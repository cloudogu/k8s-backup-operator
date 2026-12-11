//go:build acceptance

package specs

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	componentv1 "github.com/cloudogu/k8s-component-lib/api/v1"
	"github.com/cloudogu/k8s-registry-lib/repository"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// scaledownReplicasLabel holds the replica count captured at scale-down
	// time. A leftover value means a previous restore did not finish.
	scaledownReplicasLabel = "k8s.cloudogu.com/restore-scaledown-replicas"
	// backupScopeLabel marks component resources that the restore flow deletes
	// before restoring, if their component is restored.
	backupScopeLabel = "k8s.cloudogu.com/backup-scope"
	// acceptanceProviderHoldFinalizer keeps the Velero restores observable after their deletion was
	// requested, so the spec can verify that the parent remains protected until the children are gone.
	acceptanceProviderHoldFinalizer = "k8s.cloudogu.com/acceptance-provider-hold"
	// acceptanceParentHoldFinalizer keeps the parent observable after the operator released it, so
	// the deleting status and the operator finalizer removal can be asserted independently.
	acceptanceParentHoldFinalizer = "k8s.cloudogu.com/acceptance-parent-hold"
	// These values mirror the restore controller's namespace-wide Lease contract. Keeping them in
	// the black-box spec avoids coupling the acceptance test to controller implementation types.
	leaseName                     = "k8s-backup-operator-lease"
	leaseHolderNameAnnotation     = "k8s.cloudogu.com/backup-operator-lease-holder-name"
	reasonWaitingForActiveRestore = "WaitingForActiveRestore"
	// reasonProviderRestoreTimedOut mirrors the reason of a restore whose provider restores did not
	// complete before the restore timeout expired.
	reasonProviderRestoreTimedOut = "ProviderRestoreTimedOut"
	// providerDeploymentName is the default name of the provider deployment the operator checks.
	providerDeploymentName = "velero"

	restoreTestNamespace       = "ecosystem"
	throwawayReplicas    int32 = 2
)

