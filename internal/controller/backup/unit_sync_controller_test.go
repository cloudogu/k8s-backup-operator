package backup

import (
	"context"
	"slices"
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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var unitSyncTestStart = time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

// newSyncUnits creates the provider backups of all units of the test state, as they are written by a backup run.
// Every unit is completed; it starts at the given minute after unitSyncTestStart and takes one minute.
func newSyncUnits(t *testing.T, backupName string) map[string]*velerov1.Backup {
	t.Helper()
	units, err := desiredUnitBackups(newBackupForTest("ns", backupName), newBackupStateForTest(backupName), "default")
	require.NoError(t, err)

	byName := make(map[string]*velerov1.Backup, len(units))
	for i, unit := range units {
		start := metav1.NewTime(unitSyncTestStart.Add(time.Duration(i) * time.Minute))
		completion := metav1.NewTime(start.Add(time.Minute))
		unit.Status = velerov1.BackupStatus{
			Phase:               velerov1.BackupPhaseCompleted,
			StartTimestamp:      &start,
			CompletionTimestamp: &completion,
		}
		byName[unit.Name] = unit
	}
	require.Len(t, byName, 4)
	return byName
}

func unitObjects(units map[string]*velerov1.Backup, without ...string) []client.Object {
	objects := make([]client.Object, 0, len(units))
	for name, unit := range units {
		if !slices.Contains(without, name) {
			objects = append(objects, unit)
		}
	}
	return objects
}

func newUnitSyncControllerForTest(t *testing.T, counter *callCounter, objects ...client.Object) (*UnitSyncController, client.Client) {
	t.Helper()
	fakeClient := newFakeClientBuilderWithCounter(t, counter).
		WithObjects(objects...).
		WithStatusSubresource(&backupv1.Backup{}).
		Build()
	return NewUnitSyncController(fakeClient), fakeClient
}

func newSyncedBackupForTest(name string) *backupv1.Backup {
	backup := newBackupForTest("ns", name)
	backup.Spec.SyncedFromProvider = true
	return backup
}

func reconcileUnitSync(t *testing.T, controller *UnitSyncController, backupName string) {
	t.Helper()
	result, err := controller.Reconcile(context.Background(), newReconcilerRequest("ns", backupName))
	require.NoError(t, err)
	assert.Zero(t, result, "every change of a unit triggers an event, so no requeue is needed")
}

func getBackup(t *testing.T, k8sClient client.Client, name string) *backupv1.Backup {
	t.Helper()
	backup := &backupv1.Backup{}
	require.NoError(t, k8sClient.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: name}, backup))
	return backup
}

func assertSucceeded(t *testing.T, backup *backupv1.Backup, expected metav1.ConditionStatus) {
	t.Helper()
	for _, conditionType := range []string{backupv1.ConditionSucceeded, backupv1.ConditionProviderSucceeded} {
		condition := meta.FindStatusCondition(backup.Status.Conditions, conditionType)
		require.NotNil(t, condition, conditionType)
		assert.Equal(t, expected, condition.Status, conditionType)
	}
	assert.True(t, meta.IsStatusConditionTrue(backup.Status.Conditions, backupv1.ConditionPrepared))
}

