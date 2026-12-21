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
	setSucceededCondition(backup, metav1.ConditionTrue)

	return backup
}

func setSucceededCondition(backup *backupv1.Backup, status metav1.ConditionStatus) {
	meta.SetStatusCondition(&backup.Status.Conditions, metav1.Condition{
		Type:   backupv1.ConditionSucceeded,
		Status: status,
		Reason: "Test",
	})
}

func TestReconcilerensureOrphanedBackupDeleted(t *testing.T) {
	t.Run("Delete the backup when its provider backup is gone", func(t *testing.T) {
		backup := backupWithStartedProviderBackup("ns", "backup")
		fakeClient := newFakeClientBuilder(t).WithObjects(backup).Build()
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero")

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
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero")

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
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero")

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
				reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero")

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
		setSucceededCondition(backup, metav1.ConditionFalse)
		require.True(t, backup.Status.StartTimestamp.IsZero())
		fakeClient := newFakeClientBuilder(t).WithObjects(backup).Build()
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero")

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
			Reason: reasonTimeWindowExpiredBackupInProgress,
		})
		fakeClient := newFakeClientBuilder(t).WithObjects(backup).Build()
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero")

		nextAction, err := reconciler.ensureOrphanedBackupDeleted(context.Background(), backup)

		assert.NoError(t, err)
		assert.Equal(t, Next, nextAction)
		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(backup), &backupv1.Backup{}),
			"a canceled backup is the failure history of its run and must survive the deletion of its provider backup")
	})

	t.Run("Keep a backup that is not terminated, its provider backups may not exist yet", func(t *testing.T) {
		backup := backupWithStartedProviderBackup("ns", "backup")
		setSucceededCondition(backup, metav1.ConditionUnknown)
		fakeClient := newFakeClientBuilder(t).WithObjects(backup).Build()
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero")

		nextAction, err := reconciler.ensureOrphanedBackupDeleted(context.Background(), backup)

		assert.NoError(t, err)
		assert.Equal(t, Next, nextAction)
		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(backup), &backupv1.Backup{}))
	})

	t.Run("Reconcile with backoff without deleting the backup when the provider backups cannot be read", func(t *testing.T) {
		backup := backupWithStartedProviderBackup("ns", "backup")
		counter := &callCounter{veleroBackupListCount: 1, veleroBackupListCallError: assert.AnError}
		fakeClient := newFakeClientBuilderWithCounter(t, counter).WithObjects(backup).Build()
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, newRealClock(), "default", "velero")

		nextAction, err := reconciler.ensureOrphanedBackupDeleted(context.Background(), backup)

		require.ErrorIs(t, err, assert.AnError)
		assert.Equal(t, Abort, nextAction)
		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(backup), &backupv1.Backup{}))
	})
}

func TestIsOrphanDeletionAllowed(t *testing.T) {
	canceled := func(backup *backupv1.Backup) {
		meta.SetStatusCondition(&backup.Status.Conditions, metav1.Condition{
			Type:   backupv1.ConditionCanceled,
			Status: metav1.ConditionTrue,
			Reason: reasonTimeWindowExpiredBackupInProgress,
		})
	}

	tests := []struct {
		name           string
		modify         func(backup *backupv1.Backup)
		expectAllowed  bool
		expectedReason string
	}{
		{
			name:          "succeeded backup",
			modify:        func(*backupv1.Backup) {},
			expectAllowed: true,
		},
		{
			name:          "failed backup",
			modify:        func(backup *backupv1.Backup) { setSucceededCondition(backup, metav1.ConditionFalse) },
			expectAllowed: true,
		},
		{
			name: "backup that is already being deleted",
			modify: func(backup *backupv1.Backup) {
				now := metav1.Now()
				backup.DeletionTimestamp = &now
			},
			expectedReason: "the backup is already being deleted",
		},
		{
			name:           "running backup",
			modify:         func(backup *backupv1.Backup) { setSucceededCondition(backup, metav1.ConditionUnknown) },
			expectedReason: "the backup is not terminated",
		},
		{
			name: "backup without succeeded condition",
			modify: func(backup *backupv1.Backup) {
				meta.RemoveStatusCondition(&backup.Status.Conditions, backupv1.ConditionSucceeded)
			},
			expectedReason: "the backup is not terminated",
		},
		{
			name:           "backup that never started",
			modify:         func(backup *backupv1.Backup) { backup.Status.StartTimestamp = metav1.Time{} },
			expectedReason: "the backup never started",
		},
		{
			name:           "canceled backup",
			modify:         canceled,
			expectedReason: "the backup was canceled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backup := backupWithStartedProviderBackup("ns", "backup")
			tt.modify(backup)

			allowed, reason := isOrphanDeletionAllowed(backup)

			assert.Equal(t, tt.expectAllowed, allowed)
			assert.Equal(t, tt.expectedReason, reason)
		})
	}
}

func TestHasProviderBackup(t *testing.T) {
	backup := newBackupForTest("ns", "backup")

	tests := []struct {
		name            string
		providerBackups []velerov1.Backup
		expected        bool
	}{
		{name: "no provider backups", expected: false},
		{
			name:            "legacy provider backup",
			providerBackups: []velerov1.Backup{*newVeleroBackupForReconcilerTest("ns", "backup", velerov1.BackupPhaseCompleted)},
			expected:        true,
		},
		{
			name:            "own unit backup",
			providerBackups: []velerov1.Backup{*newUnitVeleroBackupForReconcilerTest("ns", "backup-dogux", "backup", velerov1.BackupPhaseCompleted)},
			expected:        true,
		},
		{
			name: "only provider backups of other backups",
			providerBackups: []velerov1.Backup{
				*newVeleroBackupForReconcilerTest("ns", "other-backup", velerov1.BackupPhaseCompleted),
				*newUnitVeleroBackupForReconcilerTest("ns", "other-backup-dogux", "other-backup", velerov1.BackupPhaseCompleted),
			},
			expected: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, hasProviderBackup(backup, tt.providerBackups))
		})
	}
}
