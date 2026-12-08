package restore

import (
	"context"
	"testing"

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

	"github.com/cloudogu/k8s-backup-operator/internal/controller/restore/state"
)

// ownedChildInPhase returns the provider restore of the given Restore in the given phase.
func ownedChildInPhase(parent *k8sv1.Restore, phase velerov1.RestorePhase) *velerov1.Restore {
	child := ownedChild(parent, testLegacyUnit)
	child.Status.Phase = phase

	return child
}

func TestAnUndecidedProviderRestoreEndsTheReconciliationWithoutAnOutcome(t *testing.T) {
	tests := []struct {
		name   string
		phase  velerov1.RestorePhase
		reason string
	}{
		{name: "not started yet", phase: velerov1.RestorePhaseNew, reason: ReasonProviderRestorePending},
		{name: "executing", phase: velerov1.RestorePhaseInProgress, reason: ReasonProviderRestoreRunning},
		{name: "finalizing after a partial failure", phase: velerov1.RestorePhaseFinalizingPartiallyFailed, reason: ReasonProviderRestoreRunning},
		{name: "a phase a later provider version added", phase: velerov1.RestorePhase("SomethingNew"), reason: ReasonProviderRestoreStateUnknown},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			restore := startableRestore()

			recorderMock := newMockEventRecorder(t)
			recorderMock.EXPECT().Eventf(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()

			factory := func(fakeClient client.WithWatch) reconcileFunction {
				return NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment).Reconcile
			}
			fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, usableSourceBackup(), ownedChildInPhase(restore, test.phase))

			results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

			require.NoError(t, errs[0])
			assert.Equal(t, ctrl.Result{RequeueAfter: providerObservationRecoveryDelay}, results[0],
				"the provider is observed through its child's events, not by waiting")
			assertPersistedCondition(t, fixture.client, k8sv1.ConditionProviderSucceeded, metav1.ConditionUnknown, test.reason)

			stored := &k8sv1.Restore{}
			require.NoError(t, fixture.client.Get(t.Context(), newRestoreRequest(testRestore).NamespacedName, stored))
			assert.False(t, isTerminal(stored), "an undecided provider restore must not end the restore")
		})
	}
}

func TestACompletedProviderRestoreResolvesItsMilestoneAndThenContinuesTheWorkflow(t *testing.T) {
	restore := startableRestore()

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, k8sv1.CreateEventReason,
		actionCompleteProviderRestore, "%s", []any{`Successfully completed the restore of the backup "test-backup".`}).Return()
	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)
	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().ScaleUp(t.Context()).Return(nil)

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, scaleMock, nil, requeueAfterTest, testBackupStorage, testProviderDeployment)
		reconciler.maintenanceModeSwitch = maintenanceMock
		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, usableSourceBackup(),
		ownedChildInPhase(restore, velerov1.RestorePhaseCompleted))

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 2)

	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	assert.Equal(t, ctrl.Result{RequeueAfter: defaultRequeueDelay}, results[0], "the resolved milestone must end the reconciliation")
	assert.Equal(t, ctrl.Result{RequeueAfter: defaultRequeueDelay}, results[1], "the workflow continues once the milestone is stored")
	assert.Equal(t, []recordedClientAction{statusUpdateOf(restore), statusUpdateOf(restore)}, fixture.clientActions.snapshot(),
		"one milestone per reconciliation, and the child must never be written")
	assertPersistedCondition(t, fixture.client, k8sv1.ConditionProviderSucceeded, metav1.ConditionTrue, ReasonProviderRestoreCompleted)
	assertPersistedCondition(t, fixture.client, k8sv1.ConditionWorkloadsRecovered, metav1.ConditionUnknown, ReasonScaleUpInitiated)
}

