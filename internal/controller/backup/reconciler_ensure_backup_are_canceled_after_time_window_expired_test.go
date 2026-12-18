package backup

import (
	"testing"
	"time"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/cloudogu/k8s-backup-operator/internal/controller/backup/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestReconcilerEnsureBackupAreCanceledAfterTimeWindowExpired(t *testing.T) {
	t.Run("If the time window has not yet expired, set canceled to false and proceed to the next step", func(t *testing.T) {
		baseTime := time.Now()
		timeLimitInMinutes := 10
		backup := newBackupForTest("ns", "backup")
		backup.CreationTimestamp = metav1.NewTime(baseTime)
		counter := &callCounter{}
		fakeClient := newFakeClientBuilderWithCounter(t, counter).
			WithObjects(backup).
			WithStatusSubresource(backup).
			Build()
		clockMock := NewMockClock(t)
		clockMock.EXPECT().
			Now().
			Return(baseTime.Add(time.Duration(timeLimitInMinutes)*time.Minute - time.Millisecond))
		mockGetter := newMockRetryTimeLimitGetter(t)
		mockGetter.EXPECT().GetRetryLimit(t.Context()).Return(30*time.Minute, nil)
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, clockMock, "default", "velero", mockGetter)

		nextAction, err := reconciler.ensureBackupIsCanceledAfterTimeWindowExpired(t.Context(), backup)

		assert.NoError(t, err)
		assert.Equal(t, Next, nextAction)

		canceledCondition := meta.FindStatusCondition(backup.Status.Conditions, backupv1.ConditionCanceled)
		assert.NotNil(t, canceledCondition)
		assert.Equal(t, metav1.ConditionFalse, canceledCondition.Status)
		assert.Equal(t, reasonTimeWindowNotExpired, canceledCondition.Reason)

		assert.Equal(t, 1, counter.subResourcePatchCount)
	})

	t.Run("If the time window has expired and the backup has not started, set canceled to true and requeue for the finalization", func(t *testing.T) {
		baseTime := time.Now()
		backup := newBackupForTest("ns", "backup")
		backup.CreationTimestamp = metav1.NewTime(baseTime)
		counter := &callCounter{}
		fakeClient := newFakeClientBuilderWithCounter(t, counter).
			WithObjects(backup).
			WithStatusSubresource(backup).
			Build()
		clockMock := NewMockClock(t)
		clockMock.EXPECT().
			Now().
			Return(baseTime.Add(10*time.Minute + time.Millisecond))
		mockGetter := newMockRetryTimeLimitGetter(t)
		mockGetter.EXPECT().GetRetryLimit(t.Context()).Return(10*time.Minute, nil)
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, clockMock, "default", "velero", mockGetter)
		stateMock := newMockBackupStateCollector(t)
		stateMock.EXPECT().Collect(t.Context(), backup).Return(state.BackupState{}, nil)
		reconciler.stateCollector = stateMock

		require.True(t, backup.Status.StartTimestamp.IsZero())

		nextAction, err := reconciler.ensureBackupIsCanceledAfterTimeWindowExpired(t.Context(), backup)

		assert.NoError(t, err)
		assert.Equal(t, Retry, nextAction)

		canceledCondition := meta.FindStatusCondition(backup.Status.Conditions, backupv1.ConditionCanceled)
		assert.NotNil(t, canceledCondition)
		assert.Equal(t, metav1.ConditionTrue, canceledCondition.Status)
		assert.Equal(t, reasonTimeWindowExpired, canceledCondition.Reason)

		assert.Equal(t, 1, counter.subResourcePatchCount)
	})

	t.Run("If the time window has expired and the velero backup is still running, set canceled to true and requeue for the finalization", func(t *testing.T) {
		backup := newBackupForTest("ns", "backup")
		baseTime := time.Now()
		backup.CreationTimestamp = metav1.NewTime(baseTime)
		backup.Status.StartTimestamp = metav1.NewTime(baseTime.Add(2 * time.Minute))
		veleroBackup := newVeleroBackupForReconcilerTest("ns", "backup", velerov1.BackupPhaseInProgress)
		veleroBackup.Labels[backupv1.BackupLabelKey] = "backup"
		veleroBackup.Labels[backupv1.BackupTypeLabelKey] = "dogu"
		counter := &callCounter{}
		fakeClient := newFakeClientBuilderWithCounter(t, counter).
			WithObjects(backup, veleroBackup).
			WithStatusSubresource(backup).
			Build()
		clockMock := NewMockClock(t)
		clockMock.EXPECT().
			Now().
			Return(baseTime.Add(10*time.Minute + 5*time.Minute))
		mockGetter := newMockRetryTimeLimitGetter(t)
		mockGetter.EXPECT().GetRetryLimit(t.Context()).Return(10*time.Minute, nil)
		reconciler := NewReconciler(fakeClient, newTestEventRecorder(), nil, clockMock, "default", "velero", mockGetter)
		stateMock := newMockBackupStateCollector(t)
		stateMock.EXPECT().Collect(t.Context(), backup).Return(state.BackupState{}, nil)
		reconciler.stateCollector = stateMock

		nextAction, err := reconciler.ensureBackupIsCanceledAfterTimeWindowExpired(t.Context(), backup)

		assert.NoError(t, err)
		assert.Equal(t, Retry, nextAction)

		canceledCondition := meta.FindStatusCondition(backup.Status.Conditions, backupv1.ConditionCanceled)
		assert.NotNil(t, canceledCondition)
		assert.Equal(t, metav1.ConditionTrue, canceledCondition.Status)
		assert.Equal(t, reasonTimeWindowExpired, canceledCondition.Reason)

		assert.Equal(t, 1, counter.veleroBackupListCount)
		assert.Equal(t, 1, counter.subResourcePatchCount)
	})
}
