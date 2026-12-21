package backup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	backupApply "github.com/cloudogu/k8s-backup-lib/applyconfiguration/api/v1"
	"github.com/cloudogu/k8s-backup-operator/internal/conditions"
	"github.com/cloudogu/k8s-backup-operator/internal/controller/backup/state"
	"github.com/cloudogu/k8s-backup-operator/internal/logging"
	veleroprovider "github.com/cloudogu/k8s-backup-operator/internal/provider/velero"
	componentv1 "github.com/cloudogu/k8s-component-lib/api/v1"
	doguv3 "github.com/cloudogu/k8s-dogu-lib/v3/api/v3beta1"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	reasonMaintenanceModesIsNotActive            = "MaintenanceModesIsNotActive"
	reasonMaintenanceModesStatusFailed           = "MaintenanceModesStatusFailed"
	reasonMaintenanceModesActivation             = "MaintenanceModesActivation"
	reasonMaintenanceModesDeactivation           = "MaintenanceModesDeactivation"
	reasonMaintenanceModesActivationFailed       = "MaintenanceModesActivationFailed"
	reasonMaintenanceModesDeactivationFailed     = "MaintenanceModesDeactivationFailed"
	reasonProviderBackupResourceDoesNotExist     = "ProviderBackupResourceDoesNotExist"
	reasonProviderBackupCreationFailed           = "ProviderBackupCreationFailed"
	reasonProviderBackupInProgress               = "ProviderBackupInProgress"
	reasonProviderBackupUnknownStatus            = "ProviderBackupUnknownStatus"
	reasonOtherProviderBackupInProgress          = "OtherProviderBackupInProgress"
	reasonCanceledProviderBackupDeleted          = "CanceledProviderBackupDeleted"
	reasonProviderBackupsCreated                 = "ProviderBackupsCreated"
	reasonProviderBackupFailed                   = "ProviderBackupFailed"
	reasonProviderBackupDeletionFailed           = "ProviderBackupDeletionFailed"
	reasonProviderBackupDeletionRetried          = "ProviderBackupDeletionRetried"
	reasonProviderBackupDeletion                 = "ProviderBackupDeletion"
	reasonWaitingForProviderBackupCompletion     = "WaitingForProviderBackupCompletion"
	reasonProviderBackupSucceeded                = "ProviderBackupSucceeded"
	reasonBackupStarted                          = "BackupStarted"
	reasonBackupDeleting                         = "BackupDeleting"
	reasonBackupSucceeded                        = "BackupSucceeded"
	reasonBackupCanceled                         = "BackupCanceled"
	reasonBackupDeletingFailed                   = "BackupDeletingFailed"
	reasonBackupNotDeleting                      = "BackupNotDeleting"
	reasonTimeWindowNotExpired                   = "TimeWindowNotExpired"
	reasonTimeWindowExpiredBackupNotStarted      = "TimeWindowExpiredBackupNotStarted"
	reasonTimeWindowExpiredBackupInProgress      = "TimeWindowExpiredBackupInProgress"
	reasonTimeWindowExpiredProviderBackupMissing = "TimeWindowExpiredProviderBackupMissing"
	reasonTimeWindowExpiredBackupTerminated      = "TimeWindowExpiredBackupTerminated"
	reasonVeleroStatusSynced                     = "VeleroStatusSynced"
	reasonVeleroBackupRunning                    = "VeleroBackupRunning"
	reasonVeleroBackupFailed                     = "VeleroBackupFailed"
	reasonBackupLeaseAquired                     = "BackupLeaseAquired"
	reasonBackupLeaseFailed                      = "BackupLeaseFailed"
	reasonInvalidExclusions                      = "InvalidExclusions"
)

const (
	actionStartBackup               = "StartBackup"
	actionCancelBackup              = "CancelBackup"
	actionCompleteBackup            = "CompleteBackup"
	actionDeleteBackup              = "DeleteBackup"
	actionAcquireBackupLease        = "AcquireBackupLease"
	actionReleaseBackupLease        = "ReleaseBackupLease"
	actionDeleteProviderBackup      = "DeleteProviderBackup"
	actionCreateProviderBackup      = "CreateProviderBackup"
	actionCompleteProviderBackup    = "CompleteProviderBackup"
	actionCheckProviderReadiness    = "CheckProviderReadiness"
	actionValidateExclusions        = "ValidateExclusions"
	actionActivateMaintenanceMode   = "ActivateMaintenanceMode"
	actionDeactivateMaintenanceMode = "DeactivateMaintenanceMode"
)

const (
	maintenanceModeTitle = "Service temporary unavailable"
	maintenanceModeText  = "Backup in progress"
)

const (
	backupConfigMapName     = "k8s-backup-operator-backup-config"
	backupRetryTimeLimitKey = "retryTimeLimit"
)

var defaultLabels = map[string]string{
	"app":                      "ces",
	"k8s.cloudogu.com/part-of": "backup",
}

var veleroBackupIsRunningPhases = []velerov1.BackupPhase{
	velerov1.BackupPhaseNew,
	velerov1.BackupPhaseQueued,
	velerov1.BackupPhaseReadyToStart,
	velerov1.BackupPhaseInProgress,
	velerov1.BackupPhaseFinalizing,
	velerov1.BackupPhaseFinalizingPartiallyFailed,
	velerov1.BackupPhaseWaitingForPluginOperations,
	velerov1.BackupPhaseWaitingForPluginOperationsPartiallyFailed,
}

var veleroBackupFailedPhases = []velerov1.BackupPhase{
	velerov1.BackupPhaseFailedValidation,
	velerov1.BackupPhasePartiallyFailed,
	velerov1.BackupPhaseFailed,
}

type maintenanceGateway interface {
	isMaintenanceModeActive(ctx context.Context) (bool, error)
	activateMaintenanceMode(ctx context.Context, title string, text string) error
	deactivateMaintenanceMode(ctx context.Context) error
}

type Clock interface {
	Now() time.Time
}

type eventRecorder interface {
	events.EventRecorder
}

type backupStateCollector interface {
	Collect(ctx context.Context, backup *backupv1.Backup) (state.BackupState, error)
	// ListDogus returns all dogus of the namespace without applying the exclusions of a backup.
	ListDogus(ctx context.Context, namespace string) ([]doguv3.Dogu, error)
	// ListComponents returns all components of the namespace without applying the exclusions of a backup.
	ListComponents(ctx context.Context, namespace string) ([]componentv1.Component, error)
}

type defaultReconciler struct {
	client                 client.Client
	recorder               eventRecorder
	maintenanceGateway     maintenanceGateway
	clock                  Clock
	backupStorageName      string
	providerDeploymentName string
	stateCollector         backupStateCollector
}

func NewReconciler(client client.Client, recorder eventRecorder, maintenanceGateway maintenanceGateway, clock Clock, backupStorageName string, providerDeploymentName string) *defaultReconciler {
	return &defaultReconciler{
		client:                 client,
		recorder:               recorder,
		maintenanceGateway:     maintenanceGateway,
		clock:                  clock,
		backupStorageName:      backupStorageName,
		providerDeploymentName: providerDeploymentName,
		stateCollector:         state.NewCollector(client),
	}
}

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

// deletionScope tells the provider backup deletion whether the backup goes away with its provider
type deletionScope int

const (
	scopeBackupAndProviderBackup deletionScope = iota
	scopeProviderBackupOnly
)

// getDeletingCondition We have now two ways of deleting, provider and our backup or only provider.
// Only the former one is a deletion in the sense of the condition.
func (s deletionScope) getDeletingCondition(reason string, message string) metav1.Condition {
	status := metav1.ConditionTrue
	if s == scopeProviderBackupOnly {
		status = metav1.ConditionFalse
	}

	return metav1.Condition{
		Type:    backupv1.ConditionDeleting,
		Status:  status,
		Reason:  reason,
		Message: message,
	}
}

