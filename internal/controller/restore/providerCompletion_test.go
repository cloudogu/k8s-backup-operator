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

	"github.com/cloudogu/k8s-backup-operator/internal/conditions"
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
				return NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout).Reconcile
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
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, scaleMock, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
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

func TestAFailedProviderRestoreContinuesWithTheWorkloadRecovery(t *testing.T) {
	for _, phase := range []velerov1.RestorePhase{
		velerov1.RestorePhaseFailed,
		velerov1.RestorePhaseFailedValidation,
		velerov1.RestorePhasePartiallyFailed,
	} {
		t.Run(string(phase), func(t *testing.T) {
			restore := startableRestore()

			recorderMock := newMockEventRecorder(t)
			recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, k8sv1.ErrorOnCreateEventReason, actionCompleteProviderRestore, "%s", mock.Anything).Return().Once()
			maintenanceMock := newMockMaintenanceModeSwitch(t)
			maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)
			scaleMock := newMockScaleManager(t)
			scaleMock.EXPECT().ScaleUp(t.Context()).Return(nil).Once()

			factory := func(fakeClient client.WithWatch) reconcileFunction {
				reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, scaleMock, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
				reconciler.maintenanceModeSwitch = maintenanceMock

				return reconciler.Reconcile
			}
			fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, usableSourceBackup(), ownedChildInPhase(restore, phase))

			results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 2)

			require.NoError(t, errs[0])
			require.NoError(t, errs[1])
			assert.Equal(t, ctrl.Result{RequeueAfter: requeueAfterTest}, results[0], "the persisted failure must end the reconciliation")
			assert.Equal(t, ctrl.Result{RequeueAfter: defaultRequeueDelay}, results[1], "the workflow continues with the recovery once the failure is stored")
			assert.Equal(t, []recordedClientAction{statusUpdateOf(restore), statusUpdateOf(restore)}, fixture.clientActions.snapshot(),
				"one milestone per reconciliation, and the child must never be written")

			assertPersistedCondition(t, fixture.client, k8sv1.ConditionProviderSucceeded, metav1.ConditionFalse, ReasonProviderRestoreFailed)
			assertPersistedCondition(t, fixture.client, k8sv1.ConditionWorkloadsRecovered, metav1.ConditionUnknown, ReasonScaleUpInitiated)
			assertPersistedCondition(t, fixture.client, k8sv1.ConditionPrepared, metav1.ConditionTrue, ReasonPreparationCompleted)

			stored := &k8sv1.Restore{}
			require.NoError(t, fixture.client.Get(t.Context(), newRestoreRequest(testRestore).NamespacedName, stored))
			assert.False(t, isTerminal(stored), "a failed provider restore must not end the restore before the workloads are recovered")
		})
	}
}

func TestAnUnpersistableProviderRestoreStateIsRetried(t *testing.T) {
	restore := startableRestore()
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonMaintenanceModeActivated, actionActivateMaintenanceMode, "Maintenance mode activated").Once()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		return NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout).Reconcile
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
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, k8sv1.ErrorOnCreateEventReason, actionCompleteProviderRestore, "%s", mock.Anything).Return().Once()
	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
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
	tests := []struct {
		name    string
		restore *k8sv1.Restore
	}{
		{name: "succeeded", restore: withProviderRestoreSuccess(startableRestore())},
		{name: "failed", restore: withProviderRestoreFailure(startableRestore())},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reconciler := &restoreReconciler{namespace: testNamespace, k8sClient: newTestClient(t, interceptor.Funcs{}, test.restore)}

			updated, outcome := reconciler.ensureProviderCompletion(t.Context(), test.restore)

			assert.Equal(t, next(), outcome)
			assert.Equal(t, test.restore, updated)
		})
	}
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
			assert.Len(t, stored.Status.Units(), 2, "the progress of every unit is persisted together with the condition")
			assert.Equal(t, k8sv1.CoverageFull, stored.Status.RestoreCoverage)
		})
	}
}

