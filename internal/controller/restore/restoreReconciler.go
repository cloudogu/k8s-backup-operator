package restore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cloudogu/k8s-backup-operator/internal/controller/restore/state"
	"github.com/cloudogu/k8s-backup-operator/internal/logging"
	"github.com/cloudogu/k8s-backup-operator/internal/metrics"
	"github.com/cloudogu/k8s-backup-operator/internal/provider/velero"
	"github.com/cloudogu/k8s-registry-lib/repository"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	k8sv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/cloudogu/k8s-backup-operator/internal/conditions"
)

type operation string

const (
	operationCreate = operation("create")
	operationDelete = operation("delete")
	operationIgnore = operation("ignore")
)

const (
	maintenanceModeTitle = "Service temporary unavailable"
	maintenanceModeText  = "Restore in progress"
)

const (
	actionStartRestore              = "StartRestore"
	actionPrepareRestore            = "PrepareRestore"
	actionCompleteRestore           = "CompleteRestore"
	actionDeleteRestore             = "DeleteRestore"
	actionCheckProviderReadiness    = "CheckProviderReadiness"
	actionCheckSourceBackup         = "CheckSourceBackup"
	actionCreateProviderRestore     = "CreateProviderRestore"
	actionCompleteProviderRestore   = "CompleteProviderRestore"
	actionDeleteProviderRestore     = "DeleteProviderRestore"
	actionRecoverWorkloads          = "RecoverWorkloads"
	actionCheckMaintenanceMode      = "CheckMaintenanceMode"
	actionActivateMaintenanceMode   = "ActivateMaintenanceMode"
	actionDeactivateMaintenanceMode = "DeactivateMaintenanceMode"
)

func NewRestoreReconciler(
	k8sClient k8sClient,
	recorder eventRecorder,
	namespace string,
	cleanup cleanupManager,
	scaleManager scaleManager,
	sareProtector sareProtector,
	requeueDelay time.Duration,
	backupStorageName string,
	providerDeploymentName string,
	restoreTimeout time.Duration,
) *restoreReconciler {
	return &restoreReconciler{
		k8sClient:              k8sClient,
		recorder:               recorder,
		namespace:              namespace,
		cleanup:                cleanup,
		scaleManager:           scaleManager,
		sareProtector:          sareProtector,
		maintenanceModeSwitch:  repository.NewMaintenanceModeAdapter("k8s-backup-operator", k8sClient, namespace),
		stateCollector:         state.NewCollector(k8sClient),
		requeueDelay:           requeueDelay,
		backupStorageName:      backupStorageName,
		providerDeploymentName: providerDeploymentName,
		restoreTimeout:         restoreTimeout,
		conditionUpdater:       newConditionUpdater(k8sClient),
	}
}

// restoreReconciler reconciles a Restore object
type restoreReconciler struct {
	k8sClient              k8sClient
	recorder               eventRecorder
	namespace              string
	cleanup                cleanupManager
	scaleManager           scaleManager
	sareProtector          sareProtector
	maintenanceModeSwitch  maintenanceModeSwitch
	requeueDelay           time.Duration
	backupStorageName      string
	providerDeploymentName string
	restoreTimeout         time.Duration
	conditionUpdater       *conditionUpdater
	stateCollector         stateCollector
}

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.15.0/pkg/reconcile
func (r *restoreReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	metrics.UpdateRestoreReconcileTotalMetric()

	restore := &k8sv1.Restore{}
	err := r.k8sClient.Get(ctx, client.ObjectKey{Namespace: r.namespace, Name: req.Name}, restore)
	if err != nil {
		logging.Debug(ctx, fmt.Sprintf("failed to get restore resource %s/%s: %s", r.namespace, req.Name, err))
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	logging.Debug(ctx, fmt.Sprintf("found restore resource %s", req.NamespacedName))

	// Init Metric timelines for conditions
	// - no increment, just create if not exists
	metrics.InitRestoreConditionTransitionMetrics(restore.Namespace, restore.Name, restore.Spec.BackupName)
	metrics.InitRestoreStatusMetrics(restore.Namespace, restore.Name, restore.Spec.BackupName)
	metrics.InitInvalidLeaseTotalMetric(restore.Namespace, restore.Name)

	switch requiredOperation(restore) {
	case operationDelete:
		return runStages(
			ctx,
			restore,
			r.requeueDelay,
			r.ensureProviderRestoreDeleted,
			r.ensureDeletingStatus,
			r.ensureRestoreLeaseReleased,
			r.ensureDeletionFinalized,
		)
	case operationIgnore:
		logging.Debug(ctx, "restore already completed, skipping the restore workflow", "outcome", restoreOutcome(restore))
		return runStages(
			ctx,
			restore,
			r.requeueDelay,
			r.ensureLegacyConditionsMigrated,
			r.ensureRestoreLeaseReleased,
		)
	case operationCreate:
		return runStages(
			ctx,
			restore,
			r.requeueDelay,
			r.ensureLegacyConditionsMigrated,
			r.ensureConditionsInitialized,
			r.ensureMetadata,
			r.ensureActiveRestoreLease,
			r.ensureProviderReady,
			r.ensureSourceBackupUsable,
			r.ensureProviderChildState,
			r.ensureMaintenanceModeActivated,
			r.ensurePreparation,
			r.ensureProviderRestore,
			r.ensureProviderCompletion,
			r.ensureScaleUpInitiated,
			r.ensureWorkloadsReady,
			r.ensureScaleUpFinalized,
			r.ensureMaintenanceModeDeactivated,
			r.ensureRestoreCompleted,
		)
	default:
		return ctrl.Result{}, nil
	}
}

// requiredOperation decides what this reconciliation has to do. The decision is derived from the
// deletion timestamp and from the effective Succeeded condition.
func requiredOperation(restore *k8sv1.Restore) operation {
	if restore.DeletionTimestamp != nil && !restore.DeletionTimestamp.IsZero() {
		return operationDelete
	}

	if isTerminal(restore) {
		return operationIgnore
	}

	return operationCreate
}

// ensureConditionsInitialized makes a restore that is about to run observable: all conditions of the
// workflow are written as Unknown in one status write, before any destructive stage, so that a
// running restore shows the milestones it has not reached yet instead of hiding them. Only absent
// conditions are written, so a milestone a later stage resolved is never reset to Unknown.
func (r *restoreReconciler) ensureConditionsInitialized(ctx context.Context, restore *k8sv1.Restore) (*k8sv1.Restore, stageOutcome) {
	missing := conditions.Missing(restore.Status.Conditions, initialWorkflowConditions)
	if len(missing) == 0 {
		return restore, next()
	}

	initialized, err := newConditionUpdater(r.k8sClient).setConditions(ctx, restore, missing...)
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to initialize the conditions of restore %s: %w", restore.Name, err))
	}

	logging.Info(ctx, "initialized the restore conditions")
	// retry after defaultDelay is a fallback since the status write triggers an instant requeue anyway
	logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the restore conditions were initialized")
	return initialized, retryAfter(r.requeueDelay)
}

