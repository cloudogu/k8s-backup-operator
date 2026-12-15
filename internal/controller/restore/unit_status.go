package restore

import (
	"fmt"
	"slices"
	"strings"

	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"

	k8sv1 "github.com/cloudogu/k8s-backup-lib/api/v1"

	"github.com/cloudogu/k8s-backup-operator/internal/controller/restore/state"
	"github.com/cloudogu/k8s-backup-operator/internal/provider/velero"
)

// unitsStatusUpdate writes the status of the restored units, the metadata of the restored backup and the coverage
// of the restore. A legacy backup has no metadata, so only the coverage of the restore is set.
func unitsStatusUpdate(restoreState state.RestoreState, restore *k8sv1.Restore, children map[string]*velerov1.Restore, timedOut bool) statusUpdate {
	unitsStatus := restoreUnitsStatus(restoreState, restore.Spec, restore.Name, children, timedOut)
	restoreCoverage := restoreState.RestoreCoverage(restore.Spec)
	return func(status *k8sv1.RestoreStatus) {
		status.UnitsStatus = unitsStatus
		status.RestoreCoverage = restoreCoverage
		status.BackupCoverage = restoreState.Coverage
		status.BlueprintID = restoreState.BlueprintID
	}
}

// restoreUnitsStatus describes the restored units with the metadata of the backup and the state of their
// provider restores. children maps the names of the provider restores to the existing ones. After the timeout
// an undecided unit has been aborted or was never started, so it counts as failed.
// A legacy backup has no unit metadata, so its units are not described.
func restoreUnitsStatus(restoreState state.RestoreState, spec k8sv1.RestoreSpec, restoreName string,
	children map[string]*velerov1.Restore, timedOut bool) k8sv1.UnitsStatus {
	status := k8sv1.UnitsStatus{}
	if restoreState.Kind != state.KindUnits {
		return status
	}

	for _, unit := range restoreState.UnitsToRestore(spec) {
		name := state.ProviderRestoreName(restoreName, unit.UnitIdentifier)
		unitStatus := unitStatusFromProviderRestore(name, children[name], timedOut)

		switch unit.Type {
		case k8sv1.UnitTypeGlobalConfig:
			status.GlobalConfig = &k8sv1.GlobalConfigStatus{UnitStatus: unitStatus, FQDN: restoreState.FQDN, Domain: restoreState.Domain}
		case k8sv1.UnitTypeDoguV2:
			status.V2Dogus = &k8sv1.V2DogusUnitStatus{UnitStatus: unitStatus, Dogus: slices.Clone(restoreState.V2Dogus)}
		case k8sv1.UnitTypeDogu:
			status.Dogus = append(status.Dogus, k8sv1.DoguUnitStatus{
				Name: unit.Name, Version: doguVersion(restoreState.V3Dogus, unit.Name),
				UnitStatus: unitStatus,
			})
		case k8sv1.UnitTypeComponents:
			status.Components = &k8sv1.ComponentsUnitStatus{UnitStatus: unitStatus, Components: restoreState.RestoredComponents(spec)}
		}
	}

	return status
}

// unitStatusFromProviderRestore maps the provider restore of a unit to its status. A missing child has not been
// started yet, because the units are restored one after another.
func unitStatusFromProviderRestore(name string, child *velerov1.Restore, timedOut bool) k8sv1.UnitStatus {
	if child == nil {
		if timedOut {
			return k8sv1.UnitStatus{
				State:   k8sv1.UnitStateFailed,
				Reason:  ReasonProviderRestoreTimedOut,
				Message: "The provider restore was not started before the restore timeout expired.",
			}
		}
		return k8sv1.UnitStatus{
			Reason:  ReasonProviderRestorePending,
			Message: "The provider restore has not been started yet.",
		}
	}

	status := k8sv1.UnitStatus{ProviderRef: &k8sv1.ProviderRef{Name: name}}
	phase := child.Status.Phase
	observation := velero.ObserveRestorePhase(phase)
	if timedOut && observation != velero.RestoreSucceeded && observation != velero.RestoreFailed {
		status.State = k8sv1.UnitStateFailed
		status.Reason = ReasonProviderRestoreTimedOut
		status.Message = fmt.Sprintf("The provider restore was aborted in phase %q, because the restore timeout expired.", phase)
		return status
	}

	switch observation {
	case velero.RestoreSucceeded:
		status.State = k8sv1.UnitStateSucceeded
		status.Reason = ReasonProviderRestoreCompleted
		status.Message = "The provider restore completed successfully."
	case velero.RestoreFailed:
		status.State = k8sv1.UnitStateFailed
		status.Reason = ReasonProviderRestoreFailed
		status.Message = failedProviderRestoreMessage(child)
	case velero.RestorePending:
		status.Reason = ReasonProviderRestorePending
		status.Message = "The provider has not started the restore yet."
	case velero.RestoreRunning:
		status.Reason = ReasonProviderRestoreRunning
		status.Message = fmt.Sprintf("The provider restore is running in phase %q.", phase)
	default:
		status.Reason = ReasonProviderRestoreStateUnknown
		status.Message = fmt.Sprintf("The provider restore has the unknown phase %q.", phase)
	}

	return status
}

// failedProviderRestoreMessage contains what the provider reports about the failure.
func failedProviderRestoreMessage(child *velerov1.Restore) string {
	message := strings.Builder{}
	// ignore the errors because strings.Builder never returns an error on Write()
	_, _ = fmt.Fprintf(&message, "The provider restore failed in phase %q with %d errors.",
		child.Status.Phase, child.Status.Errors)
	if child.Status.FailureReason != "" {
		_, _ = fmt.Fprintf(&message, " Failure reason: %s.", child.Status.FailureReason)
	}
	if len(child.Status.ValidationErrors) > 0 {
		_, _ = fmt.Fprintf(&message, " Validation errors: %s.", strings.Join(child.Status.ValidationErrors, "; "))
	}

	return message.String()
}

func doguVersion(dogus []k8sv1.DoguVersion, name string) string {
	index := slices.IndexFunc(dogus, func(dogu k8sv1.DoguVersion) bool { return dogu.Name == name })
	if index < 0 {
		return ""
	}
	return dogus[index].Version
}
