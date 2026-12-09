package restore

import (
	"context"
	"fmt"
	"time"

	k8sv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/cloudogu/k8s-backup-operator/internal/conditions"
	"github.com/cloudogu/k8s-backup-operator/internal/logging"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ensureWorkloadsReady observes the workloads after scale-up without blocking a controller worker.
// A workload that is still converging causes a controlled retry, while observation errors use the
// controller-runtime backoff. Readiness is checked again even after its reason was persisted, so a
// workload that regressed cannot let the workflow proceed.
//
// The wait is limited by the restore timeout, measured from the start of the restore. Once it
// expired, the recovery continues without the workloads, so that the maintenance mode is switched
// off and the restore ends as failed instead of reconciling forever.
func (r *restoreReconciler) ensureWorkloadsReady(
	ctx context.Context,
	restore *k8sv1.Restore,
) (*k8sv1.Restore, stageOutcome) {
	if hasWorkloadsReadinessTimedOut(restore) {
		return restore, next()
	}

	ready, err := r.scaleManager.AreWorkloadsReady(ctx)
	if err != nil {
		return restore, retryOnError(fmt.Errorf("failed to observe workloads after scale-up: %w", err))
	}

	condition := meta.FindStatusCondition(restore.Status.Conditions, k8sv1.ConditionWorkloadsRecovered)
	if !ready {
		return r.handleWorkloadsNotReady(ctx, restore, condition)
	}
	return r.handleWorkloadsReady(ctx, restore, condition)
}

func (r *restoreReconciler) handleWorkloadsNotReady(
	ctx context.Context,
	restore *k8sv1.Restore,
	condition *metav1.Condition,
) (*k8sv1.Restore, stageOutcome) {
	if running := restoreRunningFor(restore, time.Now()); running >= r.restoreTimeout {
		return r.reportWorkloadsReadinessTimeout(ctx, restore, running)
	}

	if condition != nil &&
		condition.Status == metav1.ConditionUnknown &&
		condition.Reason == ReasonWaitingForWorkloads {
		logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the workloads have not reached their target state yet")
		return restore, retryAfter(defaultRequeueDelay)
	}

	updated, err := newConditionUpdater(r.k8sClient).setConditions(ctx, restore, metav1.Condition{
		Type:    k8sv1.ConditionWorkloadsRecovered,
		Status:  metav1.ConditionUnknown,
		Reason:  ReasonWaitingForWorkloads,
		Message: "The workloads have not reached their target replica count and availability yet.",
	})
	if err != nil {
		return restore, retryOnError(fmt.Errorf(
			"failed to persist workload readiness wait for restore %s: %w",
			restore.Name,
			err,
		))
	}

	logging.Info(ctx, "waiting for the workloads to become ready")
	logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the workload readiness wait was persisted")
	return updated, retryAfter(defaultRequeueDelay)
}

func (r *restoreReconciler) handleWorkloadsReady(
	ctx context.Context,
	restore *k8sv1.Restore,
	condition *metav1.Condition,
) (*k8sv1.Restore, stageOutcome) {
	if condition != nil &&
		condition.Status == metav1.ConditionUnknown &&
		(condition.Reason == ReasonWorkloadsReady ||
			condition.Reason == ReasonScaleUpFinalized ||
			condition.Reason == ReasonMaintenanceModeDeactivated) {
		return restore, next()
	}

	updated, err := newConditionUpdater(r.k8sClient).setConditions(ctx, restore, metav1.Condition{
		Type:    k8sv1.ConditionWorkloadsRecovered,
		Status:  metav1.ConditionUnknown,
		Reason:  ReasonWorkloadsReady,
		Message: "All workloads reached their target replica count and availability.",
	})
	if err != nil {
		return restore, retryOnError(fmt.Errorf(
			"failed to persist workload readiness for restore %s: %w",
			restore.Name,
			err,
		))
	}

	logging.Info(ctx, "the workloads are ready")
	logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the workload readiness was persisted")
	return updated, retryAfter(defaultRequeueDelay)
}

// reportWorkloadsReadinessTimeout persists that the workloads did not become ready in time. The
// following stages finalize the scale-up and switch the maintenance mode off nonetheless, so that the
// ecosystem is accessible again, and the restore ends as failed.
func (r *restoreReconciler) reportWorkloadsReadinessTimeout(
	ctx context.Context,
	restore *k8sv1.Restore,
	running time.Duration,
) (*k8sv1.Restore, stageOutcome) {
	message := fmt.Sprintf("The workloads did not reach their target replica count and availability before the restore timeout of %s expired.", r.restoreTimeout)
	updated, err := newConditionUpdater(r.k8sClient).setConditions(ctx, restore, metav1.Condition{
		Type:    k8sv1.ConditionWorkloadsRecovered,
		Status:  metav1.ConditionFalse,
		Reason:  ReasonWorkloadsReadinessTimedOut,
		Message: message,
	})
	if err != nil {
		return restore, retryOnError(fmt.Errorf(
			"failed to persist the workload readiness timeout of restore %s: %w",
			restore.Name,
			err,
		))
	}

	r.recorder.Eventf(restore, nil, corev1.EventTypeWarning, ReasonWorkloadsReadinessTimedOut, actionRecoverWorkloads, "%s", message)
	logging.Info(ctx, "the workloads did not become ready in time, continuing the recovery without them",
		"timeout", r.restoreTimeout, "running for", conditions.FormatWaitDuration(running))
	logging.Debug(ctx, "Retrying restore reconciliation", "reason", "the workload readiness timeout was persisted")
	return updated, retryAfter(defaultRequeueDelay)
}