// ensureLegacyConditionsMigrated persists the Succeeded condition derived from the
// status phase of a Restore created before conditions existed. A Restore that is being deleted is left alone:
// its outcome no longer matters and writing conditions would only fight the deletion.
func (r *restoreReconciler) ensureLegacyConditionsMigrated(ctx context.Context, restore *k8sv1.Restore) (*k8sv1.Restore, stageOutcome) {
	updater := newConditionUpdater(r.k8sClient)
	hadCondition := findSuccessfulCondition(restore) != nil

	migrated, err := updater.setConditionsFromLegacyStatus(ctx, restore)
	if err != nil {
		return restore, retryOnError(err)
	}

	if !hadCondition && findSuccessfulCondition(migrated) != nil {
		logging.Info(ctx, "migrated the legacy restore status to conditions")
	}

	return migrated, next()
}

// ensureMetadata adds the finalizer and the labels of a Restore that is about to be worked on,
// in one no-op-aware write. A write ends the reconciliation and asks for another one, so that at most
// one mutating stage runs per invocation.
func (r *restoreReconciler) ensureMetadata(ctx context.Context, restore *k8sv1.Restore) (*k8sv1.Restore, stageOutcome) {
	written, err := ensureRestoreMetadata(ctx, r.k8sClient, restore)
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to converge the metadata of restore %s: %w", restore.Name, err))
	}

	if written {
		logging.Info(ctx, "persisted restore labels and finalizer")
		// retry after defaultDelay is a fallback since the metadata write triggers an instant requeue anyway
		logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the restore metadata was updated")
		return restore, retryAfter(r.requeueDelay)
	}

	return restore, next()
}

// ensureProviderChildState fails terminally before preparation if a planned unit child exists that this Restore may not use.
func (r *restoreReconciler) ensureProviderChildState(ctx context.Context, restore *k8sv1.Restore) (*k8sv1.Restore, stageOutcome) {
	// the check only protects the preparation
	prepared, err := r.isAlreadyPrepared(ctx, restore)
	if err != nil {
		return restore, retryOnError(err)
	}
	if prepared {
		return restore, next()
	}

	restoreState, err := r.stateCollector.Collect(ctx, restore)
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to collect the backup of restore %s: %w", restore.Name, err))
	}

	for _, unit := range restoreState.UnitsToRestore(restore.Spec) {
		childName := state.ProviderRestoreName(restore.Name, unit.UnitIdentifier)
		existingChild, err := velero.GetRestoreByName(ctx, r.k8sClient, restore.Namespace, childName)
		if err != nil {
			return restore, retryOnError(fmt.Errorf("failed to read the provider restore of restore %s: %w", restore.Name, err))
		}
		if existingChild == nil {
			continue
		}

		expectedBackupName := state.ProviderBackupName(restore.Spec.BackupName, unit.UnitIdentifier)
		if conflictErr := velero.CheckRestoreForConflicts(restore, existingChild, expectedBackupName); conflictErr != nil {
			return r.failOnProviderChildConflict(ctx, restore, existingChild, conflictErr)
		}
	}

	return restore, next()
}

