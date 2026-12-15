package restore

import (
	"context"
	"testing"
	"time"

	k8sv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/cloudogu/k8s-backup-operator/internal/conditions"
	"github.com/cloudogu/k8s-backup-operator/internal/provider/velero"
	"github.com/cloudogu/k8s-registry-lib/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestAnUnreadyProviderAfterTheTimeoutFailsTheRestoreWithoutTouchingTheEcosystem(t *testing.T) {
	restore := withRestoreStartedAgo(withInitializedConditions(withMetadata(newParentRestore())), testRestoreTimeout)

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonRestoreTimedOut,
		actionCheckProviderReadiness, "%s", mock.Anything).Once()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		// The mocks have no expectations: maintenance mode, scale-down and cleanup must not run.
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, newMockCleanupManager(t), newMockScaleManager(t), newMockSareProtector(t), requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
		reconciler.maintenanceModeSwitch = newMockMaintenanceModeSwitch(t)

		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, backupStorageLocation(velerov1.BackupStorageLocationPhaseUnavailable))

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.NoError(t, errs[0])
	assert.Equal(t, ctrl.Result{}, results[0], "the failed restore must not be requeued")
	assert.Equal(t, []recordedClientAction{statusUpdateOf(restore)}, fixture.clientActions.snapshot())
	assertPreparedCondition(t, fixture.client, metav1.ConditionFalse, velero.ReasonVeleroBackupStorageLocationNotAvailable)
	assertSuccessfulCondition(t, fixture.client, restore.Name, metav1.ConditionFalse, ReasonRestoreTimedOut)
}

func TestAnUndecidedProviderRestoreAfterTheTimeoutCountsAsFailed(t *testing.T) {
	tests := []struct {
		name  string
		phase velerov1.RestorePhase
	}{
		{name: "not started, e.g. because velero is gone", phase: velerov1.RestorePhaseNew},
		{name: "executing", phase: velerov1.RestorePhaseInProgress},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			restore := withRestoreStartedAgo(startableRestore(), testRestoreTimeout)

			recorderMock := newMockEventRecorder(t)
			recorderMock.EXPECT().Eventf(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()

			factory := func(fakeClient client.WithWatch) reconcileFunction {
				return NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout).Reconcile
			}
			fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, usableSourceBackup(), ownedChildInPhase(restore, test.phase))

			results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

			require.NoError(t, errs[0])
			assert.Equal(t, ctrl.Result{RequeueAfter: requeueAfterTest}, results[0], "the workload recovery must follow")
			assertPersistedCondition(t, fixture.client, k8sv1.ConditionProviderSucceeded, metav1.ConditionFalse, ReasonProviderRestoreTimedOut)

			stored := &k8sv1.Restore{}
			require.NoError(t, fixture.client.Get(t.Context(), newRestoreRequest(testRestore).NamespacedName, stored))
			assert.False(t, isTerminal(stored), "the restore is decided only after the workload recovery")
			assertNoProviderRestoreLeft(t, fixture.client)
		})
	}
}

func TestAnUndecidedProviderRestoreThatCannotBeDeletedIsRetriedBeforeTheRecovery(t *testing.T) {
	restore := withRestoreStartedAgo(startableRestore(), testRestoreTimeout)

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		return NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout).Reconcile
	}
	failingDelete := interceptor.Funcs{
		Delete: func(ctx context.Context, wrapped client.WithWatch, object client.Object, opts ...client.DeleteOption) error {
			if _, ok := object.(*velerov1.Restore); ok {
				return assert.AnError
			}
			return wrapped.Delete(ctx, object, opts...)
		},
	}
	fixture := newMultiReconcileFixture(t, failingDelete, factory, restore, usableSourceBackup(), ownedChildInPhase(restore, velerov1.RestorePhaseNew))

	_, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.ErrorIs(t, errs[0], assert.AnError)
	assert.ErrorContains(t, errs[0], "failed to delete the undecided provider restores of restore test-restore")
	assertPersistedCondition(t, fixture.client, k8sv1.ConditionProviderSucceeded, metav1.ConditionUnknown, conditions.ReasonPending)
}

func TestAProviderRestoreThatIsAlreadyBeingDeletedDoesNotBlockTheTimeout(t *testing.T) {
	restore := withRestoreStartedAgo(startableRestore(), testRestoreTimeout)
	child := ownedChildInPhase(restore, velerov1.RestorePhaseInProgress)
	// A provider that is gone never removes its finalizer.
	child.Finalizers = []string{"restores.velero.io/external-resources-finalizer"}
	child.DeletionTimestamp = &metav1.Time{Time: time.Now()}

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		return NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout).Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, usableSourceBackup(), child)

	_, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.NoError(t, errs[0])
	assertPersistedCondition(t, fixture.client, k8sv1.ConditionProviderSucceeded, metav1.ConditionFalse, ReasonProviderRestoreTimedOut)
}

