package config

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testNamespace = "test"

func TestGetRetryLimit(t *testing.T) {
	var testCtx = context.TODO()
	t.Run("should succeed", func(t *testing.T) {
		// given
		cm := &corev1.ConfigMap{Name: "k8s-backup-operator-backup-config", Namespace: testNamespace, Data: map[string]string{retryTimeLimitKey: "10"}}
		fakeClient := fake.NewClientBuilder().WithObjects(cm).Build()

		g := NewGetter(fakeClient, testNamespace)

		// when
		limit, err := g.GetRetryLimit(testCtx)

		// then
		require.NoError(t, err)
		assert.Equal(t, 10*time.Minute, limit)
	})
	t.Run("should fail getting config map", func(t *testing.T) {
		// given
		fakeClient := fake.NewClientBuilder().Build()
		g := NewGetter(fakeClient, testNamespace)

		// when
		_, err := g.GetRetryLimit(testCtx)

		// then
		require.Error(t, err, "failed to get config map [k8s-backup-operator-backup-config]")
	})
	t.Run("should fail converting value", func(t *testing.T) {
		// given
		cm := &corev1.ConfigMap{Name: "k8s-backup-operator-backup-config", Namespace: testNamespace, Data: map[string]string{retryTimeLimitKey: "invalid"}}
		fakeClient := fake.NewClientBuilder().WithObjects(cm).Build()
		g := NewGetter(fakeClient, testNamespace)

		// when
		_, err := g.GetRetryLimit(testCtx)

		// then
		require.Error(t, err, "failed to convert [invalid]: strconv.Atoi: parsing \"invalid\": invalid syntax")
	})
}
