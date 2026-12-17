package restore

import (
	"context"
	"testing"

	k8sv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/cloudogu/k8s-backup-operator/internal/conditions"
	"github.com/cloudogu/k8s-backup-operator/internal/controller/restore/state"
	"github.com/cloudogu/k8s-backup-operator/internal/provider/velero"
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

func assertPreparedCondition(t *testing.T, testClient client.Client, status metav1.ConditionStatus, reason string) {
	t.Helper()

	stored := &k8sv1.Restore{}
	require.NoError(t, testClient.Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: testRestore}, stored))

	condition := meta.FindStatusCondition(stored.Status.Conditions, k8sv1.ConditionPrepared)
	require.NotNil(t, condition, "no Prepared condition was persisted")
	assert.Equal(t, status, condition.Status)
	assert.Equal(t, reason, condition.Reason)
}

func TestPreparationScalesDownCleansUpAndPersistsItsMilestoneWithoutStartingTheRestore(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	var stageOrder []string
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparing, actionPrepareRestore, "Preparation in progress - scale down and cleanup").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonCleanupCompleted, actionPrepareRestore, "Cleanup and scale-down before restore completed").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparationCompleted, actionPrepareRestore, "Preparation completed").Once()

	recordProviderCheck := interceptor.Funcs{
		Get: func(ctx context.Context, wrapped client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			if _, checksTheProvider := object.(*velerov1.BackupStorageLocation); checksTheProvider {
				stageOrder = append(stageOrder, "provider-ready")
			}

			return wrapped.Get(ctx, key, object, opts...)
		},
	}
	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().ScaleDown(t.Context(), []string(nil), []string(nil)).Run(func(context.Context, []string, []string) {
		stageOrder = append(stageOrder, "scale-down")
	}).Return(nil).Twice()
	cleanupMock := newMockCleanupManager(t)
	cleanupMock.EXPECT().CleanupDogus(t.Context(), mock.Anything, mock.Anything).Run(func(_ context.Context, restoreState state.RestoreState, spec k8sv1.RestoreSpec) {
		assert.Equal(t, state.KindLegacy, restoreState.Kind, "the cleanup must get the collected state of the source backup")
		assert.Equal(t, restore.Spec, spec, "the cleanup must get the spec to keep ignored or excluded units")
		stageOrder = append(stageOrder, "cleanup-dogus")
	}).Return(true, nil).Once()
	cleanupMock.EXPECT().CleanupComponents(t.Context(), mock.Anything, mock.Anything).Run(func(_ context.Context, restoreState state.RestoreState, spec k8sv1.RestoreSpec) {
		assert.Equal(t, state.KindLegacy, restoreState.Kind, "the cleanup must get the collected state of the source backup")
		assert.Equal(t, restore.Spec, spec, "the cleanup must get the spec to keep ignored or excluded units")
		stageOrder = append(stageOrder, "cleanup-components")
	}).Return(true, nil).Once()
	sareProtectorMock := newMockSareProtector(t)
	sareProtectorMock.EXPECT().ProtectSARE(t.Context(), mock.Anything, mock.Anything).Return(nil).Once()
	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Run(func(context.Context) {
		stageOrder = append(stageOrder, "maintenance")
	}).Return(repository.MaintenanceModeDescription{}, true, nil).Once()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, cleanupMock, scaleMock, sareProtectorMock, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
		reconciler.maintenanceModeSwitch = maintenanceMock

		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, recordProviderCheck, factory, restore, readyStorageLocation(), readyProviderDeployment(), usableSourceBackup())

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.NoError(t, errs[0])
	assert.Equal(t, ctrl.Result{RequeueAfter: defaultRequeueDelay}, results[0], "the preparation must end the reconciliation")
	assert.Equal(t, []recordedClientAction{statusUpdateOf(restore)}, fixture.clientActions.snapshot(),
		"the preparation must persist its milestone in one status write")
	assert.Equal(t, []string{"provider-ready", "maintenance", "cleanup-dogus", "scale-down", "scale-down", "cleanup-components"}, stageOrder)
	assertPreparedCondition(t, fixture.client, metav1.ConditionTrue, ReasonPreparationCompleted)
}

