package cleanup

import (
	"context"
	"testing"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/cloudogu/k8s-backup-operator/internal/controller/restore/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var configMapGVK = corev1.SchemeGroupVersion.WithKind("ConfigMap")

func componentResource(name, component string) *unstructured.Unstructured {
	return newResource(configMapGVK, name, map[string]string{
		backupScopeLabelKey:               "component",
		"k8s.cloudogu.com/component.name": component,
	})
}

func doguPVC(name, dogu string) *unstructured.Unstructured {
	return newResource(pvcGVK, name, map[string]string{"k8s.cloudogu.com/dogu.name": dogu})
}

func TestNewManager(t *testing.T) {
	k8sClient := newMockK8sClient(t)

	actual := NewManager(k8sClient, testNamespace)

	assert.Same(t, k8sClient, actual.client)
	assert.Equal(t, testNamespace, actual.namespace)
	assert.Equal(t, defaultWaitTime, actual.deleteWaitTime)
}

func TestDefaultCleanupManager_CleanupDogusAndComponents(t *testing.T) {
	existingResources := func() []client.Object {
		return []client.Object{
			newDogu("cas"), newDogu("postfix"), newDogu("redmine"),
			// a dogu without the dogu label is only selected by a legacy cleanup
			newResource(doguGVK, "unlabeled", nil),
			doguPVC("cas-data", "cas"), doguPVC("postfix-data", "postfix"),
			componentResource("velero-config", "k8s-velero"), componentResource("loki-config", "k8s-loki"),
			// resources without a backup scope are never deleted
			newResource(configMapGVK, "unscoped", map[string]string{"k8s.cloudogu.com/component.name": "k8s-velero"}),
		}
	}
	units := state.RestoreState{
		Kind:       state.KindUnits,
		V2Dogus:    []string{"cas", "unlabeled"},
		V3Dogus:    []string{"postfix", "redmine"},
		Components: []string{"k8s-loki", "k8s-velero"},
	}

	tests := []struct {
		name               string
		restoreState       state.RestoreState
		spec               backupv1.RestoreSpec
		wantDogusDone      bool
		wantComponentsDone bool
		wantDogus          []string
		wantPVCs           []string
		wantConfigMaps     []string
		wantErrMsg         string
		wantNothingDeleted bool
	}{
		{
			name:               "legacy deletes all dogus and all resources with a backup scope",
			restoreState:       state.RestoreState{Kind: state.KindLegacy, Units: []state.UnitBackup{{}}},
			wantDogusDone:      false,
			wantComponentsDone: false,
			wantDogus:          nil,
			wantPVCs:           nil,
			wantConfigMaps:     []string{"unscoped"},
		},
		{
			name:               "units delete only the restored dogus and components",
			restoreState:       units,
			spec:               backupv1.RestoreSpec{ExcludedDogus: []string{"postfix"}, ExcludedComponents: []string{"k8s-loki"}},
			wantDogusDone:      false,
			wantComponentsDone: false,
			wantDogus:          []string{"postfix", "unlabeled"},
			wantPVCs:           []string{"postfix-data"},
			wantConfigMaps:     []string{"loki-config", "unscoped"},
		},
		{
			name:               "units without restored dogus skip the dogu cleanup",
			restoreState:       units,
			spec:               backupv1.RestoreSpec{ExcludedDogus: []string{"postfix", "redmine"}, Options: &backupv1.UnitOptions{IgnoreV2Dogus: true}},
			wantDogusDone:      true,
			wantComponentsDone: false,
			wantDogus:          []string{"cas", "postfix", "redmine", "unlabeled"},
			wantPVCs:           []string{"cas-data", "postfix-data"},
			wantConfigMaps:     []string{"unscoped"},
		},
		{
			name:               "units without restored components skip the component resource cleanup",
			restoreState:       units,
			spec:               backupv1.RestoreSpec{ExcludedComponents: []string{"k8s-loki", "k8s-velero"}},
			wantDogusDone:      false,
			wantComponentsDone: true,
			wantDogus:          []string{"unlabeled"},
			wantPVCs:           nil,
			wantConfigMaps:     []string{"loki-config", "unscoped", "velero-config"},
		},
		{
			name:         "nothing to delete means done",
			restoreState: units,
			spec: backupv1.RestoreSpec{
				ExcludedDogus:      []string{"cas", "postfix", "redmine", "unlabeled"},
				ExcludedComponents: []string{"k8s-loki", "k8s-velero"},
				Options: &backupv1.UnitOptions{
					IgnoreGlobalConfig: true,
					IgnoreV2Dogus:      true,
				},
			},
			wantDogusDone:      true,
			wantComponentsDone: true,
			wantDogus:          []string{"cas", "postfix", "redmine", "unlabeled"},
			wantPVCs:           []string{"cas-data", "postfix-data"},
			wantConfigMaps:     []string{"unscoped", "loki-config", "velero-config"},
		},
		{
			name:               "unknown backup kind fails without deleting anything",
			restoreState:       state.RestoreState{Kind: state.KindNotFound},
			wantErrMsg:         "cannot clean up for a backup of kind \"NotFound\"",
			wantNothingDeleted: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k8sClient := newFakeClient(t, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if tt.wantNothingDeleted {
						t.Errorf("unexpected deletion of %s", obj.GetName())
					}
					return c.Delete(ctx, obj, opts...)
				},
			}, existingResources()...)

			manager := newTestManager(k8sClient)

			dogusDone, dogusErr := manager.CleanupDogus(t.Context(), tt.restoreState, tt.spec)
			componentsDone, componentsErr := manager.CleanupComponents(t.Context(), tt.restoreState, tt.spec)

			if tt.wantErrMsg != "" {
				assert.ErrorContains(t, dogusErr, tt.wantErrMsg)
				assert.ErrorContains(t, componentsErr, tt.wantErrMsg)
				return
			}
			require.NoError(t, dogusErr)
			require.NoError(t, componentsErr)
			assert.Equal(t, tt.wantDogusDone, dogusDone, "dogus done")
			assert.Equal(t, tt.wantComponentsDone, componentsDone, "components done")
			assert.ElementsMatch(t, tt.wantDogus, existingNames(t, k8sClient, doguGVK), "dogus")
			assert.ElementsMatch(t, tt.wantPVCs, existingNames(t, k8sClient, pvcGVK), "pvcs")
			assert.ElementsMatch(t, tt.wantConfigMaps, existingNames(t, k8sClient, configMapGVK), "configmaps")
		})
	}
}