// failOnProviderChildConflict reports an existing provider restore that this Restore may not adopt as a terminal failure.
func (r *restoreReconciler) failOnProviderChildConflict(ctx context.Context, restore *k8sv1.Restore, child *velerov1.Restore, conflictErr error) (*k8sv1.Restore, stageOutcome) {
	r.recorder.Eventf(restore, child, corev1.EventTypeWarning, k8sv1.ErrorOnCreateEventReason, actionCreateProviderRestore, conflictErr.Error())

	updated, err := newConditionUpdater(r.k8sClient).setConditions(ctx, restore,
		metav1.Condition{
			Type:    k8sv1.ConditionProviderSucceeded,
			Status:  metav1.ConditionFalse,
			Reason:  ReasonProviderRestoreConflict,
			Message: conflictErr.Error(),
		},
		metav1.Condition{
			Type:    k8sv1.ConditionSucceeded,
			Status:  metav1.ConditionFalse,
			Reason:  ReasonProviderRestoreConflict,
			Message: fmt.Sprintf("The restore was not started: %v", conflictErr),
		},
	)
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to report the provider restore conflict of restore %s: %w", restore.Name, err))
	}

	return updated, abort()
}

// ensureProviderReady checks the provider before maintenance mode affects ecosystem availability.
// A restore that is already prepared does not need the provider readiness gate again.
func (r *restoreReconciler) ensureProviderReady(ctx context.Context, restore *k8sv1.Restore) (*k8sv1.Restore, stageOutcome) {
	prepared, err := r.isAlreadyPrepared(ctx, restore)
	if err != nil {
		return restore, retryOnError(err)
	}
	if prepared {
		return restore, next()
	}

	readiness, err := velero.CheckReady(ctx, r.k8sClient, restore.Namespace, r.backupStorageName, r.providerDeploymentName)
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to check whether the provider of restore %s is ready: %w", restore.Name, err))
	}

	if !readiness.Ready {
		if _, timedOut := r.hasTimedOut(restore); timedOut {
			return r.failOnUnreadyProviderTimeout(ctx, restore, readiness)
		}
		return r.reportUnreadyProvider(ctx, restore, readiness)
	}

	// Only record if changed to ready to avoid spam
	if wasWaitingForProvider(restore) {
		logging.Info(ctx, "the provider became ready", "reason", readiness.Reason)
		r.recorder.Eventf(restore, nil, corev1.EventTypeNormal, ReasonProviderReady, actionCheckProviderReadiness, readiness.Message)
	}

	return restore, next()
}

// reportUnreadyProvider records the provider state as Prepared=False and lets the restore wait. The
// event and the log line are guarded by the condition, to avoid spam
func (r *restoreReconciler) reportUnreadyProvider(ctx context.Context, restore *k8sv1.Restore, readiness velero.Readiness) (*k8sv1.Restore, stageOutcome) {
	notReady := metav1.Condition{
		Type:    k8sv1.ConditionPrepared,
		Status:  metav1.ConditionFalse,
		Reason:  readiness.Reason,
		Message: readiness.Message,
	}
	report := conditions.WillChange(restore.Status.Conditions, notReady)

	updated, err := newConditionUpdater(r.k8sClient).setConditions(ctx, restore, notReady)
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to report the unready provider of restore %s: %w", restore.Name, err))
	}

	if report {
		logging.Info(ctx, "waiting for the provider to become ready",
			"backupStorageLocation", r.backupStorageName,
			"reason", readiness.Reason,
			"message", readiness.Message,
		)
		r.recorder.Eventf(restore, nil, corev1.EventTypeWarning, readiness.Reason, actionCheckProviderReadiness, readiness.Message)
	}
	logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the provider is not ready")

	return updated, retryAfter(r.requeueDelay)
}

// failOnUnreadyProviderTimeout ends a restore whose provider did not become ready before the restore
// timeout expired. Nothing was touched yet, so the restore fails without a recovery.
func (r *restoreReconciler) failOnUnreadyProviderTimeout(ctx context.Context, restore *k8sv1.Restore, readiness velero.Readiness) (*k8sv1.Restore, stageOutcome) {
	message := fmt.Sprintf("The restore was not started: the provider did not become ready before the restore timeout of %s expired: %s",
		r.restoreTimeout, readiness.Message)

	updated, err := newConditionUpdater(r.k8sClient).setConditions(ctx, restore,
		metav1.Condition{
			Type:    k8sv1.ConditionPrepared,
			Status:  metav1.ConditionFalse,
			Reason:  readiness.Reason,
			Message: readiness.Message,
		},
		metav1.Condition{
			Type:    k8sv1.ConditionSucceeded,
			Status:  metav1.ConditionFalse,
			Reason:  ReasonRestoreTimedOut,
			Message: message,
		},
	)
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to report the timeout of restore %s: %w", restore.Name, err))
	}

	r.recorder.Eventf(restore, nil, corev1.EventTypeWarning, ReasonRestoreTimedOut, actionCheckProviderReadiness, "%s", message)
	logging.Info(ctx, "restore failed, the provider did not become ready in time", "timeout", r.restoreTimeout, "reason", readiness.Reason)

	return updated, abort()
}