func TestAPreparedRestoreSkipsThePreparationAndStartsTheProviderRestore(t *testing.T) {
	restore := withPreparation(withInitializedConditions(withMetadata(newParentRestore())))

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonProviderRestoreRunning, actionCreateProviderRestore, "Start provider restore process").Once()

	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)

	// The cleanup, scale and maintenance mocks carry no expectations, so any preparation step would fail.
	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, newMockCleanupManager(t), newMockScaleManager(t), newMockSareProtector(t), requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
		reconciler.maintenanceModeSwitch = maintenanceMock

		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, readyStorageLocation(), readyProviderDeployment(), usableSourceBackup())

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.NoError(t, errs[0])
	assert.Equal(t, ctrl.Result{RequeueAfter: defaultRequeueDelay}, results[0])
	assert.Equal(t, []recordedClientAction{createOf(ownedChild(restore, testLegacyUnit))}, fixture.clientActions.snapshot(),
		"a prepared restore must not be written again, it must start the provider restore")
}

// A restore whose status was lost reads as unprepared although its owned child proves it prepared.
func TestPreparationIsSkippedForAnUnpreparedRestoreThatAlreadyHasAProviderChild(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	require.False(t, meta.IsStatusConditionTrue(restore.Status.Conditions, k8sv1.ConditionPrepared),
		"the restore under test must not carry the Prepared milestone")

	writes := &clientWrites{}
	recorderMock := newMockEventRecorder(t)
	reconciler := &restoreReconciler{
		namespace: testNamespace,
		recorder:  recorderMock,
		// with owned child in the client
		k8sClient:             newTestClient(t, writes.interceptor(), restore, ownedRunningChild(restore, testLegacyUnit)),
		cleanup:               newMockCleanupManager(t),
		scaleManager:          newMockScaleManager(t),
		maintenanceModeSwitch: newMockMaintenanceModeSwitch(t),
	}

	updated, outcome := reconciler.ensurePreparation(t.Context(), restore)

	assert.Equal(t, next(), outcome, "the workflow must continue without preparing again")
	assert.Equal(t, restore, updated)
	assert.Equal(t, 0, writes.total(), "an inferred preparation must not be written")
}

// A crash after the first unit child was created must not repeat the preparation.
func TestPreparationIsSkippedForAnUnpreparedRestoreThatAlreadyHasAUnitChild(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	reconciler := &restoreReconciler{
		k8sClient:    newTestClient(t, interceptor.Funcs{}, restore, ownedRunningChild(restore, testLdapUnit)),
		cleanup:      newMockCleanupManager(t),
		scaleManager: newMockScaleManager(t),
	}

	_, outcome := reconciler.ensurePreparation(t.Context(), restore)

	assert.Equal(t, next(), outcome, "the workflow must continue without preparing again")
}

func TestAnUnlistableProviderChildRetriesThePreparation(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	failingChildList := interceptor.Funcs{
		List: func(ctx context.Context, wrapped client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, isChildList := list.(*velerov1.RestoreList); isChildList {
				return assert.AnError
			}

			return wrapped.List(ctx, list, opts...)
		},
	}
	reconciler := &restoreReconciler{
		k8sClient:    newTestClient(t, failingChildList, restore),
		cleanup:      newMockCleanupManager(t),
		scaleManager: newMockScaleManager(t),
	}

	_, outcome := reconciler.ensurePreparation(t.Context(), restore)

	require.ErrorIs(t, outcome.err, assert.AnError)
	assert.ErrorContains(t, outcome.err, "failed to determine the owned children of restore test-restore")
}