func TestDefaultCleanupManager_CleanupDogusAndComponents_errors(t *testing.T) {
	restoreState := state.RestoreState{Kind: state.KindUnits, V3Dogus: []string{"cas"}, Components: []string{"k8s-velero"}}
	failListOf := func(kind string) interceptor.Funcs {
		return interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if list.GetObjectKind().GroupVersionKind().Kind == kind {
					return assert.AnError
				}
				return c.List(ctx, list, opts...)
			},
		}
	}

	tests := []struct {
		name       string
		funcs      interceptor.Funcs
		cleanup    func(*DefaultCleanupManager, context.Context, state.RestoreState, backupv1.RestoreSpec) (bool, error)
		wantErrMsg string
	}{
		{name: "fail to cleanup dogus", funcs: failListOf("Dogu"), cleanup: (*DefaultCleanupManager).CleanupDogus, wantErrMsg: "failed to cleanup dogus"},
		{name: "fail to cleanup dogu pvcs", funcs: failListOf("PersistentVolumeClaim"), cleanup: (*DefaultCleanupManager).CleanupDogus, wantErrMsg: "failed to cleanup dogu pvcs"},
		{name: "fail to cleanup component resources", funcs: failListOf("Secret"), cleanup: (*DefaultCleanupManager).CleanupComponents, wantErrMsg: "failed to cleanup component resources"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k8sClient := newFakeClient(t, tt.funcs)

			_, err := tt.cleanup(newTestManager(k8sClient), t.Context(), restoreState, backupv1.RestoreSpec{})

			assert.ErrorIs(t, err, assert.AnError)
			assert.ErrorContains(t, err, tt.wantErrMsg)
		})
	}
}

// The dogus and the component resources are cleaned up in separate phases, so neither may touch the other.
func TestDefaultCleanupManager_CleanupPhasesAreIndependent(t *testing.T) {
	restoreState := state.RestoreState{Kind: state.KindUnits, V3Dogus: []string{"redmine"}, Components: []string{"k8s-velero"}}
	existingResources := func() []client.Object {
		return []client.Object{newDogu("redmine"), doguPVC("redmine-data", "redmine"), componentResource("velero-config", "k8s-velero")}
	}

	t.Run("the dogu cleanup keeps the component resources", func(t *testing.T) {
		k8sClient := newFakeClient(t, interceptor.Funcs{}, existingResources()...)

		_, err := newTestManager(k8sClient).CleanupDogus(t.Context(), restoreState, backupv1.RestoreSpec{})

		require.NoError(t, err)
		assert.Empty(t, existingNames(t, k8sClient, doguGVK), "dogus")
		assert.Empty(t, existingNames(t, k8sClient, pvcGVK), "pvcs")
		assert.ElementsMatch(t, []string{"velero-config"}, existingNames(t, k8sClient, configMapGVK), "configmaps")
	})

	t.Run("the component cleanup keeps the dogus", func(t *testing.T) {
		k8sClient := newFakeClient(t, interceptor.Funcs{}, existingResources()...)

		_, err := newTestManager(k8sClient).CleanupComponents(t.Context(), restoreState, backupv1.RestoreSpec{})

		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"redmine"}, existingNames(t, k8sClient, doguGVK), "dogus")
		assert.ElementsMatch(t, []string{"redmine-data"}, existingNames(t, k8sClient, pvcGVK), "pvcs")
		assert.Empty(t, existingNames(t, k8sClient, configMapGVK), "configmaps")
	})
}