// Restore is a namespace-wide destructive operation: it scales down the workloads of every restored
// dogu and component, deletes the restored dogus, and deletes every ConfigMap, Secret and PVC
// labeled with the backup scope of a restored component. It therefore must never run concurrently
// with the Backup specs or with itself, hence Serial. Run this suite only against a disposable cluster.
var _ = Describe("Restore", Serial, Ordered, Label("restore"), func() {
	suffix := uuid.New().String()
	backupKey := client.ObjectKey{Namespace: restoreTestNamespace, Name: fmt.Sprintf("restore-spec-backup-%s", suffix)}
	restoreKey := client.ObjectKey{Namespace: restoreTestNamespace, Name: fmt.Sprintf("restore-spec-%s", suffix)}
	deploymentKey := client.ObjectKey{Namespace: restoreTestNamespace, Name: fmt.Sprintf("restore-spec-workload-%s", suffix)}
	configMapKey := client.ObjectKey{Namespace: restoreTestNamespace, Name: fmt.Sprintf("restore-spec-resource-%s", suffix)}
	foreignConfigMapKey := client.ObjectKey{Namespace: restoreTestNamespace, Name: fmt.Sprintf("restore-spec-foreign-resource-%s", suffix)}
	// foreignComponent is not installed and therefore never part of the backup.
	foreignComponent := fmt.Sprintf("restore-spec-foreign-%s", suffix)

	// restoredComponent is a component of the backup. It is read from the backup, because which
	// components are backed up depends on the cluster.
	var restoredComponent string
	// unitBackupNames are the provider backups of the units, one provider restore is expected per unit.
	var unitBackupNames []string

	BeforeAll(func(ctx SpecContext) {
		expectNoLeftoverScaledownLabels(ctx)

		// This backup is deliberately NOT deleted afterwards. The snapshots it captured were deleted faster
		// than the restore of the dogus happened, so there were always dogus left stuck without pvcs.
		By("creating a backup for the restore to reference")
		backup := createBackupWithObjectKey(backupKey)
		Expect(k8sClient.Create(ctx, backup)).Should(Succeed())
		expectBackupStatus(ctx, backupKey, backupv1.BackupStatusCompleted)

		By("reading the units and components of the backup")
		unitBackups := expectUnitBackups(ctx, backupKey.Name)
		for _, unitBackup := range unitBackups {
			unitBackupNames = append(unitBackupNames, unitBackup.Name)
		}
		restoredComponent = expectBackedUpComponent(unitBackups)

		// The scale-down selects workloads by the component label, so the workload does not have
		// to be part of the backup itself.
		By("creating a throwaway workload of a restored component")
		deployment := newThrowawayDeployment(deploymentKey, throwawayReplicas, restoredComponent)
		Expect(k8sClient.Create(ctx, deployment)).Should(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			deleteAndIgnoreNotFound(ctx, newThrowawayDeployment(deploymentKey, throwawayReplicas, restoredComponent))
		})

		// Created only after the backup completed, so it is absent
		// from the backup. Cleanup must delete it and we assert that nothing brings it back.
		By("creating a throwaway resource of a restored component labeled for backup scope")
		configMap := newThrowawayConfigMap(configMapKey, restoredComponent)
		Expect(k8sClient.Create(ctx, configMap)).Should(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			deleteAndIgnoreNotFound(ctx, newThrowawayConfigMap(configMapKey, restoredComponent))
		})

		By("creating a throwaway resource of a component that is not restored labeled for backup scope")
		foreignConfigMap := newThrowawayConfigMap(foreignConfigMapKey, foreignComponent)
		Expect(k8sClient.Create(ctx, foreignConfigMap)).Should(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			deleteAndIgnoreNotFound(ctx, newThrowawayConfigMap(foreignConfigMapKey, foreignComponent))
		})
	})

	Describe("Creating a Restore", Ordered, func() {
		It("when a restore is created", func(ctx SpecContext) {
			restore := newRestoreWithObjectKey(restoreKey, backupKey.Name)
			Expect(k8sClient.Create(ctx, restore)).Should(Succeed())
		})

		It("the maintenance mode is active", func(ctx SpecContext) {
			Eventually(func(g Gomega) {
				maintenanceMode := repository.NewMaintenanceModeAdapter("k8s-backup-operator", k8sClient, restoreTestNamespace)
				description, active, err := maintenanceMode.GetStatus(ctx)
				g.Expect(err).ShouldNot(HaveOccurred())
				g.Expect(active).Should(BeTrue(),
					"maintenance mode must be active before the provider restore starts")
				g.Expect(description.Title).Should(Equal("Service temporary unavailable"))
				g.Expect(description.Text).Should(Equal("Restore in progress"))
			}).
				WithTimeout(2 * time.Minute).
				WithPolling(5 * time.Second).
				Should(Succeed())
		})

		It("the workload of a restored component is scaled down", func(ctx SpecContext) {
			Eventually(func(g Gomega) {
				deployment := &appsv1.Deployment{}
				g.Expect(k8sClient.Get(ctx, deploymentKey, deployment)).Should(Succeed())
				g.Expect(deployment.Spec.Replicas).ShouldNot(BeNil())
				g.Expect(*deployment.Spec.Replicas).Should(BeZero(),
					"the workload of a restored component must be scaled down before its resources are restored")
				g.Expect(deployment.Labels).Should(HaveKeyWithValue(scaledownReplicasLabel, strconv.Itoa(int(throwawayReplicas))),
					"the scale-down must remember the replica count for the scale-up")
			}).
				WithTimeout(2 * time.Minute).
				WithPolling(time.Second).
				Should(Succeed())
		})

		It("the provider's restores are created", func(ctx SpecContext) {
			Eventually(func(g Gomega) {
				g.Expect(providerRestoresOf(ctx, g, restoreKey)).ShouldNot(BeEmpty())
			}).
				WithTimeout(2 * time.Minute).
				WithPolling(5 * time.Second).
				Should(Succeed())
		})

		It("the restore reaches the completed status", func(ctx SpecContext) {
			expectRestoreStatus(ctx, restoreKey, backupv1.RestoreStatusCompleted)

			maintenanceMode := repository.NewMaintenanceModeAdapter("k8s-backup-operator", k8sClient, restoreTestNamespace)
			Eventually(func(g Gomega) {
				_, active, err := maintenanceMode.GetStatus(ctx)
				g.Expect(err).ShouldNot(HaveOccurred())
				g.Expect(active).Should(BeFalse(),
					"a completed restore must have deactivated maintenance mode")
			}).
				WithTimeout(5 * time.Minute).
				WithPolling(2 * time.Second).
				Should(Succeed())
		})

		It("exactly one provider restore was created per unit backup", func(ctx SpecContext) {
			restore := &backupv1.Restore{}
			Expect(k8sClient.Get(ctx, restoreKey, restore)).Should(Succeed())

			children := providerRestoresOf(ctx, Default, restoreKey)
			var restoredBackupNames []string
			for _, child := range children {
				controller := metav1.GetControllerOf(&child)
				Expect(controller).ShouldNot(BeNil(), "provider restore %s has no controller", child.Name)
				Expect(controller.UID).Should(Equal(restore.UID),
					"provider restore %s must be controlled by restore %s", child.Name, restore.Name)
				restoredBackupNames = append(restoredBackupNames, child.Spec.BackupName)
			}

			Expect(restoredBackupNames).Should(ConsistOf(unitBackupNames),
				"every unit backup must be restored exactly once")
		})

		It("the labeled resource of a restored component was deleted by the cleanup", func(ctx SpecContext) {
			configMap := &corev1.ConfigMap{}
			err := k8sClient.Get(ctx, configMapKey, configMap)
			Expect(apierrors.IsNotFound(err)).To(BeTrue(),
				"ConfigMap %s carries the backup scope label of the restored component %s and was not part of the backup, "+
					"so the restore cleanup must have deleted it permanently", configMapKey.Name, restoredComponent)
		})

		It("the labeled resource of a component that is not restored was left untouched", func(ctx SpecContext) {
			configMap := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, foreignConfigMapKey, configMap)).Should(Succeed(),
				"ConfigMap %s belongs to component %s, which is not part of the backup, "+
					"so the restore cleanup must not delete it", foreignConfigMapKey.Name, foreignComponent)
		})

		It("the scaled-down workload is back at its original replica count", func(ctx SpecContext) {
			Eventually(func(g Gomega) {
				deployment := &appsv1.Deployment{}
				g.Expect(k8sClient.Get(ctx, deploymentKey, deployment)).Should(Succeed())
				g.Expect(deployment.Spec.Replicas).ShouldNot(BeNil())
				g.Expect(*deployment.Spec.Replicas).Should(Equal(throwawayReplicas),
					"the restore must scale the workload back to the replica count it captured, not to zero or one")
				g.Expect(deployment.Labels).ShouldNot(HaveKey(scaledownReplicasLabel),
					"the scaledown bookkeeping label must be removed once the workload is scaled up again")
			}).
				WithTimeout(10 * time.Minute).
				WithPolling(5 * time.Second).
				Should(Succeed())
		})

		It("every restored volume is bound and every workload becomes ready", func(ctx SpecContext) {
			expectWorkloadsConverged(ctx)
		})

		It("reconciling the completed restore again changes nothing", func(ctx SpecContext) {
			By("forcing a new reconcile of the already completed restore")
			restore := &backupv1.Restore{}
			Expect(k8sClient.Get(ctx, restoreKey, restore)).Should(Succeed())
			patch := client.MergeFrom(restore.DeepCopy())
			if restore.Annotations == nil {
				restore.Annotations = map[string]string{}
			}
			restore.Annotations["k8s.cloudogu.com/restore-spec-touch"] = suffix
			Expect(k8sClient.Patch(ctx, restore, patch)).Should(Succeed())

			By("verifying the restore stays completed and the workload stays scaled up")
			Consistently(func(g Gomega) {
				persisted := &backupv1.Restore{}
				g.Expect(k8sClient.Get(ctx, restoreKey, persisted)).Should(Succeed())
				g.Expect(persisted.Status.Status).Should(Equal(backupv1.RestoreStatusCompleted))

				deployment := &appsv1.Deployment{}
				g.Expect(k8sClient.Get(ctx, deploymentKey, deployment)).Should(Succeed())
				g.Expect(deployment.Spec.Replicas).ShouldNot(BeNil())
				g.Expect(*deployment.Spec.Replicas).Should(Equal(throwawayReplicas))
			}).
				WithTimeout(30 * time.Second).
				WithPolling(5 * time.Second).
				Should(Succeed())
		})
	})

	Describe("Deleting a restore", Ordered, func() {
		// restoreUID is captured up front, because the provider restores are found by the UID of their
		// parent, which is gone at the end of these specs.
		var restoreUID types.UID
		var childKeys []client.ObjectKey

		BeforeAll(func(ctx SpecContext) {
			restore := &backupv1.Restore{}
			Expect(k8sClient.Get(ctx, restoreKey, restore)).Should(Succeed())
			restoreUID = restore.UID

			DeferCleanup(func(ctx SpecContext) {
				for _, childKey := range childKeys {
					removeObjectFinalizerAndIgnoreNotFound(ctx, childKey, &velerov1.Restore{}, acceptanceProviderHoldFinalizer)
				}
				removeObjectFinalizerAndIgnoreNotFound(ctx, restoreKey, &backupv1.Restore{}, acceptanceParentHoldFinalizer)
				for _, childKey := range childKeys {
					deleteAndIgnoreNotFound(ctx, &velerov1.Restore{ObjectMeta: metav1.ObjectMeta{Name: childKey.Name, Namespace: childKey.Namespace}})
				}
				deleteAndIgnoreNotFound(ctx, newRestoreWithObjectKey(restoreKey, backupKey.Name))
			})

			children := providerRestoresOfUID(ctx, Default, restoreUID)
			Expect(children).ShouldNot(BeEmpty(), "the completed restore must still own its provider restores")
			for _, child := range children {
				childKeys = append(childKeys, client.ObjectKeyFromObject(&child))
			}

			By("holding the parent and every provider restore so every deletion stage remains observable")
			ensureObjectFinalizer(ctx, restoreKey, &backupv1.Restore{}, acceptanceParentHoldFinalizer)
			for _, childKey := range childKeys {
				ensureObjectFinalizer(ctx, childKey, &velerov1.Restore{}, acceptanceProviderHoldFinalizer)
			}
		})

		It("if the restore is deleted", func(ctx SpecContext) {
			restore := newRestoreWithObjectKey(restoreKey, backupKey.Name)
			Expect(k8sClient.Delete(ctx, restore)).Should(Succeed())
		})

		It("every provider restore starts terminating while the parent remains protected", func(ctx SpecContext) {
			Eventually(func(g Gomega) {
				for _, childKey := range childKeys {
					veleroRestore := &velerov1.Restore{}
					g.Expect(k8sClient.Get(ctx, childKey, veleroRestore)).Should(Succeed())
					g.Expect(veleroRestore.DeletionTimestamp).ShouldNot(BeNil(),
						"provider restore %s must be deleted together with its parent", childKey.Name)
				}

				restore := &backupv1.Restore{}
				g.Expect(k8sClient.Get(ctx, restoreKey, restore)).Should(Succeed())
				g.Expect(restore.Finalizers).Should(ContainElement(backupv1.RestoreFinalizer),
					"the parent must remain protected while its provider restores still exist")
			}).
				WithTimeout(10 * time.Minute).
				WithPolling(5 * time.Second).
				Should(Succeed())
		})

		It("the provider restores are deleted after their holds are released", func(ctx SpecContext) {
			for _, childKey := range childKeys {
				removeObjectFinalizerAndIgnoreNotFound(ctx, childKey, &velerov1.Restore{}, acceptanceProviderHoldFinalizer)
			}

			Eventually(func(g Gomega) {
				g.Expect(providerRestoresOfUID(ctx, g, restoreUID)).Should(BeEmpty())
			}).
				WithTimeout(10 * time.Minute).
				WithPolling(10 * time.Second).
				Should(Succeed())
		})

		It("the parent persists the deleting status and releases only the operator finalizer", func(ctx SpecContext) {
			Eventually(func(g Gomega) {
				restore := &backupv1.Restore{}
				g.Expect(k8sClient.Get(ctx, restoreKey, restore)).Should(Succeed())
				g.Expect(restore.Status.Status).Should(Equal(backupv1.RestoreStatusDeleting))
				g.Expect(restore.Finalizers).ShouldNot(ContainElement(backupv1.RestoreFinalizer))
				g.Expect(restore.Finalizers).Should(ContainElement(acceptanceParentHoldFinalizer),
					"the operator must not remove finalizers owned by another controller")
			}).
				WithTimeout(10 * time.Minute).
				WithPolling(5 * time.Second).
				Should(Succeed())
		})

		It("the parent is deleted after the acceptance hold is released", func(ctx SpecContext) {
			removeObjectFinalizerAndIgnoreNotFound(ctx, restoreKey, &backupv1.Restore{}, acceptanceParentHoldFinalizer)

			Eventually(func(g Gomega) {
				restore := &backupv1.Restore{}
				err := k8sClient.Get(ctx, restoreKey, restore)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}).
				WithTimeout(2 * time.Minute).
				WithPolling(2 * time.Second).
				Should(Succeed())
		})
	})

	// A timed out restore leaves the restored dogus and components incomplete, so these specs must run
	// before a complete restore, which repairs the ecosystem again (here: the lease specs).
	Describe("Timing out a Restore", Ordered, func() {
		timeoutKey := client.ObjectKey{Namespace: restoreTestNamespace, Name: fmt.Sprintf("restore-timeout-%s", suffix)}
		providerKey := client.ObjectKey{Namespace: restoreTestNamespace, Name: providerDeploymentName}
		var undecidedKeys []client.ObjectKey
		var finishedKeys []client.ObjectKey

		BeforeAll(func(ctx SpecContext) {
			expectNoLeftoverScaledownLabels(ctx)

			DeferCleanup(func(ctx SpecContext) {
				for _, childKey := range undecidedKeys {
					removeObjectFinalizerAndIgnoreNotFound(ctx, childKey, &velerov1.Restore{}, acceptanceProviderHoldFinalizer)
				}
				scaleDeploymentAndWait(ctx, providerKey, 1)
			})
		})

		It("when a restore is created and the provider is stopped after the first unit was started", func(ctx SpecContext) {
			Expect(k8sClient.Create(ctx, newRestoreWithObjectKey(timeoutKey, backupKey.Name))).Should(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(providerRestoresOf(ctx, g, timeoutKey)).ShouldNot(BeEmpty())
			}).
				WithTimeout(10 * time.Minute).
				WithPolling(time.Second).
				Should(Succeed())

			// This could be flaky if all restore units are completed before velero is scaled down.
			// But with lop-idp installed (as condition for the whole acceptance test), the component unit should
			// not finish before the scale down.
			scaleDeploymentAndWait(ctx, providerKey, 0)
		})

		It("a unit stays unfinished while the provider is stopped", func(ctx SpecContext) {
			// The first unit may have finished before the provider was stopped. The operator then starts
			// the next unit, which stays unfinished without a provider. Once an unfinished unit exists,
			// the operator starts no further one, so the set of children is stable.
			Eventually(func(g Gomega) {
				children := providerRestoresOf(ctx, g, timeoutKey)

				var undecided, finished []client.ObjectKey
				for _, child := range children {
					if isFailedProviderRestorePhase(child.Status.Phase) {
						StopTrying(fmt.Sprintf("provider restore %s failed with phase %s before the timeout, "+
							"the restore would fail with a provider failure instead of a timeout", child.Name, child.Status.Phase)).Now()
					}
					if child.Status.Phase == velerov1.RestorePhaseCompleted {
						finished = append(finished, client.ObjectKeyFromObject(&child))
					} else {
						undecided = append(undecided, client.ObjectKeyFromObject(&child))
					}
				}

				if len(undecided) == 0 && len(finished) == len(unitBackupNames) {
					StopTrying("every unit finished before the provider was stopped, so no unit is left to time out; " +
						"the backup needs more or larger units").Now()
				}
				g.Expect(undecided).ShouldNot(BeEmpty(), "waiting for the operator to start the next unit")

				undecidedKeys, finishedKeys = undecided, finished
			}).
				WithTimeout(5 * time.Minute).
				WithPolling(2 * time.Second).
				Should(Succeed())

			// Wait and be sure no more units will be created.
			Consistently(func(g Gomega) {
				g.Expect(providerRestoresOf(ctx, g, timeoutKey)).Should(HaveLen(len(undecidedKeys) + len(finishedKeys)))
			}).
				WithTimeout(15 * time.Second).
				WithPolling(3 * time.Second).
				Should(Succeed())

			By("holding the unfinished provider restores so that their deletion remains observable")
			for _, childKey := range undecidedKeys {
				ensureObjectFinalizer(ctx, childKey, &velerov1.Restore{}, acceptanceProviderHoldFinalizer)
			}
		})

		It("when the restore timeout expires", func(ctx SpecContext) {
			restore := &backupv1.Restore{}
			Expect(k8sClient.Get(ctx, timeoutKey, restore)).Should(Succeed())
			Expect(restore.Status.StartTimestamp.IsZero()).Should(BeFalse(),
				"a restore that started its units must have a start timestamp")

			// A merge patch without resource version wins against the operator, which retries its own
			// status writes on conflict and never moves an existing start timestamp.
			patch := client.MergeFrom(restore.DeepCopy())
			restore.Status.StartTimestamp = metav1.NewTime(time.Now().Add(-30 * 24 * time.Hour))
			Expect(k8sClient.Status().Patch(ctx, restore, patch)).Should(Succeed())
		})

		It("the unfinished provider restores are deleted and the finished ones are kept", func(ctx SpecContext) {
			Eventually(func(g Gomega) {
				for _, childKey := range undecidedKeys {
					child := &velerov1.Restore{}
					g.Expect(k8sClient.Get(ctx, childKey, child)).Should(Succeed())
					g.Expect(child.DeletionTimestamp).ShouldNot(BeNil(),
						"the unfinished provider restore %s must be deleted after the timeout", childKey.Name)
				}
			}).
				WithTimeout(5 * time.Minute).
				WithPolling(2 * time.Second).
				Should(Succeed())

			for _, childKey := range finishedKeys {
				child := &velerov1.Restore{}
				Expect(k8sClient.Get(ctx, childKey, child)).Should(Succeed())
				Expect(child.DeletionTimestamp).Should(BeNil(),
					"the finished provider restore %s must be kept after the timeout", childKey.Name)
			}
		})

		It("the restore fails with the provider timeout", func(ctx SpecContext) {
			Eventually(func(g Gomega) {
				restore := &backupv1.Restore{}
				g.Expect(k8sClient.Get(ctx, timeoutKey, restore)).Should(Succeed())

				provider := meta.FindStatusCondition(restore.Status.Conditions, backupv1.ConditionProviderSucceeded)
				g.Expect(provider).ShouldNot(BeNil())
				g.Expect(provider.Status).Should(Equal(metav1.ConditionFalse))
				g.Expect(provider.Reason).Should(Equal(reasonProviderRestoreTimedOut))

				succeeded := meta.FindStatusCondition(restore.Status.Conditions, backupv1.ConditionSucceeded)
				g.Expect(succeeded).ShouldNot(BeNil())
				g.Expect(succeeded.Status).Should(Equal(metav1.ConditionFalse))
				g.Expect(succeeded.Reason).Should(Equal(reasonProviderRestoreTimedOut),
					"the provider timeout must stay the reason, even if the workloads did not become ready in time")
			}).
				WithTimeout(10 * time.Minute).
				WithPolling(2 * time.Second).
				Should(Succeed())
		})

		It("the maintenance mode is disabled and the workload is scaled up after the timeout", func(ctx SpecContext) {
			expectMaintenanceMode(ctx, false)

			Eventually(func(g Gomega) {
				deployment := &appsv1.Deployment{}
				g.Expect(k8sClient.Get(ctx, deploymentKey, deployment)).Should(Succeed())
				g.Expect(deployment.Spec.Replicas).ShouldNot(BeNil())
				g.Expect(*deployment.Spec.Replicas).Should(Equal(throwawayReplicas))
				g.Expect(deployment.Labels).ShouldNot(HaveKey(scaledownReplicasLabel))
			}).
				WithTimeout(5 * time.Minute).
				WithPolling(2 * time.Second).
				Should(Succeed())
		})
	})

	Describe("Serializing concurrent Restores with a Lease", Ordered, func() {
		firstKey := client.ObjectKey{Namespace: restoreTestNamespace, Name: fmt.Sprintf("restore-lease-first-%s", suffix)}
		secondKey := client.ObjectKey{Namespace: restoreTestNamespace, Name: fmt.Sprintf("restore-lease-second-%s", suffix)}
		leaseKey := client.ObjectKey{Namespace: restoreTestNamespace, Name: leaseName}
		var holderKey client.ObjectKey
		var waiterKey client.ObjectKey

		BeforeAll(func(ctx SpecContext) {
			DeferCleanup(func(ctx SpecContext) {
				deleteAndIgnoreNotFound(ctx, newRestoreWithObjectKey(firstKey, backupKey.Name))
				deleteAndIgnoreNotFound(ctx, newRestoreWithObjectKey(secondKey, backupKey.Name))
			})
		})

		It("creates two competing restores", func(ctx SpecContext) {
			Expect(k8sClient.Create(ctx, newRestoreWithObjectKey(firstKey, backupKey.Name))).Should(Succeed())
			Expect(k8sClient.Create(ctx, newRestoreWithObjectKey(secondKey, backupKey.Name))).Should(Succeed())
		})

		It("allows only the lease holder to start its provider restores", func(ctx SpecContext) {
			Eventually(func(g Gomega) {
				lease := &coordinationv1.Lease{}
				g.Expect(k8sClient.Get(ctx, leaseKey, lease)).Should(Succeed())
				g.Expect(lease.Spec.HolderIdentity).ShouldNot(BeNil())

				var observedHolderKey client.ObjectKey
				var observedWaiterKey client.ObjectKey
				if lease.Annotations[leaseHolderNameAnnotation] == firstKey.Name {
					observedHolderKey, observedWaiterKey = firstKey, secondKey
				} else {
					observedHolderKey, observedWaiterKey = secondKey, firstKey
				}
				g.Expect(lease.Annotations[leaseHolderNameAnnotation]).Should(
					Or(Equal(firstKey.Name), Equal(secondKey.Name)),
					"the lease must be held by one of the competing restores")

				holder := &backupv1.Restore{}
				g.Expect(k8sClient.Get(ctx, observedHolderKey, holder)).Should(Succeed())
				g.Expect(*lease.Spec.HolderIdentity).Should(Equal(string(holder.UID)))

				waiter := &backupv1.Restore{}
				g.Expect(k8sClient.Get(ctx, observedWaiterKey, waiter)).Should(Succeed())
				condition := meta.FindStatusCondition(waiter.Status.Conditions, backupv1.ConditionSucceeded)
				g.Expect(condition).ShouldNot(BeNil())
				g.Expect(condition.Status).Should(Equal(metav1.ConditionUnknown))
				g.Expect(condition.Reason).Should(Equal(reasonWaitingForActiveRestore))

				g.Expect(providerRestoresOfUID(ctx, g, waiter.UID)).Should(BeEmpty(),
					"the waiting restore must not start a provider restore before it owns the lease")

				holderKey, waiterKey = observedHolderKey, observedWaiterKey
			}).
				WithTimeout(10 * time.Minute).
				WithPolling(2 * time.Second).
				Should(Succeed())
		})

		It("completes the initial lease holder", func(ctx SpecContext) {
			expectRestoreStatus(ctx, holderKey, backupv1.RestoreStatusCompleted)
		})

		It("transfers the lease to the waiting restore", func(ctx SpecContext) {
			Eventually(func(g Gomega) {
				waiter := &backupv1.Restore{}
				g.Expect(k8sClient.Get(ctx, waiterKey, waiter)).Should(Succeed())

				lease := &coordinationv1.Lease{}
				g.Expect(k8sClient.Get(ctx, leaseKey, lease)).Should(Succeed())
				g.Expect(lease.Annotations[leaseHolderNameAnnotation]).Should(Equal(waiterKey.Name))
				g.Expect(lease.Spec.HolderIdentity).ShouldNot(BeNil())
				g.Expect(*lease.Spec.HolderIdentity).Should(Equal(string(waiter.UID)))
			}).
				WithTimeout(10 * time.Minute).
				WithPolling(2 * time.Second).
				Should(Succeed())
		})

		It("starts and completes the restore after acquiring the lease", func(ctx SpecContext) {
			Eventually(func(g Gomega) {
				g.Expect(providerRestoresOf(ctx, g, waiterKey)).ShouldNot(BeEmpty())
			}).
				WithTimeout(30 * time.Minute).
				WithPolling(5 * time.Second).
				Should(Succeed())

			expectRestoreStatus(ctx, waiterKey, backupv1.RestoreStatusCompleted)
		})
	})
})