// getWaitAnchor names the relevant condition for determining the waiting time.
func (s deletionScope) getWaitAnchor() string {
	if s == scopeProviderBackupOnly {
		return backupv1.ConditionCanceled
	}
	return backupv1.ConditionDeleting
}

// getDeletionSubject names what is going away, so one message serves both scopes.
func (s deletionScope) getDeletionSubject() string {
	if s == scopeProviderBackupOnly {
		return "Provider backup of canceled backup is deleting"
	}
	return "Backup is deleting"
}

func (c *defaultReconciler) ensureDeletingProviderBackup(ctx context.Context, backup *backupv1.Backup) (action, error) {
	veleroBackup, err := veleroprovider.GetBackup(ctx, c.client, backup.Namespace, backup.Name)
	if err != nil {
		c.recorder.Eventf(backup, nil, corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteBackup, "Failed to get provider backup")
		return Abort, fmt.Errorf("get the velero backup resource to check if it exists: %w", err)
	}
	if veleroBackup == nil {
		return c.finalizeProviderBackupDeletion(ctx, backup)
	}

	return c.deleteProviderBackup(ctx, backup, veleroBackup, scopeBackupAndProviderBackup)
}

func (c *defaultReconciler) deleteProviderBackup(
	ctx context.Context,
	backup *backupv1.Backup,
	providerBackup *velerov1.Backup,
	scope deletionScope,
) (action, error) {
	if isProviderBackupInProgress(providerBackup) {
		return c.waitForProviderBackupBeforeDeletion(ctx, backup, providerBackup, scope)
	}

	return c.ensureProviderBackupDeletionRequested(ctx, backup, providerBackup, scope)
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

func (c *defaultReconciler) waitForProviderBackupBeforeDeletion(
	ctx context.Context,
	backup *backupv1.Backup,
	providerBackup *velerov1.Backup,
	scope deletionScope,
) (action, error) {
	if err := veleroprovider.DeleteVeleroDeleteBackupRequestIfExists(ctx, c.client, backup); err != nil {
		return Abort, err
	}

	deleting := scope.getDeletingCondition(
		reasonWaitingForProviderBackupCompletion,
		fmt.Sprintf("Waiting for the provider backup to complete before deleting it (phase: %s)", providerBackup.Status.Phase),
	)
	patchErr := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, deleting)
	})
	if patchErr != nil {
		return Abort, fmt.Errorf("patch conditions while waiting for provider backup completion: %w", patchErr)
	}
	c.recorder.Eventf(backup, providerBackup, corev1.EventTypeNormal, reasonProviderBackupDeletion, actionDeleteProviderBackup, "Waiting for the provider backup to complete")
	return Retry, nil
}

func (c *defaultReconciler) ensureProviderBackupDeletionRequested(
	ctx context.Context,
	backup *backupv1.Backup,
	providerBackup *velerov1.Backup,
	scope deletionScope,
) (action, error) {
	deleteReq, err := veleroprovider.CreateVeleroDeleteBackupRequestIfNotExists(ctx, c.client, backup)
	if err != nil {
		c.recorder.Eventf(backup, providerBackup, corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteProviderBackup, "Failed to create provider delete request")
		return Abort, err
	}
	// A processed delete request whose provider backup still exists did not achieve its goal:
	// Velero keeps such a request with its errors instead of removing it together with the backup.
	// Waiting for it would wait forever, so it is dropped here and recreated on the next pass.
	if deleteReq.Status.Phase == velerov1.DeleteBackupRequestPhaseProcessed {
		return c.retryProviderBackupDeletionRequest(ctx, backup, providerBackup, deleteReq, scope)
	}

	waited := conditions.ElapsedInCurrentStatus(backup.Status.Conditions, scope.getWaitAnchor(), c.clock.Now())
	deleting := scope.getDeletingCondition(
		reasonBackupDeleting,
		fmt.Sprintf("%s (phase: %s, running for %s)", scope.getDeletionSubject(), deleteReq.Status.Phase, conditions.FormatWaitDuration(waited)),
	)
	reportDeleting := conditions.WillChange(backup.Status.Conditions, deleting)

	if err := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, deleting)
	}); err != nil {
		return Abort, fmt.Errorf("patch conditions to mark backup as deleting: %w", err)
	}
	if reportDeleting {
		// The delete request carries the provider errors of a deletion that cannot finish. They
		// are reported here because they are otherwise only visible on the delete request itself.
		logging.Info(ctx, "waiting for the velero backup to be deleted",
			"phase", deleteReq.Status.Phase,
			"running for", conditions.FormatWaitDuration(waited),
			"providerErrors", deleteReq.Status.Errors,
		)
	}
	logging.Debug(ctx, "Retrying backup reconciliation", "reason", "the provider backup deletion is still in progress")
	c.recorder.Eventf(backup, providerBackup, corev1.EventTypeNormal, reasonProviderBackupDeletion, actionDeleteProviderBackup, "The provider backup deletion is still in progress")
	return Retry, nil
}

// retryProviderBackupDeletionRequest drops a delete request the provider processed without deleting
// the backup. The next reconciliation recreates it, so the wait for the deletion stays meaningful.
func (c *defaultReconciler) retryProviderBackupDeletionRequest(
	ctx context.Context,
	backup *backupv1.Backup,
	providerBackup *velerov1.Backup,
	deleteReq *velerov1.DeleteBackupRequest,
	scope deletionScope,
) (action, error) {
	if err := veleroprovider.DeleteVeleroDeleteBackupRequestIfExists(ctx, c.client, backup); err != nil {
		c.recorder.Eventf(backup, providerBackup, corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteProviderBackup, "Failed to delete the processed provider delete request")
		return Abort, err
	}

	deleting := scope.getDeletingCondition(
		reasonProviderBackupDeletionRetried,
		fmt.Sprintf("The provider processed the deletion request without deleting the backup (provider errors: %s)", formatProviderErrors(deleteReq.Status.Errors)),
	)

	report := conditions.WillChange(backup.Status.Conditions, deleting)

	if err := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, deleting)
	}); err != nil {
		return Abort, fmt.Errorf("patch conditions to retry the provider backup deletion: %w", err)
	}

	if report {
		logging.Info(ctx, "recreating the velero delete backup request",
			"reason", "the request was processed but the velero backup still exists",
			"providerErrors", deleteReq.Status.Errors,
		)
		c.recorder.Eventf(backup, providerBackup, corev1.EventTypeWarning, reasonProviderBackupDeletionRetried, actionDeleteProviderBackup, deleting.Message)
	}
	logging.Debug(ctx, "Retrying backup reconciliation", "reason", "the processed provider delete request must be recreated")
	return Retry, nil
}

func formatProviderErrors(providerErrors []string) string {
	if len(providerErrors) == 0 {
		return "none reported"
	}
	return strings.Join(providerErrors, "; ")
}