func TestUnitSyncControllerReconcile(t *testing.T) {
	t.Run("create a missing backup with the status of its units", func(t *testing.T) {
		units := newSyncUnits(t, "backup")
		controller, fakeClient := newUnitSyncControllerForTest(t, &callCounter{}, unitObjects(units)...)

		reconcileUnitSync(t, controller, "backup")

		backup := getBackup(t, fakeClient, "backup")
		assert.True(t, backup.Spec.SyncedFromProvider)
		assert.Equal(t, backupv1.ProviderVelero, string(backup.Spec.Provider))
		assert.Contains(t, backup.Finalizers, backupv1.BackupFinalizer)
		assert.Equal(t, defaultLabels, backup.Labels)

		assertSucceeded(t, backup, metav1.ConditionTrue)
		assert.Equal(t, backupv1.BackupCoverageFull, backup.Status.BackupCoverage)
		assert.True(t, unitSyncTestStart.Equal(backup.Status.StartTimestamp.Time), "the backup starts with its first unit")
		assert.True(t, unitSyncTestStart.Add(4*time.Minute).Equal(backup.Status.CompletionTimestamp.Time), "the backup completes with its last unit")

		require.NotNil(t, backup.Status.GlobalConfig)
		assert.Equal(t, backupv1.UnitStateSucceeded, backup.Status.GlobalConfig.State)
		assert.Equal(t, "ces.example.com", backup.Status.GlobalConfig.FQDN)
		require.NotNil(t, backup.Status.V2Dogus)
		assert.Equal(t, backupv1.UnitStateSucceeded, backup.Status.V2Dogus.State)
		require.NotNil(t, backup.Status.Components)
		assert.Equal(t, backupv1.UnitStateSucceeded, backup.Status.Components.State)
		require.Len(t, backup.Status.Dogus, 1)
		assert.Equal(t, "ldap", backup.Status.Dogus[0].Name)
		assert.Equal(t, "2.6.8-1", backup.Status.Dogus[0].Version)
		assert.Equal(t, backupv1.UnitStateSucceeded, backup.Status.Dogus[0].State)
	})

	t.Run("mark a missing unit as missing and fail the backup", func(t *testing.T) {
		units := newSyncUnits(t, "backup")
		missingUnit := unitNameOfType(t, units, backupv1.UnitTypeGlobalConfig)
		controller, fakeClient := newUnitSyncControllerForTest(t, &callCounter{}, unitObjects(units, missingUnit)...)

		reconcileUnitSync(t, controller, "backup")

		backup := getBackup(t, fakeClient, "backup")
		assertSucceeded(t, backup, metav1.ConditionFalse)
		require.NotNil(t, backup.Status.GlobalConfig)
		assert.Equal(t, backupv1.UnitStateMissing, backup.Status.GlobalConfig.State)
		assert.Empty(t, backup.Status.GlobalConfig.FQDN, "fqdn and domain are only written to the global config unit")
		assert.Equal(t, backupv1.UnitStateSucceeded, backup.Status.Dogus[0].State)
	})

	t.Run("fail the backup if a unit failed", func(t *testing.T) {
		units := newSyncUnits(t, "backup")
		units[unitNameOfType(t, units, backupv1.UnitTypeDogu)].Status.Phase = velerov1.BackupPhasePartiallyFailed
		controller, fakeClient := newUnitSyncControllerForTest(t, &callCounter{}, unitObjects(units)...)

		reconcileUnitSync(t, controller, "backup")

		backup := getBackup(t, fakeClient, "backup")
		assertSucceeded(t, backup, metav1.ConditionFalse)
		assert.Equal(t, backupv1.UnitStateFailed, backup.Status.Dogus[0].State)
	})

	t.Run("treat units which are not terminated as missing", func(t *testing.T) {
		for _, phase := range []velerov1.BackupPhase{velerov1.BackupPhaseInProgress, velerov1.BackupPhaseDeleting} {
			t.Run(string(phase), func(t *testing.T) {
				units := newSyncUnits(t, "backup")
				units[unitNameOfType(t, units, backupv1.UnitTypeComponents)].Status.Phase = phase
				controller, fakeClient := newUnitSyncControllerForTest(t, &callCounter{}, unitObjects(units)...)

				reconcileUnitSync(t, controller, "backup")

				backup := getBackup(t, fakeClient, "backup")
				assertSucceeded(t, backup, metav1.ConditionFalse)
				assert.Equal(t, backupv1.UnitStateMissing, backup.Status.Components.State)
			})
		}
	})

	t.Run("give a unit its state as soon as it appears", func(t *testing.T) {
		units := newSyncUnits(t, "backup")
		missingUnit := unitNameOfType(t, units, backupv1.UnitTypeGlobalConfig)
		controller, fakeClient := newUnitSyncControllerForTest(t, &callCounter{}, unitObjects(units, missingUnit)...)
		reconcileUnitSync(t, controller, "backup")
		assertSucceeded(t, getBackup(t, fakeClient, "backup"), metav1.ConditionFalse)

		appeared := units[missingUnit].DeepCopy()
		appeared.ResourceVersion = ""
		require.NoError(t, fakeClient.Create(context.Background(), appeared))
		reconcileUnitSync(t, controller, "backup")

		backup := getBackup(t, fakeClient, "backup")
		assertSucceeded(t, backup, metav1.ConditionTrue)
		assert.Equal(t, backupv1.UnitStateSucceeded, backup.Status.GlobalConfig.State)
		assert.Equal(t, "ces.example.com", backup.Status.GlobalConfig.FQDN)
	})

	t.Run("do not patch an unchanged status", func(t *testing.T) {
		units := newSyncUnits(t, "backup")
		counter := &callCounter{}
		controller, _ := newUnitSyncControllerForTest(t, counter, unitObjects(units)...)
		reconcileUnitSync(t, controller, "backup")
		require.Equal(t, 1, counter.subResourcePatchCount)

		reconcileUnitSync(t, controller, "backup")

		assert.Equal(t, 1, counter.subResourcePatchCount)
	})

	t.Run("ignore units with the label but not the annotation of the backup", func(t *testing.T) {
		// The label only contains the truncated name, so the annotation decides to which backup a unit belongs.
		otherUnits := newSyncUnits(t, "other")
		for _, unit := range otherUnits {
			unit.Labels[backupv1.BackupLabelKey] = "backup"
			unit.Status.Phase = velerov1.BackupPhaseFailed
		}
		objects := append(unitObjects(newSyncUnits(t, "backup")), unitObjects(otherUnits)...)
		controller, fakeClient := newUnitSyncControllerForTest(t, &callCounter{}, objects...)

		reconcileUnitSync(t, controller, "backup")

		assertSucceeded(t, getBackup(t, fakeClient, "backup"), metav1.ConditionTrue)
	})

	t.Run("synchronize a backup whose name is longer than a label value", func(t *testing.T) {
		backupName := strings.Repeat("a", 70)
		controller, fakeClient := newUnitSyncControllerForTest(t, &callCounter{}, unitObjects(newSyncUnits(t, backupName))...)

		reconcileUnitSync(t, controller, backupName)

		assertSucceeded(t, getBackup(t, fakeClient, backupName), metav1.ConditionTrue)
	})

	t.Run("do not create a backup without terminated units", func(t *testing.T) {
		units := newSyncUnits(t, "backup")
		for _, unit := range units {
			unit.Status.Phase = velerov1.BackupPhaseInProgress
		}
		controller, fakeClient := newUnitSyncControllerForTest(t, &callCounter{}, unitObjects(units)...)

		reconcileUnitSync(t, controller, "backup")

		err := fakeClient.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "backup"}, &backupv1.Backup{})
		assert.True(t, apierrors.IsNotFound(err))
	})

	t.Run("do not touch the status of a locally created backup", func(t *testing.T) {
		units := newSyncUnits(t, "backup")
		local := backupWithStartedProviderBackup("ns", "backup")
		counter := &callCounter{}
		controller, fakeClient := newUnitSyncControllerForTest(t, counter, append(unitObjects(units, unitNameOfType(t, units, backupv1.UnitTypeDogu)), local)...)

		reconcileUnitSync(t, controller, "backup")

		assert.Zero(t, counter.subResourcePatchCount)
		backup := getBackup(t, fakeClient, "backup")
		assert.Nil(t, meta.FindStatusCondition(backup.Status.Conditions, backupv1.ConditionPrepared))
		assert.Equal(t, "Test", meta.FindStatusCondition(backup.Status.Conditions, backupv1.ConditionSucceeded).Reason)
		assert.Nil(t, backup.Status.GlobalConfig, "the missing dogu unit must not be written to the status")
	})

	t.Run("do not touch the status of a synchronized backup that is being deleted", func(t *testing.T) {
		units := newSyncUnits(t, "backup")
		deleting := newSyncedBackupForTest("backup")
		deleting.Finalizers = []string{backupv1.BackupFinalizer}
		now := metav1.Now()
		deleting.DeletionTimestamp = &now
		counter := &callCounter{}
		controller, _ := newUnitSyncControllerForTest(t, counter, append(unitObjects(units), deleting)...)

		reconcileUnitSync(t, controller, "backup")

		assert.Zero(t, counter.subResourcePatchCount)
	})

	t.Run("delete a terminated backup without provider backups", func(t *testing.T) {
		for name, backup := range map[string]*backupv1.Backup{
			"synchronized backup":    withSynced(backupWithStartedProviderBackup("ns", "backup")),
			"locally created backup": backupWithStartedProviderBackup("ns", "backup"),
		} {
			t.Run(name, func(t *testing.T) {
				controller, fakeClient := newUnitSyncControllerForTest(t, &callCounter{}, backup)

				reconcileUnitSync(t, controller, "backup")

				err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(backup), &backupv1.Backup{})
				assert.True(t, apierrors.IsNotFound(err))
			})
		}
	})

	t.Run("keep a backup without provider backups if the orphan deletion is not allowed", func(t *testing.T) {
		running := backupWithStartedProviderBackup("ns", "backup")
		setSucceededCondition(running, metav1.ConditionUnknown)
		controller, fakeClient := newUnitSyncControllerForTest(t, &callCounter{}, running)

		reconcileUnitSync(t, controller, "backup")

		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(running), &backupv1.Backup{}))
	})

	t.Run("keep a backup whose units are being deleted", func(t *testing.T) {
		units := newSyncUnits(t, "backup")
		for _, unit := range units {
			unit.Status.Phase = velerov1.BackupPhaseDeleting
		}
		backup := withSynced(backupWithStartedProviderBackup("ns", "backup"))
		controller, fakeClient := newUnitSyncControllerForTest(t, &callCounter{}, append(unitObjects(units), backup)...)

		reconcileUnitSync(t, controller, "backup")

		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(backup), &backupv1.Backup{}),
			"the backup is deleted with the event of its last deleted unit")
	})

	t.Run("delete a backup if only units of other backups carry its label", func(t *testing.T) {
		otherUnits := newSyncUnits(t, "other")
		for _, unit := range otherUnits {
			unit.Labels[backupv1.BackupLabelKey] = "backup"
		}
		backup := backupWithStartedProviderBackup("ns", "backup")
		controller, fakeClient := newUnitSyncControllerForTest(t, &callCounter{}, append(unitObjects(otherUnits), backup)...)

		reconcileUnitSync(t, controller, "backup")

		err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(backup), &backupv1.Backup{})
		assert.True(t, apierrors.IsNotFound(err))
	})

	t.Run("do nothing without backup and units", func(t *testing.T) {
		controller, _ := newUnitSyncControllerForTest(t, &callCounter{})

		reconcileUnitSync(t, controller, "backup")
	})

	t.Run("fail if the velero backups cannot be listed", func(t *testing.T) {
		counter := &callCounter{veleroBackupListCount: 1, veleroBackupListCallError: assert.AnError}
		controller, _ := newUnitSyncControllerForTest(t, counter)

		_, err := controller.Reconcile(context.Background(), newReconcilerRequest("ns", "backup"))

		require.ErrorIs(t, err, assert.AnError)
	})

	t.Run("fail if the annotations of the units are invalid", func(t *testing.T) {
		units := newSyncUnits(t, "backup")
		for _, unit := range units {
			unit.Annotations[backupv1.UnitsAnnotationKey] = "{"
		}
		controller, fakeClient := newUnitSyncControllerForTest(t, &callCounter{}, unitObjects(units)...)

		_, err := controller.Reconcile(context.Background(), newReconcilerRequest("ns", "backup"))

		require.ErrorContains(t, err, "rebuild the state of backup ns/backup from its units")
		getErr := fakeClient.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "backup"}, &backupv1.Backup{})
		assert.True(t, apierrors.IsNotFound(getErr), "no backup must be created from invalid units")
	})

	t.Run("fail if the backup cannot be created", func(t *testing.T) {
		units := newSyncUnits(t, "backup")
		counter := &callCounter{createCallError: assert.AnError}
		controller, _ := newUnitSyncControllerForTest(t, counter, unitObjects(units)...)

		_, err := controller.Reconcile(context.Background(), newReconcilerRequest("ns", "backup"))

		require.ErrorIs(t, err, assert.AnError)
	})
}

