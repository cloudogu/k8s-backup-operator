package restore

import (
	"testing"

	k8sv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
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
		})
	}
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
	children := &velerov1.RestoreList{}
	require.NoError(t, fixture.client.List(t.Context(), children, client.InNamespace(testNamespace)))
	assert.Empty(t, children.Items, "no provider restore may be created after the timeout")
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
