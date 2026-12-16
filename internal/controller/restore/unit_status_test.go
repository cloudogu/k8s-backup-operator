package restore

import (
	"testing"

	k8sv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/stretchr/testify/assert"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"

	"github.com/cloudogu/k8s-backup-operator/internal/controller/restore/state"
)

func veleroRestoreInPhase(phase velerov1.RestorePhase) *velerov1.Restore {
	return &velerov1.Restore{Status: velerov1.RestoreStatus{Phase: phase}}
}

func TestUnitStatusFromProviderRestore(t *testing.T) {
	const name = "test-restore-dogu-ldap"
	ref := &k8sv1.ProviderRef{Name: name}
	failed := &velerov1.Restore{Status: velerov1.RestoreStatus{
		Phase: velerov1.RestorePhaseFailedValidation, Errors: 2,
		FailureReason: "backup not found", ValidationErrors: []string{"first", "second"},
	}}

	tests := []struct {
		name     string
		child    *velerov1.Restore
		timedOut bool
		want     k8sv1.UnitStatus
	}{
		{
			name: "not started yet",
			want: k8sv1.UnitStatus{Reason: ReasonProviderRestorePending, Message: "The provider restore has not been started yet."},
		},
		{
			name:     "not started before the timeout",
			timedOut: true,
			want: k8sv1.UnitStatus{State: k8sv1.UnitStateFailed, Reason: ReasonProviderRestoreTimedOut,
				Message: "The provider restore was not started before the restore timeout expired."},
		},
		{
			name:  "accepted by the provider",
			child: veleroRestoreInPhase(velerov1.RestorePhaseNew),
			want:  k8sv1.UnitStatus{Reason: ReasonProviderRestorePending, Message: "The provider has not started the restore yet.", ProviderRef: ref},
		},
		{
			name:  "running",
			child: veleroRestoreInPhase(velerov1.RestorePhaseInProgress),
			want:  k8sv1.UnitStatus{Reason: ReasonProviderRestoreRunning, Message: `The provider restore is running in phase "InProgress".`, ProviderRef: ref},
		},
		{
			name:  "unknown phase",
			child: veleroRestoreInPhase("SomethingNew"),
			want:  k8sv1.UnitStatus{Reason: ReasonProviderRestoreStateUnknown, Message: `The provider restore has the unknown phase "SomethingNew".`, ProviderRef: ref},
		},
		{
			name:     "aborted at the timeout",
			child:    veleroRestoreInPhase(velerov1.RestorePhaseInProgress),
			timedOut: true,
			want: k8sv1.UnitStatus{State: k8sv1.UnitStateFailed, Reason: ReasonProviderRestoreTimedOut,
				Message: `The provider restore was aborted in phase "InProgress", because the restore timeout expired.`, ProviderRef: ref},
		},
		{
			name:  "succeeded",
			child: veleroRestoreInPhase(velerov1.RestorePhaseCompleted),
			want:  k8sv1.UnitStatus{State: k8sv1.UnitStateSucceeded, Reason: ReasonProviderRestoreCompleted, Message: "The provider restore completed successfully.", ProviderRef: ref},
		},
		{
			name:     "succeeded before the timeout",
			child:    veleroRestoreInPhase(velerov1.RestorePhaseCompleted),
			timedOut: true,
			want:     k8sv1.UnitStatus{State: k8sv1.UnitStateSucceeded, Reason: ReasonProviderRestoreCompleted, Message: "The provider restore completed successfully.", ProviderRef: ref},
		},
		{
			name:  "partially failed",
			child: veleroRestoreInPhase(velerov1.RestorePhasePartiallyFailed),
			want: k8sv1.UnitStatus{State: k8sv1.UnitStateFailed, Reason: ReasonProviderRestoreFailed,
				Message: `The provider restore failed in phase "PartiallyFailed" with 0 errors.`, ProviderRef: ref},
		},
		{
			name:     "failed with the details of the provider, also before the timeout",
			child:    failed,
			timedOut: true,
			want: k8sv1.UnitStatus{State: k8sv1.UnitStateFailed, Reason: ReasonProviderRestoreFailed,
				Message:     `The provider restore failed in phase "FailedValidation" with 2 errors. Failure reason: backup not found. Validation errors: first; second.`,
				ProviderRef: ref},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, unitStatusFromProviderRestore(name, tt.child, tt.timedOut))
		})
	}
}

