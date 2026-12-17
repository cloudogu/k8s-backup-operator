package config

import (
	"context"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	configMapName     = "k8s-backup-operator-backup-config"
	retryTimeLimitKey = "retryTimeLimit"
)

type k8sClient interface {
	client.Client
}

type getter struct {
	client    k8sClient
	namespace string
}

func NewGetter(client client.Client, namespace string) Getter {
	return &getter{client: client, namespace: namespace}
}

type Getter interface {
	// GetRetryLimit returns the configuration value for the retrylimit as int.
	GetRetryLimit(context.Context) (time.Duration, error)
}

func (g *getter) GetRetryLimit(ctx context.Context) (time.Duration, error) {
	configMap := &corev1.ConfigMap{}
	err := g.client.Get(ctx, types.NamespacedName{Name: configMapName, Namespace: g.namespace}, configMap)
	if err != nil {
		return 0, fmt.Errorf("get backup operator config map '%s/%s': %w", g.namespace, configMapName, err)
	}

	backupRetryTimeLimitStr, ok := configMap.Data[retryTimeLimitKey]
	if !ok {
		return 0, fmt.Errorf("read key '%s' from backup operator config map '%s'", retryTimeLimitKey, configMapName)
	}

	retryLimit, err := strconv.Atoi(backupRetryTimeLimitStr)
	if err != nil {
		return 0, fmt.Errorf("convert backup retry limit from string '%s' to int: %w", backupRetryTimeLimitStr, err)
	}

	return time.Duration(retryLimit) * time.Minute, nil
}