func TestPreparationContinuesWhenTheMaintenanceModeCannotBeActivated(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparing, actionPrepareRestore, "Preparation in progress - scale down and cleanup").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonCleanupCompleted, actionPrepareRestore, "Cleanup and scale-down before restore completed").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonMaintenanceModeActivated, actionActivateMaintenanceMode, "Could not activate maintenance mode; continuing restore.").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparationCompleted, actionPrepareRestore, "Preparation completed").Once()

	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, false, nil).Once()
	maintenanceMock.EXPECT().Activate(t.Context(), repository.MaintenanceModeDescription{
		Title: maintenanceModeTitle,
		Text:  maintenanceModeText,
	}, false).Return(assert.AnError).Once()
	scaleMock := newMockScaleManager(t)
	// once for the dogus and once for the components
	scaleMock.EXPECT().ScaleDown(t.Context(), []string(nil), []string(nil)).Return(nil).Twice()
	cleanupMock := newMockCleanupManager(t)
	cleanupMock.EXPECT().CleanupDogus(t.Context(), mock.Anything, mock.Anything).Return(true, nil).Once()
	cleanupMock.EXPECT().CleanupComponents(t.Context(), mock.Anything, mock.Anything).Return(true, nil).Once()
	sareProtectorMock := newMockSareProtector(t)
	sareProtectorMock.EXPECT().ProtectSARE(t.Context(), mock.Anything, mock.Anything).Return(nil).Once()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, cleanupMock, scaleMock, sareProtectorMock, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
		reconciler.maintenanceModeSwitch = maintenanceMock
		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, readyStorageLocation(), readyProviderDeployment(), usableSourceBackup())

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.NoError(t, errs[0])
	// expected requeue, because of condition write
	assert.Equal(t, ctrl.Result{RequeueAfter: defaultRequeueDelay}, results[0])
	assertPreparedCondition(t, fixture.client, metav1.ConditionTrue, ReasonPreparationCompleted)
}

func TestAFailedScaleDownReportsPreparedFalseAndRetriesWithoutCleaningUp(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparing, actionPrepareRestore, "Preparation in progress - scale down and cleanup").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonPreparationFailed, actionPrepareRestore, "The preparation of the ecosystem failed -> retrying").Once()

	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)
	cleanupMock := newMockCleanupManager(t)
	cleanupMock.EXPECT().CleanupDogus(t.Context(), mock.Anything, mock.Anything).Return(true, nil).Once()
	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().ScaleDown(t.Context(), []string(nil), []string(nil)).Return(assert.AnError).Once()
	sareProtectorMock := newMockSareProtector(t)
	sareProtectorMock.EXPECT().ProtectSARE(t.Context(), mock.Anything, mock.Anything).Return(nil).Once()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, cleanupMock, scaleMock, sareProtectorMock, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
		reconciler.maintenanceModeSwitch = maintenanceMock
		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, readyStorageLocation(), readyProviderDeployment(), usableSourceBackup())

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.ErrorIs(t, errs[0], assert.AnError)
	assert.ErrorContains(t, errs[0], "failed to scale down dogus before restore")
	assert.Equal(t, ctrl.Result{}, results[0], "an error carries the retry, so there must be no explicit requeue")
	assertPreparedCondition(t, fixture.client, metav1.ConditionFalse, ReasonPreparationFailed)

	stored := &k8sv1.Restore{}
	require.NoError(t, fixture.client.Get(t.Context(), newRestoreRequest(testRestore).NamespacedName, stored))
	assert.False(t, isTerminal(stored), "a failed preparation must leave the restore resumable")
}

func TestAFailedSAREProtectionReportsPreparedFalseAndRetries(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparing, actionPrepareRestore, "Preparation in progress - scale down and cleanup").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonPreparationFailed, actionPrepareRestore, "The preparation of the ecosystem failed -> retrying").Once()

	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)
	scaleMock := newMockScaleManager(t)
	cleanupMock := newMockCleanupManager(t)
	sareProtectorMock := newMockSareProtector(t)
	sareProtectorMock.EXPECT().ProtectSARE(t.Context(), mock.Anything, mock.Anything).Return(assert.AnError).Once()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, cleanupMock, scaleMock, sareProtectorMock, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
		reconciler.maintenanceModeSwitch = maintenanceMock
		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, readyStorageLocation(), readyProviderDeployment(), usableSourceBackup())

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.ErrorIs(t, errs[0], assert.AnError)
	assert.ErrorContains(t, errs[0], "failed to protect SAREs")
	assert.Equal(t, ctrl.Result{}, results[0])
	assertPreparedCondition(t, fixture.client, metav1.ConditionFalse, ReasonPreparationFailed)
}