// providerRestoresOf lists the provider restores the operator created for the restore with the given key.
func providerRestoresOf(ctx context.Context, g Gomega, key client.ObjectKey) []velerov1.Restore {
	restore := &backupv1.Restore{}
	g.Expect(k8sClient.Get(ctx, key, restore)).Should(Succeed())

	return providerRestoresOfUID(ctx, g, restore.UID)
}

// providerRestoresOfUID lists the provider restores of the units by the UID label of their parent.
// The name label is not used, because it is truncated and would also match the children of an
// earlier restore with the same name.
func providerRestoresOfUID(ctx context.Context, g Gomega, uid types.UID) []velerov1.Restore {
	children := &velerov1.RestoreList{}
	g.Expect(k8sClient.List(ctx, children, client.InNamespace(restoreTestNamespace),
		client.MatchingLabels{backupv1.RestoreSourceUIDLabelKey: string(uid)})).Should(Succeed())

	return children.Items
}

// expectUnitBackups returns the provider backups of the units of the given backup. A backup without
// units is a legacy backup, which these specs do not cover.
func expectUnitBackups(ctx SpecContext, backupName string) []velerov1.Backup {
	unitBackups := &velerov1.BackupList{}
	Expect(k8sClient.List(ctx, unitBackups, client.InNamespace(restoreTestNamespace),
		client.MatchingLabels{backupv1.BackupLabelKey: backupv1.GetTruncatedName(backupName)})).Should(Succeed())
	Expect(unitBackups.Items).ShouldNot(BeEmpty(),
		"backup %s has no unit backups labeled with %s", backupName, backupv1.BackupLabelKey)

	return unitBackups.Items
}

