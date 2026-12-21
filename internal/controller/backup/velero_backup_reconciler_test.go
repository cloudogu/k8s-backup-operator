package backup

import (
	"context"
	"errors"
	"testing"
	"time"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestVeleroBackupReconcilerDeleteBackupIfExists(t *testing.T) {
	key := types.NamespacedName{Namespace: "ns", Name: "backup"}

	t.Run("Delete the backup of a deleted velero backup", func(t *testing.T) {
		backup := newBackupForTest("ns", "backup")
		fakeClient := newFakeClientBuilder(t).WithObjects(backup).Build()
		reconciler := NewVeleroBackupReconciler(fakeClient)

		require.NoError(t, reconciler.deleteBackupIfExists(context.Background(), key))

		err := fakeClient.Get(context.Background(), key, &backupv1.Backup{})
		assert.True(t, apierrors.IsNotFound(err), "a backup whose velero backup is gone cannot be restored")
		require.NoError(t, fakeClient.Get(context.Background(), key, &velerov1.DeleteBackupRequest{}),
			"the deletion has to reach the backup storage location as well")
	})

	t.Run("Keep a canceled backup whose provider backup the operator deleted itself", func(t *testing.T) {
		backup := canceledBackupForReconcilerTest("ns", "backup")
		fakeClient := newFakeClientBuilder(t).WithObjects(backup).Build()
		reconciler := NewVeleroBackupReconciler(fakeClient)

		require.NoError(t, reconciler.deleteBackupIfExists(context.Background(), key))

		require.NoError(t, fakeClient.Get(context.Background(), key, &backupv1.Backup{}),
			"a canceled backup is the failure history of its run and must survive")
		require.NoError(t, fakeClient.Get(context.Background(), key, &velerov1.DeleteBackupRequest{}),
			"the abandoned provider backup must still be removed from the backup storage location")
	})

	t.Run("Do nothing when there is no backup for the velero backup", func(t *testing.T) {
		fakeClient := newFakeClientBuilder(t).Build()
		reconciler := NewVeleroBackupReconciler(fakeClient)

		require.NoError(t, reconciler.deleteBackupIfExists(context.Background(), key))

		err := fakeClient.Get(context.Background(), key, &velerov1.DeleteBackupRequest{})
		assert.True(t, apierrors.IsNotFound(err))
	})

	t.Run("Report an error when the backup cannot be read", func(t *testing.T) {
		counter := &callCounter{getCallError: assert.AnError}
		fakeClient := newFakeClientBuilderWithCounter(t, counter).Build()
		reconciler := NewVeleroBackupReconciler(fakeClient)

		assert.Error(t, reconciler.deleteBackupIfExists(context.Background(), key))
	})
}

func newVeleroBackupReconcilerForSyncTest(t *testing.T, counter *callCounter, objects ...client.Object) (*defaultVeleroBackupReconciler, client.Client) {
	t.Helper()
	fakeClient := newFakeClientBuilderWithCounter(t, counter).
		WithObjects(objects...).
		WithStatusSubresource(&backupv1.Backup{}).
		Build()
	return NewVeleroBackupReconciler(fakeClient), fakeClient
}

func getSyncedBackup(t *testing.T, k8sClient client.Client) *backupv1.Backup {
	t.Helper()
	backup := &backupv1.Backup{}
	require.NoError(t, k8sClient.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "backup"}, backup))
	return backup
}