// ensureOrphanedBackupDeleted deletes a terminal backup whose provider backup has disappeared.
// A completed backup without providerBackup cannot be restored.
func (c *defaultReconciler) ensureOrphanedBackupDeleted(ctx context.Context, backup *backupv1.Backup) (action, error) {
	if allowed, reason := isOrphanDeletionAllowed(backup); !allowed {
		logging.Debug(ctx, fmt.Sprintf("ensureOrphanedBackupDeleted: %s -> NEXT", reason))
		return Next, nil
	}

	providerBackups := &velerov1.BackupList{}
	err := c.client.List(ctx, providerBackups, client.InNamespace(backup.Namespace))
	if err != nil {
		return Abort, fmt.Errorf("failed to list the velero unit backups to check if they still exists for cloudogu backup: %w", err)
	}

	if hasProviderBackup(backup, providerBackups.Items) {
		logging.Debug(ctx, "ensureOrphanedBackupDeleted: the provider backup still exists -> NEXT")
		return Next, nil
	}

	logging.Debug(ctx, "ensureOrphanedBackupDeleted: the provider backup is gone -> delete the backup, ABORT")
	logging.Info(ctx, "deleting the backup", "reason", "the velero backup it mirrors no longer exists")

	deleteErr := c.client.Delete(ctx, backup)
	if deleteErr != nil && !apierrors.IsNotFound(deleteErr) {
		c.recorder.Eventf(backup, nil, corev1.EventTypeWarning, reasonBackupDeletingFailed, actionDeleteBackup, "Failed to delete the backup of a missing provider backup")
		return Abort, fmt.Errorf("delete backup whose provider backup no longer exists: %w", deleteErr)
	}

	logging.Debug(ctx, "Retrying backup reconciliation", "reason", "the deletion of the backup must be finalized")
	return Retry, nil
}

// ensureCanceledProviderBackupDeleted deletes the provider backup a canceled run might leave behind.
// After canceling a backup, the provider backup will terminate itself. It might even complete, but
// will then be possibly inconsistent (because maintenance mode was already deactivated). So to prevent
// the restore of canceled backups the provider backups will be deleted after they terminate, while our own
// backup resources will be kept for failure history.
func (c *defaultReconciler) ensureCanceledProviderBackupDeleted(ctx context.Context, backup *backupv1.Backup) (action, error) {
	if !meta.IsStatusConditionTrue(backup.Status.Conditions, backupv1.ConditionCanceled) ||
		backup.Status.StartTimestamp.IsZero() {
		return Next, nil
	}

	providerBackup, err := veleroprovider.GetBackup(ctx, c.client, backup.Namespace, backup.Name)
	if err != nil {
		return Abort, fmt.Errorf("get the velero backup resource of the canceled backup: %w", err)
	}
	if providerBackup == nil {
		return c.completeCanceledProviderBackupDeletion(ctx, backup)
	}

	return c.deleteProviderBackup(ctx, backup, providerBackup, scopeProviderBackupOnly)
}

func (c *defaultReconciler) completeCanceledProviderBackupDeletion(ctx context.Context, backup *backupv1.Backup) (action, error) {
	deleting := scopeProviderBackupOnly.getDeletingCondition(
		reasonCanceledProviderBackupDeleted,
		"Provider backup of canceled backup no longer exists.",
	)
	// The provider backup stays gone, so this reports the completion once instead of on every pass.
	if !conditions.WillChange(backup.Status.Conditions, deleting) {
		logging.Debug(ctx, "ensureCanceledProviderBackupDeleted: the provider backup of the canceled backup is gone -> NEXT")
		return Next, nil
	}

	if err := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, deleting)
	}); err != nil {
		return Abort, fmt.Errorf("patch conditions to complete the provider backup deletion of the canceled backup: %w", err)
	}

	logging.Info(ctx, "deleted the provider backup of the canceled backup",
		"reason", "the canceled run abandoned it while the provider may still have been writing",
	)
	c.recorder.Eventf(backup, nil, corev1.EventTypeNormal, reasonCanceledProviderBackupDeleted, actionDeleteProviderBackup, "Provider backup of canceled backup no longer exists")
	logging.Debug(ctx, "ensureCanceledProviderBackupDeleted: the provider backup deletion is complete -> NEXT")
	return Next, nil
}

func (c *defaultReconciler) ensureBackupMetadata(ctx context.Context, backup *backupv1.Backup) (action, error) {
	metadataChanged := mergeMissingOrChangedValues(&backup.Labels, defaultLabels)

	// finalizer
	metadataChanged = controllerutil.AddFinalizer(backup, backupv1.BackupFinalizer) || metadataChanged

	if !metadataChanged {
		return Next, nil
	}

	// write backup
	backupApplyConfiguration := backupApply.Backup(backup.Name, backup.Namespace).WithLabels(defaultLabels).WithFinalizers(backupv1.BackupFinalizer)
	err := c.client.Apply(ctx, backupApplyConfiguration, client.FieldOwner("k8s-backup-operator"))
	if err != nil {
		return Abort, fmt.Errorf("apply default labels and finalizer: %w", err)
	}

	logging.Info(ctx, "persisted default labels and finalizer")
	return Next, nil
}

func mergeMissingOrChangedValues(target *map[string]string, desired map[string]string) bool {
	changed := false
	for key, desiredValue := range desired {
		if currentValue, exists := (*target)[key]; exists && currentValue == desiredValue {
			continue
		}

		if *target == nil {
			*target = make(map[string]string)
		}
		(*target)[key] = desiredValue
		changed = true
	}

	return changed
}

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
			return Abort, fmt.Errorf("patch status to mark the canceled condition as 'time window not expired'")
		}
		return Next, nil
	}

	backupHasNotStarted := backup.Status.StartTimestamp.IsZero()
	if backupHasNotStarted {
		return c.handleTimeWindowExpiredBackupNotStarted(ctx, backup)
	}

	return c.handleTimeWindowExpiredBackupStarted(ctx, backup)

}

func (c *defaultReconciler) ensureBackupIsPrepared(ctx context.Context, backup *backupv1.Backup) (action, error) {
	providerBackups := &velerov1.BackupList{}
	if err := c.client.List(ctx, providerBackups, client.InNamespace(backup.Namespace)); err != nil {
		return Abort, fmt.Errorf("list velero backups to look for a running backup unit of another run: %w", err)
	}

	// If any provider backup for this backup already exists we can and should skip the check
	for _, providerBackup := range providerBackups.Items {
		if isOwnProviderBackup(backup, &providerBackup) {
			logging.Debug(ctx, "ensureBackupIsPrepared: a provider backup of this backup already exists -> skip provider check, NEXT")
			return Next, nil
		}
	}

	if err := c.validateExclusions(ctx, backup); err != nil {
		if _, ok := errors.AsType[*invalidExclusionsError](err); ok {
			return c.failBackupWithInvalidExclusions(ctx, backup, err.Error())
		}
		return Abort, err
	}

	readiness, err := veleroprovider.CheckReady(ctx, c.client, backup.Namespace, c.backupStorageName, c.providerDeploymentName)
	if err != nil {
		return Abort, err
	}

	// Only guard runs that have not created their own provider backup yet.
	if readiness.Ready && backup.Status.StartTimestamp.IsZero() {
		// Prevent creating any further velero backups, if there are still any in progress.
		runningProviderBackup := findRunningProviderBackupOfAnotherRun(backup, providerBackups)
		if runningProviderBackup != nil {
			readiness = veleroprovider.Readiness{
				Ready:  false,
				Reason: reasonOtherProviderBackupInProgress,
				Message: fmt.Sprintf(
					"The velero unit backup '%s' of another backup run is still running in phase '%s'.",
					runningProviderBackup.Name, runningProviderBackup.Status.Phase,
				),
			}
		}
	}

	prepared := metav1.Condition{
		Type:    backupv1.ConditionPrepared,
		Status:  metav1.ConditionTrue,
		Reason:  readiness.Reason,
		Message: readiness.Message,
	}
	if !readiness.Ready {
		prepared.Status = metav1.ConditionFalse
	}
	reportPrepared := conditions.WillChange(backup.Status.Conditions, prepared)

	patchErr := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, prepared)
	})
	if patchErr != nil {
		return Abort, fmt.Errorf("patch conditions to report the provider readiness: %w", patchErr)
	}

	if !readiness.Ready {
		logging.Debug(ctx, "ensureBackupIsPrepared: the provider is not ready -> Prepared = False, RETRY")
		// only report when changed to avoid spam
		if reportPrepared {
			logging.Info(ctx, "waiting for the provider to become ready",
				"backupStorageLocation", c.backupStorageName,
				"reason", readiness.Reason,
				"message", readiness.Message,
			)
			c.recorder.Eventf(backup, nil, corev1.EventTypeWarning, readiness.Reason, actionCheckProviderReadiness, readiness.Message)
		}
		logging.Debug(ctx, "Retrying backup reconciliation", "reason", "the provider is not ready")
		return Retry, nil
	}

	logging.Debug(ctx, "ensureBackupIsPrepared: the provider is ready -> Prepared = True, NEXT")
	if reportPrepared {
		logging.Info(ctx, "backup prepared", "backupStorageLocation", c.backupStorageName)
	}
	return Next, nil
}

