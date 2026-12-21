package backup

import (
	"context"
	"fmt"
	"slices"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/cloudogu/k8s-backup-operator/internal/controller/backup/state"
	"github.com/cloudogu/k8s-backup-operator/internal/logging"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// UnitSyncController synchronizes the Cloudogu backups with the provider backups of their units. This is needed for
// disaster recovery: Velero restores the provider backups from the backup storage location, and this controller
// rebuilds the Cloudogu backups from them.
//
// Legacy provider backups without units are synchronized by the VeleroBackupController.
type UnitSyncController struct {
	client client.Client
}

func NewUnitSyncController(client client.Client) *UnitSyncController {
	return &UnitSyncController{client: client}
}

// Reconcile synchronizes one Cloudogu backup. The request contains the name of the Cloudogu backup, not the name of
// a unit, so the events of all units of a backup are merged by the work queue.
//
//   - A Cloudogu backup without any provider backup is deleted as orphan, also if it was created locally.
//   - A missing Cloudogu backup is created as soon as at least one of its units is terminated.
//   - The status of a synchronized Cloudogu backup is recomputed from its terminated units. Locally created backups
//     are not touched, so the conditions of their run are kept.
func (c *UnitSyncController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	units, err := c.listUnits(ctx, req.NamespacedName)
	if err != nil {
		return ctrl.Result{}, err
	}

	backup := &backupv1.Backup{}
	backupExists := true
	if err = c.client.Get(ctx, req.NamespacedName, backup); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("get cloudogu backup %s: %w", req.NamespacedName, err)
		}
		backupExists = false
	}

	if backupExists && len(units) == 0 {
		return ctrl.Result{}, c.deleteBackupIfOrphaned(ctx, backup)
	}

	terminatedUnits := slices.DeleteFunc(slices.Clone(units), func(unit velerov1.Backup) bool {
		return !isProviderBackupTerminated(&unit)
	})
	if len(terminatedUnits) == 0 {
		logging.Debug(ctx, "UnitSyncController: no unit of the backup is terminated -> nothing to sync")
		return ctrl.Result{}, nil
	}

	if backupExists && !backup.Spec.SyncedFromProvider {
		logging.Debug(ctx, "UnitSyncController: the backup was created locally -> nothing to sync")
		return ctrl.Result{}, nil
	}
	if backupExists && !backup.DeletionTimestamp.IsZero() {
		logging.Debug(ctx, "UnitSyncController: the backup is being deleted -> nothing to sync")
		return ctrl.Result{}, nil
	}

	// The annotations are the same on every unit, so units that are not terminated can provide them, too.
	expectedState, err := state.FromUnits(units)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("rebuild the state of backup %s from its units: %w", req.NamespacedName, err)
	}

	if !backupExists {
		backup, err = c.createSyncedBackup(ctx, req.NamespacedName)
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{}, c.syncStatus(ctx, backup, expectedState, terminatedUnits)
}

// listUnits returns the unit backups of the Cloudogu backup. They are selected by the label, which only contains the
// truncated name of the backup, and checked by the annotation with the full name.
func (c *UnitSyncController) listUnits(ctx context.Context, key types.NamespacedName) ([]velerov1.Backup, error) {
	providerBackups := &velerov1.BackupList{}
	if err := c.client.List(ctx, providerBackups,
		client.InNamespace(key.Namespace),
		client.MatchingLabels{backupv1.BackupLabelKey: backupv1.GetTruncatedName(key.Name)},
	); err != nil {
		return nil, fmt.Errorf("list velero unit backups of backup %s: %w", key, err)
	}
	// Different backups can share a truncated name, so only the annotation identifies the units of the backup.
	return slices.DeleteFunc(providerBackups.Items, func(unit velerov1.Backup) bool {
		return unit.Annotations[backupv1.BackupAnnotationKey] != key.Name
	}), nil
}

// deleteBackupIfOrphaned deletes a backup without units, unless the orphan deletion is not allowed. Only backups
// with units are reconciled here, so they never had a legacy provider backup.
func (c *UnitSyncController) deleteBackupIfOrphaned(ctx context.Context, backup *backupv1.Backup) error {
	if allowed, reason := isOrphanDeletionAllowed(backup); !allowed {
		logging.Debug(ctx, fmt.Sprintf("UnitSyncController: the backup has no units, but %s -> keep it", reason))
		return nil
	}

	logging.Info(ctx, "deleting the backup", "reason", "none of its velero unit backups exists anymore")
	if err := c.client.Delete(ctx, backup); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete cloudogu backup without provider backups: %w", err)
	}
	return nil
}

