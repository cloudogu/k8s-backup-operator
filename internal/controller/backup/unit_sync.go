package backup

import (
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// unitTimestamps returns the earliest start and the latest completion of the units. A synchronized backup starts
// with its first unit and is completed with its last unit. Units without timestamps are skipped, so a timestamp
// stays zero if no unit has one.
func unitTimestamps(units []velerov1.Backup) (start metav1.Time, completion metav1.Time) {
	for _, unit := range units {
		if unitStart := unit.Status.StartTimestamp; unitStart != nil && (start.IsZero() || unitStart.Before(&start)) {
			start = *unitStart
		}
		if unitCompletion := unit.Status.CompletionTimestamp; unitCompletion != nil && completion.Before(unitCompletion) {
			completion = *unitCompletion
		}
	}
	return start, completion
}
