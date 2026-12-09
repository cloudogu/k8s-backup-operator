package restore

import (
	"context"
	"fmt"

	k8sv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/cloudogu/k8s-backup-operator/internal/logging"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ensureRestoreCompleted decides the restore only after workload readiness, replica-label cleanup
// and maintenance-mode deactivation were persisted, so that the ecosystem is usable again whatever
// the outcome. A failed provider restore or workloads that did not become ready in time end the
// restore as failed, otherwise it succeeded. This terminal stage performs no external recovery
// action itself.
func (r *restoreReconciler) ensureRestoreCompleted(
	ctx context.Context,
	restore *k8sv1.Restore,
) (*k8sv1.Restore, stageOutcome) {
	if isTerminal(restore) {
		return restore, abort()
	}

	provider := meta.FindStatusCondition(restore.Status.Conditions, k8sv1.ConditionProviderSucceeded)
	if hasWorkloadsReadinessTimedOut(restore) {
		return r.completeUnrecoveredRestore(ctx, restore, provider)
	}

	recovery := meta.FindStatusCondition(restore.Status.Conditions, k8sv1.ConditionWorkloadsRecovered)
	if recovery == nil ||
		recovery.Status != metav1.ConditionUnknown ||
		recovery.Reason != ReasonMaintenanceModeDeactivated {
		logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the workload recovery has not completed yet")
		return restore, retryAfter(defaultRequeueDelay)
	}

	recovered := reachedMilestone(k8sv1.ConditionWorkloadsRecovered, ReasonWorkloadRecoveryCompleted,
		"The workloads reached their target state, their recovery labels were removed and the maintenance mode was switched off.")

	if provider != nil && provider.Status == metav1.ConditionFalse {
		return r.completeFailedRestore(ctx, restore, recovered, provider)
	}

	updated, err := newConditionUpdater(r.k8sClient).setConditions(ctx, restore,
		recovered,
		reachedMilestone(k8sv1.ConditionSucceeded, ReasonRestoreCompleted,
			"The restore workflow finished successfully."),
	)
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to persist the completed restore %s: %w", restore.Name, err))
	}

	r.recorder.Eventf(restore, nil, corev1.EventTypeNormal, ReasonRestoreCompleted, actionCompleteRestore, "Restore successful")
	logging.Info(ctx, "restore completed successfully")

	return updated, abort()
}

// completeFailedRestore ends a restore whose provider restores failed. The workloads were recovered
// nonetheless, so the ecosystem is accessible again and another restore can be started.
func (r *restoreReconciler) completeFailedRestore(
	ctx context.Context,
	restore *k8sv1.Restore,
	recovered metav1.Condition,
	provider *metav1.Condition,
) (*k8sv1.Restore, stageOutcome) {
	updated, err := newConditionUpdater(r.k8sClient).setConditions(ctx, restore,
		recovered,
		metav1.Condition{
			Type:   k8sv1.ConditionSucceeded,
			Status: metav1.ConditionFalse,
			Reason: provider.Reason,
			Message: fmt.Sprintf("The provider restore failed: %s The workloads were recovered and the maintenance mode was switched off.",
				provider.Message),
		},
	)
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to persist the failed restore %s: %w", restore.Name, err))
	}

	r.recorder.Eventf(restore, nil, corev1.EventTypeWarning, provider.Reason, actionCompleteRestore, "Restore failed; the workloads were recovered")
	logging.Info(ctx, "restore failed, the workloads were recovered", "message", provider.Message)

	return updated, abort()
}

// completeUnrecoveredRestore ends a restore whose workloads did not become ready in time. The
// WorkloadsRecovered condition keeps the timeout. The maintenance mode was switched off
// nonetheless, so the ecosystem is accessible again for an analysis and another restore can be
// started. A failed provider restore is the more likely cause, so it stays the reason of the failure.
func (r *restoreReconciler) completeUnrecoveredRestore(
	ctx context.Context,
	restore *k8sv1.Restore,
	provider *metav1.Condition,
) (*k8sv1.Restore, stageOutcome) {
	reason := ReasonWorkloadsReadinessTimedOut
	message := fmt.Sprintf("The workloads did not become ready before the restore timeout of %s expired. The maintenance mode was switched off.", r.restoreTimeout)
	if provider != nil && provider.Status == metav1.ConditionFalse {
		reason = provider.Reason
		message = fmt.Sprintf("The provider restore failed: %s %s", provider.Message, message)
	}

	updated, err := newConditionUpdater(r.k8sClient).setConditions(ctx, restore, metav1.Condition{
		Type:    k8sv1.ConditionSucceeded,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to persist the failed restore %s: %w", restore.Name, err))
	}

	r.recorder.Eventf(restore, nil, corev1.EventTypeWarning, reason, actionCompleteRestore, "Restore failed; the workloads did not become ready in time")
	logging.Info(ctx, "restore failed, the workloads did not become ready in time", "message", message)

	return updated, abort()
}