// failBackupWithInvalidExclusions marks the backup as failed, because its exclusions do not match the cluster. The
// backup has not started yet, so there is nothing to clean up. Succeeded = False routes all further reconciliations
// to operationIgnore, so the reconciliation is aborted for good.
func (c *defaultReconciler) failBackupWithInvalidExclusions(ctx context.Context, backup *backupv1.Backup, message string) (action, error) {
	patchErr := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type:    backupv1.ConditionPrepared,
			Status:  metav1.ConditionFalse,
			Reason:  reasonInvalidExclusions,
			Message: message,
		})
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type:    backupv1.ConditionSucceeded,
			Status:  metav1.ConditionFalse,
			Reason:  reasonInvalidExclusions,
			Message: message,
		})
	})
	if patchErr != nil {
		return Abort, fmt.Errorf("patch conditions to report invalid exclusions: %w", patchErr)
	}

	logging.Info(ctx, "backup failed because of invalid exclusions", "message", message)
	c.recorder.Eventf(backup, nil, corev1.EventTypeWarning, reasonInvalidExclusions, actionValidateExclusions, message)
	logging.Debug(ctx, "ensureBackupIsPrepared: invalid exclusions -> Prepared = False, Succeeded = False, ABORT")
	return Abort, nil
}

func findRunningProviderBackupOfAnotherRun(backup *backupv1.Backup, providerBackups *velerov1.BackupList) *velerov1.Backup {
	for _, providerBackup := range providerBackups.Items {
		// ignore, if it's our own
		if isOwnProviderBackup(backup, &providerBackup) {
			continue
		}

		if isProviderBackupInProgress(&providerBackup) {
			return &providerBackup
		}
	}

	return nil
}

func isOwnProviderBackup(backup *backupv1.Backup, providerBackup *velerov1.Backup) bool {
	return backup.GetTruncatedName() == providerBackup.Labels[backupv1.BackupLabelKey]
}

func isLegacyProviderBackup(backup *backupv1.Backup, providerBackup *velerov1.Backup) bool {
	_, isUnit := providerBackup.Labels[backupv1.BackupLabelKey]
	return !isUnit && providerBackup.Name == backup.Name
}

// hasProviderBackup reports whether at least one provider backup of the backup still exists, either
// its legacy provider backup or one of its unit backups.
func hasProviderBackup(backup *backupv1.Backup, providerBackups []velerov1.Backup) bool {
	for i := range providerBackups {
		if isOwnProviderBackup(backup, &providerBackups[i]) || isLegacyProviderBackup(backup, &providerBackups[i]) {
			return true
		}
	}
	return false
}

// isOrphanDeletionAllowed decides whether a backup may be deleted once none of its provider backups
// exist anymore. If not, it returns the reason. The main reconciler and the unit backup sync share
// these rules, so both keep the same backups.
func isOrphanDeletionAllowed(backup *backupv1.Backup) (bool, string) {
	if !backup.DeletionTimestamp.IsZero() {
		return false, "the backup is already being deleted"
	}

	// A running backup has not written its provider backups yet.
	if !hasBackupSucceededOrFailed(meta.FindStatusCondition(backup.Status.Conditions, backupv1.ConditionSucceeded)) {
		return false, "the backup is not terminated"
	}

	// A backup that never started never had a provider backup. That is the case for a run that was canceled
	// before it reached the provider, e.g. because of invalid exclusions or an expired time window.
	// Backup can stay for failure history reasons.
	if backup.Status.StartTimestamp.IsZero() {
		return false, "the backup never started"
	}

	// Canceled runs are kept for the failure history, while their provider backups get deleted on purpose.
	if meta.IsStatusConditionTrue(backup.Status.Conditions, backupv1.ConditionCanceled) {
		return false, "the backup was canceled"
	}

	return true, ""
}

func (c *defaultReconciler) ensureMaintenanceActivated(ctx context.Context, backup *backupv1.Backup) (action, error) {
	isActive, err := c.maintenanceGateway.isMaintenanceModeActive(ctx)
	if err != nil {
		c.recorder.Eventf(backup, nil, corev1.EventTypeWarning, reasonMaintenanceModesStatusFailed, actionActivateMaintenanceMode, "Failed to get maintenance mode status")
		return Abort, fmt.Errorf("check if maintenance is active: %w", err)
	}

	if isActive {
		logging.Debug(ctx, "ensureMaintenanceActivated: is active -> NEXT")
		return Next, nil
	}

	logging.Debug(ctx, "ensureMaintenanceActivated: maintenance mode is not active -> activate it; RETRY")

	maintenanceErr := c.maintenanceGateway.activateMaintenanceMode(ctx, maintenanceModeTitle, maintenanceModeText)
	if maintenanceErr != nil {
		c.recorder.Eventf(backup, nil, corev1.EventTypeWarning, reasonMaintenanceModesActivationFailed, actionActivateMaintenanceMode, "Maintenance mode activation has failed")
		return Abort, fmt.Errorf("activate maintenance mode: %w", maintenanceErr)
	}
	logging.Info(ctx, "activated maintenance mode")

	patchErr := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type:    backupv1.ConditionSucceeded,
			Status:  metav1.ConditionUnknown,
			Reason:  reasonMaintenanceModesIsNotActive,
			Message: "Maintenance mode is not active",
		})
	})
	if patchErr != nil {
		return Abort, fmt.Errorf("patch status to mark the complete condition as failed: %w", patchErr)
	}
	logging.Debug(ctx, "Retrying backup reconciliation", "reason", "the maintenance mode was activated")
	c.recorder.Eventf(backup, nil, corev1.EventTypeNormal, reasonMaintenanceModesActivation, actionActivateMaintenanceMode, "Maintenance mode was activated")
	return Retry, nil
}

func (c *defaultReconciler) ensureProviderBackupCreated(ctx context.Context, backup *backupv1.Backup) (action, error) {
	// The state is collected on every run. The maintenance mode is active, so the state does not change between
	// two runs and all units get the same metadata.
	backupState, desiredUnits, existingUnits, err := c.getBackupCreationPlan(ctx, backup)
	if err != nil {
		return Abort, err
	}

	creationResult := c.createMissingUnits(ctx, backup, desiredUnits, existingUnits)
	createErr := creationResult.err()

	// The status is patched even if a unit failed. The start timestamp guards
	// ensureBackupIsPrepared as soon as the first unit exists.
	if err = c.patchStatusIfChanged(ctx, backup, c.unitCreationStatusUpdate(backup, backupState, desiredUnits, creationResult)); err != nil {
		return Abort, errors.Join(createErr, fmt.Errorf("patch status of backup resource: %w", err))
	}

	if createErr != nil {
		// Units which cannot be created do not block the backup of the other units. The failed units are retried
		// on every reconciliation, because all steps run again. The completion step waits for all desired units
		// until they are finished or the time window expires.
		logging.Error(ctx, createErr, "ensureProviderBackupCreated: failed to create provider backups of some units -> NEXT")
	} else {
		logging.Debug(ctx, "ensureProviderBackupCreated: provider backups of all units exist -> NEXT")
	}

	return Next, nil
}

