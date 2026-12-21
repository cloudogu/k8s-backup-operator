package backup

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestUnitTimestamps(t *testing.T) {
	newUnit := func(start, completion *time.Time) velerov1.Backup {
		unit := velerov1.Backup{}
		if start != nil {
			unit.Status.StartTimestamp = &metav1.Time{Time: *start}
		}
		if completion != nil {
			unit.Status.CompletionTimestamp = &metav1.Time{Time: *completion}
		}
		return unit
	}
	base := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	at := func(minutes int) *time.Time {
		value := base.Add(time.Duration(minutes) * time.Minute)
		return &value
	}

	t.Run("use the earliest start and the latest completion", func(t *testing.T) {
		start, completion := unitTimestamps([]velerov1.Backup{
			newUnit(at(2), at(5)),
			newUnit(at(0), at(3)),
			newUnit(at(1), at(9)),
		})

		assert.Equal(t, *at(0), start.Time)
		assert.Equal(t, *at(9), completion.Time)
	})

	t.Run("skip units without timestamps", func(t *testing.T) {
		start, completion := unitTimestamps([]velerov1.Backup{
			newUnit(nil, nil),
			newUnit(at(4), nil),
			newUnit(nil, at(6)),
		})

		assert.Equal(t, *at(4), start.Time)
		assert.Equal(t, *at(6), completion.Time)
	})

	t.Run("stay zero without any timestamps", func(t *testing.T) {
		start, completion := unitTimestamps([]velerov1.Backup{newUnit(nil, nil)})

		assert.True(t, start.IsZero())
		assert.True(t, completion.IsZero())
	})
}