// wasWaitingForProvider reports whether a previous pass stopped this restore at the provider gate.
func wasWaitingForProvider(restore *k8sv1.Restore) bool {
	condition := meta.FindStatusCondition(restore.Status.Conditions, k8sv1.ConditionPrepared)
	if condition == nil || condition.Status != metav1.ConditionFalse {
		return false
	}

	return velero.IsProviderNotReadyReason(condition.Reason)
}

// ensurePreparation runs the destructive preparation of the ecosystem: scale-down and cleanup.
func (r *restoreReconciler) ensurePreparation(ctx context.Context, restore *k8sv1.Restore) (*k8sv1.Restore, stageOutcome) {
	prepared, err := r.isAlreadyPrepared(ctx, restore)
	if err != nil {
		return restore, retryOnError(err)
	}
	if prepared {
		return restore, next()
	}

	r.recorder.Eventf(restore, nil, corev1.EventTypeNormal, ReasonPreparing, actionPrepareRestore, "Preparation in progress - scale down and cleanup")

	restoreState, err := r.stateCollector.Collect(ctx, restore)
	if err != nil {
		r.recorder.Eventf(restore, nil, corev1.EventTypeWarning, ReasonCollectStateFailed, actionPrepareRestore, "Collect restore state failed")
		return r.reportFailedPreparation(ctx, restore, fmt.Errorf("failed to collect restore state: %w", err))
	}
	logging.Info(ctx, "collected restore state")

	_, restoredV3Dogus := restoreState.RestoredDogus(restore.Spec)
	restoredComponents := restoreState.RestoredComponents(restore.Spec)

	err = r.sareProtector.ProtectSARE(ctx, restoredV3Dogus, restoredComponents)
	if err != nil {
		return r.reportFailedPreparation(ctx, restore, fmt.Errorf("failed to protect SAREs: %w", err))
	}

	// Phase 1: dogus.
	// The components keep running during this phase, because they may be needed to complete the deletion
	// of a dogu (e.g. an operator removing the finalizers of resources the dogu brought along).
	dogusDone, err := r.cleanup.CleanupDogus(ctx, restoreState, restore.Spec)
	if err != nil {
		r.recorder.Eventf(restore, nil, corev1.EventTypeWarning, ReasonCleanupFailed, actionPrepareRestore, "Cleanup before restore failed")
		return r.reportFailedPreparation(ctx, restore, fmt.Errorf("failed to cleanup dogus before restore: %w", err))
	}

	// We do the scale-down after the cleanup to avoid the drift-detection in the dogu operator scaling the resources up again.
	if err := r.scaleManager.ScaleDown(ctx, restoredV3Dogus, nil); err != nil {
		return r.reportFailedPreparation(ctx, restore, fmt.Errorf("failed to scale down dogus before restore: %w", err))
	}
	logging.Info(ctx, "scaled down the dogus")

	// If a workload is annotated with helm.sh/resource-policy=keep, we need to scale down in order to delete the PVC.
	// That's why we need this check after the scale-down.
	if !dogusDone {
		logging.Debug(ctx, "Requeuing restore reconciliation", "reason", "the dogu cleanup is not yet done")
		return restore, retryAfter(r.requeueDelay)
	}

	// Phase 2: components.
	// The components are scaled down before their resources are deleted, so that their pvcs are no longer in use
	// and a running component does not recreate a deleted resource which would then be skipped by the restore.
	if err := r.scaleManager.ScaleDown(ctx, nil, restoredComponents); err != nil {
		return r.reportFailedPreparation(ctx, restore, fmt.Errorf("failed to scale down components before restore: %w", err))
	}
	logging.Info(ctx, "scaled down the components")

	componentsDone, err := r.cleanup.CleanupComponents(ctx, restoreState, restore.Spec)
	if err != nil {
		r.recorder.Eventf(restore, nil, corev1.EventTypeWarning, ReasonCleanupFailed, actionPrepareRestore, "Cleanup before restore failed")
		return r.reportFailedPreparation(ctx, restore, fmt.Errorf("failed to cleanup components before restore: %w", err))
	}

	if !componentsDone {
		logging.Debug(ctx, "Requeuing restore reconciliation", "reason", "the component cleanup is not yet done")
		return restore, retryAfter(r.requeueDelay)
	}

	r.recorder.Eventf(restore, nil, corev1.EventTypeNormal, ReasonCleanupCompleted, actionPrepareRestore, "Cleanup and scale-down before restore completed")

	updated, err := newConditionUpdater(r.k8sClient).setConditions(ctx, restore, metav1.Condition{
		Type:    k8sv1.ConditionPrepared,
		Status:  metav1.ConditionTrue,
		Reason:  ReasonPreparationCompleted,
		Message: "The ecosystem was prepared for the restore: workloads are scaled down and the resources to be restored are removed.",
	})
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to persist the preparation of restore %s: %w", restore.Name, err))
	}

	// retry after defaultDelay is a fallback since the status write triggers an instant requeue anyway
	logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the restore preparation was persisted")
	r.recorder.Eventf(restore, nil, corev1.EventTypeNormal, ReasonPreparationCompleted, actionPrepareRestore, "Preparation completed")
	return updated, retryAfter(r.requeueDelay)
}