func TestTheUndecidedUnitsFailAfterTheTimeout(t *testing.T) {
	restore := withRestoreStartedAgo(startableRestore(), testRestoreTimeout)

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()
	testClient := newTestClient(t, interceptor.Funcs{}, restore,
		unitChildInPhase(restore, testGlobalConfigUnit, velerov1.RestorePhaseInProgress))
	reconciler := newUnitRestoreReconciler(t, testClient, recorderMock, restore)

	_, outcome := reconciler.ensureProviderCompletion(t.Context(), restore)

	require.NoError(t, outcome.err)
	assertPersistedCondition(t, testClient, k8sv1.ConditionProviderSucceeded, metav1.ConditionFalse, ReasonProviderRestoreTimedOut)
	stored := &k8sv1.Restore{}
	require.NoError(t, testClient.Get(t.Context(), client.ObjectKeyFromObject(restore), stored))
	assert.Equal(t, k8sv1.UnitStatus{
		State: k8sv1.UnitStateFailed, Reason: ReasonProviderRestoreTimedOut,
		Message:     `The provider restore was aborted in phase "InProgress", because the restore timeout expired.`,
		ProviderRef: &k8sv1.ProviderRef{Name: "test-restore-global-config"},
	}, stored.Status.GlobalConfig.UnitStatus)
	assert.Equal(t, k8sv1.UnitStatus{
		State: k8sv1.UnitStateFailed, Reason: ReasonProviderRestoreTimedOut,
		Message: "The provider restore was not started before the restore timeout expired.",
	}, stored.Status.Dogus[0].UnitStatus)
}

func assertNoProviderRestoreLeft(t *testing.T, testClient client.Client) {
	t.Helper()

	children := &velerov1.RestoreList{}
	require.NoError(t, testClient.List(t.Context(), children, client.InNamespace(testNamespace)))
	assert.Empty(t, children.Items, "an undecided provider restore must not survive the timeout")
}

func TestADecidedProviderRestoreAfterTheTimeoutKeepsItsOutcome(t *testing.T) {
	restore := withRestoreStartedAgo(startableRestore(), testRestoreTimeout)

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		return NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout).Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, usableSourceBackup(), ownedChildInPhase(restore, velerov1.RestorePhaseCompleted))

	_, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.NoError(t, errs[0])
	assertPersistedCondition(t, fixture.client, k8sv1.ConditionProviderSucceeded, metav1.ConditionTrue, ReasonProviderRestoreCompleted)
}

func TestNoFurtherProviderRestoreIsStartedAfterTheTimeout(t *testing.T) {
	restore := withRestoreStartedAgo(startableRestore(), testRestoreTimeout)

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		return NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout).Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, usableSourceBackup())

	_, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.NoError(t, errs[0])
	assertNoProviderRestoreLeft(t, fixture.client)
	assertPersistedCondition(t, fixture.client, k8sv1.ConditionProviderSucceeded, metav1.ConditionFalse, ReasonProviderRestoreTimedOut)
}

func TestAProviderTimeoutRecoversTheWorkloadsBeforeTheRestoreFails(t *testing.T) {
	restore := withRestoreStartedAgo(startableRestore(), testRestoreTimeout)

	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().ScaleUp(t.Context()).Return(nil)
	scaleMock.EXPECT().AreWorkloadsReady(t.Context()).Return(true, nil)
	scaleMock.EXPECT().FinalizeScaleUp(t.Context()).Return(nil)
	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)
	maintenanceMock.EXPECT().Deactivate(t.Context(), false).Return(nil)
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonProviderRestoreTimedOut,
		actionCompleteRestore, "Restore failed; the workloads were recovered").Once()
	recorderMock.EXPECT().Eventf(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()
	recorderMock.EXPECT().Eventf(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, scaleMock, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
		reconciler.maintenanceModeSwitch = maintenanceMock

		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, usableSourceBackup(),
		ownedChildInPhase(restore, velerov1.RestorePhaseNew))

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 6)

	for index := range results {
		require.NoError(t, errs[index], "reconciliation %d", index+1)
	}
	require.Equal(t, ctrl.Result{}, results[5], "the decided restore must not be requeued")

	assertPersistedCondition(t, fixture.client, k8sv1.ConditionProviderSucceeded, metav1.ConditionFalse, ReasonProviderRestoreTimedOut)
	assertPersistedCondition(t, fixture.client, k8sv1.ConditionWorkloadsRecovered, metav1.ConditionTrue, ReasonWorkloadRecoveryCompleted)
	assertSuccessfulCondition(t, fixture.client, restore.Name, metav1.ConditionFalse, ReasonProviderRestoreTimedOut)
}
