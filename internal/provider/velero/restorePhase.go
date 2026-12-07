package velero

import (
	"fmt"
	"strings"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
)

// RestoreObservation is what the operator observed of a provider restore, in provider-independent terms.
type RestoreObservation string

const (
	// RestorePending means the provider accepted the restore but has not started working on it.
	RestorePending RestoreObservation = "Pending"
	// RestoreRunning means the provider is still working on the restore.
	RestoreRunning RestoreObservation = "Running"
	// RestoreSucceeded means the provider finished the restore successfully.
	RestoreSucceeded RestoreObservation = "Succeeded"
	// RestoreFailed means the provider finished the restore with a terminal failure, including
	// validation and partial failures.
	RestoreFailed RestoreObservation = "Failed"
	// RestoreUnknown means the provider reported something this operator does not know, for
	// example a phase a later Velero version added. It is never an outcome.
	RestoreUnknown RestoreObservation = "Unknown"
)

var unsuccessfulObservations = []RestoreObservation{RestoreFailed, RestoreRunning, RestorePending, RestoreUnknown}

// ObserveRestorePhase maps a phase of the owned Velero restore to a RestoreObservation.
//
// A phase in which Velero is still executing yields RestoreRunning even when Velero already knows
// that parts of it failed: Velero moves on to a terminal phase itself, and reacting earlier would let
// this operator recover workloads while the provider still writes to the cluster. An unmapped or
// future phase is never reported as success or failure.
func ObserveRestorePhase(phase velerov1.RestorePhase) RestoreObservation {
	switch phase {
	case "", velerov1.RestorePhaseNew:
		return RestorePending
	case velerov1.RestorePhaseInProgress,
		velerov1.RestorePhaseWaitingForPluginOperations,
		velerov1.RestorePhaseWaitingForPluginOperationsPartiallyFailed,
		velerov1.RestorePhaseFinalizing,
		velerov1.RestorePhaseFinalizingPartiallyFailed:
		return RestoreRunning
	case velerov1.RestorePhaseCompleted:
		return RestoreSucceeded
	case velerov1.RestorePhaseFailedValidation,
		velerov1.RestorePhasePartiallyFailed,
		velerov1.RestorePhaseFailed:
		return RestoreFailed
	default:
		return RestoreUnknown
	}
}

// RestoreCompletion collects the observations of the provider restores of one Cloudogu Restore in
// restore order, so that the aggregated observation and its message are stable between reconciliations.
type RestoreCompletion struct {
	observations []unitRestoreObservation
}

type unitRestoreObservation struct {
	name        string
	phase       velerov1.RestorePhase
	observation RestoreObservation
}

// Observe adds the provider restore with the given name. A nil child has not been started yet, because
// the units are restored one after another, and counts as pending.
func (rc *RestoreCompletion) Observe(name string, child *velerov1.Restore) {
	if child == nil {
		rc.observations = append(rc.observations, unitRestoreObservation{name: name, observation: RestorePending})
		return
	}

	rc.observations = append(rc.observations, unitRestoreObservation{
		name:        name,
		phase:       child.Status.Phase,
		observation: ObserveRestorePhase(child.Status.Phase),
	})
}

// AggregatedObservation sums up the observed provider restores:
//   - Unknown if nothing was observed or any phase is unknown, so an unknown phase is never an outcome
//   - Pending if no provider restore has started yet
//   - Running as long as any provider restore is still running or has yet to start
//   - Failed if all provider restores terminated and at least one of them failed
//   - Succeeded if all provider restores succeeded
func (rc *RestoreCompletion) AggregatedObservation() RestoreObservation {
	counts := rc.counts()

	observationLen := len(rc.observations)
	switch {
	case observationLen == 0 || counts[RestoreUnknown] > 0:
		return RestoreUnknown
	case counts[RestorePending] == observationLen:
		return RestorePending
	case counts[RestoreRunning] > 0 || counts[RestorePending] > 0:
		return RestoreRunning
	case counts[RestoreFailed] > 0:
		return RestoreFailed
	default:
		return RestoreSucceeded
	}
}

// Message returns a human-readable summary of the observed provider restores for conditions, events and
// logs. Only the provider restores that are not done successfully are listed by name.
func (rc *RestoreCompletion) Message() string {
	if len(rc.observations) == 0 {
		return "No provider restore was observed."
	}

	counts := rc.counts()
	message := strings.Builder{}
	// ignore the error because strings.Builder never returns an error on Write()
	_, _ = fmt.Fprintf(&message, "%d of %d provider restores succeeded.", counts[RestoreSucceeded], len(rc.observations))

	// fetch messages by restoreObservation
	for _, observation := range unsuccessfulObservations {
		var names []string
		for _, unit := range rc.observations {
			if unit.observation != observation {
				continue
			}
			if unit.phase == "" {
				names = append(names, unit.name)
			} else {
				names = append(names, fmt.Sprintf("%s (%s)", unit.name, unit.phase))
			}
		}
		if len(names) > 0 {
			_, _ = fmt.Fprintf(&message, " %s: %s.", observation, strings.Join(names, ", "))
		}
	}

	return message.String()
}

func (rc *RestoreCompletion) counts() map[RestoreObservation]int {
	counts := map[RestoreObservation]int{}
	for _, unit := range rc.observations {
		counts[unit.observation]++
	}
	return counts
}
