package restore

import (
	"testing"
	"time"

	k8sv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/cloudogu/k8s-registry-lib/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// withProviderRestoreEndedAgo moves the end of the provider restores into the past, which is where
// the workload readiness timeout is measured from.
func withProviderRestoreEndedAgo(restore *k8sv1.Restore, ago time.Duration) *k8sv1.Restore {
	condition := meta.FindStatusCondition(restore.Status.Conditions, k8sv1.ConditionProviderSucceeded)
	condition.LastTransitionTime = metav1.NewTime(time.Now().Add(-ago))

	return restore
}

// withWorkloadsReadinessTimedOut adds the timeout the workload readiness stage writes.
func withWorkloadsReadinessTimedOut(restore *k8sv1.Restore) *k8sv1.Restore {
	applyConditions(restore, []metav1.Condition{{
		Type:    k8sv1.ConditionWorkloadsRecovered,
		Status:  metav1.ConditionFalse,
		Reason:  ReasonWorkloadsReadinessTimedOut,
		Message: "The workloads did not become ready in time.",
	}})

	return restore
}

func timedOutRestore() *k8sv1.Restore {
	return withWorkloadsReadinessTimedOut(recoverableRestore())
}

func TestWorkloadsNotReadyAfterTheTimeoutPersistTheTimeoutAndRequeue(t *testing.T) {
	restore := withProviderRestoreEndedAgo(
		restoreWithWorkloadRecoveryStatusUnknownAndReason(ReasonWaitingForWorkloads), testWorkloadReadinessTimeout+time.Minute)

	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().AreWorkloadsReady(t.Context()).Return(false, nil).Once()
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonWorkloadsReadinessTimedOut,
		actionRecoverWorkloads, "%s", []any{"The workloads did not reach their target replica count and availability within 30m0s."}).Return().Once()
	writes := &clientWrites{}
	testClient := newTestClientWithParent(t, writes.interceptor(), restore)
	reconciler := NewRestoreReconciler(testClient, recorderMock, testNamespace, nil, scaleMock, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testWorkloadReadinessTimeout)

	updated, outcome := reconciler.ensureWorkloadsReady(t.Context(), restore)

	assert.Equal(t, retryAfter(defaultRequeueDelay), outcome)
	assert.Equal(t, 1, writes.total())
	assertPersistedCondition(t, testClient, k8sv1.ConditionWorkloadsRecovered, metav1.ConditionFalse, ReasonWorkloadsReadinessTimedOut)
	assert.True(t, hasWorkloadsReadinessTimedOut(updated))
	assert.False(t, isTerminal(updated), "the restore is decided only after the maintenance mode was switched off")
}

func TestWorkloadsNotReadyWithinTheTimeoutKeepWaiting(t *testing.T) {
	restore := withProviderRestoreEndedAgo(
		restoreWithWorkloadRecoveryStatusUnknownAndReason(ReasonWaitingForWorkloads), testWorkloadReadinessTimeout-time.Minute)

	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().AreWorkloadsReady(t.Context()).Return(false, nil).Once()
	writes := &clientWrites{}
	reconciler := NewRestoreReconciler(
		newTestClientWithParent(t, writes.interceptor(), restore), nil, testNamespace, nil, scaleMock, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testWorkloadReadinessTimeout,
	)

	updated, outcome := reconciler.ensureWorkloadsReady(t.Context(), restore)

	assert.Equal(t, retryAfter(defaultRequeueDelay), outcome)
	assert.Same(t, restore, updated)
	assert.Equal(t, 0, writes.total())
}

func TestWorkloadsReadyAfterTheTimeoutAreRecovered(t *testing.T) {
	restore := withProviderRestoreEndedAgo(
		restoreWithWorkloadRecoveryStatusUnknownAndReason(ReasonWaitingForWorkloads), testWorkloadReadinessTimeout+time.Minute)

	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().AreWorkloadsReady(t.Context()).Return(true, nil).Once()
	testClient := newTestClientWithParent(t, interceptor.Funcs{}, restore)
	reconciler := NewRestoreReconciler(testClient, nil, testNamespace, nil, scaleMock, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testWorkloadReadinessTimeout)

	_, outcome := reconciler.ensureWorkloadsReady(t.Context(), restore)

	assert.Equal(t, retryAfter(defaultRequeueDelay), outcome)
	assertPersistedCondition(t, testClient, k8sv1.ConditionWorkloadsRecovered, metav1.ConditionUnknown, ReasonWorkloadsReady)
}

