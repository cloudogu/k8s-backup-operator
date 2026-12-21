package backup

import (
	"context"
	"encoding/json/v2"
	"fmt"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/cloudogu/k8s-backup-operator/internal/logging"
	veleroprovider "github.com/cloudogu/k8s-backup-operator/internal/provider/velero"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ensureCanceledProviderBackupStatus writes inconsistent for timed-out units into the backup status.
func (c *defaultReconciler) ensureCanceledProviderBackupStatus(ctx context.Context, backup *backupv1.Backup) (action, error) {
	providerBackupList := &velerov1.BackupList{}
	if err := c.client.List(ctx, providerBackupList, client.InNamespace(backup.Namespace),
		client.MatchingLabels{backupv1.BackupLabelKey: backup.GetTruncatedName()}); err != nil {
		return Abort, fmt.Errorf("list velero backups of the canceled backup %s: %w", backup.Name, err)
	}

	retryTimeLimit, err := c.retryTimeLimitGetter.GetRetryLimit(ctx)
	if err != nil {
		return Abort, fmt.Errorf("get backup retry time limit: %w", err)
	}

	var statusPatches []func(status *backupv1.BackupStatus)
	for _, providerBackup := range providerBackupList.Items {
		if !providerBackup.DeletionTimestamp.IsZero() {
			// ignore provider backups that are being deleted
			continue
		}
		if providerBackup.Status.StartTimestamp == nil {
			// the backup should already have been deleted on cancellation
			logging.Debug(ctx, "provider backup has not started yet, deleting",
				"providerBackup", providerBackup.Name)
			if _, err := veleroprovider.CreateVeleroDeleteBackupRequestIfNotExists(ctx, c.client, &providerBackup); err != nil {
				c.recorder.Eventf(backup, &providerBackup, corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteProviderBackup, "Failed to create provider delete request for cancelled backup")
				return Abort, fmt.Errorf("delete not started cancelled provider backup %s: %w", providerBackup.Name, err)
			}
			continue
		}
		if providerBackup.Status.CompletionTimestamp == nil {
			logging.Info(ctx, "Cannot determine timeout for provider backup with unset start- or completion-timestamp",
				"backup", backup.Name, "providerBackup", providerBackup.Name)
			continue
		}

		if _, ok := providerBackup.Labels[backupv1.BackupTypeLabelKey]; !ok {
			logging.Info(ctx, "Skip provider backup without backup type label",
				"backup", backup.Name, "providerBackup", providerBackup.Name)
			continue
		}

		// if timed out -> write inconsistent status
		if providerBackup.Status.CompletionTimestamp.Sub(providerBackup.Status.StartTimestamp.Time) > retryTimeLimit &&
			isTimedOutUnitTerminal(ctx, backup.Status, providerBackup) {
			statusPatches = append(statusPatches, inconsistentStatusPatch(providerBackup))
		}
	}

	if len(statusPatches) > 0 {
		if err = c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
			for _, statusPatch := range statusPatches {
				statusPatch(status)
			}
		}); err != nil {
			return Abort, fmt.Errorf("patch status for canceled backup: %w", err)
		}
	}

	return Next, nil
}

func inconsistentStatusPatch(providerBackup velerov1.Backup) func(status *backupv1.BackupStatus) {
	return func(status *backupv1.BackupStatus) {
	unitTypeSwitch:
		switch backupv1.UnitType(providerBackup.Labels[backupv1.BackupTypeLabelKey]) {
		case backupv1.UnitTypeDogu:
			doguName := providerBackup.Labels[backupv1.DoguNameLabelKey]
			for i, unitStatus := range status.Dogus {
				if unitStatus.Name == doguName {
					status.Dogus[i].UnitStatus = modifyInconsistentUnitStatus(status.Dogus[i].UnitStatus, providerBackup)
					break unitTypeSwitch
				}
			}
			// unit status not found -> add it
			status.Dogus = append(status.Dogus, backupv1.DoguUnitStatus{
				Name:    doguName,
				Version: providerBackup.Labels[backupv1.DoguVersionLabelKey],
				UnitStatus: modifyInconsistentUnitStatus(
					backupv1.UnitStatus{ProviderRef: &backupv1.ProviderRef{Name: providerBackup.Name}},
					providerBackup),
			})
		case backupv1.UnitTypeDoguV2:
			if status.V2Dogus == nil {
				status.V2Dogus = &backupv1.V2DogusUnitStatus{}
			}
			status.V2Dogus.UnitStatus = modifyInconsistentUnitStatus(status.V2Dogus.UnitStatus, providerBackup)
		case backupv1.UnitTypeGlobalConfig:
			if status.GlobalConfig == nil {
				status.GlobalConfig = &backupv1.GlobalConfigStatus{}
			}
			status.GlobalConfig.UnitStatus = modifyInconsistentUnitStatus(status.GlobalConfig.UnitStatus, providerBackup)
		case backupv1.UnitTypeComponents:
			if status.Components == nil {
				status.Components = &backupv1.ComponentsUnitStatus{}
			}
			status.Components.UnitStatus = modifyInconsistentUnitStatus(status.Components.UnitStatus, providerBackup)
		}
	}
}

