package restore

import (
	"testing"

	k8sv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/cloudogu/k8s-backup-operator/internal/controller/restore/state"
)

// restoreOfOlderOperator returns a terminal Restore of an older operator that wrote no coverages.
func restoreOfOlderOperator() *k8sv1.Restore {
	restore := newParentRestore()
	restore.Status = k8sv1.RestoreStatus{
		Status: k8sv1.RestoreStatusCompleted,
		Conditions: []metav1.Condition{{
			Type:               k8sv1.ConditionSucceeded,
			Status:             metav1.ConditionTrue,
			LastTransitionTime: metav1.Now(),
		}},
	}
	return restore
}

func storedRestoreStatus(t *testing.T, testClient client.Client) k8sv1.RestoreStatus {
	t.Helper()
	stored := &k8sv1.Restore{}
	require.NoError(t, testClient.Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: testRestore}, stored))
	return stored.Status
}

func TestEnsureLegacyRestoreStatus(t *testing.T) {
	t.Run("writes the coverages and the blueprint ID of the legacy backup", func(t *testing.T) {
		restore := restoreOfOlderOperator()
		backup := usableSourceBackup()
		backup.Annotations = map[string]string{k8sv1.BlueprintIDAnnotationKey: "blueprint-1"}
		testClient := newTestClient(t, interceptor.Funcs{}, restore, backup)
		reconciler := &restoreReconciler{k8sClient: testClient, stateCollector: state.NewCollector(testClient)}

		actual, outcome := reconciler.ensureLegacyRestoreStatus(t.Context(), restore)

		assert.Equal(t, next(), outcome)
		status := storedRestoreStatus(t, testClient)
		assert.Equal(t, k8sv1.CoverageFull, status.RestoreCoverage)
		assert.Equal(t, k8sv1.CoverageFull, status.BackupCoverage)
		assert.Equal(t, "blueprint-1", status.BlueprintID)
		assert.Equal(t, k8sv1.RestoreStatusCompleted, status.Status, "the deprecated status is kept")
		assert.Equal(t, status, actual.Status)
	})

	t.Run("writes the coverages without a blueprint ID if the backup no longer exists", func(t *testing.T) {
		restore := restoreOfOlderOperator()
		testClient := newTestClient(t, interceptor.Funcs{}, restore)
		reconciler := &restoreReconciler{k8sClient: testClient, stateCollector: state.NewCollector(testClient)}

		_, outcome := reconciler.ensureLegacyRestoreStatus(t.Context(), restore)

		assert.Equal(t, next(), outcome)
		status := storedRestoreStatus(t, testClient)
		assert.Equal(t, k8sv1.CoverageFull, status.RestoreCoverage)
		assert.Equal(t, k8sv1.CoverageFull, status.BackupCoverage)
		assert.Empty(t, status.BlueprintID)
	})

	t.Run("writes the coverages of a restore that an operator with workflow conditions completed", func(t *testing.T) {
		restore := newParentRestore()
		restore.Status = k8sv1.RestoreStatus{Conditions: []metav1.Condition{
			{Type: k8sv1.ConditionSucceeded, Status: metav1.ConditionTrue, Reason: ReasonRestoreCompleted, LastTransitionTime: metav1.Now()},
			{Type: k8sv1.ConditionPrepared, Status: metav1.ConditionTrue, Reason: ReasonPreparationCompleted, LastTransitionTime: metav1.Now()},
		}}
		testClient := newTestClient(t, interceptor.Funcs{}, restore, usableSourceBackup())
		reconciler := &restoreReconciler{k8sClient: testClient, stateCollector: state.NewCollector(testClient)}

		_, outcome := reconciler.ensureLegacyRestoreStatus(t.Context(), restore)

		assert.Equal(t, next(), outcome)
		status := storedRestoreStatus(t, testClient)
		assert.Equal(t, k8sv1.CoverageFull, status.RestoreCoverage)
		assert.Equal(t, k8sv1.CoverageFull, status.BackupCoverage)
	})

	t.Run("writes the coverages if only one coverage was written", func(t *testing.T) {
		restore := restoreOfOlderOperator()
		restore.Status.RestoreCoverage = k8sv1.CoverageFull
		testClient := newTestClient(t, interceptor.Funcs{}, restore)
		reconciler := &restoreReconciler{k8sClient: testClient, stateCollector: state.NewCollector(testClient)}

		_, outcome := reconciler.ensureLegacyRestoreStatus(t.Context(), restore)

		assert.Equal(t, next(), outcome)
		assert.Equal(t, k8sv1.CoverageFull, storedRestoreStatus(t, testClient).BackupCoverage)
	})

	for _, prepared := range []metav1.ConditionStatus{metav1.ConditionFalse, metav1.ConditionUnknown} {
		t.Run("skips a restore that failed before its preparation completed with prepared "+string(prepared), func(t *testing.T) {
			restore := newParentRestore()
			restore.Status.Conditions = []metav1.Condition{
				{Type: k8sv1.ConditionSucceeded, Status: metav1.ConditionFalse, Reason: ReasonSourceBackupNotFound},
				{Type: k8sv1.ConditionPrepared, Status: prepared, Reason: ReasonSourceBackupNotFound},
			}
			// the mock fails the test if the backup is collected
			reconciler := &restoreReconciler{stateCollector: newMockStateCollector(t)}

			actual, outcome := reconciler.ensureLegacyRestoreStatus(t.Context(), restore)

			assert.Equal(t, next(), outcome)
			assert.Same(t, restore, actual)
		})
	}

	t.Run("does not write the metadata of unit backups that now carry the backup name", func(t *testing.T) {
		restore := restoreOfOlderOperator()
		writes := &clientWrites{}
		testClient := newTestClient(t, writes.interceptor(), restore)
		collector := newMockStateCollector(t)
		collector.EXPECT().Collect(mock.Anything, restore).
			Return(state.RestoreState{Kind: state.KindUnits, Coverage: k8sv1.CoveragePartial, BlueprintID: "blueprint-2"}, nil)
		reconciler := &restoreReconciler{k8sClient: testClient, stateCollector: collector}

		actual, outcome := reconciler.ensureLegacyRestoreStatus(t.Context(), restore)

		assert.Equal(t, next(), outcome)
		assert.Same(t, restore, actual)
		assert.Equal(t, 0, writes.total())
	})

	t.Run("skips a restore whose coverages were written by this workflow", func(t *testing.T) {
		restore := newParentRestore()
		restore.Status.Conditions = []metav1.Condition{{
			Type: k8sv1.ConditionSucceeded, Status: metav1.ConditionFalse, Reason: ReasonProviderRestoreFailed,
		}}
		restore.Status.RestoreCoverage = k8sv1.CoverageFull
		restore.Status.BackupCoverage = k8sv1.CoverageFull
		// the mock fails the test if the backup is collected
		reconciler := &restoreReconciler{stateCollector: newMockStateCollector(t)}

		actual, outcome := reconciler.ensureLegacyRestoreStatus(t.Context(), restore)

		assert.Equal(t, next(), outcome)
		assert.Same(t, restore, actual)
	})

	t.Run("skips a legacy restore whose status was already written", func(t *testing.T) {
		restore := restoreOfOlderOperator()
		restore.Status.RestoreCoverage = k8sv1.CoverageFull
		restore.Status.BackupCoverage = k8sv1.CoverageFull
		// the mock fails the test if the backup is collected
		reconciler := &restoreReconciler{stateCollector: newMockStateCollector(t)}

		actual, outcome := reconciler.ensureLegacyRestoreStatus(t.Context(), restore)

		assert.Equal(t, next(), outcome)
		assert.Same(t, restore, actual)
	})

	t.Run("retries if the backup cannot be collected", func(t *testing.T) {
		restore := restoreOfOlderOperator()
		collector := newMockStateCollector(t)
		collector.EXPECT().Collect(mock.Anything, restore).Return(state.RestoreState{}, assert.AnError)
		reconciler := &restoreReconciler{stateCollector: collector}

		_, outcome := reconciler.ensureLegacyRestoreStatus(t.Context(), restore)

		require.Error(t, outcome.err)
		assert.ErrorIs(t, outcome.err, assert.AnError)
		assert.ErrorContains(t, outcome.err, "failed to collect the restore state of legacy restore")
	})

	t.Run("retries if the status cannot be written", func(t *testing.T) {
		restore := restoreOfOlderOperator()
		testClient := newTestClient(t, failingStatusUpdate(assert.AnError), restore, sourceBackup(velerov1.BackupPhaseCompleted))
		reconciler := &restoreReconciler{k8sClient: testClient, stateCollector: state.NewCollector(testClient)}

		_, outcome := reconciler.ensureLegacyRestoreStatus(t.Context(), restore)

		require.Error(t, outcome.err)
		assert.ErrorIs(t, outcome.err, assert.AnError)
		assert.ErrorContains(t, outcome.err, "failed to write the status of legacy restore")
	})
}