func (c *UnitSyncController) createSyncedBackup(ctx context.Context, key types.NamespacedName) (*backupv1.Backup, error) {
	backup := &backupv1.Backup{
		Name:       key.Name,
		Namespace:  key.Namespace,
		Labels:     copyDefaultLabels(),
		Finalizers: []string{backupv1.BackupFinalizer},
		Spec: backupv1.BackupSpec{
			Provider:           backupv1.ProviderVelero,
			SyncedFromProvider: true,
		},
	}

	// An already existing backup is synchronized with the next event.
	if err := c.client.Create(ctx, backup); err != nil {
		return nil, fmt.Errorf("create cloudogu backup for velero unit backups: %w", err)
	}

	logging.Info(ctx, "created the backup", "reason", "its velero unit backups exist")
	return backup, nil
}

// syncStatus recomputes the status from the terminated units. The status can not be written on creation, so it is
// always patched separately. It is only patched if it changes.
func (c *UnitSyncController) syncStatus(ctx context.Context, backup *backupv1.Backup, expectedState state.BackupState, terminatedUnits []velerov1.Backup) error {
	update, succeeded, err := syncedStatusUpdate(ctx, backup, expectedState, terminatedUnits)
	if err != nil {
		return err
	}

	patched, err := patchStatusIfChanged(ctx, c.client, backup, update)
	if err != nil {
		return fmt.Errorf("patch status of synchronized backup: %w", err)
	}

	if patched {
		logging.Info(ctx, "synchronized the backup status from the velero unit backups", "succeeded", succeeded.Status, "reason", succeeded.Reason)
	} else {
		logging.Debug(ctx, "UnitSyncController: the backup status is up to date")
	}
	return nil
}

// syncedStatusUpdate returns the status of a synchronized backup. Only terminated units are passed, so expected units
// which are not passed are missing. A synchronized backup is always terminated: it succeeded if all expected units
// succeeded and failed otherwise. A missing unit counts as failed, it gets its real state when it appears.
func syncedStatusUpdate(
	ctx context.Context,
	backup *backupv1.Backup,
	expectedState state.BackupState,
	terminatedUnits []velerov1.Backup,
) (statusUpdate, metav1.Condition, error) {
	completionState, unitStatusUpdate, err := determineUnitCompletion(ctx, backup, terminatedUnits, expectedState)
	if err != nil {
		return nil, metav1.Condition{}, fmt.Errorf("determine unit status of synchronized backup: %w", err)
	}

	succeeded := metav1.Condition{
		Type:    backupv1.ConditionSucceeded,
		Status:  metav1.ConditionTrue,
		Reason:  reasonVeleroStatusSynced,
		Message: "The succeeded backup status was synchronized from the Velero backups of all units.",
	}
	if completionState != unitsSucceeded {
		succeeded.Status = metav1.ConditionFalse
		succeeded.Reason = reasonVeleroBackupFailed
		succeeded.Message = "At least one unit of the synchronized backup failed or is missing."
	}

	// Set providerSucceeded and Succeeded together to keep the guards working correctly
	providerSucceeded := succeeded
	providerSucceeded.Type = backupv1.ConditionProviderSucceeded

	prepared := metav1.Condition{
		Type:    backupv1.ConditionPrepared,
		Status:  metav1.ConditionTrue,
		Reason:  reasonVeleroStatusSynced,
		Message: "The backup already exists in Velero.",
	}

	start, completion := unitTimestamps(terminatedUnits)

	return func(status *backupv1.BackupStatus) {
		unitStatusUpdate(status)
		status.BlueprintID = expectedState.BlueprintId
		status.BackupCoverage = expectedState.Coverage
		status.StartTimestamp = start
		status.CompletionTimestamp = completion
		meta.SetStatusCondition(&status.Conditions, prepared)
		meta.SetStatusCondition(&status.Conditions, providerSucceeded)
		meta.SetStatusCondition(&status.Conditions, succeeded)
	}, succeeded, nil
}

// isProviderBackupTerminated reports whether the provider backup completed or failed. Running provider backups and
// provider backups which are being deleted are not terminated.
func isProviderBackupTerminated(providerBackup *velerov1.Backup) bool {
	return hasProviderBackupSucceeded(providerBackup) || hasProviderBackupFailed(providerBackup)
}

// backupRequestOfUnit maps the event of a unit to its Cloudogu backup. The delete event contains the last known
// state of the unit, so this works on deletion, too.
func backupRequestOfUnit(_ context.Context, obj client.Object) []reconcile.Request {
	backupName := obj.GetAnnotations()[backupv1.BackupAnnotationKey]
	if backupName == "" {
		return nil
	}
	return []reconcile.Request{{Namespace: obj.GetNamespace(), Name: backupName}}
}

// SetupWithManager sets up the controller with the Manager. It watches only unit backups; legacy provider backups
// are left to the VeleroBackupController.
func (c *UnitSyncController) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("velero-unit-backup-sync").
		Watches(
			&velerov1.Backup{},
			handler.EnqueueRequestsFromMapFunc(backupRequestOfUnit),
			builder.WithPredicates(predicate.NewPredicateFuncs(isUnitBackup)),
		).
		Complete(c)
}

func isUnitBackup(obj client.Object) bool {
	return !isLegacyBackup(obj)
}