// expectBackedUpComponent returns a component of the backup. A component is only backed up if it owns
// resources labeled for backup scope, so the cluster must provide at least one such component.
func expectBackedUpComponent(unitBackups []velerov1.Backup) string {
	for _, unitBackup := range unitBackups {
		annotation, ok := unitBackup.Annotations[backupv1.ComponentsAnnotationKey]
		if !ok {
			continue
		}

		var components []backupv1.ComponentVersion
		Expect(json.Unmarshal([]byte(annotation), &components)).Should(Succeed())
		if len(components) > 0 {
			return components[0].Name
		}
	}

	Fail(fmt.Sprintf("the backup contains no component; the cluster needs at least one component "+
		"with resources labeled %s to test the restore of components", backupScopeLabel))
	return ""
}

// expectNoLeftoverScaledownLabels fails fast when a previous restore left
// backup labels behind. Scale-down skips workloads that already carry the
// replicas label and scale-up would then write back a stale count, so running
// on top of dirty state produces misleading failures.
func expectNoLeftoverScaledownLabels(ctx SpecContext) {
	deployments := &appsv1.DeploymentList{}
	Expect(k8sClient.List(ctx, deployments, client.InNamespace(restoreTestNamespace))).Should(Succeed())

	var dirty []string
	for _, deployment := range deployments.Items {
		if _, exists := deployment.Labels[scaledownReplicasLabel]; exists {
			dirty = append(dirty, deployment.Name)
		}
	}
	Expect(dirty).Should(BeEmpty(),
		"workloads still carry %s from an unfinished restore; clean the cluster before running these specs",
		scaledownReplicasLabel)
}