func (c *defaultReconciler) getBackupCreationPlan(ctx context.Context, backup *backupv1.Backup) (state.BackupState, []*velerov1.Backup, map[string]struct{}, error) {
	backupState, err := c.stateCollector.Collect(ctx, backup)
	if err != nil {
		return state.BackupState{}, nil, nil, fmt.Errorf("collect backup state for creating backup units: %w", err)
	}

	desiredUnits, err := desiredUnitBackups(backup, backupState, c.backupStorageName)
	if err != nil {
		return state.BackupState{}, nil, nil, fmt.Errorf("build backup units: %w", err)
	}

	existingUnits, err := c.listOwnProviderBackupNames(ctx, backup)
	if err != nil {
		return state.BackupState{}, nil, nil, err
	}

	return backupState, desiredUnits, existingUnits, nil
}

// unitCreationResult describes the outcome of creating the missing provider backups of the units.
type unitCreationResult struct {
	// unitsCreated tells whether at least one unit was created in this run.
	unitsCreated bool
	// failed contains the units which could not be created in this run.
	failed []unitCreationError
	// started contains the names of all existing provider backups, including the ones created in this run.
	started map[string]struct{}
}

// err joins the failures of all units which could not be created. It returns nil if no unit failed.
func (r unitCreationResult) err() error {
	errs := make([]error, 0, len(r.failed))
	for _, failure := range r.failed {
		errs = append(errs, failure)
	}
	return errors.Join(errs...)
}

// createMissingUnits creates the provider backups of all desired units which do not exist yet.
// Existing units are not checked for changed metadata. The system state cannot change during the
// backup because of the maintenance mode.
// A failing unit does not stop the creation of the remaining units, so that a single blocked unit does not
// prevent the backup of all other units.
// An event is recorded for every created and every failed unit.
func (c *defaultReconciler) createMissingUnits(ctx context.Context, backup *backupv1.Backup, desiredUnits []*velerov1.Backup, existingUnits map[string]struct{}) unitCreationResult {
	result := unitCreationResult{started: maps.Clone(existingUnits)}
	for _, unit := range desiredUnits {
		if _, exists := existingUnits[unit.Name]; exists {
			continue
		}

		err := c.client.Create(ctx, unit)
		if apierrors.IsAlreadyExists(err) {
			// Cache lag
			logging.Debug(ctx, "ensureProviderBackupCreated: velero unit backup already exists", "unit", unit.Name)
			result.started[unit.Name] = struct{}{}
			continue
		}
		if err != nil {
			c.recorder.Eventf(backup, unit, corev1.EventTypeWarning, reasonProviderBackupCreationFailed, actionCreateProviderBackup, "Failed to create the provider backup of unit %s: %v", unit.Name, err)
			result.failed = append(result.failed, unitCreationError{unit: unit, err: err})
			continue
		}

		c.recorder.Eventf(backup, unit, corev1.EventTypeNormal, reasonProviderBackupInProgress, actionCreateProviderBackup, "Provider backup of unit %s started", unit.Name)
		result.unitsCreated = true
		result.started[unit.Name] = struct{}{}
		logging.Info(ctx, "created the velero unit backup", "unit", unit.Name, "backupStorageLocation", c.backupStorageName)
	}
	return result
}

// unitCreationStatusUpdate returns the status update for the creation of the units. It populates the unit status, sets the
// creation progress condition and sets the start timestamp once the first unit was created.
// Only missing fields are added, so the results of later steps are kept.
func (c *defaultReconciler) unitCreationStatusUpdate(
	backup *backupv1.Backup,
	backupState state.BackupState,
	desiredUnits []*velerov1.Backup,
	creationResult unitCreationResult,
) statusUpdate {
	progress := providerBackupCreationProgress(desiredUnits, creationResult.failed)
	return func(status *backupv1.BackupStatus) {
		populateUnitStatus(status, backup.Name, backupState, creationResult.started)
		meta.SetStatusCondition(&status.Conditions, progress)
		if creationResult.unitsCreated && status.StartTimestamp.IsZero() {
			status.StartTimestamp = metav1.NewTime(c.clock.Now())
		}
	}
}

// patchStatusIfChanged applies the update to a copy of the current status and patches the status only if the
// update changes it.
func (c *defaultReconciler) patchStatusIfChanged(ctx context.Context, backup *backupv1.Backup, update statusUpdate) error {
	_, err := patchStatusIfChanged(ctx, c.client, backup, update)
	return err
}

// patchStatusIfChanged applies the update to a copy of the current status and patches the status only if the
// update changes it. It reports whether the status was patched.
func patchStatusIfChanged(ctx context.Context, k8sClient client.Client, backup *backupv1.Backup, update statusUpdate) (bool, error) {
	desired := backup.Status.DeepCopy()
	update(desired)
	if reflect.DeepEqual(*desired, backup.Status) {
		return false, nil
	}
	return true, newConditionsUpdater(k8sClient).updateStatus(ctx, backup, update)
}

// unitCreationError describes a unit whose provider backup could not be created.
type unitCreationError struct {
	unit *velerov1.Backup
	err  error
}

func (f unitCreationError) Error() string {
	return fmt.Sprintf("create velero unit backup %s: %v", f.unit.Name, f.err)
}

func (f unitCreationError) Unwrap() error {
	return f.err
}

// providerBackupCreationProgress returns the succeeded condition which shows how many units exist and which units
// could not be created. Without failures, all desired units exist. This also replaces a creation failure of a previous
// run, even if this run created nothing, e.g. because the previous run created the units but failed to patch the status.
func providerBackupCreationProgress(desiredUnits []*velerov1.Backup, failedUnits []unitCreationError) metav1.Condition {
	if len(failedUnits) > 0 {
		existingCount := len(desiredUnits) - len(failedUnits)
		failures := make([]string, 0, len(failedUnits))
		for _, failure := range failedUnits {
			failures = append(failures, fmt.Sprintf("%s (%v)", failure.unit.Name, failure.err))
		}

		return metav1.Condition{
			Type:    backupv1.ConditionSucceeded,
			Status:  metav1.ConditionUnknown,
			Reason:  reasonProviderBackupCreationFailed,
			Message: fmt.Sprintf("Failed to create the provider backups of units %s. Provider backups for %d out of %d units exist.", strings.Join(failures, ", "), existingCount, len(desiredUnits)),
		}
	}

	return metav1.Condition{
		Type:    backupv1.ConditionSucceeded,
		Status:  metav1.ConditionUnknown,
		Reason:  reasonProviderBackupsCreated,
		Message: fmt.Sprintf("Provider backups of all %d units exist.", len(desiredUnits)),
	}
}

func (c *defaultReconciler) listOwnProviderBackupNames(ctx context.Context, backup *backupv1.Backup) (map[string]struct{}, error) {
	providerBackups := &velerov1.BackupList{}
	if err := c.client.List(ctx, providerBackups, client.InNamespace(backup.Namespace), client.MatchingLabels{backupv1.BackupLabelKey: backup.GetTruncatedName()}); err != nil {
		return nil, fmt.Errorf("list velero unit backups of backup: %w", err)
	}

	names := make(map[string]struct{}, len(providerBackups.Items))
	for _, providerBackup := range providerBackups.Items {
		names[providerBackup.Name] = struct{}{}
	}
	return names, nil
}