func TestAFailedProviderRestoreIsTerminalWithoutRecoveringTheWorkloads(t *testing.T) {
	for _, phase := range []velerov1.RestorePhase{
		velerov1.RestorePhaseFailed,
		velerov1.RestorePhaseFailedValidation,
		velerov1.RestorePhasePartiallyFailed,
	} {
		t.Run(string(phase), func(t *testing.T) {
			restore := startableRestore()

			recorderMock := newMockEventRecorder(t)
			recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, k8sv1.ErrorOnCreateEventReason, actionCompleteProviderRestore, "%s", mock.Anything).Return()
			maintenanceMock := newMockMaintenanceModeSwitch(t)
			maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)
			maintenanceMock.EXPECT().Deactivate(t.Context(), false).Return(nil).Once()

			factory := func(fakeClient client.WithWatch) reconcileFunction {
				reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, newMockScaleManager(t), nil, requeueAfterTest, testBackupStorage, testProviderDeployment)
				reconciler.maintenanceModeSwitch = maintenanceMock

				return reconciler.Reconcile
			}
			fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, usableSourceBackup(), ownedChildInPhase(restore, phase))

			results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 2)

			require.NoError(t, errs[0])
			require.NoError(t, errs[1])
			assert.Equal(t, ctrl.Result{}, results[0], "a terminal failure must not be requeued")
			assert.Equal(t, ctrl.Result{}, results[1])
			assert.Equal(t, []recordedClientAction{statusUpdateOf(restore), deleteOf(newRestoreLease(restore))}, fixture.clientActions.snapshot(),
				"the failure must be reported exactly once, in one write")

			assertPersistedCondition(t, fixture.client, k8sv1.ConditionProviderSucceeded, metav1.ConditionFalse, ReasonProviderRestoreFailed)
			assertPersistedCondition(t, fixture.client, k8sv1.ConditionWorkloadsRecovered, metav1.ConditionFalse, ReasonRecoveryNotAttemptedAfterProviderFailure)
			assertPersistedCondition(t, fixture.client, k8sv1.ConditionSucceeded, metav1.ConditionFalse, ReasonProviderRestoreFailed)
			assertPersistedCondition(t, fixture.client, k8sv1.ConditionPrepared, metav1.ConditionTrue, ReasonPreparationCompleted)
		})
	}
}

func TestAFailedProviderRestoreIsReportedEvenWhenTheMaintenanceModeStaysOn(t *testing.T) {
	restore := startableRestore()

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, k8sv1.ErrorOnCreateEventReason, actionCompleteProviderRestore, "%s", mock.Anything).Return()
	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)
	maintenanceMock.EXPECT().Deactivate(t.Context(), false).Return(assert.AnError).Once()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment)
		reconciler.maintenanceModeSwitch = maintenanceMock

		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, usableSourceBackup(),
		ownedChildInPhase(restore, velerov1.RestorePhaseFailed))

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.NoError(t, errs[0])
	assert.Equal(t, ctrl.Result{}, results[0])
	assertPersistedCondition(t, fixture.client, k8sv1.ConditionSucceeded, metav1.ConditionFalse, ReasonProviderRestoreFailed)
}

func TestAnUnpersistableProviderRestoreStateIsRetried(t *testing.T) {
	restore := startableRestore()
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonMaintenanceModeActivated, actionActivateMaintenanceMode, "Maintenance mode activated").Once()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		return NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment).Reconcile
	}
	fixture := newMultiReconcileFixture(t, failingStatusUpdate(assert.AnError), factory, restore, usableSourceBackup(),
		ownedChildInPhase(restore, velerov1.RestorePhaseInProgress))

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.ErrorIs(t, errs[0], assert.AnError)
	assert.ErrorContains(t, errs[0], "failed to persist the provider restore state of restore test-restore")
	assert.Equal(t, ctrl.Result{}, results[0], "an error carries the retry, so there must be no explicit requeue")
}