func withSynced(backup *backupv1.Backup) *backupv1.Backup {
	backup.Spec.SyncedFromProvider = true
	return backup
}

func unitNameOfType(t *testing.T, units map[string]*velerov1.Backup, unitType backupv1.UnitType) string {
	t.Helper()
	for name, unit := range units {
		if unit.Labels[backupv1.BackupTypeLabelKey] == string(unitType) {
			return name
		}
	}
	require.Failf(t, "unit not found", "no unit of type %s", unitType)
	return ""
}

func TestBackupRequestOfUnit(t *testing.T) {
	t.Run("map a unit to its backup", func(t *testing.T) {
		unit := newUnitVeleroBackupForReconcilerTest("ns", "backup-ldap", "backup", velerov1.BackupPhaseCompleted)
		unit.Annotations = map[string]string{backupv1.BackupAnnotationKey: strings.Repeat("a", 70)}

		requests := backupRequestOfUnit(context.Background(), unit)

		require.Len(t, requests, 1)
		assert.Equal(t, types.NamespacedName{Namespace: "ns", Name: strings.Repeat("a", 70)}, requests[0].NamespacedName)
	})

	t.Run("ignore a unit without backup annotation", func(t *testing.T) {
		unit := newUnitVeleroBackupForReconcilerTest("ns", "backup-ldap", "backup", velerov1.BackupPhaseCompleted)

		assert.Empty(t, backupRequestOfUnit(context.Background(), unit))
	})
}

func TestIsUnitBackup(t *testing.T) {
	assert.True(t, isUnitBackup(newUnitVeleroBackupForReconcilerTest("ns", "backup-ldap", "backup", velerov1.BackupPhaseCompleted)))
	assert.False(t, isUnitBackup(newVeleroBackupForReconcilerTest("ns", "backup", velerov1.BackupPhaseCompleted)))
}