func TestTimedOutWorkloadsAreNotObservedAgain(t *testing.T) {
	restore := timedOutRestore()

	// After the scale-up was finalized no workload carries a recovery label, so an observation
	// would report them ready and hide the timeout.
	scaleMock := newMockScaleManager(t)
	writes := &clientWrites{}
	reconciler := NewRestoreReconciler(
		newTestClientWithParent(t, writes.interceptor(), restore), nil, testNamespace, nil, scaleMock, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testWorkloadReadinessTimeout,
	)

	updated, outcome := reconciler.ensureWorkloadsReady(t.Context(), restore)

	assert.Equal(t, next(), outcome)
	assert.Same(t, restore, updated)
	assert.Equal(t, 0, writes.total())
}

func TestUnpersistableWorkloadsReadinessTimeoutIsRetriedWithoutEvent(t *testing.T) {
	restore := withProviderRestoreEndedAgo(
		restoreWithWorkloadRecoveryStatusUnknownAndReason(ReasonWaitingForWorkloads), testWorkloadReadinessTimeout+time.Minute)

	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().AreWorkloadsReady(t.Context()).Return(false, nil).Once()
	reconciler := NewRestoreReconciler(
		newTestClientWithParent(t, failingStatusUpdate(assert.AnError), restore),
		nil, testNamespace, nil, scaleMock, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testWorkloadReadinessTimeout,
	)

	updated, outcome := reconciler.ensureWorkloadsReady(t.Context(), restore)

	require.ErrorIs(t, outcome.err, assert.AnError)
	assert.ErrorContains(t, outcome.err, "failed to persist the workload readiness timeout of restore test-restore")
	assert.False(t, hasWorkloadsReadinessTimedOut(updated))
}

func TestScaleUpInitiationKeepsTheWorkloadsReadinessTimeout(t *testing.T) {
	restore := timedOutRestore()

	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().ScaleUp(t.Context()).Return(nil).Once()
	writes := &clientWrites{}
	reconciler := NewRestoreReconciler(
		newTestClientWithParent(t, writes.interceptor(), restore), nil, testNamespace, nil, scaleMock, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testWorkloadReadinessTimeout,
	)

	updated, outcome := reconciler.ensureScaleUpInitiated(t.Context(), restore)

	assert.Equal(t, next(), outcome)
	assert.Same(t, restore, updated)
	assert.Equal(t, 0, writes.total())
}

func TestScaleUpFinalizationRemovesTheLabelsButKeepsTheWorkloadsReadinessTimeout(t *testing.T) {
	restore := timedOutRestore()

	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().FinalizeScaleUp(t.Context()).Return(nil).Once()
	writes := &clientWrites{}
	reconciler := NewRestoreReconciler(
		newTestClientWithParent(t, writes.interceptor(), restore), nil, testNamespace, nil, scaleMock, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testWorkloadReadinessTimeout,
	)

	updated, outcome := reconciler.ensureScaleUpFinalized(t.Context(), restore)

	assert.Equal(t, next(), outcome)
	assert.Same(t, restore, updated)
	assert.Equal(t, 0, writes.total())
}

func TestMaintenanceModeIsDeactivatedButTheWorkloadsReadinessTimeoutIsKept(t *testing.T) {
	restore := timedOutRestore()

	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().Deactivate(t.Context(), false).Return(nil).Once()
	writes := &clientWrites{}
	reconciler := NewRestoreReconciler(
		newTestClientWithParent(t, writes.interceptor(), restore), nil, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testWorkloadReadinessTimeout,
	)
	reconciler.maintenanceModeSwitch = maintenanceMock

	updated, outcome := reconciler.ensureMaintenanceModeDeactivated(t.Context(), restore)

	assert.Equal(t, next(), outcome)
	assert.Same(t, restore, updated)
	assert.Equal(t, 0, writes.total())
}

