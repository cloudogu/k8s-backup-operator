package backup

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/cloudogu/k8s-backup-operator/internal/logging"
	veleroprovider "github.com/cloudogu/k8s-backup-operator/internal/provider/velero"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func (c *defaultReconciler) ensureProviderBackupDeleted(ctx context.Context, backup *backupv1.Backup) (action, error) {
	if !backup.DeletionTimestamp.IsZero() {
		return c.ensureDeletingProviderBackup(ctx, backup)
	}

	logging.Debug(ctx, "ensureProviderBackupDeleted: backup is not deleted -> mark backup as not deleting, NEXT")

	patchErr := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type:    backupv1.ConditionDeleting,
			Status:  metav1.ConditionFalse,
			Reason:  reasonBackupNotDeleting,
			Message: "Backup is not deleting.",
		})
	})
	if patchErr != nil {
		return Abort, fmt.Errorf("patch condition to mark backup as not deleting: %w", patchErr)
	}
	return Next, nil
}

func (c *defaultReconciler) ensureDeletingProviderBackup(ctx context.Context, backup *backupv1.Backup) (action, error) {
	providerBackupList := &velerov1.BackupList{}
	if err := c.client.List(ctx, providerBackupList, client.InNamespace(backup.Namespace), client.MatchingLabels{backupv1.BackupLabelKey: backup.GetTruncatedName()}); err != nil {
		c.recorder.Eventf(backup, nil, corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteBackup, "Failed to list provider unit backups")
		return Abort, fmt.Errorf("list velero unit backups for deletion of %s: %w", backup.Name, err)
	}

	legacyProviderBackup, err := veleroprovider.GetBackup(ctx, c.client, backup.Namespace, backup.Name)
	if err != nil {
		c.recorder.Eventf(backup, nil, corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteBackup, "Failed to get legacy provider backup")
		return Abort, fmt.Errorf("get the velero legacy backup resource for deletion of %s: %w", backup.Name, err)
	}

	providerBackups := providerBackupList.Items
	if legacyProviderBackup != nil {
		providerBackups = append(providerBackups, *legacyProviderBackup)
	}

	if len(providerBackups) == 0 {
		return c.finalizeProviderBackupDeletion(ctx, backup)
	}

	return c.deleteProviderBackups(ctx, backup, providerBackups)
}

func (c *defaultReconciler) finalizeProviderBackupDeletion(ctx context.Context, backup *backupv1.Backup) (action, error) {
	logging.Debug(ctx, "ensureProviderBackupDeleted: backup is deleted and provider backup not found -> remove finalizer, ABORT")

	controllerutil.RemoveFinalizer(backup, backupv1.BackupFinalizer)
	if err := c.client.Update(ctx, backup); err != nil {
		c.recorder.Eventf(backup, nil, corev1.EventTypeWarning, reasonBackupDeletingFailed, actionDeleteBackup, "Failed to remove backup finalizer")
		return Abort, fmt.Errorf("update backup after removing finalizer: %w", err)
	}
	// Removing the finalizer releases the backup for deletion, so this is the last point at
	// which the deletion can be reported.
	logging.Info(ctx, "deleted the backup")
	// This is for the sake of completeness only - the object will be gone
	c.recorder.Eventf(backup, nil, corev1.EventTypeNormal, reasonBackupDeleting, actionDeleteBackup, "Removed finalizer - deletion completed")
	return Abort, nil
}