func restoreStateWithMetadata() state.RestoreState {
	return state.RestoreState{
		Kind: state.KindUnits,
		Units: []state.UnitBackup{
			{Type: k8sv1.UnitTypeGlobalConfig},
			{Type: k8sv1.UnitTypeComponents},
			{Type: k8sv1.UnitTypeDoguV2},
			{Type: k8sv1.UnitTypeDogu, Name: "ldap"},
			{Type: k8sv1.UnitTypeDogu, Name: "redmine"},
		},
		Coverage:    k8sv1.CoverageFull,
		BlueprintID: "blueprint-1",
		FQDN:        "ces.example.com",
		Domain:      "example.com",
		V2Dogus:     []k8sv1.DoguVersion{{Name: "cockpit", Version: "1.0.0-1"}},
		V3Dogus:     []k8sv1.DoguVersion{{Name: "ldap", Version: "2.6.8-1"}, {Name: "redmine", Version: "5.1.3-1"}},
		Components:  []k8sv1.ComponentVersion{{Name: "k8s-loki", Version: "3.3.2-1"}, {Name: "k8s-velero", Version: "10.0.1-1"}},
	}
}

func TestRestoreUnitsStatus(t *testing.T) {
	t.Run("describes all restored units with the metadata of the backup", func(t *testing.T) {
		children := map[string]*velerov1.Restore{
			"test-restore-global-config": veleroRestoreInPhase(velerov1.RestorePhaseCompleted),
			"test-restore-components":    veleroRestoreInPhase(velerov1.RestorePhasePartiallyFailed),
			"test-restore-doguv2":        veleroRestoreInPhase(velerov1.RestorePhaseInProgress),
		}

		status := restoreUnitsStatus(restoreStateWithMetadata(), k8sv1.RestoreSpec{BackupName: testBackup}, testRestore, children, false)

		assert.Equal(t, "ces.example.com", status.GlobalConfig.FQDN)
		assert.Equal(t, "example.com", status.GlobalConfig.Domain)
		assert.Equal(t, k8sv1.UnitStateSucceeded, status.GlobalConfig.State)
		assert.Equal(t, []k8sv1.ComponentVersion{{Name: "k8s-loki", Version: "3.3.2-1"}, {Name: "k8s-velero", Version: "10.0.1-1"}}, status.Components.Components)
		assert.Equal(t, k8sv1.UnitStateFailed, status.Components.State)
		assert.Equal(t, []k8sv1.DoguVersion{{Name: "cockpit", Version: "1.0.0-1"}}, status.V2Dogus.Dogus)
		assert.Equal(t, ReasonProviderRestoreRunning, status.V2Dogus.Reason)
		assert.Equal(t, []k8sv1.DoguUnitStatus{
			{Name: "ldap", Version: "2.6.8-1", UnitStatus: unitStatusFromProviderRestore("test-restore-dogu-ldap", nil, false)},
			{Name: "redmine", Version: "5.1.3-1", UnitStatus: unitStatusFromProviderRestore("test-restore-dogu-redmine", nil, false)},
		}, status.Dogus)
		assert.Len(t, status.Units(), 5)
	})

	t.Run("omits the excluded and ignored units", func(t *testing.T) {
		spec := k8sv1.RestoreSpec{
			BackupName:         testBackup,
			ExcludedDogus:      []string{"redmine"},
			ExcludedComponents: []string{"k8s-loki"},
			Options:            &k8sv1.UnitOptions{IgnoreGlobalConfig: true, IgnoreV2Dogus: true},
		}

		status := restoreUnitsStatus(restoreStateWithMetadata(), spec, testRestore, nil, false)

		assert.Nil(t, status.GlobalConfig)
		assert.Nil(t, status.V2Dogus)
		assert.Equal(t, []k8sv1.ComponentVersion{{Name: "k8s-velero", Version: "10.0.1-1"}}, status.Components.Components)
		assert.Equal(t, []k8sv1.UnitIdentifier{{Type: k8sv1.UnitTypeDogu, Name: "ldap"}, {Type: k8sv1.UnitTypeComponents}},
			[]k8sv1.UnitIdentifier{status.Units()[0].UnitIdentifier, status.Units()[1].UnitIdentifier})
	})

	t.Run("omits the components unit if all components are excluded", func(t *testing.T) {
		spec := k8sv1.RestoreSpec{BackupName: testBackup, ExcludedComponents: []string{"k8s-loki", "k8s-velero"}}

		status := restoreUnitsStatus(restoreStateWithMetadata(), spec, testRestore, nil, false)

		assert.Nil(t, status.Components)
	})

	t.Run("fails the undecided units after the timeout", func(t *testing.T) {
		children := map[string]*velerov1.Restore{
			"test-restore-global-config": veleroRestoreInPhase(velerov1.RestorePhaseCompleted),
			"test-restore-components":    veleroRestoreInPhase(velerov1.RestorePhaseInProgress),
		}

		status := restoreUnitsStatus(restoreStateWithMetadata(), k8sv1.RestoreSpec{BackupName: testBackup}, testRestore, children, true)

		assert.Equal(t, k8sv1.UnitStateSucceeded, status.GlobalConfig.State)
		failedUnits := status.FailedUnits()
		assert.Len(t, failedUnits, 4)
		for _, unit := range failedUnits {
			assert.Equal(t, ReasonProviderRestoreTimedOut, unit.Reason, "unit %v", unit.UnitIdentifier)
		}
	})

	t.Run("describes no units of a legacy backup", func(t *testing.T) {
		legacy := state.RestoreState{Kind: state.KindLegacy, Units: []state.UnitBackup{{UnitIdentifier: testLegacyUnit}}}

		status := restoreUnitsStatus(legacy, k8sv1.RestoreSpec{BackupName: testBackup}, testRestore,
			map[string]*velerov1.Restore{testRestore: veleroRestoreInPhase(velerov1.RestorePhaseCompleted)}, false)

		assert.Equal(t, k8sv1.UnitsStatus{}, status)
	})
}