func TestAFailedCleanupReportsPreparedFalseAndRetries(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparing, actionPrepareRestore, "Preparation in progress - scale down and cleanup").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonCleanupFailed, actionPrepareRestore, "Cleanup before restore failed").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonPreparationFailed, actionPrepareRestore, "The preparation of the ecosystem failed -> retrying").Once()

	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)
	scaleMock := newMockScaleManager(t)
	cleanupMock := newMockCleanupManager(t)
	cleanupMock.EXPECT().CleanupDogus(t.Context(), mock.Anything, mock.Anything).Return(false, assert.AnError).Once()
	sareProtectorMock := newMockSareProtector(t)
	sareProtectorMock.EXPECT().ProtectSARE(t.Context(), mock.Anything, mock.Anything).Return(nil).Once()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, cleanupMock, scaleMock, sareProtectorMock, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
		reconciler.maintenanceModeSwitch = maintenanceMock
		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, readyStorageLocation(), readyProviderDeployment(), usableSourceBackup())

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.ErrorIs(t, errs[0], assert.AnError)
	assert.ErrorContains(t, errs[0], "failed to cleanup dogus before restore")
	assert.Equal(t, ctrl.Result{}, results[0])
	assertPreparedCondition(t, fixture.client, metav1.ConditionFalse, ReasonPreparationFailed)
}

func TestACleanupWithDoneFalseStaysPreparedUnknownAndRetries(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparing, actionPrepareRestore, "Preparation in progress - scale down and cleanup").Once()

	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)
	scaleMock := newMockScaleManager(t)
	// only the dogus are scaled down; the components are needed until the dogus are deleted
	scaleMock.EXPECT().ScaleDown(t.Context(), []string(nil), []string(nil)).Return(nil).Once()
	cleanupMock := newMockCleanupManager(t)
	cleanupMock.EXPECT().CleanupDogus(t.Context(), mock.Anything, mock.Anything).Return(false, nil).Once()
	sareProtectorMock := newMockSareProtector(t)
	sareProtectorMock.EXPECT().ProtectSARE(t.Context(), mock.Anything, mock.Anything).Return(nil).Once()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, cleanupMock, scaleMock, sareProtectorMock, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
		reconciler.maintenanceModeSwitch = maintenanceMock
		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, readyStorageLocation(), readyProviderDeployment(), usableSourceBackup())

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.NoError(t, errs[0])
	assert.Equal(t, ctrl.Result{RequeueAfter: requeueAfterTest}, results[0])
	assertPreparedCondition(t, fixture.client, metav1.ConditionUnknown, conditions.ReasonPending)
}

func TestAFailedStateCollectionReportsPreparedFalseWithoutTouchingTheEcosystem(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparing, actionPrepareRestore, "Preparation in progress - scale down and cleanup").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonCollectStateFailed, actionPrepareRestore, "Collect restore state failed").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonPreparationFailed, actionPrepareRestore, "The preparation of the ecosystem failed -> retrying").Once()

	stateCollectorMock := newMockStateCollector(t)
	stateCollectorMock.EXPECT().Collect(t.Context(), restore).Return(state.RestoreState{}, assert.AnError).Once()

	testClient := newTestClient(t, interceptor.Funcs{}, restore)
	// The cleanup and scale mocks carry no expectations, so the ecosystem must stay untouched.
	reconciler := &restoreReconciler{
		namespace:      testNamespace,
		recorder:       recorderMock,
		k8sClient:      testClient,
		cleanup:        newMockCleanupManager(t),
		scaleManager:   newMockScaleManager(t),
		stateCollector: stateCollectorMock,
	}

	_, outcome := reconciler.ensurePreparation(t.Context(), restore)

	require.ErrorIs(t, outcome.err, assert.AnError)
	assert.ErrorContains(t, outcome.err, "failed to collect restore state")
	assertPreparedCondition(t, testClient, metav1.ConditionFalse, ReasonPreparationFailed)
}