func TestAFailedUnitIsReportedOnceAllUnitsTerminated(t *testing.T) {
	restore := startableRestore()

	wantMessage := "1 of 2 provider restores succeeded. Failed: test-restore-global-config (PartiallyFailed)."
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, k8sv1.ErrorOnCreateEventReason, actionCompleteProviderRestore, "%s", []any{wantMessage}).Return().Once()
	testClient := newTestClient(t, interceptor.Funcs{}, restore,
		unitChildInPhase(restore, testGlobalConfigUnit, velerov1.RestorePhasePartiallyFailed),
		unitChildInPhase(restore, testLdapUnit, velerov1.RestorePhaseCompleted))
	reconciler := newUnitRestoreReconciler(t, testClient, recorderMock, restore)

	updated, outcome := reconciler.ensureProviderCompletion(t.Context(), restore)

	assert.Equal(t, retryAfter(requeueAfterTest), outcome)
	assert.False(t, isTerminal(updated), "the restore is only decided after the workload recovery")
	assertPersistedCondition(t, testClient, k8sv1.ConditionProviderSucceeded, metav1.ConditionFalse, ReasonProviderRestoreFailed)
	assertPersistedCondition(t, testClient, k8sv1.ConditionSucceeded, metav1.ConditionUnknown, conditions.ReasonPending)
	stored := &k8sv1.Restore{}
	require.NoError(t, testClient.Get(t.Context(), client.ObjectKeyFromObject(restore), stored))
	assert.Equal(t, wantMessage, meta.FindStatusCondition(stored.Status.Conditions, k8sv1.ConditionProviderSucceeded).Message)

	assert.Equal(t, k8sv1.UnitStateFailed, stored.Status.GlobalConfig.State)
	assert.Equal(t, ReasonProviderRestoreFailed, stored.Status.GlobalConfig.Reason)
	assert.Equal(t, &k8sv1.ProviderRef{Name: "test-restore-global-config"}, stored.Status.GlobalConfig.ProviderRef)
	assert.Equal(t, []k8sv1.DoguUnitStatus{{
		Name:  "ldap",
		State: k8sv1.UnitStateSucceeded, Reason: ReasonProviderRestoreCompleted,
		Message: "The provider restore completed successfully.", ProviderRef: &k8sv1.ProviderRef{Name: "test-restore-dogu-ldap"},
	}}, stored.Status.Dogus)
}

func TestTheUnitsAreDescribedWithTheMetadataOfTheBackup(t *testing.T) {
	restore := startableRestore()
	restore.Spec.ExcludedDogus = []string{"redmine"}

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()
	testClient := newTestClient(t, interceptor.Funcs{}, restore,
		unitChildInPhase(restore, k8sv1.UnitIdentifier{Type: k8sv1.UnitTypeGlobalConfig}, velerov1.RestorePhaseCompleted),
		unitChildInPhase(restore, k8sv1.UnitIdentifier{Type: k8sv1.UnitTypeComponents}, velerov1.RestorePhaseInProgress))
	collectorMock := newMockStateCollector(t)
	collectorMock.EXPECT().Collect(t.Context(), restore).Return(restoreStateWithMetadata(), nil)
	reconciler := NewRestoreReconciler(testClient, recorderMock, testNamespace, nil, nil, nil, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
	reconciler.stateCollector = collectorMock

	_, outcome := reconciler.ensureProviderCompletion(t.Context(), restore)

	require.NoError(t, outcome.err)
	stored := &k8sv1.Restore{}
	require.NoError(t, testClient.Get(t.Context(), client.ObjectKeyFromObject(restore), stored))
	assert.Equal(t, k8sv1.CoveragePartial, stored.Status.RestoreCoverage)
	assert.Equal(t, k8sv1.CoverageFull, stored.Status.BackupCoverage)
	assert.Equal(t, "blueprint-1", stored.Status.BlueprintID)
	assert.Equal(t, "ces.example.com", stored.Status.GlobalConfig.FQDN)
	assert.Equal(t, k8sv1.UnitStateSucceeded, stored.Status.GlobalConfig.State)
	assert.Equal(t, ReasonProviderRestoreRunning, stored.Status.Components.Reason)
	assert.Equal(t, []k8sv1.DoguVersion{{Name: "cockpit", Version: "1.0.0-1"}}, stored.Status.V2Dogus.Dogus)
	assert.Equal(t, ReasonProviderRestorePending, stored.Status.V2Dogus.Reason)
	assert.Equal(t, []k8sv1.DoguVersion{{Name: "ldap", Version: "2.6.8-1"}}, []k8sv1.DoguVersion{stored.Status.Dogus[0].DoguVersion})
	assert.Len(t, stored.Status.Dogus, 1, "the excluded dogu is not restored")
}