func (c *defaultReconciler) deleteProviderBackups(
	ctx context.Context,
	backup *backupv1.Backup,
	providerBackups []velerov1.Backup,
) (action, error) {
	var inProgressProviderBackups []string
	var errs []error
	var reason string
	var messages []string
	for _, providerBackup := range providerBackups {
		if isProviderBackupInProgress(&providerBackup) {
			reason = reasonWaitingForProviderBackupCompletion
			inProgressProviderBackups = append(inProgressProviderBackups, providerBackup.Name)
			c.recorder.Eventf(backup, &providerBackup, corev1.EventTypeNormal, reasonProviderBackupDeletion, actionDeleteProviderBackup, "Waiting for the provider backup to complete")
			if err := veleroprovider.DeleteVeleroDeleteBackupRequestIfExists(ctx, c.client, &providerBackup); err != nil {
				errs = append(errs, err)
			}

			continue
		}

		c.recorder.Eventf(backup, &providerBackup, corev1.EventTypeNormal, reasonProviderBackupDeletion, actionDeleteProviderBackup, "The provider backup deletion is still in progress")
		unitReason, unitMessage, err := c.ensureProviderBackupDeletionRequested(ctx, backup, &providerBackup)
		if err != nil {
			errs = append(errs, err)
			continue
		}

		// priority is reasonWaitingForProviderBackupCompletion > reasonBackupDeleting > reasonProviderBackupDeletionRetried
		if reason == "" || reason == reasonProviderBackupDeletionRetried {
			reason = unitReason
		}
		messages = append(messages, unitMessage)
	}
	if len(inProgressProviderBackups) > 0 {
		messages = slices.Insert(messages, 0, fmt.Sprintf("Waiting for the following provider backups to complete before deleting them: %v", inProgressProviderBackups))
	}

	if len(errs) > 0 {
		messages = slices.Insert(messages, 0, fmt.Sprintf("Errors: %q", errs), "")
	}

	deleting := metav1.Condition{
		Type:    backupv1.ConditionDeleting,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: strings.Join(messages, "\n"),
	}
	patchErr := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, deleting)
	})
	if patchErr != nil {
		errs = append(errs, fmt.Errorf("patch conditions for backup deletion: %w", patchErr))
	}

	logging.Debug(ctx, "Retrying backup reconciliation", "reason", "the provider backup deletion is still in progress")
	return Retry, errors.Join(errs...)
}

func (c *defaultReconciler) ensureProviderBackupDeletionRequested(
	ctx context.Context,
	backup *backupv1.Backup,
	providerBackup *velerov1.Backup,
) (reason string, message string, err error) {
	deleteReq, err := veleroprovider.CreateVeleroDeleteBackupRequestIfNotExists(ctx, c.client, providerBackup)
	if err != nil {
		c.recorder.Eventf(backup, providerBackup, corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteProviderBackup, "Failed to create provider delete request")
		return "", "", err
	}

	// A processed delete request whose provider backup still exists did not achieve its goal:
	// Velero keeps such a request with its errors instead of removing it together with the backup.
	// Waiting for it would wait forever, so it is dropped here and recreated on the next pass.
	if deleteReq.Status.Phase == velerov1.DeleteBackupRequestPhaseProcessed {
		message, err = c.retryProviderBackupDeletionRequest(ctx, backup, providerBackup, deleteReq)
		return reasonProviderBackupDeletionRetried, message, err
	}

	// The delete request carries the provider errors of a deletion that cannot finish. They
	// are reported here because they are otherwise only visible on the delete request itself.
	logging.Debug(ctx, "waiting for the velero backup to be deleted",
		"providerBackup", providerBackup.Name,
		"phase", deleteReq.Status.Phase,
		"providerErrors", deleteReq.Status.Errors,
	)

	message = fmt.Sprintf("Provider backup %s is deleting (phase: %s)", providerBackup.Name, deleteReq.Status.Phase)
	return reasonBackupDeleting, message, nil
}

// retryProviderBackupDeletionRequest drops a delete request the provider processed without deleting
// the backup. The next reconciliation recreates it, so the wait for the deletion stays meaningful.
func (c *defaultReconciler) retryProviderBackupDeletionRequest(
	ctx context.Context,
	backup *backupv1.Backup,
	providerBackup *velerov1.Backup,
	deleteReq *velerov1.DeleteBackupRequest,
) (message string, err error) {
	if err := veleroprovider.DeleteVeleroDeleteBackupRequestIfExists(ctx, c.client, providerBackup); err != nil {
		c.recorder.Eventf(backup, providerBackup, corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteProviderBackup, "Failed to delete the processed provider delete request")
		return "", err
	}

	logging.Debug(ctx, "deleting velero backup deletion request",
		"providerBackup", providerBackup.Name,
		"reason", "the request was processed but the velero backup still exists",
		"providerErrors", deleteReq.Status.Errors,
	)
	message = fmt.Sprintf("The provider processed the deletion request for %s without deleting the backup (provider errors: %s)", providerBackup.Name, formatProviderErrors(deleteReq.Status.Errors))
	c.recorder.Eventf(backup, providerBackup, corev1.EventTypeWarning, reasonProviderBackupDeletionRetried, actionDeleteProviderBackup, message)
	return message, nil
}

func formatProviderErrors(providerErrors []string) string {
	if len(providerErrors) == 0 {
		return "none reported"
	}
	return strings.Join(providerErrors, "; ")
}