func TestAnUnpersistablePreparationMilestoneIsRetriedWithoutStartingTheRestore(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparing, actionPrepareRestore, "Preparation in progress - scale down and cleanup").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonCleanupCompleted, actionPrepareRestore, "Cleanup and scale-down before restore completed").Once()

	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)
	scaleMock := newMockScaleManager(t)
	// once for the dogus and once for the components
	scaleMock.EXPECT().ScaleDown(t.Context(), []string(nil), []string(nil)).Return(nil).Twice()
	cleanupMock := newMockCleanupManager(t)
	cleanupMock.EXPECT().CleanupDogus(t.Context(), mock.Anything, mock.Anything).Return(true, nil).Once()
	cleanupMock.EXPECT().CleanupComponents(t.Context(), mock.Anything, mock.Anything).Return(true, nil).Once()
	sareProtectorMock := newMockSareProtector(t)
	sareProtectorMock.EXPECT().ProtectSARE(t.Context(), mock.Anything, mock.Anything).Return(nil).Once()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, cleanupMock, scaleMock, sareProtectorMock, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
		reconciler.maintenanceModeSwitch = maintenanceMock
		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, failingStatusUpdate(assert.AnError), factory, restore, readyStorageLocation(), readyProviderDeployment(), usableSourceBackup())

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.ErrorIs(t, errs[0], assert.AnError)
	assert.ErrorContains(t, errs[0], "failed to persist the preparation of restore test-restore")
	assert.Equal(t, ctrl.Result{}, results[0])
}

func TestAnUnreadyProviderPreventsMaintenanceAndPreparationWithoutTouchingTheEcosystem(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning,
		velero.ReasonVeleroBackupStorageLocationNotAvailable,
		actionCheckProviderReadiness,
		"The velero backup storage location 'name=test-backup-storage' is not available (phase: Unavailable).").Once()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, newMockCleanupManager(t), newMockScaleManager(t), newMockSareProtector(t), requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
		reconciler.maintenanceModeSwitch = newMockMaintenanceModeSwitch(t)

		return reconciler.Reconcile
	}
	unavailableProvider := backupStorageLocation(velerov1.BackupStorageLocationPhaseUnavailable)
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, unavailableProvider)

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.NoError(t, errs[0], "an unready provider is an expected wait, not an error")
	assert.Equal(t, ctrl.Result{RequeueAfter: requeueAfterTest}, results[0])
	assert.Equal(t, []recordedClientAction{statusUpdateOf(restore)}, fixture.clientActions.snapshot(),
		"an unready provider must only be reported, the ecosystem must stay untouched")
	assertPreparedCondition(t, fixture.client, metav1.ConditionFalse, velero.ReasonVeleroBackupStorageLocationNotAvailable)
}

func TestAVeleroDeploymentWithoutReadyReplicasPreventsMaintenanceAndPreparation(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning,
		velero.ReasonVeleroDeploymentNotReady, mock.Anything, mock.Anything).Once()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, newMockCleanupManager(t), newMockScaleManager(t), newMockSareProtector(t), requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
		reconciler.maintenanceModeSwitch = newMockMaintenanceModeSwitch(t)

		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore, readyStorageLocation(), providerDeployment(0))

	results, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.NoError(t, errs[0], "a velero that is not running yet is an expected wait, not an error")
	assert.Equal(t, ctrl.Result{RequeueAfter: requeueAfterTest}, results[0])
	assert.Equal(t, []recordedClientAction{statusUpdateOf(restore)}, fixture.clientActions.snapshot(),
		"an unready velero must only be reported, the ecosystem must stay untouched")
	assertPreparedCondition(t, fixture.client, metav1.ConditionFalse, velero.ReasonVeleroDeploymentNotReady)
}