func TestRestoreCompletionFailsTheRestoreAfterAWorkloadsReadinessTimeout(t *testing.T) {
	restore := timedOutRestore()

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonWorkloadsReadinessTimedOut,
		actionCompleteRestore, "Restore failed; the workloads did not become ready in time").Return().Once()
	writes := &clientWrites{}
	testClient := newTestClientWithParent(t, writes.interceptor(), restore)
	reconciler := NewRestoreReconciler(testClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testWorkloadReadinessTimeout)

	updated, outcome := reconciler.ensureRestoreCompleted(t.Context(), restore)

	assert.Equal(t, abort(), outcome)
	assert.Equal(t, 1, writes.total())
	assertPersistedCondition(t, testClient, k8sv1.ConditionWorkloadsRecovered, metav1.ConditionFalse, ReasonWorkloadsReadinessTimedOut)
	assertPersistedCondition(t, testClient, k8sv1.ConditionSucceeded, metav1.ConditionFalse, ReasonWorkloadsReadinessTimedOut)
	assert.Equal(t, k8sv1.RestoreStatusFailed, updated.Status.Status) //nolint:staticcheck // legacy restore status compatibility
	assert.True(t, isTerminal(updated))
}

func TestRestoreCompletionKeepsTheProviderFailureAsCauseOfAWorkloadsReadinessTimeout(t *testing.T) {
	restore := withWorkloadsReadinessTimedOut(withProviderRestoreFailure(recoverableRestore()))

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonProviderRestoreFailed,
		actionCompleteRestore, "Restore failed; the workloads did not become ready in time").Return().Once()
	testClient := newTestClientWithParent(t, interceptor.Funcs{}, restore)
	reconciler := NewRestoreReconciler(testClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testWorkloadReadinessTimeout)

	updated, outcome := reconciler.ensureRestoreCompleted(t.Context(), restore)

	assert.Equal(t, abort(), outcome)
	assertPersistedCondition(t, testClient, k8sv1.ConditionWorkloadsRecovered, metav1.ConditionFalse, ReasonWorkloadsReadinessTimedOut)
	assertPersistedCondition(t, testClient, k8sv1.ConditionSucceeded, metav1.ConditionFalse, ReasonProviderRestoreFailed)
	message := findSuccessfulCondition(updated).Message
	assert.Contains(t, message, "The provider failed to restore the backup.")
	assert.Contains(t, message, "did not become ready within 30m0s")
}

func TestUnreadyWorkloadsEndTheRestoreAsFailedWithTheMaintenanceModeSwitchedOff(t *testing.T) {
	restore := startableRestore()

	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().ScaleUp(t.Context()).Return(nil)
	scaleMock.EXPECT().AreWorkloadsReady(t.Context()).Return(false, nil).Once()
	scaleMock.EXPECT().FinalizeScaleUp(t.Context()).Return(nil).Once()
	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)
	maintenanceMock.EXPECT().Deactivate(t.Context(), false).Return(nil).Once()
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonWorkloadsReadinessTimedOut,
		actionCompleteRestore, "Restore failed; the workloads did not become ready in time").Once()
	recorderMock.EXPECT().Eventf(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()
	recorderMock.EXPECT().Eventf(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		// Any wait exceeds this timeout, so the first not ready observation times out.
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, scaleMock, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, time.Nanosecond)
		reconciler.maintenanceModeSwitch = maintenanceMock

		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, usableSourceBackup(),
		ownedChildInPhase(restore, velerov1.RestorePhaseCompleted))

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 4)

	for index := range results {
		require.NoError(t, errs[index], "reconciliation %d", index+1)
	}
	for index := range 3 {
		require.Equal(t, ctrl.Result{RequeueAfter: defaultRequeueDelay}, results[index], "stage %d must end its reconciliation", index+1)
	}
	require.Equal(t, ctrl.Result{}, results[3], "the decided restore must not be requeued")

	require.Equal(t, []recordedClientAction{
		statusUpdateOf(restore), // ProviderSucceeded=True
		statusUpdateOf(restore), // ScaleUpInitiated
		statusUpdateOf(restore), // WorkloadsRecovered=False (timeout)
		statusUpdateOf(restore), // Succeeded=False
	}, fixture.clientActions.snapshot(), "the timeout is written once, and the child is never written")

	assertPersistedCondition(t, fixture.client, k8sv1.ConditionProviderSucceeded, metav1.ConditionTrue, ReasonProviderRestoreCompleted)
	assertPersistedCondition(t, fixture.client, k8sv1.ConditionWorkloadsRecovered, metav1.ConditionFalse, ReasonWorkloadsReadinessTimedOut)
	assertSuccessfulCondition(t, fixture.client, restore.Name, metav1.ConditionFalse, ReasonWorkloadsReadinessTimedOut)
}
