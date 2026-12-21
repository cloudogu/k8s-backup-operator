package backup

import (
	"context"
	"strings"
	"testing"
	"time"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func backupWithStartedProviderBackup(namespace string, name string) *backupv1.Backup {
	backup := newBackupForTest(namespace, name)
	backup.Status.StartTimestamp = metav1.NewTime(time.Now())

	return backup
}

func TestReconcilerensureOrphanedBackupDeleted(t *testing.T) {
	t.Run("Delete the backup when its provider backup is gone", func(t *testing.T) {
		backup := backupWithStartedProviderBackup("ns", "backup")
		fakeClient := newFakeClientBuilder(t).WithObjects(backup).Build()
		mockGetter := newMockRetryTimeLimitGetter(t)
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero", mockGetter)

		nextAction, err := reconciler.ensureOrphanedBackupDeleted(context.Background(), backup)

		assert.NoError(t, err)
		assert.Equal(t, Retry, nextAction, "the deletion has to be finalized even if its update event is lost")

		err = fakeClient.Get(context.Background(), client.ObjectKeyFromObject(backup), &backupv1.Backup{})
		assert.True(t, apierrors.IsNotFound(err), "the backup of a missing provider backup must be deleted")
	})

	t.Run("Keep the backup when its legacy provider backup still exists", func(t *testing.T) {
		backup := backupWithStartedProviderBackup("ns", "backup")
		veleroBackup := newVeleroBackupForReconcilerTest("ns", "backup", velerov1.BackupPhaseCompleted)
		fakeClient := newFakeClientBuilder(t).WithObjects(backup, veleroBackup).Build()
		mockGetter := newMockRetryTimeLimitGetter(t)
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero", mockGetter)

		nextAction, err := reconciler.ensureOrphanedBackupDeleted(context.Background(), backup)

		assert.NoError(t, err)
		assert.Equal(t, Next, nextAction)
		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(backup), &backupv1.Backup{}))
	})

	t.Run("Keep the backup when at least one provider unit backup still exists", func(t *testing.T) {
		backupName := strings.Repeat("a", 64)
		backup := backupWithStartedProviderBackup("ns", backupName)
		veleroBackup := newUnitVeleroBackupForReconcilerTest("ns", "backup-dogux", backupName, velerov1.BackupPhaseCompleted)
		fakeClient := newFakeClientBuilder(t).WithObjects(backup, veleroBackup).Build()
		mockGetter := newMockRetryTimeLimitGetter(t)
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero", mockGetter)

		nextAction, err := reconciler.ensureOrphanedBackupDeleted(context.Background(), backup)

		assert.NoError(t, err)
		assert.Equal(t, Next, nextAction)
		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(backup), &backupv1.Backup{}))
	})

	t.Run("Delete the backup when only provider backups that do not belong to it exist", func(t *testing.T) {
		tests := []struct {
			name         string
			veleroBackup *velerov1.Backup
		}{
			{
				name:         "unit backup of another backup",
				veleroBackup: newUnitVeleroBackupForReconcilerTest("ns", "other-backup-dogux", "other-backup", velerov1.BackupPhaseCompleted),
			},
			{
				name:         "own unit backup in another namespace",
				veleroBackup: newUnitVeleroBackupForReconcilerTest("other-ns", "backup-dogux", "backup", velerov1.BackupPhaseCompleted),
			},
			{
				name:         "provider backup with the same name but the unit label of another backup",
				veleroBackup: newUnitVeleroBackupForReconcilerTest("ns", "backup", "other-backup", velerov1.BackupPhaseCompleted),
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				backup := backupWithStartedProviderBackup("ns", "backup")
				fakeClient := newFakeClientBuilder(t).WithObjects(backup, tt.veleroBackup).Build()
				mockGetter := newMockRetryTimeLimitGetter(t)
				reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero", mockGetter)

				nextAction, err := reconciler.ensureOrphanedBackupDeleted(context.Background(), backup)

				assert.NoError(t, err)
				assert.Equal(t, Retry, nextAction)

				err = fakeClient.Get(context.Background(), client.ObjectKeyFromObject(backup), &backupv1.Backup{})
				assert.True(t, apierrors.IsNotFound(err), "a provider backup of another backup must not keep the backup")
			})
		}
	})

	t.Run("Keep a backup that never started, it mirrors no provider backup", func(t *testing.T) {
		backup := newBackupForTest("ns", "backup")
		require.True(t, backup.Status.StartTimestamp.IsZero())
		fakeClient := newFakeClientBuilder(t).WithObjects(backup).Build()
		mockGetter := newMockRetryTimeLimitGetter(t)
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero", mockGetter)

		nextAction, err := reconciler.ensureOrphanedBackupDeleted(context.Background(), backup)

		assert.NoError(t, err)
		assert.Equal(t, Next, nextAction)
		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(backup), &backupv1.Backup{}),
			"a canceled backup that never reached the provider must survive")
	})

	t.Run("Keep a canceled backup whose provider backup was deleted on purpose", func(t *testing.T) {
		backup := backupWithStartedProviderBackup("ns", "backup")
		meta.SetStatusCondition(&backup.Status.Conditions, metav1.Condition{
			Type:   backupv1.ConditionCanceled,
			Status: metav1.ConditionTrue,
			Reason: reasonTimeWindowExpired,
		})
		fakeClient := newFakeClientBuilder(t).WithObjects(backup).Build()
		mockGetter := newMockRetryTimeLimitGetter(t)
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero", mockGetter)

		nextAction, err := reconciler.ensureOrphanedBackupDeleted(context.Background(), backup)

		assert.NoError(t, err)
		assert.Equal(t, Next, nextAction)
		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(backup), &backupv1.Backup{}),
			"a canceled backup is the failure history of its run and must survive the deletion of its provider backup")
	})

	t.Run("Reconcile with backoff without deleting the backup when the provider backups cannot be read", func(t *testing.T) {
		backup := backupWithStartedProviderBackup("ns", "backup")
		counter := &callCounter{veleroBackupListCount: 1, veleroBackupListCallError: assert.AnError}
		fakeClient := newFakeClientBuilderWithCounter(t, counter).WithObjects(backup).Build()
		mockGetter := newMockRetryTimeLimitGetter(t)
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero", mockGetter)

		nextAction, err := reconciler.ensureOrphanedBackupDeleted(context.Background(), backup)

		require.ErrorIs(t, err, assert.AnError)
		assert.Equal(t, Abort, nextAction)
		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(backup), &backupv1.Backup{}))
	})
}