func modifyInconsistentUnitStatus(status backupv1.UnitStatus, providerBackup velerov1.Backup) backupv1.UnitStatus {
	currentStatus, completionState := unitStatusFromProviderBackup(&providerBackup)
	if completionState == unitsSucceeded {
		status.State = backupv1.UnitStateInconsistent
		status.Reason = reasonTimeWindowExpiredBackupInconsistent
		status.Message = messageUnitFinishedAfterTimeout
	} else {
		status = currentStatus
	}
	return status
}

func isTimedOutUnitTerminal(ctx context.Context, backupStatus backupv1.BackupStatus, providerBackup velerov1.Backup) bool {
	switch backupv1.UnitType(providerBackup.Labels[backupv1.BackupTypeLabelKey]) {
	case backupv1.UnitTypeDogu:
		doguName := providerBackup.Labels[backupv1.DoguNameLabelKey]
		for _, unitStatus := range backupStatus.Dogus {
			if unitStatus.Name == doguName {
				return isTimedOutUnitStatusTerminal(unitStatus.UnitStatus)
			}
		}
		// Unit not found in backup status -> add it later
		return false
	case backupv1.UnitTypeDoguV2:
		if backupStatus.V2Dogus == nil {
			return false
		}
		return isTimedOutUnitStatusTerminal(backupStatus.V2Dogus.UnitStatus)
	case backupv1.UnitTypeGlobalConfig:
		if backupStatus.GlobalConfig == nil {
			return false
		}
		return isTimedOutUnitStatusTerminal(backupStatus.GlobalConfig.UnitStatus)
	case backupv1.UnitTypeComponents:
		if backupStatus.Components == nil {
			return false
		}
		return isTimedOutUnitStatusTerminal(backupStatus.Components.UnitStatus)
	default:
		logging.Info(ctx, "Unit does not match any known unit type, ignoring it",
			"providerBackup", providerBackup.Name,
			"unitType", backupv1.UnitType(providerBackup.Labels[backupv1.BackupTypeLabelKey]))
		return true
	}
}

func isTimedOutUnitStatusTerminal(status backupv1.UnitStatus) bool {
	switch status.State {
	case backupv1.UnitStateInconsistent, backupv1.UnitStateFailed:
		return true
	default:
		return false
	}
}

// ensureBackupIsCanceledAfterTimeWindowExpired ensures that the backup is canceled after the time window has expired.
func (c *defaultReconciler) ensureBackupIsCanceledAfterTimeWindowExpired(ctx context.Context, backup *backupv1.Backup) (action, error) {
	timeWindowHasExpired, err := c.hasTimeWindowExpired(ctx, backup)
	if err != nil {
		return Abort, err
	}

	if !timeWindowHasExpired {
		logging.Debug(ctx, "ensureBackupIsCanceledAfterTimeWindowExpired: time window has not expired -> Canceled = False, NEXT")

		patchErr := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
			meta.SetStatusCondition(&status.Conditions, metav1.Condition{
				Type:    backupv1.ConditionCanceled,
				Status:  metav1.ConditionFalse,
				Reason:  reasonTimeWindowNotExpired,
				Message: "The time window has not expired.",
			})
		})
		if patchErr != nil {
			return Abort, fmt.Errorf("patch status of backup %s to mark the canceled condition as 'time window not expired': %w", backup.Name, patchErr)
		}
		return Next, nil
	}

	return c.handleTimeWindowExpired(ctx, backup)
}

func (c *defaultReconciler) handleTimeWindowExpired(ctx context.Context, backup *backupv1.Backup) (action, error) {
	providerBackupList := &velerov1.BackupList{}
	backupHasStarted := !backup.Status.StartTimestamp.IsZero()
	if backupHasStarted {
		if err := c.client.List(ctx, providerBackupList, client.InNamespace(backup.Namespace), client.MatchingLabels{backupv1.BackupLabelKey: backup.GetTruncatedName()}); err != nil {
			return Abort, fmt.Errorf("list velero backups of the canceled backup %s: %w", backup.Name, err)
		}
	}

	var units []backupv1.UnitIdentifier
	for _, providerBackup := range providerBackupList.Items {
		if units == nil {
			if unitsRaw, ok := providerBackup.Annotations[backupv1.UnitsAnnotationKey]; ok {
				if err := json.Unmarshal([]byte(unitsRaw), &units); err != nil {
					return Abort, fmt.Errorf("unmarshal units annotation for cancelled provider backup %s: %w", providerBackup.Name, err)
				}
			}
		}
		if providerBackup.Status.StartTimestamp.IsZero() {
			logging.Debug(ctx, "provider backup has not started yet, deleting", "providerBackup", providerBackup.Name)
			if _, err := veleroprovider.CreateVeleroDeleteBackupRequestIfNotExists(ctx, c.client, &providerBackup); err != nil {
				c.recorder.Eventf(backup, &providerBackup, corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteProviderBackup, "Failed to create provider delete request for cancelled backup")
				return Abort, fmt.Errorf("delete not started cancelled provider backup %s: %w", providerBackup.Name, err)
			}
		}
	}

	statusPatch := cancellationBackupStatusPatch(ctx, units, providerBackupList.Items)
	return c.writeCanceledStatusAndRetry(ctx, backup, statusPatch)
}