func TestVeleroBackupReconcilerEnsureBackupSynced(t *testing.T) {
	t.Run("create the missing backup and synchronize the completed status and timestamps", func(t *testing.T) {
		start := metav1.NewTime(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
		completion := metav1.NewTime(start.Add(10 * time.Minute))
		veleroBackup := newVeleroBackupForReconcilerTest("ns", "backup", velerov1.BackupPhaseCompleted)
		veleroBackup.Status.StartTimestamp = &start
		veleroBackup.Status.CompletionTimestamp = &completion
		reconciler, fakeClient := newVeleroBackupReconcilerForSyncTest(t, &callCounter{}, veleroBackup)

		require.NoError(t, reconciler.ensureBackupSynced(context.Background(), veleroBackup))

		backup := getSyncedBackup(t, fakeClient)
		assert.True(t, backup.Spec.SyncedFromProvider)
		assert.Equal(t, backupv1.BackupStatusCompleted, backup.Status.Status) //nolint:staticcheck // legacy backup status compatibility
		assert.True(t, backup.Status.StartTimestamp.Equal(&start))
		assert.True(t, backup.Status.CompletionTimestamp.Equal(&completion))
		assertCondition(t, backup, backupv1.ConditionPrepared, metav1.ConditionTrue, reasonVeleroStatusSynced)
		assertCondition(t, backup, backupv1.ConditionSucceeded, metav1.ConditionTrue, reasonVeleroStatusSynced)
		assertCondition(t, backup, backupv1.ConditionProviderSucceeded, metav1.ConditionTrue, reasonVeleroStatusSynced)
	})

	t.Run("update the status of an existing synchronized backup", func(t *testing.T) {
		backup := newBackupForTest("ns", "backup")
		backup.Spec.SyncedFromProvider = true
		veleroBackup := newVeleroBackupForReconcilerTest("ns", "backup", velerov1.BackupPhaseCompleted)
		reconciler, fakeClient := newVeleroBackupReconcilerForSyncTest(t, &callCounter{}, backup, veleroBackup)

		require.NoError(t, reconciler.ensureBackupSynced(context.Background(), veleroBackup))

		assertCondition(t, getSyncedBackup(t, fakeClient), backupv1.ConditionSucceeded, metav1.ConditionTrue, reasonVeleroStatusSynced)
	})

	t.Run("synchronize a running velero backup as running", func(t *testing.T) {
		for _, phase := range []velerov1.BackupPhase{velerov1.BackupPhaseInProgress, velerov1.BackupPhase("Unexpected")} {
			t.Run(string(phase), func(t *testing.T) {
				veleroBackup := newVeleroBackupForReconcilerTest("ns", "backup", phase)
				reconciler, fakeClient := newVeleroBackupReconcilerForSyncTest(t, &callCounter{}, veleroBackup)

				require.NoError(t, reconciler.ensureBackupSynced(context.Background(), veleroBackup))

				backup := getSyncedBackup(t, fakeClient)
				assert.Equal(t, backupv1.BackupStatusInProgress, backup.Status.Status) //nolint:staticcheck // legacy backup status compatibility
				assertCondition(t, backup, backupv1.ConditionSucceeded, metav1.ConditionUnknown, reasonVeleroBackupRunning)
				assertCondition(t, backup, backupv1.ConditionProviderSucceeded, metav1.ConditionUnknown, reasonVeleroBackupRunning)
			})
		}
	})

	for _, phase := range veleroBackupFailedPhases {
		t.Run("synchronize the failed phase "+string(phase), func(t *testing.T) {
			veleroBackup := newVeleroBackupForReconcilerTest("ns", "backup", phase)
			reconciler, fakeClient := newVeleroBackupReconcilerForSyncTest(t, &callCounter{}, veleroBackup)

			require.NoError(t, reconciler.ensureBackupSynced(context.Background(), veleroBackup))

			backup := getSyncedBackup(t, fakeClient)
			assert.Equal(t, backupv1.BackupStatusFailed, backup.Status.Status) //nolint:staticcheck // legacy backup status compatibility
			assertCondition(t, backup, backupv1.ConditionSucceeded, metav1.ConditionFalse, reasonVeleroBackupFailed)
			assertCondition(t, backup, backupv1.ConditionProviderSucceeded, metav1.ConditionFalse, reasonVeleroBackupFailed)
		})
	}

	t.Run("leave missing timestamps empty", func(t *testing.T) {
		veleroBackup := newVeleroBackupForReconcilerTest("ns", "backup", velerov1.BackupPhaseCompleted)
		reconciler, fakeClient := newVeleroBackupReconcilerForSyncTest(t, &callCounter{}, veleroBackup)

		require.NoError(t, reconciler.ensureBackupSynced(context.Background(), veleroBackup))

		backup := getSyncedBackup(t, fakeClient)
		assert.True(t, backup.Status.StartTimestamp.IsZero())
		assert.True(t, backup.Status.CompletionTimestamp.IsZero())
	})

	t.Run("do not patch an unchanged status", func(t *testing.T) {
		veleroBackup := newVeleroBackupForReconcilerTest("ns", "backup", velerov1.BackupPhaseCompleted)
		counter := &callCounter{}
		reconciler, _ := newVeleroBackupReconcilerForSyncTest(t, counter, veleroBackup)
		require.NoError(t, reconciler.ensureBackupSynced(context.Background(), veleroBackup))
		require.Equal(t, 1, counter.subResourcePatchCount)

		require.NoError(t, reconciler.ensureBackupSynced(context.Background(), veleroBackup))

		assert.Equal(t, 1, counter.subResourcePatchCount)
	})

	t.Run("do not touch the status of a locally created backup", func(t *testing.T) {
		backup := backupWithStartedProviderBackup("ns", "backup")
		veleroBackup := newVeleroBackupForReconcilerTest("ns", "backup", velerov1.BackupPhaseFailed)
		counter := &callCounter{}
		reconciler, fakeClient := newVeleroBackupReconcilerForSyncTest(t, counter, backup, veleroBackup)

		require.NoError(t, reconciler.ensureBackupSynced(context.Background(), veleroBackup))

		assert.Zero(t, counter.subResourcePatchCount)
		assert.Nil(t, meta.FindStatusCondition(getSyncedBackup(t, fakeClient).Status.Conditions, backupv1.ConditionPrepared))
	})

	t.Run("do not touch the status of a synchronized backup that is being deleted", func(t *testing.T) {
		backup := withDeletionTimestamp(newBackupForTest("ns", "backup"))
		backup.Spec.SyncedFromProvider = true
		veleroBackup := newVeleroBackupForReconcilerTest("ns", "backup", velerov1.BackupPhaseCompleted)
		counter := &callCounter{}
		reconciler, _ := newVeleroBackupReconcilerForSyncTest(t, counter, backup, veleroBackup)

		require.NoError(t, reconciler.ensureBackupSynced(context.Background(), veleroBackup))

		assert.Zero(t, counter.subResourcePatchCount)
	})

	t.Run("fail if the backup cannot be read", func(t *testing.T) {
		veleroBackup := newVeleroBackupForReconcilerTest("ns", "backup", velerov1.BackupPhaseCompleted)
		reconciler, _ := newVeleroBackupReconcilerForSyncTest(t, &callCounter{getCallError: assert.AnError}, veleroBackup)

		require.ErrorIs(t, reconciler.ensureBackupSynced(context.Background(), veleroBackup), assert.AnError)
	})

	t.Run("fail if the backup cannot be created", func(t *testing.T) {
		veleroBackup := newVeleroBackupForReconcilerTest("ns", "backup", velerov1.BackupPhaseCompleted)
		reconciler, _ := newVeleroBackupReconcilerForSyncTest(t, &callCounter{createCallError: assert.AnError}, veleroBackup)

		require.ErrorIs(t, reconciler.ensureBackupSynced(context.Background(), veleroBackup), assert.AnError)
	})

	t.Run("fail if the status cannot be patched", func(t *testing.T) {
		veleroBackup := newVeleroBackupForReconcilerTest("ns", "backup", velerov1.BackupPhaseCompleted)
		counter := &callCounter{subResourcePatchCallError: errors.New("patch failed")}
		reconciler, _ := newVeleroBackupReconcilerForSyncTest(t, counter, veleroBackup)

		require.ErrorContains(t, reconciler.ensureBackupSynced(context.Background(), veleroBackup), "patch backup status synchronized from Velero")
	})
}

func assertCondition(t *testing.T, backup *backupv1.Backup, conditionType string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	condition := meta.FindStatusCondition(backup.Status.Conditions, conditionType)
	require.NotNil(t, condition)
	assert.Equal(t, status, condition.Status)
	assert.Equal(t, reason, condition.Reason)
}