func TestUnitsStatusUpdate(t *testing.T) {
	t.Run("writes the units, the metadata of the restored backup and the coverage of the restore", func(t *testing.T) {
		restore := &k8sv1.Restore{
			Name: testRestore,
			Spec: k8sv1.RestoreSpec{BackupName: testBackup, ExcludedDogus: []string{"redmine"}},
		}
		status := k8sv1.RestoreStatus{}

		unitsStatusUpdate(restoreStateWithMetadata(), restore, nil, false)(&status)

		assert.Equal(t, k8sv1.CoveragePartial, status.RestoreCoverage)
		assert.Equal(t, k8sv1.CoverageFull, status.BackupCoverage)
		assert.Equal(t, "blueprint-1", status.BlueprintID)
		assert.Len(t, status.Units(), 4)
	})

	t.Run("writes the coverages and the blueprint ID but no units for a legacy backup", func(t *testing.T) {
		legacy := state.RestoreState{
			Kind: state.KindLegacy, Coverage: k8sv1.CoverageFull, BlueprintID: "blueprint-1",
			Units: []state.UnitBackup{{UnitIdentifier: testLegacyUnit}},
		}
		restore := &k8sv1.Restore{Name: testRestore, Spec: k8sv1.RestoreSpec{BackupName: testBackup}}
		status := k8sv1.RestoreStatus{}

		unitsStatusUpdate(legacy, restore, nil, false)(&status)

		assert.Equal(t, k8sv1.RestoreStatus{
			RestoreCoverage: k8sv1.CoverageFull,
			BackupCoverage:  k8sv1.CoverageFull,
			BlueprintID:     "blueprint-1",
		}, status)
	})
}