func TestAnUnreportableProviderRestoreFailureIsRetried(t *testing.T) {
	restore := startableRestore()

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, k8sv1.ErrorOnCreateEventReason, actionCompleteProviderRestore, "%s", mock.Anything).Return()
	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)
	maintenanceMock.EXPECT().Deactivate(t.Context(), false).Return(nil)

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment)
		reconciler.maintenanceModeSwitch = maintenanceMock

		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, failingStatusUpdate(assert.AnError), factory, restore, usableSourceBackup(),
		ownedChildInPhase(restore, velerov1.RestorePhaseFailed))

	_, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.ErrorIs(t, errs[0], assert.AnError)
	assert.ErrorContains(t, errs[0], "failed to report the failed provider restore of restore test-restore")
}

// A resolved milestone is the outcome, so the child is not read again — not even when it is gone.
func TestAResolvedProviderRestoreIsNotObservedAgain(t *testing.T) {
	restore := withProviderRestoreSuccess(startableRestore())

	reconciler := &restoreReconciler{namespace: testNamespace, k8sClient: newTestClient(t, interceptor.Funcs{}, restore)}

	updated, outcome := reconciler.ensureProviderCompletion(t.Context(), restore)

	assert.Equal(t, next(), outcome)
	assert.Equal(t, restore, updated)
}

// The barrier stage reads the child first, so an unreadable child stops the reconciliation before this
// stage. It must report the failure rather than treat the unknown state as an outcome.
func TestAnUnreadableChildStopsTheObservation(t *testing.T) {
	restore := startableRestore()

	failingChildGet := interceptor.Funcs{
		Get: func(ctx context.Context, wrapped client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			if _, isChild := object.(*velerov1.Restore); isChild {
				return assert.AnError
			}

			return wrapped.Get(ctx, key, object, opts...)
		},
	}
	collectorMock := newMockStateCollector(t)
	collectorMock.EXPECT().Collect(t.Context(), restore).Return(globalConfigAndLdapUnits(), nil)
	reconciler := &restoreReconciler{namespace: testNamespace, k8sClient: newTestClient(t, failingChildGet, restore), stateCollector: collectorMock}

	updated, outcome := reconciler.ensureProviderCompletion(t.Context(), restore)

	require.ErrorIs(t, outcome.err, assert.AnError)
	assert.ErrorContains(t, outcome.err, "failed to read the provider restore of restore test-restore")
	assert.False(t, isTerminal(updated), "an unreadable child is not an outcome")
}

func TestAnUncollectableStateStopsTheObservation(t *testing.T) {
	restore := startableRestore()

	collectorMock := newMockStateCollector(t)
	collectorMock.EXPECT().Collect(t.Context(), restore).Return(state.RestoreState{}, assert.AnError)
	reconciler := &restoreReconciler{namespace: testNamespace, k8sClient: newTestClient(t, interceptor.Funcs{}, restore), stateCollector: collectorMock}

	updated, outcome := reconciler.ensureProviderCompletion(t.Context(), restore)

	require.ErrorIs(t, outcome.err, assert.AnError)
	assert.ErrorContains(t, outcome.err, "failed to collect the backup state of restore test-restore")
	assert.False(t, isTerminal(updated))
}