func (c *defaultReconciler) ensureProviderBackupCompleted(ctx context.Context, backup *backupv1.Backup) (action, error) {
	var unitBackups velerov1.BackupList
	err := c.client.List(ctx, &unitBackups, client.InNamespace(backup.Namespace), client.MatchingLabels{backupv1.BackupLabelKey: backup.GetTruncatedName()})
	if err != nil {
		return Abort, fmt.Errorf("listing unit backups: %w", err)
	}

	backupState, err := c.stateCollector.Collect(ctx, backup)
	if err != nil {
		return Abort, fmt.Errorf("collecting backup state: %w", err)
	}

	completionState, statusPatch, err := determineUnitCompletion(ctx, backup, unitBackups.Items, backupState)
	if err != nil {
		return Abort, fmt.Errorf("determining unit completion: %w", err)
	}

	switch completionState {
	case unitsInProgress:
		return c.handleProviderBackupInProgress(ctx, backup, statusPatch)
	case unitsFailed:
		return c.handleProviderBackupFailed(ctx, backup, statusPatch)
	case unitsSucceeded:
		return c.handleProviderBackupSucceeded(ctx, backup, statusPatch)
	case unknownStatus:
		_, err = c.handleProviderBackupInProgress(ctx, backup, statusPatch)
		return Abort, errors.Join(fmt.Errorf("provider backup is in unknown status"), err)
	}
	return Abort, fmt.Errorf("invalid completionState='%d' should not occur here", completionState)
}

func (c *defaultReconciler) handleProviderBackupInProgress(ctx context.Context, backup *backupv1.Backup, patch statusUpdate) (action, error) {
	logging.Debug(ctx, "ensureProviderBackupCompleted: provider backup is in progress -> RETRY")

	// The elapsed time is part of the message, so the message changes once per minute and the
	// guard below turns into a heartbeat for a wait that spans many reconciliations.
	waited := conditions.ElapsedInCurrentStatus(backup.Status.Conditions, backupv1.ConditionProviderSucceeded, c.clock.Now())
	inProgress := metav1.Condition{
		Type:    backupv1.ConditionProviderSucceeded,
		Status:  metav1.ConditionUnknown,
		Reason:  reasonProviderBackupInProgress,
		Message: fmt.Sprintf("Provider backup is in progress (running for %s).", conditions.FormatWaitDuration(waited)),
	}
	reportProgress := conditions.WillChange(backup.Status.Conditions, inProgress)

	if err := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		patch(status)
		meta.SetStatusCondition(&status.Conditions, inProgress)
	}); err != nil {
		return Abort, fmt.Errorf("patch status of backup resource: %w", err)
	}
	if reportProgress {
		logging.Info(ctx, "waiting for one or more backup units to complete",
			"running for", conditions.FormatWaitDuration(waited),
		)
	}
	logging.Debug(ctx, "Retrying backup reconciliation", "reason", "the provider backup is still in progress")
	return Retry, nil
}

func (c *defaultReconciler) handleProviderBackupFailed(ctx context.Context, backup *backupv1.Backup, patch statusUpdate) (action, error) {
	logging.Debug(ctx, "ensureProviderBackupCompleted: provider backup has failed -> ABORT")
	if err := c.patchProviderBackupCompletedStatus(ctx, backup, metav1.ConditionFalse, reasonProviderBackupFailed, "Provider backup has failed.", patch); err != nil {
		return Abort, err
	}
	// Velero rejecting or failing a backup is an expected outcome of this stage rather than an
	// operator error, so it is reported without an error.
	logging.Info(ctx, "one or more backup units failed")
	return Next, nil
}

func (c *defaultReconciler) handleProviderBackupSucceeded(
	ctx context.Context,
	backup *backupv1.Backup,
	patch statusUpdate,
) (action, error) {
	logging.Debug(ctx, "ensureProviderBackupCompleted: provider backup has succeeded -> NEXT")
	if err := c.patchProviderBackupCompletedStatus(ctx, backup, metav1.ConditionTrue, reasonProviderBackupSucceeded, "Provider backup has succeeded.", patch); err != nil {
		return Abort, err
	}
	logging.Info(ctx, "all backup units succeeded")
	c.recorder.Eventf(backup, nil, corev1.EventTypeNormal, reasonProviderBackupSucceeded, actionCompleteProviderBackup, "Provider Backup completed")
	return Next, nil
}

func (c *defaultReconciler) patchProviderBackupCompletedStatus(ctx context.Context, backup *backupv1.Backup, conditionStatus metav1.ConditionStatus, reason string, message string, patch statusUpdate) error {
	if err := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		patch(status)
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type:    backupv1.ConditionProviderSucceeded,
			Status:  conditionStatus,
			Reason:  reason,
			Message: message,
		})
		if status.CompletionTimestamp.IsZero() {
			status.CompletionTimestamp = metav1.NewTime(c.clock.Now())
		}
	}); err != nil {
		return fmt.Errorf("patch status of backup resource: %w", err)
	}
	return nil
}

func (c *defaultReconciler) ensureMaintenanceDeactivated(ctx context.Context, backup *backupv1.Backup) (action, error) {
	// Safety-net, should normally not happen. Retry until provider is finished. A backup that is
	// being deleted is let through, mirroring ensureBackupLeaseReleased: its run is over either way
	// and the deletion path is the last chance to give the maintenance mode back.
	if !isPostProcessing(backup) && backup.DeletionTimestamp.IsZero() {
		logging.Debug(ctx, "ensureMaintenanceDeactivated: the backup run is not finished -> RETRY")
		return Retry, nil
	}

	// The maintenance mode is owned by the lease holder. Without this gate a backup that owns no
	// lease - a cancelled backup that never started, or one whose run is already over - switches off
	// the maintenance mode that a concurrently running backup depends on.
	holdsLease, err := c.holdsBackupLease(ctx, backup)
	if err != nil {
		return Abort, err
	}
	if !holdsLease {
		logging.Debug(ctx, "ensureMaintenanceDeactivated: the backup does not hold the backup lease -> NEXT")
		return Next, nil
	}

	maintenanceModeIsActive, err := c.maintenanceGateway.isMaintenanceModeActive(ctx)
	if err != nil {
		c.recorder.Eventf(backup, nil, corev1.EventTypeWarning, reasonMaintenanceModesStatusFailed, actionDeactivateMaintenanceMode, "Failed to get maintenance mode status")
		return Abort, fmt.Errorf("check maintenance mode: %w", err)
	}

	if !maintenanceModeIsActive {
		logging.Debug(ctx, "ensureMaintenanceDeactivated: is not active -> NEXT")
		return Next, nil
	}

	logging.Debug(ctx, "ensureMaintenanceDeactivated: is active and the backup run is finished -> deactivate it, NEXT")

	maintenanceErr := c.maintenanceGateway.deactivateMaintenanceMode(ctx)
	if maintenanceErr != nil {
		c.recorder.Eventf(backup, nil, corev1.EventTypeWarning, reasonMaintenanceModesDeactivationFailed, actionDeactivateMaintenanceMode, "Failed to deactivate maintenance mode")
		return Abort, fmt.Errorf("deactivate maintenance mode: %w", maintenanceErr)
	}
	logging.Info(ctx, "deactivated maintenance mode")
	c.recorder.Eventf(backup, nil, corev1.EventTypeNormal, reasonMaintenanceModesDeactivation, actionDeactivateMaintenanceMode, "Maintenance mode deactivated")
	return Next, nil
}