// The gate reports the provider once and then keeps quiet until the provider comes back.
func TestAnUnreadyProviderIsReportedOnceAndTheRecoveryIsReportedOnce(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))

	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning,
		velero.ReasonVeleroBackupStorageLocationNotFound, mock.Anything, mock.Anything).Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal,
		ReasonProviderReady, mock.Anything, mock.Anything).Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparing, mock.Anything, mock.Anything).Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonCleanupCompleted, mock.Anything, mock.Anything).Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparationCompleted, mock.Anything, mock.Anything).Once()

	maintenanceMock := newMockMaintenanceModeSwitch(t)
	maintenanceMock.EXPECT().GetStatus(t.Context()).Return(repository.MaintenanceModeDescription{}, true, nil)
	scaleMock := newMockScaleManager(t)
	// once for the dogus and once for the components
	scaleMock.EXPECT().ScaleDown(t.Context(), []string(nil), []string(nil)).Return(nil).Twice()
	cleanupMock := newMockCleanupManager(t)
	cleanupMock.EXPECT().CleanupDogus(t.Context(), mock.Anything, mock.Anything).Return(true, nil).Once()
	cleanupMock.EXPECT().CleanupComponents(t.Context(), mock.Anything, mock.Anything).Return(true, nil).Once()
	sareProtectorMock := newMockSareProtector(t)
	sareProtectorMock.EXPECT().ProtectSARE(t.Context(), mock.Anything, mock.Anything).Return(nil).Once()

	factory := func(fakeClient client.WithWatch) reconcileFunction {
		reconciler := NewRestoreReconciler(fakeClient, recorderMock, testNamespace, cleanupMock, scaleMock, sareProtectorMock, requeueAfterTest, testBackupStorage, testProviderDeployment, testRestoreTimeout)
		reconciler.maintenanceModeSwitch = maintenanceMock

		return reconciler.Reconcile
	}
	fixture := newMultiReconcileFixture(t, interceptor.Funcs{}, factory, restore)

	// two passes without a provider: only the first one may report it
	_, errs := fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 2)
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	assertPreparedCondition(t, fixture.client, metav1.ConditionFalse, velero.ReasonVeleroBackupStorageLocationNotFound)

	fixture.simulateExternalWrite(t, func(testClient client.WithWatch) error {
		if err := testClient.Create(t.Context(), readyProviderDeployment()); err != nil {
			return err
		}
		if err := testClient.Create(t.Context(), usableSourceBackup()); err != nil {
			return err
		}

		return testClient.Create(t.Context(), readyStorageLocation())
	})

	_, errs = fixture.reconcileTimes(t.Context(), newRestoreRequest(testRestore), 1)

	require.NoError(t, errs[0])
	assertPreparedCondition(t, fixture.client, metav1.ConditionTrue, ReasonPreparationCompleted)
}

// unitRestoreState is the state of a unit backup with a dogu and a component, e.g. a dogu bringing along
// resources whose finalizers are removed by the operator of the component.
func unitRestoreState() state.RestoreState {
	return state.RestoreState{Kind: state.KindUnits, V3Dogus: []string{"redmine"}, Components: []string{"k8s-auth-registration"}}
}