// isAlreadyPrepared reports whether the destructive preparation must be skipped because it has
// already happened.
func (r *restoreReconciler) isAlreadyPrepared(ctx context.Context, restore *k8sv1.Restore) (bool, error) {
	if meta.IsStatusConditionTrue(restore.Status.Conditions, k8sv1.ConditionPrepared) {
		return true, nil
	}

	// The condition is not the single source of truth: If any owned child exists, the preparation already happened.
	hasChild, err := velero.HasOwnedRestore(ctx, r.k8sClient, restore)
	if err != nil {
		return false, fmt.Errorf("failed to determine the owned children of restore %s: %w", restore.Name, err)
	}

	return hasChild, nil
}

// reportFailedPreparation records a failed preparation as Prepared=False and retries it with the controller-runtime backoff.
func (r *restoreReconciler) reportFailedPreparation(ctx context.Context, restore *k8sv1.Restore, preparationErr error) (*k8sv1.Restore, stageOutcome) {
	updated, err := newConditionUpdater(r.k8sClient).setConditions(ctx, restore, metav1.Condition{
		Type:    k8sv1.ConditionPrepared,
		Status:  metav1.ConditionFalse,
		Reason:  ReasonPreparationFailed,
		Message: fmt.Sprintf("The preparation of the ecosystem failed and is retried: %v", preparationErr),
	})
	if err != nil {
		preparationErr = errors.Join(preparationErr, fmt.Errorf("failed to report the failed preparation of restore %s: %w", restore.Name, err))
	}

	r.recorder.Eventf(restore, nil, corev1.EventTypeWarning, ReasonPreparationFailed, actionPrepareRestore, "The preparation of the ecosystem failed -> retrying")

	return updated, retryOnError(preparationErr)
}

// ensureProviderRestore starts the provider restores of the units one after another and returns without
// waiting for them, so no worker is occupied while the provider runs. The next unit starts once the
// previous one finished, successfully or not; a missing child is created again.
func (r *restoreReconciler) ensureProviderRestore(ctx context.Context, restore *k8sv1.Restore) (*k8sv1.Restore, stageOutcome) {
	// The provider restores already succeeded or failed -> skip
	if hasProviderRestoreOutcome(restore) {
		return restore, next()
	}

	restoreState, err := r.stateCollector.Collect(ctx, restore)
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to collect the backup of restore %s: %w", restore.Name, err))
	}

	for _, unit := range restoreState.UnitsToRestore(restore.Spec) {
		request := providerRestoreRequest(restore, unit.UnitIdentifier)
		child, err := velero.GetRestoreByName(ctx, r.k8sClient, restore.Namespace, request.Name)
		if err != nil {
			return restore, retryOnError(fmt.Errorf("failed to read the provider restore of restore %s: %w", restore.Name, err))
		}
		if child == nil {
			// After the timeout no further unit is started. The completion stage reports the timeout.
			if _, timedOut := r.hasTimedOut(restore); timedOut {
				return restore, next()
			}
			return r.startProviderRestore(ctx, restore, request)
		}
		// Do not create more restores, if there is still one in progress
		if !isProviderRestoreFinished(child) {
			return restore, next()
		}
	}

	return restore, next()
}

// isProviderRestoreFinished reports whether the provider will not change the child's outcome anymore.
func isProviderRestoreFinished(child *velerov1.Restore) bool {
	observation := velero.ObserveRestorePhase(child.Status.Phase)
	return observation == velero.RestoreSucceeded || observation == velero.RestoreFailed
}

// startProviderRestore creates the requested provider restore; an existing owned child is used instead.
func (r *restoreReconciler) startProviderRestore(ctx context.Context, restore *k8sv1.Restore, request velero.RestoreRequest) (*k8sv1.Restore, stageOutcome) {
	r.recorder.Eventf(restore, nil, corev1.EventTypeNormal, ReasonProviderRestoreRunning, actionCreateProviderRestore, "Start provider restore process")

	if _, err := velero.EnsureRestore(ctx, r.k8sClient, restore, request); err != nil {
		// A conflict is not transient: another restore's child occupies the expected name, and no
		// number of retries will change that.
		if conflictErr, ok := errors.AsType[*velero.ConflictError](err); ok {
			return r.failOnProviderChildConflict(ctx, restore, nil, conflictErr)
		}

		r.recorder.Eventf(restore, nil, corev1.EventTypeWarning, ReasonProviderRestoreFailed, actionCreateProviderRestore, err.Error())

		return restore, retryOnError(fmt.Errorf("failed to start the provider restore of restore %s: %w", restore.Name, err))
	}

	logging.Info(ctx, "created the velero restore", "name", request.Name, "backup", request.BackupName)
	// The child's own events drive the next reconciliation; the delay is only the fallback.
	logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the provider restore was created")
	return restore, retryAfter(r.requeueDelay)
}

