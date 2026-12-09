package config

import (
	"fmt"
	"os"
	"testing"

	"github.com/Masterminds/semver/v3"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func TestNewOperatorConfig(t *testing.T) {
	t.Run("should fail to read stage and parse version", func(t *testing.T) {
		// given
		t.Setenv(StageEnvVar, "")
		err := os.Unsetenv(StageEnvVar)
		require.NoError(t, err)

		oldLog := log
		defer func() { log = oldLog }()
		logMock := newMockLogSink(t)
		logMock.EXPECT().Init(mock.Anything).Return()
		logMock.EXPECT().Error(mock.Anything, "Error reading stage environment variable. Use stage production").Return()
		log = logr.New(logMock)

		// when
		actual, err := NewOperatorConfig("not-semver")

		// then
		require.Error(t, err)
		assert.ErrorContains(t, err, "failed to parse version")
		assert.Nil(t, actual)
	})
	t.Run("should use development stage and fail to get namespace", func(t *testing.T) {
		// given
		t.Setenv(StageEnvVar, StageDevelopment)
		t.Setenv(namespaceEnvVar, "")
		err := os.Unsetenv(namespaceEnvVar)
		require.NoError(t, err)

		oldLog := log
		defer func() { log = oldLog }()
		logMock := newMockLogSink(t)
		logMock.EXPECT().Init(mock.Anything).Return()
		logMock.EXPECT().Enabled(0).Return(true)
		logMock.EXPECT().Info(0, "Version: [0.1.0]").Return()
		logMock.EXPECT().Info(0, "Starting in development mode! This is not recommended for production!").Return()
		log = logr.New(logMock)

		// when
		actual, err := NewOperatorConfig("0.1.0")

		// then
		require.Error(t, err)
		assert.ErrorContains(t, err, "failed to read namespace: failed to get env var [NAMESPACE]: environment variable NAMESPACE must be set")
		assert.Nil(t, actual)
	})
	t.Run("should use development stage and succeed", func(t *testing.T) {
		// given
		t.Setenv(StageEnvVar, StageDevelopment)
		t.Setenv(namespaceEnvVar, "ecosystem")
		t.Setenv(imagePullSecretsEnvVar, "ces-container-registries,other")

		oldLog := log
		defer func() { log = oldLog }()
		logMock := newMockLogSink(t)
		logMock.EXPECT().Init(mock.Anything).Return()
		logMock.EXPECT().Enabled(0).Return(true)
		logMock.EXPECT().Info(0, "Version: [0.1.0]").Return()
		logMock.EXPECT().Info(0, "Starting in development mode! This is not recommended for production!").Return()
		logMock.EXPECT().Info(0, "Deploying the k8s dogu operator in namespace ecosystem").Return()
		logMock.EXPECT().Info(0, "Using image pull secrets: [{ces-container-registries} {other}]").Return()
		logMock.EXPECT().Info(0, "Using backup requeue time: 5").Return()
		logMock.EXPECT().Info(0, "Using backup storage name: default").Return()
		logMock.EXPECT().Info(0, "Using provider deployment name: velero").Return()
		logMock.EXPECT().Info(0, "Using restore workload readiness timeout in minutes: 30").Return()
		log = logr.New(logMock)

		// when
		actual, err := NewOperatorConfig("0.1.0")

		// then
		require.NoError(t, err)
		expected := &OperatorConfig{
			Version:   semver.MustParse("0.1.0"),
			Namespace: "ecosystem",
			ImagePullSecrets: []corev1.LocalObjectReference{
				{Name: "ces-container-registries"},
				{Name: "other"},
			},
			RequeueTimeSeconds:     5,
			BackupStorageName:      "default",
			ProviderDeploymentName: "velero",

			RestoreWorkloadReadinessTimeoutMinutes: 30,
		}
		assert.Equal(t, expected, actual)
	})
}

func TestGetLogLevel(t *testing.T) {
	tests := []struct {
		name    string
		want    string
		wantErr assert.ErrorAssertionFunc
	}{
		{
			name:    "test log level not set",
			wantErr: assert.Error,
		},
		{
			name:    "test log level set to debug",
			want:    "debug",
			wantErr: assert.NoError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.want != "" {
				t.Setenv(logLevelEnvVar, tt.want)
			} else {
				_ = os.Unsetenv(logLevelEnvVar)
			}
			got, err := GetLogLevel()
			if !tt.wantErr(t, err, fmt.Sprintf("GetLogLevel()")) {
				return
			}
			assert.Equalf(t, tt.want, got, "GetLogLevel()")
		})
	}
}

func TestGetRestoreWorkloadReadinessTimeoutMinutes(t *testing.T) {
	t.Run("should use the default if the variable is not set", func(t *testing.T) {
		actual, err := getRestoreWorkloadReadinessTimeoutMinutes()

		require.NoError(t, err)
		assert.Equal(t, 30, actual)
	})
	t.Run("should use the configured minutes", func(t *testing.T) {
		t.Setenv(restoreWorkloadReadinessTimeoutEnvVar, "45")

		actual, err := getRestoreWorkloadReadinessTimeoutMinutes()

		require.NoError(t, err)
		assert.Equal(t, 45, actual)
	})
	t.Run("should fail on a value that is not a number", func(t *testing.T) {
		t.Setenv(restoreWorkloadReadinessTimeoutEnvVar, "30m")

		_, err := getRestoreWorkloadReadinessTimeoutMinutes()

		require.Error(t, err)
		assert.ErrorContains(t, err, "parse environment variable RESTORE_WORKLOAD_READINESS_TIMEOUT_MINUTES")
	})
	t.Run("should fail on a value that is not positive", func(t *testing.T) {
		t.Setenv(restoreWorkloadReadinessTimeoutEnvVar, "0")

		_, err := getRestoreWorkloadReadinessTimeoutMinutes()

		require.Error(t, err)
		assert.ErrorContains(t, err, "RESTORE_WORKLOAD_READINESS_TIMEOUT_MINUTES must be greater than zero")
	})
}