// expectWorkloadsConverged waits until the namespace is actually usable again.
func expectWorkloadsConverged(ctx SpecContext) {
	Eventually(func(g Gomega) {
		claims := &corev1.PersistentVolumeClaimList{}
		g.Expect(k8sClient.List(ctx, claims, client.InNamespace(restoreTestNamespace))).Should(Succeed())
		for _, claim := range claims.Items {
			g.Expect(claim.Status.Phase).Should(Equal(corev1.ClaimBound),
				"PersistentVolumeClaim %s is %s; a restored volume that never binds usually means its "+
					"snapshot is gone", claim.Name, claim.Status.Phase)
		}

		deployments := &appsv1.DeploymentList{}
		g.Expect(k8sClient.List(ctx, deployments, client.InNamespace(restoreTestNamespace))).Should(Succeed())
		for _, deployment := range deployments.Items {
			desired := int32(1)
			if deployment.Spec.Replicas != nil {
				desired = *deployment.Spec.Replicas
			}
			g.Expect(deployment.Status.ReadyReplicas).Should(Equal(desired),
				"Deployment %s has %d/%d ready replicas", deployment.Name,
				deployment.Status.ReadyReplicas, desired)
		}
	}).
		WithTimeout(15 * time.Minute).
		WithPolling(10 * time.Second).
		Should(Succeed())
}

