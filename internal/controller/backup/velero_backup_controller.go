package backup

import (
	"context"
	"fmt"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

type veleroBackupReconciler interface {
	ensureBackupSynced(ctx context.Context, veleroBackup *velerov1.Backup) error
	deleteBackupIfExists(ctx context.Context, key client.ObjectKey) error
}

// VeleroBackupController reconciles Velero backups with their cloudogu Backup counterpart.
type VeleroBackupController struct {
	client     client.Client
	reconciler veleroBackupReconciler
}

func NewVeleroBackupController(client client.Client, reconciler veleroBackupReconciler) *VeleroBackupController {
	return &VeleroBackupController{client: client, reconciler: reconciler}
}

func (c *VeleroBackupController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// get velero backup from request
	veleroBackup := &velerov1.Backup{}
	if err := c.client.Get(ctx, req.NamespacedName, veleroBackup); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("get velero backup %s: %w", req.NamespacedName, err)
		}
		if err = c.reconciler.deleteBackupIfExists(ctx, req.NamespacedName); err != nil {
			return ctrl.Result{}, fmt.Errorf("delete cloudogu backup for deleted velero backup %s: %w", req.NamespacedName, err)
		}
		return ctrl.Result{}, nil
	}

	if !veleroBackup.DeletionTimestamp.IsZero() {
		if err := c.reconciler.deleteBackupIfExists(ctx, req.NamespacedName); err != nil {
			return ctrl.Result{}, fmt.Errorf("delete cloudogu backup for deleting velero backup %s: %w", req.NamespacedName, err)
		}
		return ctrl.Result{}, nil
	}

	// Create the backup of the velero backup and synchronize its status. If the backup was created concurrently, the
	// error makes the request retry, so the status is still synchronized.
	if err := c.reconciler.ensureBackupSynced(ctx, veleroBackup); err != nil {
		return ctrl.Result{}, fmt.Errorf("ensure cloudogu backup for velero backup %s: %w", req.NamespacedName, err)
	}

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
//
// Unit backups are synchronized by the UnitSyncController, so only legacy Velero backups
// without unit label are synced here. Filtering on events instead of in Reconcile also skips deletions
// of unit backups, whose labels are no longer readable once the Velero backup is gone.
func (c *VeleroBackupController) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("velero-backup-sync").
		For(&velerov1.Backup{}, builder.WithPredicates(predicate.NewPredicateFuncs(isLegacyBackup))).
		Complete(c)
}

func isLegacyBackup(obj client.Object) bool {
	_, isUnitBackup := obj.GetLabels()[backupv1.BackupLabelKey]
	return !isUnitBackup
}