// ensureBackupRunCompleted writes the terminal Succeeded condition and closes the run.
func (c *defaultReconciler) ensureBackupRunCompleted(ctx context.Context, backup *backupv1.Backup) (action, error) {
	// Safety-net, should normally not happen. Retry until provider is finished
	if !isPostProcessing(backup) {
		logging.Debug(ctx, "ensureBackupRunCompleted: the backup run is not finished -> RETRY")
		return Retry, nil
	}

	// A run without a provider result got here through the cancellation, so the provider result is
	// the outcome whenever there is one.
	succeeded := metav1.Condition{
		Type:    backupv1.ConditionSucceeded,
		Status:  metav1.ConditionFalse,
		Reason:  reasonBackupCanceled,
		Message: "The backup was canceled.",
	}
	providerSucceeded := meta.FindStatusCondition(backup.Status.Conditions, backupv1.ConditionProviderSucceeded)
	if hasBackupSucceededOrFailed(providerSucceeded) {
		succeeded.Status = providerSucceeded.Status
		succeeded.Reason = providerSucceeded.Reason
		succeeded.Message = providerSucceeded.Message
	}

	patchErr := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, succeeded)
	})
	if patchErr != nil {
		return Abort, fmt.Errorf("patch status to complete the backup run: %w", patchErr)
	}

	if succeeded.Status == metav1.ConditionTrue {
		c.recorder.Eventf(backup, nil, corev1.EventTypeNormal, reasonBackupSucceeded, actionCompleteBackup, "Backup completed")
	}
	logging.Info(ctx, "backup finished", "outcome", backupRunOutcome(backup), "duration", backupRunDuration(backup))

	// Retry canceled runs to trigger provider backup deletion
	if meta.IsStatusConditionTrue(backup.Status.Conditions, backupv1.ConditionCanceled) {
		logging.Debug(ctx, "Retrying backup reconciliation", "reason", "the provider backup of the canceled run must be deleted")
		return Retry, nil
	}

	logging.Debug(ctx, "ensureBackupRunCompleted: the backup run is complete -> ABORT")
	return Abort, nil
}

func (c *defaultReconciler) patchStatus(ctx context.Context, backup *backupv1.Backup, updateFn statusUpdate) error {
	return newConditionsUpdater(c.client).updateStatus(ctx, backup, updateFn)
}

// ensureConditionsInitialized makes a backup that is about to run observable: every condition of the
// workflow is written in one status write, before any stage acts, so that a running backup shows the
// milestones it has not reached yet instead of hiding them. Only absent conditions are written, so a
// condition a later stage resolved is never reset to its seed value.
func (c *defaultReconciler) ensureConditionsInitialized(ctx context.Context, backup *backupv1.Backup) (action, error) {
	missing := conditions.Missing(backup.Status.Conditions, initialBackupConditions)
	if len(missing) == 0 {
		return Next, nil
	}

	patchErr := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		for _, condition := range missing {
			meta.SetStatusCondition(&status.Conditions, condition)
		}
	})
	if patchErr != nil {
		return Abort, fmt.Errorf("patch status to initialize the backup conditions: %w", patchErr)
	}

	logging.Info(ctx, "initialized the backup conditions")
	return Next, nil
}

func (c *defaultReconciler) ensureVeleroStatusSynced(
	ctx context.Context,
	backup *backupv1.Backup,
) (action, error) {
	// Backups created locally do not need their status synchronized from Velero.
	if !backup.Spec.SyncedFromProvider {
		return Next, nil
	}

	// otherwise refresh conditions and status
	veleroBackup := &velerov1.Backup{}
	if err := c.client.Get(ctx, backup.GetNamespacedName(), veleroBackup); err != nil {
		return Abort, fmt.Errorf("get velero backup to sync status: %w", err)
	}

	prepared := metav1.Condition{
		Type:    backupv1.ConditionPrepared,
		Status:  metav1.ConditionTrue,
		Reason:  reasonVeleroStatusSynced,
		Message: "The backup already exists in Velero.",
	}
	succeeded, nextAction, report := veleroStatusSyncOutcome(veleroBackup.Status.Phase)

	// Set providerSucceeded and Succeeded together to keep the guards working correctly
	providerSucceeded := succeeded
	providerSucceeded.Type = backupv1.ConditionProviderSucceeded

	reportSync := conditions.WillChange(backup.Status.Conditions, succeeded)

	if err := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, prepared)
		meta.SetStatusCondition(&status.Conditions, providerSucceeded)
		meta.SetStatusCondition(&status.Conditions, succeeded)

		if veleroBackup.Status.StartTimestamp != nil {
			status.StartTimestamp = *veleroBackup.Status.StartTimestamp
		}
		if veleroBackup.Status.CompletionTimestamp != nil {
			status.CompletionTimestamp = *veleroBackup.Status.CompletionTimestamp
		}
	}); err != nil {
		return Abort, fmt.Errorf("patch backup status synchronized from Velero: %w", err)
	}

	logging.Debug(ctx, fmt.Sprintf("synchronized backup status from Velero- Phase: %s", veleroBackup.Status.Phase))
	if reportSync {
		logging.Info(ctx, report, "phase", veleroBackup.Status.Phase)
	}
	if nextAction == Retry {
		logging.Debug(ctx, "Retrying backup reconciliation", "reason", "the synchronized provider backup is still in progress")
	}
	return nextAction, nil
}

func veleroStatusSyncOutcome(phase velerov1.BackupPhase) (metav1.Condition, action, string) {
	succeeded := metav1.Condition{
		Type:   backupv1.ConditionSucceeded,
		Status: metav1.ConditionUnknown,
	}
	switch {
	case phase == velerov1.BackupPhaseCompleted:
		succeeded.Status = metav1.ConditionTrue
		succeeded.Reason = reasonVeleroStatusSynced
		succeeded.Message = "The succeeded backup status was synchronized from Velero."
		return succeeded, Abort, "synchronized the succeeded velero backup status"
	case slices.Contains(veleroBackupFailedPhases, phase):
		succeeded.Status = metav1.ConditionFalse
		succeeded.Reason = reasonVeleroBackupFailed
		succeeded.Message = fmt.Sprintf("The Velero backup failed in phase %s.", phase)
		return succeeded, Abort, "synchronized the failed velero backup status"
	default:
		succeeded.Reason = reasonVeleroBackupRunning
		succeeded.Message = fmt.Sprintf("The Velero backup is in phase %s.", phase)
		return succeeded, Retry, "waiting for the synchronized velero backup to complete"
	}
}

func (c *defaultReconciler) handleTimeWindowExpiredBackupNotStarted(ctx context.Context, backup *backupv1.Backup) (action, error) {
	logging.Debug(ctx, "ensureBackupIsCanceledAfterTimeWindowExpired: time window has expired, Backup has not started -> Canceled = True, RETRY")

	patchErr := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type:    backupv1.ConditionCanceled,
			Status:  metav1.ConditionTrue,
			Reason:  reasonTimeWindowExpiredBackupNotStarted,
			Message: "The backup has not started when the time window expired.",
		})
	})
	if patchErr != nil {
		return Abort, fmt.Errorf("patch status to mark the canceled condition as 'time window not expired'")
	}
	logging.Info(ctx, "canceled the backup", "reason", "the time window expired before the backup started")
	c.recorder.Eventf(backup, nil, corev1.EventTypeWarning, reasonTimeWindowExpiredBackupNotStarted, actionCancelBackup, "The backup is being canceled - time window expired")
	// Canceled = True routes the next pass to operationFinalize, which writes the terminal Succeeded
	// condition and closes the run -> Retry
	logging.Debug(ctx, "Retrying backup reconciliation", "reason", "the canceled backup run must be finalized")
	return Retry, nil
}