// expectBackupStatus waits for the backup to reach status.
//
// A failed assertion inside Eventually only means "not yet", so a backup that
// has already failed would otherwise be polled until the timeout expires. The
// failed status is terminal, so abort the retry loop with StopTrying instead of
// waiting ten minutes for a state that can no longer change.
func expectBackupStatus(ctx SpecContext, key client.ObjectKey, status string) {
	Eventually(func(g Gomega) {
		backup := &backupv1.Backup{}
		g.Expect(k8sClient.Get(ctx, key, backup)).Should(Succeed())

		if status != backupv1.BackupStatusFailed && backup.Status.Status == backupv1.BackupStatusFailed {
			StopTrying(fmt.Sprintf("backup %s reached the terminal status %q while waiting for %q",
				key.Name, backupv1.BackupStatusFailed, status)).
				Attach("backup status", backup.Status).
				Now()
		}

		g.Expect(backup.Status.Status).Should(Equal(status))
	}).
		WithTimeout(10 * time.Minute).
		WithPolling(5 * time.Second).
		Should(Succeed())
}

// expectRestoreStatus waits for the restore to reach status. See
// expectBackupStatus for why the terminal failed status aborts the retry loop.
func expectRestoreStatus(ctx SpecContext, key client.ObjectKey, status string) {
	Eventually(func(g Gomega) {
		restore := &backupv1.Restore{}
		g.Expect(k8sClient.Get(ctx, key, restore)).Should(Succeed())

		if status != backupv1.RestoreStatusFailed && restore.Status.Status == backupv1.RestoreStatusFailed {
			StopTrying(fmt.Sprintf("restore %s reached the terminal status %q while waiting for %q",
				key.Name, backupv1.RestoreStatusFailed, status)).
				Attach("restore status", restore.Status).
				Now()
		}

		g.Expect(restore.Status.Status).Should(Equal(status))
	}).
		WithTimeout(10 * time.Minute).
		WithPolling(5 * time.Second).
		Should(Succeed())
}