// The units are restored one after another, so the provider restores of later units do not exist while
// an earlier one is running. A missing child is therefore not started yet rather than an outcome.
func TestTheProviderRestoresOfAllUnitsAreAggregated(t *testing.T) {
	tests := []struct {
		name        string
		children    func(restore *k8sv1.Restore) []client.Object
		wantStatus  metav1.ConditionStatus
		wantReason  string
		wantMessage string
	}{
		{
			name:        "no unit started yet",
			children:    func(*k8sv1.Restore) []client.Object { return nil },
			wantStatus:  metav1.ConditionUnknown,
			wantReason:  ReasonProviderRestorePending,
			wantMessage: "0 of 2 provider restores succeeded. Pending: test-restore-global-config, test-restore-dogu-ldap.",
		},
		{
			name: "the first unit succeeded, the second is not started yet",
			children: func(restore *k8sv1.Restore) []client.Object {
				return []client.Object{unitChildInPhase(restore, testGlobalConfigUnit, velerov1.RestorePhaseCompleted)}
			},
			wantStatus:  metav1.ConditionUnknown,
			wantReason:  ReasonProviderRestoreRunning,
			wantMessage: "1 of 2 provider restores succeeded. Pending: test-restore-dogu-ldap.",
		},
		{
			name: "the first unit failed, the second is still running",
			children: func(restore *k8sv1.Restore) []client.Object {
				return []client.Object{
					unitChildInPhase(restore, testGlobalConfigUnit, velerov1.RestorePhasePartiallyFailed),
					unitChildInPhase(restore, testLdapUnit, velerov1.RestorePhaseInProgress),
				}
			},
			wantStatus:  metav1.ConditionUnknown,
			wantReason:  ReasonProviderRestoreRunning,
			wantMessage: "0 of 2 provider restores succeeded. Failed: test-restore-global-config (PartiallyFailed). Running: test-restore-dogu-ldap (InProgress).",
		},
		{
			name: "all units succeeded",
			children: func(restore *k8sv1.Restore) []client.Object {
				return []client.Object{
					unitChildInPhase(restore, testGlobalConfigUnit, velerov1.RestorePhaseCompleted),
					unitChildInPhase(restore, testLdapUnit, velerov1.RestorePhaseCompleted),
				}
			},
			wantStatus:  metav1.ConditionTrue,
			wantReason:  ReasonProviderRestoreCompleted,
			wantMessage: `Successfully completed the restore of the backup "test-backup".`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			restore := startableRestore()
			recorderMock := newMockEventRecorder(t)
			recorderMock.EXPECT().Eventf(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()
			testClient := newTestClient(t, interceptor.Funcs{}, append([]client.Object{restore}, test.children(restore)...)...)
			reconciler := newUnitRestoreReconciler(t, testClient, recorderMock, restore)

			_, outcome := reconciler.ensureProviderCompletion(t.Context(), restore)

			require.NoError(t, outcome.err)
			assertPersistedCondition(t, testClient, k8sv1.ConditionProviderSucceeded, test.wantStatus, test.wantReason)
			stored := &k8sv1.Restore{}
			require.NoError(t, testClient.Get(t.Context(), client.ObjectKeyFromObject(restore), stored))
			assert.Equal(t, test.wantMessage, meta.FindStatusCondition(stored.Status.Conditions, k8sv1.ConditionProviderSucceeded).Message)
			assert.False(t, isTerminal(stored), "only a failure is terminal")
		})
	}
}

func TestAFailedUnitIsTerminalOnceAllUnitsTerminated(t *testing.T) {
	restore := startableRestore()

	wantMessage := "1 of 2 provider restores succeeded. Failed: test-restore-global-config (PartiallyFailed)."
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, k8sv1.ErrorOnCreateEventReason, actionCompleteProviderRestore, "%s", []any{wantMessage}).Return()
	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().Deactivate(t.Context(), false).Return(nil).Once()
	testClient := newTestClient(t, interceptor.Funcs{}, restore,
		unitChildInPhase(restore, testGlobalConfigUnit, velerov1.RestorePhasePartiallyFailed),
		unitChildInPhase(restore, testLdapUnit, velerov1.RestorePhaseCompleted))
	reconciler := newUnitRestoreReconciler(t, testClient, recorderMock, restore)
	reconciler.maintenanceModeSwitch = maintenanceMock

	updated, outcome := reconciler.ensureProviderCompletion(t.Context(), restore)

	assert.Equal(t, abort(), outcome)
	assert.True(t, isTerminal(updated))
	assertPersistedCondition(t, testClient, k8sv1.ConditionProviderSucceeded, metav1.ConditionFalse, ReasonProviderRestoreFailed)
	assertPersistedCondition(t, testClient, k8sv1.ConditionSucceeded, metav1.ConditionFalse, ReasonProviderRestoreFailed)
}