func (c *defaultReconciler) handleTimeWindowExpiredBackupStarted(ctx context.Context, backup *backupv1.Backup) (action, error) {
	veleroBackup, err := veleroprovider.GetBackup(ctx, c.client, backup.Namespace, backup.Name)
	if err != nil {
		return Abort, fmt.Errorf("handle expired time window: %w", err)
	}

	// A not available Velero, but available CRD will lead to a CR without a status.
	// If it has no Status after the timeout, it wasn't touched once -> CANCEL
	if veleroBackup == nil || reflect.DeepEqual(veleroBackup.Status, velerov1.BackupStatus{}) {
		return c.handleMissingProviderBackupAfterTimeWindowExpired(ctx, backup)
	}

	logging.Debug(ctx,
		fmt.Sprintf(
			"ensureBackupIsCanceledAfterTimeWindowExpired: time window has expired, Backup is running (Velero backup phase: '%s')",
			veleroBackup.Status.Phase,
		),
	)

	if isProviderBackupInProgress(veleroBackup) {
		return c.handleInProgressProviderBackupAfterTimeWindowExpired(ctx, backup, veleroBackup)
	}

	return c.handleTerminatedProviderBackupAfterTimeWindowExpired(ctx, backup)
}

func (c *defaultReconciler) handleMissingProviderBackupAfterTimeWindowExpired(
	ctx context.Context,
	backup *backupv1.Backup,
) (action, error) {
	// getProviderBackup returns (nil, nil) on NotFound. The backup has a start timestamp, so the
	// provider backup was deleted underneath us and this run can never complete.
	logging.Debug(ctx, "ensureBackupIsCanceledAfterTimeWindowExpired: time window has expired, provider backup is gone or was not touched once -> Canceled = True, RETRY")

	if err := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type:    backupv1.ConditionCanceled,
			Status:  metav1.ConditionTrue,
			Reason:  reasonTimeWindowExpiredProviderBackupMissing,
			Message: "The provider backup no longer existed or was not touched once when the time window expired.",
		})
	}); err != nil {
		return Abort, fmt.Errorf("patch status to mark the canceled condition as 'time window expired and provider backup is missing'")
	}

	logging.Info(ctx, "canceled the backup", "reason", "the time window expired and the velero backup no longer exists or was not touched once")
	c.recorder.Eventf(backup, nil, corev1.EventTypeWarning, reasonTimeWindowExpiredProviderBackupMissing, actionCancelBackup, "Provider backup no longer existed or was not touched once when the time window expired")
	// Retry for finalize
	return Retry, nil
}

func (c *defaultReconciler) handleInProgressProviderBackupAfterTimeWindowExpired(
	ctx context.Context,
	backup *backupv1.Backup,
	providerBackup *velerov1.Backup,
) (action, error) {
	// A running provider backup might not be able to be cancelled from the outside (like in Velero's case),
	// but it must not keep the maintenance mode and the backup lease past the time window: The run is abandoned,
	// the Provider backup keeps running and is left behind as an orphan.
	logging.Debug(ctx, "ensureBackupIsCanceledAfterTimeWindowExpired: time window has expired, Backup is running -> Canceled = True, RETRY")

	if err := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type:    backupv1.ConditionCanceled,
			Status:  metav1.ConditionTrue,
			Reason:  reasonTimeWindowExpiredBackupInProgress,
			Message: "The backup was still running when the time window expired.",
		})
	}); err != nil {
		return Abort, fmt.Errorf("patch status to mark the canceled condition as 'time window expired and backup is running'")
	}

	logging.Info(ctx, "canceled the backup", "reason", "the time window expired while the provider backup was still running", "phase", providerBackup.Status.Phase)
	c.recorder.Eventf(backup, providerBackup, corev1.EventTypeWarning, reasonTimeWindowExpiredBackupInProgress, actionCancelBackup, "Backup is being canceled - provider backup was still running when the time window expired")
	// Retry with Canceled=true to finalize.
	logging.Debug(ctx, "Retrying backup reconciliation", "reason", "the canceled backup run must be finalized")
	return Retry, nil
}

// handleTerminatedProviderBackupAfterTimeWindowExpired lets a provider backup that already reached a
// terminal phase finish its regular run.
func (c *defaultReconciler) handleTerminatedProviderBackupAfterTimeWindowExpired(
	ctx context.Context,
	backup *backupv1.Backup,
) (action, error) {
	logging.Debug(ctx, "ensureBackupIsCanceledAfterTimeWindowExpired: time window has expired, Backup has terminated -> Canceled = False, NEXT")

	if err := c.patchStatus(ctx, backup, func(status *backupv1.BackupStatus) {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type:    backupv1.ConditionCanceled,
			Status:  metav1.ConditionFalse,
			Reason:  reasonTimeWindowExpiredBackupTerminated,
			Message: "The backup had terminated when the time window expired.",
		})
	}); err != nil {
		return Abort, fmt.Errorf("patch status to mark the canceled condition as 'time window expired and backup has terminated'")
	}

	return Next, nil
}

func (c *defaultReconciler) hasTimeWindowExpired(ctx context.Context, backup *backupv1.Backup) (bool, error) {
	var backupConfigMap = &corev1.ConfigMap{}
	err := c.client.Get(ctx, types.NamespacedName{Namespace: backup.Namespace, Name: backupConfigMapName}, backupConfigMap)
	if err != nil {
		return false, fmt.Errorf("get backup operator config map '%s/%s': %w", backup.Namespace, backupConfigMapName, err)
	}

	backupRetryTimeLimitAsStr, ok := backupConfigMap.Data[backupRetryTimeLimitKey]
	if !ok {
		return false, fmt.Errorf("read key '%s' from backup operator config map '%s'", backupRetryTimeLimitKey, backupConfigMapName)
	}

	backupRetryTimeLimit, err := strconv.Atoi(backupConfigMap.Data[backupRetryTimeLimitKey])
	if err != nil {
		return false, fmt.Errorf("convert backup retry limit from string '%s' to int: %w", backupRetryTimeLimitAsStr, err)
	}

	return c.clock.Now().Sub(backup.CreationTimestamp.Time) > time.Duration(backupRetryTimeLimit)*time.Minute, nil
}

func isProviderBackupInProgress(backup *velerov1.Backup) bool {
	return slices.Contains(veleroBackupIsRunningPhases, backup.Status.Phase)
}

func hasProviderBackupFailed(backup *velerov1.Backup) bool {
	return slices.Contains(veleroBackupFailedPhases, backup.Status.Phase)
}

func hasProviderBackupSucceeded(backup *velerov1.Backup) bool {
	return backup.Status.Phase == velerov1.BackupPhaseCompleted
}

// isPostProcessing reports that the backup has no work left to do and only owes its post-processing:
// switching the maintenance mode off, releasing the lease and writing the terminal condition.
func isPostProcessing(backup *backupv1.Backup) bool {
	providerSucceeded := meta.FindStatusCondition(backup.Status.Conditions, backupv1.ConditionProviderSucceeded)
	if hasBackupSucceededOrFailed(providerSucceeded) {
		return true
	}
	return meta.IsStatusConditionTrue(backup.Status.Conditions, backupv1.ConditionCanceled)
}

func hasBackupSucceededOrFailed(condition *metav1.Condition) bool {
	return condition != nil && (condition.Status == metav1.ConditionTrue || condition.Status == metav1.ConditionFalse)
}