// ensureProviderCompletion observes the provider restores of all units without blocking. The units are
// restored one after another, so a provider restore that does not exist yet has not been started and
// counts as pending. As long as the restores are not terminated, stop reconciliation and wait for the
// next change on a child resource. Once all of them terminated, the outcome is persisted and the
// workflow continues with the workload recovery, whether the provider restores succeeded or not: a
// failed restore must not leave the ecosystem scaled down and in maintenance mode.
func (r *restoreReconciler) ensureProviderCompletion(ctx context.Context, restore *k8sv1.Restore) (*k8sv1.Restore, stageOutcome) {
	if hasProviderRestoreOutcome(restore) {
		return restore, next()
	}

	restoreState, err := r.stateCollector.Collect(ctx, restore)
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to collect the backup state of restore %s: %w", restore.Name, err))
	}

	var completion velero.RestoreCompletion
	var children []*velerov1.Restore
	for _, unit := range restoreState.UnitsToRestore(restore.Spec) {
		name := state.ProviderRestoreName(restore.Name, unit.UnitIdentifier)
		child, err := velero.GetRestoreByName(ctx, r.k8sClient, restore.Namespace, name)
		if err != nil {
			return restore, retryOnError(fmt.Errorf("failed to read the provider restore of restore %s: %w", restore.Name, err))
		}
		completion.Observe(name, child)
		if child != nil {
			children = append(children, child)
		}
	}

	status, reason, message := observeProviderRestoreState(completion)
	if status == metav1.ConditionFalse {
		return r.reportFailedProviderRestore(ctx, restore, message, reason)
	}

	// Undecided provider restores are not awaited after the timeout, e.g. because the provider is
	// gone. They count as failed, so that the workloads are recovered.
	if _, timedOut := r.hasTimedOut(restore); timedOut && status == metav1.ConditionUnknown {
		// The workloads are scaled up next. A provider restore that runs afterward, e.g. once the
		// provider is back, would restore into the running ecosystem, so it is deleted first.
		if err := r.deleteUndecidedProviderRestores(ctx, restore, children); err != nil {
			return restore, retryOnError(err)
		}
		message = fmt.Sprintf("The provider restores did not complete before the restore timeout of %s expired. %s", r.restoreTimeout, message)
		return r.reportFailedProviderRestore(ctx, restore, message, ReasonProviderRestoreTimedOut)
	}

	if status == metav1.ConditionTrue {
		message = fmt.Sprintf("Successfully completed the restore of the backup %q.", restore.Spec.BackupName)
		r.recorder.Eventf(restore, nil, corev1.EventTypeNormal, k8sv1.CreateEventReason, actionCompleteProviderRestore, "%s", message)
	}

	observation := metav1.Condition{
		Type:    k8sv1.ConditionProviderSucceeded,
		Status:  status,
		Reason:  reason,
		Message: message,
	}
	// The message carries the progress of every unit, so a changed state of any unit is reported once
	// and a repeated observation of the same state is not reported again.
	report := conditions.WillChange(restore.Status.Conditions, observation)
	waited := conditions.ElapsedInCurrentStatus(restore.Status.Conditions, k8sv1.ConditionProviderSucceeded, time.Now())

	// The write is no-op aware, so an unchanged state costs nothing; a changed one makes the phase the
	// restore is actually in visible in its status.
	updated, err := newConditionUpdater(r.k8sClient).setConditions(ctx, restore, observation)
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to persist the provider restore state of restore %s: %w", restore.Name, err))
	}

	if report {
		if status == metav1.ConditionTrue {
			logging.Info(ctx, "the velero restores succeeded", "running for", conditions.FormatWaitDuration(waited))
		} else {
			logging.Info(ctx, "waiting for the velero restores to complete", "running for", conditions.FormatWaitDuration(waited))
		}
	}

	if status == metav1.ConditionTrue {
		// retry after defaultDelay is a fallback since the status write triggers an instant requeue anyway
		logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the successful provider restore state was persisted")
		return updated, retryAfter(r.requeueDelay)
	}

	logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the provider restores have not completed yet")
	return updated, retryAfter(providerObservationRecoveryDelay)
}

