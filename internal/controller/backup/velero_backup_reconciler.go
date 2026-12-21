package backup

import (
	"context"
	"fmt"
	"maps"
	"slices"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/cloudogu/k8s-backup-operator/internal/annotations"
	"github.com/cloudogu/k8s-backup-operator/internal/logging"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type defaultVeleroBackupReconciler struct {
	client client.Client
}

func NewVeleroBackupReconciler(client client.Client) *defaultVeleroBackupReconciler {
	return &defaultVeleroBackupReconciler{client: client}
}

// ensureBackupSynced creates the Cloudogu backup of the legacy velero backup if it is missing and synchronizes its
// status. Locally created backups and backups which are being deleted are not touched.
func (r *defaultVeleroBackupReconciler) ensureBackupSynced(ctx context.Context, veleroBackup *velerov1.Backup) error {
	backup := &backupv1.Backup{}
	err := r.client.Get(ctx, client.ObjectKeyFromObject(veleroBackup), backup)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("get cloudogu backup: %w", err)
	}
	if apierrors.IsNotFound(err) {
		backup, err = r.createSyncedBackup(ctx, veleroBackup)
		if err != nil {
			return err
		}
	}

	if !backup.Spec.SyncedFromProvider || !backup.DeletionTimestamp.IsZero() {
		return nil
	}

	return r.syncStatus(ctx, backup, veleroBackup)
}

func (r *defaultVeleroBackupReconciler) createSyncedBackup(ctx context.Context, veleroBackup *velerov1.Backup) (*backupv1.Backup, error) {
	backup := &backupv1.Backup{
		Name:        veleroBackup.Name,
		Namespace:   veleroBackup.Namespace,
		Labels:      copyDefaultLabels(),
		Annotations: annotations.GetBackupAnnotations(veleroBackup.ObjectMeta),
		Finalizers:  []string{backupv1.BackupFinalizer},
		Spec: backupv1.BackupSpec{
			Provider:           backupv1.ProviderVelero,
			SyncedFromProvider: true,
		},
	}

	if err := r.client.Create(ctx, backup); err != nil {
		return nil, fmt.Errorf("create cloudogu backup: %w", err)
	}

	return backup, nil
}

// syncStatus writes the status of the velero backup to the synchronized backup. The status can not be written on
// creation, so it is always patched separately. It is only patched if it changes. Every change of the velero backup
// triggers an event, so a running velero backup needs no requeue.
func (r *defaultVeleroBackupReconciler) syncStatus(ctx context.Context, backup *backupv1.Backup, veleroBackup *velerov1.Backup) error {
	prepared := metav1.Condition{
		Type:    backupv1.ConditionPrepared,
		Status:  metav1.ConditionTrue,
		Reason:  reasonVeleroStatusSynced,
		Message: "The backup already exists in Velero.",
	}
	succeeded, report := veleroStatusSyncOutcome(veleroBackup.Status.Phase)

	// Set providerSucceeded and Succeeded together to keep the guards working correctly
	providerSucceeded := succeeded
	providerSucceeded.Type = backupv1.ConditionProviderSucceeded

	patched, err := patchStatusIfChanged(ctx, r.client, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, prepared)
		meta.SetStatusCondition(&status.Conditions, providerSucceeded)
		meta.SetStatusCondition(&status.Conditions, succeeded)

		if veleroBackup.Status.StartTimestamp != nil {
			status.StartTimestamp = *veleroBackup.Status.StartTimestamp
		}
		if veleroBackup.Status.CompletionTimestamp != nil {
			status.CompletionTimestamp = *veleroBackup.Status.CompletionTimestamp
		}
	})
	if err != nil {
		return fmt.Errorf("patch backup status synchronized from Velero: %w", err)
	}

	if patched {
		logging.Info(ctx, report, "phase", veleroBackup.Status.Phase)
	}
	return nil
}

func veleroStatusSyncOutcome(phase velerov1.BackupPhase) (metav1.Condition, string) {
	succeeded := metav1.Condition{
		Type:   backupv1.ConditionSucceeded,
		Status: metav1.ConditionUnknown,
	}
	switch {
	case phase == velerov1.BackupPhaseCompleted:
		succeeded.Status = metav1.ConditionTrue
		succeeded.Reason = reasonVeleroStatusSynced
		succeeded.Message = "The succeeded backup status was synchronized from Velero."
		return succeeded, "synchronized the succeeded velero backup status"
	case slices.Contains(veleroBackupFailedPhases, phase):
		succeeded.Status = metav1.ConditionFalse
		succeeded.Reason = reasonVeleroBackupFailed
		succeeded.Message = fmt.Sprintf("The Velero backup failed in phase %s.", phase)
		return succeeded, "synchronized the failed velero backup status"
	default:
		succeeded.Reason = reasonVeleroBackupRunning
		succeeded.Message = fmt.Sprintf("The Velero backup is in phase %s.", phase)
		return succeeded, "waiting for the synchronized velero backup to complete"
	}
}

func (r *defaultVeleroBackupReconciler) deleteBackupIfExists(ctx context.Context, key client.ObjectKey) error {
	backup := &backupv1.Backup{}
	if err := r.client.Get(ctx, key, backup); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get cloudogu backup: %w", err)
	}

	if err := r.ensureDeleteBackupRequestExists(ctx, key); err != nil {
		return err
	}

	// Do not delete canceled backups, they stay for failure history, whereas its provider backup is always deleted.
	if meta.IsStatusConditionTrue(backup.Status.Conditions, backupv1.ConditionCanceled) {
		return nil
	}

	if err := r.client.Delete(ctx, backup); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete cloudogu backup: %w", err)
	}

	return nil
}

func (r *defaultVeleroBackupReconciler) ensureDeleteBackupRequestExists(ctx context.Context, key client.ObjectKey) error {
	deleteRequest := &velerov1.DeleteBackupRequest{}
	if err := r.client.Get(ctx, key, deleteRequest); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get velero delete backup request: %w", err)
	}

	deleteRequest = &velerov1.DeleteBackupRequest{
		Name:      key.Name,
		Namespace: key.Namespace,
		Spec: velerov1.DeleteBackupRequestSpec{
			BackupName: key.Name,
		},
	}
	if err := r.client.Create(ctx, deleteRequest); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create velero delete backup request: %w", err)
	}

	return nil
}

func copyDefaultLabels() map[string]string {
	labels := make(map[string]string, len(defaultLabels))
	maps.Copy(labels, defaultLabels)
	return labels
}