func cancellationBackupStatusPatch(ctx context.Context, units []backupv1.UnitIdentifier, providerBackups []velerov1.Backup) func(*backupv1.BackupStatus) {
	providerBackupByIdentifier := make(map[backupv1.UnitIdentifier]*velerov1.Backup, len(providerBackups))
	for _, providerBackup := range providerBackups {
		unitType, ok := providerBackup.Labels[backupv1.BackupTypeLabelKey]
		if !ok {
			logging.Debug(ctx, "provider backup has no type label, skipping",
				"providerBackup", providerBackup.Name)
			continue
		}

		// not started backup gets deleted, so treat it as missing
		if providerBackup.Status.StartTimestamp.IsZero() {
			continue
		}

		// is empty if label does not exist
		doguName := providerBackup.Labels[backupv1.DoguNameLabelKey]
		providerBackupByIdentifier[backupv1.UnitIdentifier{
			Type: backupv1.UnitType(unitType),
			Name: doguName,
		}] = &providerBackup
	}
	return func(status *backupv1.BackupStatus) {
		for _, includedUnit := range units {
			providerBackup := providerBackupByIdentifier[includedUnit]
			writeCancellationStatusForUnit(ctx, includedUnit, providerBackup, status)
		}
	}
}

func writeCancellationStatusForUnit(
	ctx context.Context,
	unit backupv1.UnitIdentifier,
	providerBackup *velerov1.Backup,
	status *backupv1.BackupStatus,
) {
	unitStatus := backupv1.UnitStatus{
		State:       backupv1.UnitStateMissing,
		Reason:      reasonTimeWindowExpired,
		Message:     messageUnitCancelledOnTimeout,
		ProviderRef: nil,
	}
	if providerBackup != nil {
		unitStatus, _ = unitStatusFromProviderBackup(providerBackup)
	}

unitTypeSwitch:
	switch unit.Type {
	case backupv1.UnitTypeDogu:
		for i, dogu := range status.Dogus {
			if dogu.Name == unit.Name {
				status.Dogus[i].UnitStatus = unitStatus
				break unitTypeSwitch
			}
		}
		// best-effort; version is empty if provider backup doesn't exit
		var version string
		if providerBackup != nil {
			version = providerBackup.Labels[backupv1.DoguVersionLabelKey]
		}
		status.Dogus = append(status.Dogus,
			backupv1.DoguUnitStatus{UnitStatus: unitStatus, Name: unit.Name, Version: version})
	case backupv1.UnitTypeDoguV2:
		if status.V2Dogus == nil {
			status.V2Dogus = &backupv1.V2DogusUnitStatus{}
		}
		status.V2Dogus.UnitStatus = unitStatus
	case backupv1.UnitTypeGlobalConfig:
		if status.GlobalConfig == nil {
			status.GlobalConfig = &backupv1.GlobalConfigStatus{}
		}
		status.GlobalConfig.UnitStatus = unitStatus
	case backupv1.UnitTypeComponents:
		if status.Components == nil {
			status.Components = &backupv1.ComponentsUnitStatus{}
		}
		status.Components.UnitStatus = unitStatus
	default:
		logging.Info(ctx, "Unit does not match any known unit type, ignoring it", "unitType", unit.Type)
	}
}

func (c *defaultReconciler) writeCanceledStatusAndRetry(ctx context.Context, backup *backupv1.Backup, statusPatch func(*backupv1.BackupStatus)) (action, error) {
	if err := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		statusPatch(status)
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type:    backupv1.ConditionCanceled,
			Status:  metav1.ConditionTrue,
			Reason:  reasonTimeWindowExpired,
			Message: "The time window expired. Some provider backups might still run and backup inconsistent state.",
		})
	}); err != nil {
		return Abort, fmt.Errorf("patch status of backup %s to mark the canceled condition as 'time window expired': %w", backup.Name, err)
	}

	logging.Info(ctx, "canceled the backup", "reason", "the time window expired")
	c.recorder.Eventf(backup, nil, corev1.EventTypeWarning, reasonTimeWindowExpired, actionCancelBackup,
		"Backup is being canceled - started provider backups might still be running")
	// Retry with Canceled=true to finalize.
	logging.Debug(ctx, "Retrying backup reconciliation", "reason", "the canceled backup run must be finalized")
	return Retry, nil
}

func (c *defaultReconciler) hasTimeWindowExpired(ctx context.Context, backup *backupv1.Backup) (bool, error) {
	backupRetryTimeLimit, err := c.retryTimeLimitGetter.GetRetryLimit(ctx)
	if err != nil {
		return false, fmt.Errorf("get backup retry time limit: %w", err)
	}

	return c.clock.Now().Sub(backup.CreationTimestamp.Time) > backupRetryTimeLimit, nil
}