// reportFailedProviderRestore persists the failure of the provider restores. The failure is not
// terminal yet: the restore stays undecided so that the following stages scale the workloads up
// again and switch the maintenance mode off. The terminal outcome is written once the recovery
// completed.
func (r *restoreReconciler) reportFailedProviderRestore(ctx context.Context, restore *k8sv1.Restore, message, reason string) (*k8sv1.Restore, stageOutcome) {
	r.recorder.Eventf(restore, nil, corev1.EventTypeWarning, k8sv1.ErrorOnCreateEventReason, actionCompleteProviderRestore, "%s", message)
	updated, err := newConditionUpdater(r.k8sClient).setConditions(ctx, restore, metav1.Condition{
		Type:    k8sv1.ConditionProviderSucceeded,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to report the failed provider restore of restore %s: %w", restore.Name, err))
	}

	logging.Info(ctx, "the velero restores failed, recovering the workloads", "message", message)
	logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the failed provider restore state was persisted")
	return updated, retryAfter(r.requeueDelay)
}

// restoreRunningFor measures the restore from its start timestamp, which is set once the restore
// acquired the backup/restore lease. A restore without one has not started yet and reports zero.
func restoreRunningFor(restore *k8sv1.Restore, now time.Time) time.Duration {
	start := restore.Status.StartTimestamp
	if start.IsZero() || now.Before(start.Time) {
		return 0
	}

	return now.Sub(start.Time)
}

// deleteUndecidedProviderRestores deletes the owned provider restores that did not finish yet. It
// does not wait for their removal: a provider that is gone would never remove its finalizer.
func (r *restoreReconciler) deleteUndecidedProviderRestores(ctx context.Context, restore *k8sv1.Restore, children []*velerov1.Restore) error {
	var errs []error
	for _, child := range children {
		if !velero.IsOwnedRestore(restore, child) || isProviderRestoreFinished(child) ||
			(child.DeletionTimestamp != nil && !child.DeletionTimestamp.IsZero()) {
			continue
		}

		if err := velero.DeleteRestore(ctx, r.k8sClient, child); err != nil {
			errs = append(errs, err)
			continue
		}
		logging.Info(ctx, "deleted the undecided provider restore after the restore timeout", "providerRestore", child.Name, "phase", child.Status.Phase)
		r.recorder.Eventf(restore, child, corev1.EventTypeWarning, ReasonProviderRestoreTimedOut, actionDeleteProviderRestore,
			"Deleted the provider restore %s, because it did not complete before the restore timeout expired", child.Name)
	}

	if len(errs) > 0 {
		return fmt.Errorf("failed to delete the undecided provider restores of restore %s: %w", restore.Name, errors.Join(errs...))
	}

	return nil
}

// hasTimedOut reports whether the restore timeout expired and how long the restore has been running.
// A restore without start timestamp has not started and cannot time out.
func (r *restoreReconciler) hasTimedOut(restore *k8sv1.Restore) (time.Duration, bool) {
	if restore.Status.StartTimestamp.IsZero() || r.restoreTimeout <= 0 {
		return 0, false
	}

	running := restoreRunningFor(restore, time.Now())
	return running, running >= r.restoreTimeout
}

// hasProviderRestoreOutcome reports whether the provider restores already succeeded or failed, so
// they are neither started nor observed again.
func hasProviderRestoreOutcome(restore *k8sv1.Restore) bool {
	condition := meta.FindStatusCondition(restore.Status.Conditions, k8sv1.ConditionProviderSucceeded)
	return condition != nil && condition.Status != metav1.ConditionUnknown
}

// ensureDeletingStatus persists the deprecated scalar deleting status for consumers that have not
// migrated to deletion timestamps yet. The deletion timestamp remains the source of truth; this
// compatibility write is no-op-aware and ends the reconciliation when it changes the Restore.
func (r *restoreReconciler) ensureDeletingStatus(ctx context.Context, restore *k8sv1.Restore) (*k8sv1.Restore, stageOutcome) {
	// Check legacy state first
	if restore.Status.Status == k8sv1.RestoreStatusDeleting { //nolint:staticcheck // legacy restore status compatibility
		return restore, next()
	}

	// Re-Set conditions to synchronize state
	updated, err := r.conditionUpdater.setConditions(ctx, restore)
	if err != nil {
		return restore, retryOnError(fmt.Errorf(
			"failed to persist deleting status of restore %s: %w",
			restore.Name,
			err,
		))
	}

	logging.Info(ctx, "deleting the restore")
	logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the deleting status was persisted")
	return updated, retryAfter(r.requeueDelay)
}

// ensureProviderRestoreDeleted removes any provider children (units or legacy) before the parent is allowed to disappear.
// It only deletes owned children, except for restores migrated from the legacy status model whose
// children predate owner references. Foreign restores are left untouched and do not block deletion.
// An accepted child deletion is verified by a later reconciliation before continuing.
func (r *restoreReconciler) ensureProviderRestoreDeleted(ctx context.Context, restore *k8sv1.Restore) (*k8sv1.Restore, stageOutcome) {
	outcome, shouldReturn := r.deleteUnitRestores(ctx, restore)
	if shouldReturn {
		return restore, outcome
	}

	outcome, shouldReturn = r.deleteLegacyRestore(ctx, restore)
	if shouldReturn {
		return restore, outcome
	}

	return restore, next()
}

func (r *restoreReconciler) deleteUnitRestores(ctx context.Context, restore *k8sv1.Restore) (stageOutcome, bool) {
	childList := &velerov1.RestoreList{}
	err := r.k8sClient.List(ctx, childList, client.InNamespace(restore.Namespace), client.MatchingLabels{k8sv1.RestoreSourceNameLabelKey: k8sv1.GetTruncatedName(restore.Name)})
	if err != nil {
		return retryOnError(fmt.Errorf(
			"failed to list provider restores of restore %s: %w",
			restore.Name,
			err,
		)), true
	}

	done := true
	var errs []error
	for _, child := range childList.Items {
		if !velero.IsOwnedRestore(restore, &child) {
			continue
		}

		done = false
		if child.DeletionTimestamp != nil && !child.DeletionTimestamp.IsZero() {
			continue
		}

		err := r.k8sClient.Delete(ctx, &child)
		if err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return retryOnError(fmt.Errorf(
			"failed to delete provider restore(s) of restore %s: %w",
			restore.Name,
			errors.Join(errs...),
		)), true
	}

	if done {
		return stageOutcome{}, false
	}

	logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the deletion of the provider restores is still in progress", "restore", restore.Name)
	return retryAfter(r.requeueDelay), true
}

func (r *restoreReconciler) deleteLegacyRestore(ctx context.Context, restore *k8sv1.Restore) (stageOutcome, bool) {
	// Check if provider (velero for now) Restore exists
	legacyChild, err := velero.GetLegacyRestore(ctx, r.k8sClient, restore)
	if err != nil {
		// notfound is not an error - child would be nil in this case
		return retryOnError(fmt.Errorf(
			"failed to get legacy provider restore of restore %s: %w",
			restore.Name,
			err,
		)), true
	}

	// The provider restore is already deleted
	if legacyChild == nil {
		return stageOutcome{}, false
	}

	successfulCondition := effectiveSuccessfulCondition(restore)
	hasLegacyStatus := successfulCondition != nil &&
		successfulCondition.Reason == ReasonMigratedFromLegacyStatus

	// check if provider restore is owned by own restore
	if !velero.IsOwnedRestore(restore, legacyChild) && !hasLegacyStatus {
		message := fmt.Sprintf(
			"Leaving provider restore [%s] untouched because it is not owned by this restore. "+
				"Remove it manually if it is not needed.",
			legacyChild.Name,
		)

		logging.Info(ctx, message)
		r.recorder.Eventf(
			restore, legacyChild,
			corev1.EventTypeWarning,
			k8sv1.DeleteEventReason, actionDeleteProviderRestore,
			message,
		)

		// the foreign child does not prevent deletion of parent
		return stageOutcome{}, false
	}

	// if the child is still deleting, we have to wait (requeue)
	if legacyChild.DeletionTimestamp != nil && !legacyChild.DeletionTimestamp.IsZero() {
		logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the provider restore deletion is still in progress")
		return retryAfter(r.requeueDelay), true
	}

	// trigger actual provider restore deletion
	if err := velero.DeleteRestore(ctx, r.k8sClient, legacyChild); err != nil {
		return retryOnError(fmt.Errorf(
			"failed to delete provider restore of restore %s: %w",
			restore.Name,
			err,
		)), true
	}

	logging.Info(ctx, "requested the deletion of the velero restore", "veleroRestore", legacyChild.Name)
	// Delete only acknowledges acceptance of the deletion request. Only a subsequent
	// Get can determine whether the child has actually been removed.
	logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the provider restore deletion was requested")
	return retryAfter(r.requeueDelay), true
}

// ensureDeletionFinalized releases the parent after every preceding deletion stage converged. Removing
// the controller finalizer lets Kubernetes complete the already requested deletion; an absent
// finalizer is treated as the desired state and no other finalizer is changed.
func (r *restoreReconciler) ensureDeletionFinalized(ctx context.Context, restore *k8sv1.Restore) (*k8sv1.Restore, stageOutcome) {
	// No-op on repeated reconciliations or if the finalizer was never added.
	if !controllerutil.ContainsFinalizer(restore, k8sv1.RestoreFinalizer) {
		return restore, abort()
	}

	// Remove finalizer to get the Restore deleted
	err := removeFinalizer(
		ctx,
		r.k8sClient,
		restore,
		k8sv1.RestoreFinalizer,
	)

	if err != nil {
		wrappedErr := fmt.Errorf(
			"failed to remove finalizer %s from restore %s: %w",
			k8sv1.RestoreFinalizer,
			restore.Name,
			err,
		)

		r.recorder.Eventf(
			restore, nil,
			corev1.EventTypeWarning,
			k8sv1.DeleteEventReason, actionDeleteRestore,
			fmt.Sprintf("Delete failed. Reason: %s", wrappedErr),
		)

		return restore, retryOnError(wrappedErr)
	}

	r.recorder.Eventf(
		restore, nil,
		corev1.EventTypeNormal,
		k8sv1.DeleteEventReason, actionDeleteRestore,
		"Delete successful",
	)

	// Removing the finalizer completes the workflow. If no other finalizers
	// remain, Kubernetes deletes the Restore afterwards. This is therefore the last point at which
	// the deletion can be reported.
	logging.Info(ctx, "deleted the restore")
	return restore, abort()
}

// SetupWithManager sets up the controller with the Manager.
//
// Owns Velero restore resources to get notified when restore finishes or fails.
//
// There is deliberately no controller-wide event filter and no predicate on either source: a
// GenerationChangedPredicate would drop the provider restore's phase transitions and the parent's own
// status, finalizer and deletion events, all of which this level-triggered workflow reconciles on.
func (r *restoreReconciler) SetupWithManager(mgr controllerManager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&k8sv1.Restore{}).
		Owns(&velerov1.Restore{}).
		Complete(r)
}