func newPhasedPreparationReconciler(t *testing.T, restore *k8sv1.Restore, recorderMock *mockEventRecorder, cleanupMock *mockCleanupManager, scaleMock *mockScaleManager) (*restoreReconciler, client.Client) {
	t.Helper()

	stateCollectorMock := newMockStateCollector(t)
	stateCollectorMock.EXPECT().Collect(t.Context(), restore).Return(unitRestoreState(), nil).Once()
	sareProtectorMock := newMockSareProtector(t)
	sareProtectorMock.EXPECT().ProtectSARE(t.Context(), []string{"redmine"}, []string{"k8s-auth-registration"}).Return(nil).Once()

	testClient := newTestClient(t, interceptor.Funcs{}, restore)
	return &restoreReconciler{
		namespace:      testNamespace,
		recorder:       recorderMock,
		k8sClient:      testClient,
		cleanup:        cleanupMock,
		scaleManager:   scaleMock,
		sareProtector:  sareProtectorMock,
		stateCollector: stateCollectorMock,
		requeueDelay:   requeueAfterTest,
	}, testClient
}

// Components may be needed to delete a dogu, e.g. an operator removing the finalizers of resources the dogu
// brought along. They must keep running until the dogus are deleted.
func TestPreparationKeepsTheComponentsRunningUntilTheDogusAreDeleted(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparing, actionPrepareRestore, "Preparation in progress - scale down and cleanup").Once()
	cleanupMock := newMockCleanupManager(t)
	cleanupMock.EXPECT().CleanupDogus(t.Context(), unitRestoreState(), restore.Spec).Return(false, nil).Once()
	// The mocks carry no expectations for the components, so scaling them down or deleting their resources would fail.
	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().ScaleDown(t.Context(), []string{"redmine"}, []string(nil)).Return(nil).Once()
	reconciler, testClient := newPhasedPreparationReconciler(t, restore, recorderMock, cleanupMock, scaleMock)

	_, outcome := reconciler.ensurePreparation(t.Context(), restore)

	assert.Equal(t, retryAfter(requeueAfterTest), outcome)
	assertPreparedCondition(t, testClient, metav1.ConditionUnknown, conditions.ReasonPending)
}

// The components are scaled down before their resources are deleted: a pvc in use cannot be deleted, and a
// running component could recreate a deleted resource, which the restore would then skip.
func TestPreparationScalesDownTheComponentsAfterTheDogusAndBeforeDeletingTheirResources(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	var stageOrder []string
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparing, actionPrepareRestore, "Preparation in progress - scale down and cleanup").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonCleanupCompleted, actionPrepareRestore, "Cleanup and scale-down before restore completed").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparationCompleted, actionPrepareRestore, "Preparation completed").Once()
	cleanupMock := newMockCleanupManager(t)
	cleanupMock.EXPECT().CleanupDogus(t.Context(), unitRestoreState(), restore.Spec).Run(func(context.Context, state.RestoreState, k8sv1.RestoreSpec) {
		stageOrder = append(stageOrder, "cleanup-dogus")
	}).Return(true, nil).Once()
	cleanupMock.EXPECT().CleanupComponents(t.Context(), unitRestoreState(), restore.Spec).Run(func(context.Context, state.RestoreState, k8sv1.RestoreSpec) {
		stageOrder = append(stageOrder, "cleanup-components")
	}).Return(true, nil).Once()
	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().ScaleDown(t.Context(), []string{"redmine"}, []string(nil)).Run(func(context.Context, []string, []string) {
		stageOrder = append(stageOrder, "scale-down-dogus")
	}).Return(nil).Once()
	scaleMock.EXPECT().ScaleDown(t.Context(), []string(nil), []string{"k8s-auth-registration"}).Run(func(context.Context, []string, []string) {
		stageOrder = append(stageOrder, "scale-down-components")
	}).Return(nil).Once()
	reconciler, testClient := newPhasedPreparationReconciler(t, restore, recorderMock, cleanupMock, scaleMock)

	_, outcome := reconciler.ensurePreparation(t.Context(), restore)

	assert.Equal(t, retryAfter(requeueAfterTest), outcome)
	assert.Equal(t, []string{"cleanup-dogus", "scale-down-dogus", "scale-down-components", "cleanup-components"}, stageOrder)
	assertPreparedCondition(t, testClient, metav1.ConditionTrue, ReasonPreparationCompleted)
}