func deleteAndIgnoreNotFound(ctx SpecContext, object client.Object) {
	err := k8sClient.Delete(ctx, object)
	if err != nil && !apierrors.IsNotFound(err) {
		Expect(err).ShouldNot(HaveOccurred())
	}
}

// ensureObjectFinalizer adds a test-owned finalizer and retries conflicts with other controllers.
func ensureObjectFinalizer(ctx SpecContext, key client.ObjectKey, object client.Object, finalizer string) {
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, key, object)).Should(Succeed())
		before := object.DeepCopyObject().(client.Object)
		if !controllerutil.AddFinalizer(object, finalizer) {
			return
		}

		g.Expect(k8sClient.Patch(ctx, object, client.MergeFrom(before))).Should(Succeed())
	}).
		WithTimeout(2 * time.Minute).
		WithPolling(time.Second).
		Should(Succeed())
}

// removeObjectFinalizerAndIgnoreNotFound releases a test-owned hold during the spec and cleanup.
func removeObjectFinalizerAndIgnoreNotFound(ctx SpecContext, key client.ObjectKey, object client.Object, finalizer string) {
	Eventually(func(g Gomega) {
		err := k8sClient.Get(ctx, key, object)
		if apierrors.IsNotFound(err) {
			return
		}
		g.Expect(err).ShouldNot(HaveOccurred())

		before := object.DeepCopyObject().(client.Object)
		if !controllerutil.RemoveFinalizer(object, finalizer) {
			return
		}

		g.Expect(k8sClient.Patch(ctx, object, client.MergeFrom(before))).Should(Succeed())
	}).
		WithTimeout(2 * time.Minute).
		WithPolling(time.Second).
		Should(Succeed())
}

