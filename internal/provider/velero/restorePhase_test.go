package velero

import (
	"testing"

	"github.com/stretchr/testify/assert"
	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
)

func TestObserveRestorePhaseMapsEveryPhaseOfTheSupportedVeleroVersion(t *testing.T) {
	tests := []struct {
		phase     velerov1.RestorePhase
		wantState RestoreObservation
	}{
		{phase: "", wantState: RestorePending},
		{phase: velerov1.RestorePhaseNew, wantState: RestorePending},
		{phase: velerov1.RestorePhaseInProgress, wantState: RestoreRunning},
		{phase: velerov1.RestorePhaseWaitingForPluginOperations, wantState: RestoreRunning},
		{phase: velerov1.RestorePhaseWaitingForPluginOperationsPartiallyFailed, wantState: RestoreRunning},
		{phase: velerov1.RestorePhaseFinalizing, wantState: RestoreRunning},
		{phase: velerov1.RestorePhaseFinalizingPartiallyFailed, wantState: RestoreRunning},
		{phase: velerov1.RestorePhaseCompleted, wantState: RestoreSucceeded},
		{phase: velerov1.RestorePhaseFailedValidation, wantState: RestoreFailed},
		{phase: velerov1.RestorePhasePartiallyFailed, wantState: RestoreFailed},
		{phase: velerov1.RestorePhaseFailed, wantState: RestoreFailed},
		{phase: velerov1.RestorePhase("SomePhaseAFutureVeleroAdded"), wantState: RestoreUnknown},
	}

	for _, test := range tests {
		t.Run(string(test.phase), func(t *testing.T) {
			assert.Equal(t, test.wantState, ObserveRestorePhase(test.phase))
		})
	}
}

func TestObserveRestorePhaseNeverReportsAnUnhandledPhaseAsAnOutcome(t *testing.T) {
	unhandled := []velerov1.RestorePhase{"", "Unknown", "Deleting", "Succeeded", "someLowercasePhase"}

	for _, phase := range unhandled {
		state := ObserveRestorePhase(phase)

		assert.NotEqual(t, RestoreSucceeded, state, "phase %q must not be reported as success", phase)
		assert.NotEqual(t, RestoreFailed, state, "phase %q must not be reported as failure", phase)
	}
}

// TestRestoreIsOnlyFinishedWhenVeleroStoppedWorking pins the interpretation the workflow relies on:
// a phase in which Velero still runs must never produce a terminal state.
func TestRestoreIsOnlyFinishedWhenVeleroStoppedWorking(t *testing.T) {
	stillRunning := []velerov1.RestorePhase{
		velerov1.RestorePhaseNew,
		velerov1.RestorePhaseInProgress,
		velerov1.RestorePhaseWaitingForPluginOperations,
		velerov1.RestorePhaseWaitingForPluginOperationsPartiallyFailed,
		velerov1.RestorePhaseFinalizing,
		velerov1.RestorePhaseFinalizingPartiallyFailed,
	}
	stopped := []velerov1.RestorePhase{
		velerov1.RestorePhaseCompleted,
		velerov1.RestorePhaseFailedValidation,
		velerov1.RestorePhasePartiallyFailed,
		velerov1.RestorePhaseFailed,
	}

	terminal := []RestoreObservation{RestoreSucceeded, RestoreFailed}
	for _, phase := range stillRunning {
		assert.NotContains(t, terminal, ObserveRestorePhase(phase),
			"phase %q is still running and must not be terminal", phase)
	}

	for _, phase := range stopped {
		assert.Contains(t, terminal, ObserveRestorePhase(phase),
			"phase %q stopped and must be terminal", phase)
	}
}

// observed is a provider restore as the reconciler passes it to RestoreCompletion.Observe; a nil child
// has not been started yet.
type observed struct {
	name  string
	child *velerov1.Restore
}

func completionOf(restores ...observed) RestoreCompletion {
	var completion RestoreCompletion
	for _, restore := range restores {
		completion.Observe(restore.name, restore.child)
	}
	return completion
}

func veleroRestoreWithPhase(phase velerov1.RestorePhase) *velerov1.Restore {
	return &velerov1.Restore{Status: velerov1.RestoreStatus{Phase: phase}}
}

func TestRestoreCompletionAggregatesTheProviderRestoresOfAllUnits(t *testing.T) {
	tests := []struct {
		name     string
		restores []observed
		want     RestoreObservation
	}{
		{name: "nothing observed", want: RestoreUnknown},
		{name: "not started yet", restores: []observed{{"a", nil}, {"b", nil}}, want: RestorePending},
		{name: "all new or not started", restores: []observed{{"a", veleroRestoreWithPhase(velerov1.RestorePhaseNew)}, {"b", nil}}, want: RestorePending},
		{name: "one succeeded, one not started", restores: []observed{{"a", veleroRestoreWithPhase(velerov1.RestorePhaseCompleted)}, {"b", nil}}, want: RestoreRunning},
		{name: "one failed, one running", restores: []observed{{"a", veleroRestoreWithPhase(velerov1.RestorePhaseFailed)}, {"b", veleroRestoreWithPhase(velerov1.RestorePhaseInProgress)}}, want: RestoreRunning},
		{name: "one failed, one not started", restores: []observed{{"a", veleroRestoreWithPhase(velerov1.RestorePhaseFailed)}, {"b", nil}}, want: RestoreRunning},
		{name: "one failed, one succeeded", restores: []observed{{"a", veleroRestoreWithPhase(velerov1.RestorePhasePartiallyFailed)}, {"b", veleroRestoreWithPhase(velerov1.RestorePhaseCompleted)}}, want: RestoreFailed},
		{name: "all succeeded", restores: []observed{{"a", veleroRestoreWithPhase(velerov1.RestorePhaseCompleted)}, {"b", veleroRestoreWithPhase(velerov1.RestorePhaseCompleted)}}, want: RestoreSucceeded},
		{name: "an unknown phase is never an outcome", restores: []observed{{"a", veleroRestoreWithPhase(velerov1.RestorePhaseCompleted)}, {"b", veleroRestoreWithPhase("UnknownVeleroPhase")}}, want: RestoreUnknown},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			completion := completionOf(test.restores...)

			assert.Equal(t, test.want, completion.AggregatedObservation())
		})
	}
}

// The groups always follow the order failed, running, pending, unknown; within a group the provider
// restores keep the order in which they were observed, which is the restore order of the units.
func TestRestoreCompletionMessageListsTheUnfinishedRestoresGroupedByObservation(t *testing.T) {
	completion := completionOf(
		observed{"r-global-config", veleroRestoreWithPhase(velerov1.RestorePhaseCompleted)},
		observed{"r-components", nil},
		observed{"r-dogu-cas", veleroRestoreWithPhase(velerov1.RestorePhaseInProgress)},
		observed{"r-dogu-ldap", veleroRestoreWithPhase(velerov1.RestorePhasePartiallyFailed)},
		observed{"r-dogu-redmine", nil},
	)

	assert.Equal(t, "1 of 5 provider restores succeeded. Failed: r-dogu-ldap (PartiallyFailed). Running: r-dogu-cas (InProgress). Pending: r-components, r-dogu-redmine.",
		completion.Message())
	empty := RestoreCompletion{}
	assert.Equal(t, "No provider restore was observed.", empty.Message())
}