func TestAnUnfinishedComponentCleanupStaysPreparedUnknownAndRetries(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparing, actionPrepareRestore, "Preparation in progress - scale down and cleanup").Once()
	cleanupMock := newMockCleanupManager(t)
	cleanupMock.EXPECT().CleanupDogus(t.Context(), mock.Anything, mock.Anything).Return(true, nil).Once()
	cleanupMock.EXPECT().CleanupComponents(t.Context(), mock.Anything, mock.Anything).Return(false, nil).Once()
	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().ScaleDown(t.Context(), []string{"redmine"}, []string(nil)).Return(nil).Once()
	scaleMock.EXPECT().ScaleDown(t.Context(), []string(nil), []string{"k8s-auth-registration"}).Return(nil).Once()
	reconciler, testClient := newPhasedPreparationReconciler(t, restore, recorderMock, cleanupMock, scaleMock)

	_, outcome := reconciler.ensurePreparation(t.Context(), restore)

	assert.Equal(t, retryAfter(requeueAfterTest), outcome)
	assertPreparedCondition(t, testClient, metav1.ConditionUnknown, conditions.ReasonPending)
}

func TestAFailedComponentScaleDownReportsPreparedFalseWithoutCleaningUpTheComponents(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparing, actionPrepareRestore, "Preparation in progress - scale down and cleanup").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonPreparationFailed, actionPrepareRestore, "The preparation of the ecosystem failed -> retrying").Once()
	cleanupMock := newMockCleanupManager(t)
	cleanupMock.EXPECT().CleanupDogus(t.Context(), mock.Anything, mock.Anything).Return(true, nil).Once()
	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().ScaleDown(t.Context(), []string{"redmine"}, []string(nil)).Return(nil).Once()
	scaleMock.EXPECT().ScaleDown(t.Context(), []string(nil), []string{"k8s-auth-registration"}).Return(assert.AnError).Once()
	reconciler, testClient := newPhasedPreparationReconciler(t, restore, recorderMock, cleanupMock, scaleMock)

	_, outcome := reconciler.ensurePreparation(t.Context(), restore)

	require.ErrorIs(t, outcome.err, assert.AnError)
	assert.ErrorContains(t, outcome.err, "failed to scale down components before restore")
	assertPreparedCondition(t, testClient, metav1.ConditionFalse, ReasonPreparationFailed)
}

func TestAFailedComponentCleanupReportsPreparedFalseAndRetries(t *testing.T) {
	restore := withInitializedConditions(withMetadata(newParentRestore()))
	recorderMock := newMockEventRecorder(t)
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonPreparing, actionPrepareRestore, "Preparation in progress - scale down and cleanup").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonCleanupFailed, actionPrepareRestore, "Cleanup before restore failed").Once()
	recorderMock.EXPECT().Eventf(matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeWarning, ReasonPreparationFailed, actionPrepareRestore, "The preparation of the ecosystem failed -> retrying").Once()
	cleanupMock := newMockCleanupManager(t)
	cleanupMock.EXPECT().CleanupDogus(t.Context(), mock.Anything, mock.Anything).Return(true, nil).Once()
	cleanupMock.EXPECT().CleanupComponents(t.Context(), mock.Anything, mock.Anything).Return(false, assert.AnError).Once()
	scaleMock := newMockScaleManager(t)
	scaleMock.EXPECT().ScaleDown(t.Context(), []string{"redmine"}, []string(nil)).Return(nil).Once()
	scaleMock.EXPECT().ScaleDown(t.Context(), []string(nil), []string{"k8s-auth-registration"}).Return(nil).Once()
	reconciler, testClient := newPhasedPreparationReconciler(t, restore, recorderMock, cleanupMock, scaleMock)

	_, outcome := reconciler.ensurePreparation(t.Context(), restore)

	require.ErrorIs(t, outcome.err, assert.AnError)
	assert.ErrorContains(t, outcome.err, "failed to cleanup components before restore")
	assertPreparedCondition(t, testClient, metav1.ConditionFalse, ReasonPreparationFailed)
}