// expectMaintenanceMode waits until the maintenance mode has the given state.
func expectMaintenanceMode(ctx SpecContext, active bool) {
	maintenanceMode := repository.NewMaintenanceModeAdapter("k8s-backup-operator", k8sClient, restoreTestNamespace)
	Eventually(func(g Gomega) {
		_, isActive, err := maintenanceMode.GetStatus(ctx)
		g.Expect(err).ShouldNot(HaveOccurred())
		g.Expect(isActive).Should(Equal(active), "maintenance mode active")
	}).
		WithTimeout(5 * time.Minute).
		WithPolling(2 * time.Second).
		Should(Succeed())
}

// scaleDeploymentAndWait scales the deployment and waits until it reached the replica count. When
// scaled to zero, it also waits until every pod is gone, because a terminating pod may still work.
func scaleDeploymentAndWait(ctx SpecContext, key client.ObjectKey, replicas int32) {
	Eventually(func(g Gomega) {
		deployment := &appsv1.Deployment{}
		g.Expect(k8sClient.Get(ctx, key, deployment)).Should(Succeed())
		patch := client.MergeFrom(deployment.DeepCopy())
		deployment.Spec.Replicas = &replicas
		g.Expect(k8sClient.Patch(ctx, deployment, patch)).Should(Succeed())
	}).
		WithTimeout(time.Minute).
		WithPolling(time.Second).
		Should(Succeed())

	Eventually(func(g Gomega) {
		deployment := &appsv1.Deployment{}
		g.Expect(k8sClient.Get(ctx, key, deployment)).Should(Succeed())
		g.Expect(deployment.Status.ObservedGeneration).Should(BeNumerically(">=", deployment.Generation))

		if replicas > 0 {
			g.Expect(deployment.Status.ReadyReplicas).Should(Equal(replicas))
			return
		}

		g.Expect(deployment.Status.Replicas).Should(BeZero())
		selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
		g.Expect(err).ShouldNot(HaveOccurred())
		pods := &corev1.PodList{}
		g.Expect(k8sClient.List(ctx, pods, client.InNamespace(key.Namespace),
			client.MatchingLabelsSelector{Selector: selector})).Should(Succeed())
		g.Expect(pods.Items).Should(BeEmpty(), "the pods of deployment %s are still terminating", key.Name)
	}).
		WithTimeout(5 * time.Minute).
		WithPolling(2 * time.Second).
		Should(Succeed())
}

// isFailedProviderRestorePhase reports whether the provider restore finished unsuccessfully.
func isFailedProviderRestorePhase(phase velerov1.RestorePhase) bool {
	return phase == velerov1.RestorePhaseFailed ||
		phase == velerov1.RestorePhasePartiallyFailed ||
		phase == velerov1.RestorePhaseFailedValidation
}

func newRestoreWithObjectKey(objectKey client.ObjectKey, backupName string) *backupv1.Restore {
	return &backupv1.Restore{
		ObjectMeta: metav1.ObjectMeta{
			Name:      objectKey.Name,
			Namespace: objectKey.Namespace,
		},
		Spec: backupv1.RestoreSpec{
			Provider:   backupv1.ProviderVelero,
			BackupName: backupName,
		},
	}
}

// newThrowawayDeployment builds a workload of the given component to test the scale down and
// correct scale up again. The scale-down selects the workloads of the restored components by their
// component label.
func newThrowawayDeployment(objectKey client.ObjectKey, replicas int32, component string) *appsv1.Deployment {
	selector := map[string]string{"app": objectKey.Name}

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      objectKey.Name,
			Namespace: objectKey.Namespace,
			Labels:    map[string]string{componentv1.ComponentNameLabelKey: component},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: selector},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: selector},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    "pause",
						Image:   "registry.k8s.io/pause:3.9",
						Command: nil,
					}},
				},
			},
		},
	}
}

// newThrowawayConfigMap builds a resource of the given component labeled for backup scope. The
// restore cleanup deletes it only if the component is restored.
func newThrowawayConfigMap(objectKey client.ObjectKey, component string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      objectKey.Name,
			Namespace: objectKey.Namespace,
			Labels: map[string]string{
				backupScopeLabel:                  "restore",
				componentv1.ComponentNameLabelKey: component,
			},
		},
		Data: map[string]string{"spec": "throwaway"},
	}
}
