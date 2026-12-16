package restore

import (
	"context"
	"fmt"

	k8sv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cloudogu/k8s-backup-operator/internal/controller/restore/state"
	"github.com/cloudogu/k8s-backup-operator/internal/logging"
)

// ensureLegacyRestoreStatus writes the coverages and the blueprint ID to a terminal Restore that has none, because
// an older operator never wrote them. The older operator only restored legacy backups as a whole, so both coverages
// are full even if the backup no longer exists; only the blueprint ID needs the backup. A Restore that failed before
// its preparation completed restored nothing and is left alone, as is a Restore whose backup name now belongs to
// unit backups, because their metadata does not describe what was restored. Written coverages mark the Restore as
// done, so the backup is read only once.
func (r *restoreReconciler) ensureLegacyRestoreStatus(ctx context.Context, restore *k8sv1.Restore) (*k8sv1.Restore, stageOutcome) {
	if hasCoverages(restore) || failedBeforePreparation(restore) {
		return restore, next()
	}

	restoreState, err := r.stateCollector.Collect(ctx, restore)
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to collect the restore state of legacy restore %s: %w", restore.Name, err))
	}

	switch restoreState.Kind {
	case state.KindLegacy:
	case state.KindNotFound:
		restoreState = state.RestoreState{Kind: state.KindLegacy, Coverage: k8sv1.CoverageFull}
	default:
		logging.Info(ctx, "not writing the status of the legacy restore, because its backup now consists of backup units",
			"backup", restore.Spec.BackupName)
		return restore, next()
	}

	updated, err := newConditionUpdater(r.k8sClient).updateStatus(ctx, restore, legacyRestoreStatusUpdate(restoreState))
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to write the status of legacy restore %s: %w", restore.Name, err))
	}

	logging.Info(ctx, "wrote the coverages and the blueprint ID of the legacy restore")
	return updated, next()
}

// hasCoverages reports whether the coverages of the Restore were already written.
func hasCoverages(restore *k8sv1.Restore) bool {
	return restore.Status.RestoreCoverage != "" && restore.Status.BackupCoverage != ""
}

// failedBeforePreparation reports whether the workflow ended before its preparation completed, so nothing was
// restored. A Restore created before conditions existed carries no Prepared condition and is not affected.
func failedBeforePreparation(restore *k8sv1.Restore) bool {
	prepared := meta.FindStatusCondition(restore.Status.Conditions, k8sv1.ConditionPrepared)
	return prepared != nil && prepared.Status != metav1.ConditionTrue
}

// legacyRestoreStatusUpdate writes the metadata of a legacy backup; a legacy backup is always restored as a whole.
func legacyRestoreStatusUpdate(restoreState state.RestoreState) statusUpdate {
	return func(status *k8sv1.RestoreStatus) {
		status.RestoreCoverage = k8sv1.CoverageFull
		status.BackupCoverage = restoreState.Coverage
		status.BlueprintID = restoreState.BlueprintID
	}
}
