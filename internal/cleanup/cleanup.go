package cleanup

import (
	"context"
	"fmt"
	"slices"
	"time"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/cloudogu/k8s-backup-operator/internal/controller/restore/state"
	"github.com/cloudogu/k8s-backup-operator/internal/logging"
	componentv1 "github.com/cloudogu/k8s-component-lib/api/v1"
	doguv2 "github.com/cloudogu/k8s-dogu-lib/v3/api/v2"
	doguv3 "github.com/cloudogu/k8s-dogu-lib/v3/api/v3beta1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const defaultWaitTime = time.Second * 3
const backupScopeLabelKey = "k8s.cloudogu.com/backup-scope"

var (
	doguGVK = doguv2.GroupVersion.WithKind("Dogu")
	pvcGVK  = corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim")
	// componentResourceGVKs are the kinds of the resources with a backup scope, in the order of their deletion.
	componentResourceGVKs = []schema.GroupVersionKind{
		corev1.SchemeGroupVersion.WithKind("ConfigMap"),
		pvcGVK,
		corev1.SchemeGroupVersion.WithKind("Secret"),
	}
)

type k8sClient interface {
	Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error
	List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error
	Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error
}

// DefaultCleanupManager deletes the resources in its namespace that a restore replaces.
type DefaultCleanupManager struct {
	client    k8sClient
	namespace string
	// deleteWaitTime is the interval in which a deleted resource is checked for being gone.
	deleteWaitTime time.Duration
}

// NewManager creates a new instance of DefaultCleanupManager.
// The client should read uncached, because the cleanup waits for the deletions to be visible.
func NewManager(client k8sClient, namespace string) *DefaultCleanupManager {
	return &DefaultCleanupManager{client: client, namespace: namespace, deleteWaitTime: defaultWaitTime}
}

// CleanupDogus deletes the dogus and their pvcs that need to be deleted before restoring the backup.
// It reports whether the deletion completed; until then it has to be called again.
// For a unit backup only the restored dogus are deleted; ignored or excluded ones are kept.
// For a legacy backup all dogus are deleted, because the whole backup is restored.
//
// The dogus are cleaned up separately from the component resources, because components may still be
// needed to complete the deletion of a dogu (e.g. an operator removing the finalizers of resources the dogu brought along).
func (c *DefaultCleanupManager) CleanupDogus(ctx context.Context, restoreState state.RestoreState, spec backupv1.RestoreSpec) (bool, error) {
	logging.Info(ctx, "starting dogu cleanup before restore...", "kind", restoreState.Kind)

	selectors, err := newCleanupSelectors(restoreState, spec)
	if err != nil {
		return false, fmt.Errorf("failed to determine the dogus to clean up: %w", err)
	}

	if selectors.dogus == nil {
		logging.Info(ctx, "no dogus to clean up")
		return true, nil
	}

	return c.cleanupDogus(ctx, selectors.dogus, selectors.doguPVCs)
}

// CleanupComponents deletes the resources with a backup scope of the components that need to be deleted before
// restoring the backup. It reports whether the deletion completed; until then it has to be called again.
// For a unit backup only the resources of the restored components are deleted; ignored or excluded ones are kept.
// For a legacy backup all resources with a backup scope are deleted, because the whole backup is restored.
func (c *DefaultCleanupManager) CleanupComponents(ctx context.Context, restoreState state.RestoreState, spec backupv1.RestoreSpec) (bool, error) {
	logging.Info(ctx, "starting component cleanup before restore...", "kind", restoreState.Kind)

	selectors, err := newCleanupSelectors(restoreState, spec)
	if err != nil {
		return false, fmt.Errorf("failed to determine the component resources to clean up: %w", err)
	}

	if selectors.componentResources == nil {
		logging.Info(ctx, "no components to clean up component resources for")
		return true, nil
	}

	return c.cleanupComponentResources(ctx, selectors.componentResources)
}

// cleanupDogus deletes the dogus and the dogu pvcs matching the selectors.
// The pvcs are deleted separately because the statefulset pvcs of v3 dogus are not owned by their dogu.
func (c *DefaultCleanupManager) cleanupDogus(ctx context.Context, doguSelector, pvcSelector labels.Selector) (done bool, err error) {
	var dogusDone bool
	if dogusDone, err = c.deleteMatching(ctx, doguGVK, doguSelector); err != nil {
		return false, fmt.Errorf("failed to cleanup dogus: %w", err)
	}

	var pvcsDone bool
	if pvcsDone, err = c.deleteMatching(ctx, pvcGVK, pvcSelector); err != nil {
		return false, fmt.Errorf("failed to cleanup dogu pvcs: %w", err)
	}

	return dogusDone && pvcsDone, nil
}

// cleanupComponentResources deletes all component resources matching the selector
func (c *DefaultCleanupManager) cleanupComponentResources(ctx context.Context, componentResourcesSelector labels.Selector) (done bool, err error) {
	var inProgress bool
	for _, gvk := range componentResourceGVKs {
		if done, err = c.deleteMatching(ctx, gvk, componentResourcesSelector); err != nil {
			return false, fmt.Errorf("failed to cleanup component resources: %w", err)
		} else if !done {
			inProgress = true
		}
	}
	return !inProgress, nil
}

// cleanupSelectors select the resources to delete before the restore; a nil selector means nothing to delete.
type cleanupSelectors struct {
	dogus              labels.Selector
	doguPVCs           labels.Selector
	componentResources labels.Selector
}

func newCleanupSelectors(restoreState state.RestoreState, spec backupv1.RestoreSpec) (cleanupSelectors, error) {
	switch restoreState.Kind {
	case state.KindLegacy:
		return legacyCleanupSelectors()
	case state.KindUnits:
		v2Dogus, v3Dogus := restoreState.RestoredDogus(spec)
		return unitCleanupSelectors(slices.Concat(v2Dogus, v3Dogus), restoreState.RestoredComponents(spec))
	default:
		return cleanupSelectors{}, fmt.Errorf("cannot clean up for a backup of kind %q", restoreState.Kind)
	}
}

// legacyCleanupSelectors select all dogus and all resources with a backup scope.
// The pvcs of v2 dogus are deleted with their dogu; those of v3 dogus are selected by their dogu label.
func legacyCleanupSelectors() (cleanupSelectors, error) {
	doguPVCs, err := selectorOf(doguv3.DoguLabelName, selection.Exists)
	if err != nil {
		return cleanupSelectors{}, err
	}
	componentResources, err := selectorOf(backupScopeLabelKey, selection.Exists)
	if err != nil {
		return cleanupSelectors{}, err
	}

	return cleanupSelectors{dogus: labels.Everything(), doguPVCs: doguPVCs, componentResources: componentResources}, nil
}

// unitCleanupSelectors select the given dogus and the resources with a backup scope of the given components.
// A label selector with the operator "in" requires at least one value, so a selector without values stays nil.
func unitCleanupSelectors(dogus, components []string) (cleanupSelectors, error) {
	var selectors cleanupSelectors

	if len(dogus) > 0 {
		doguSelector, err := selectorOf(doguv3.DoguLabelName, selection.In, dogus...)
		if err != nil {
			return cleanupSelectors{}, err
		}
		selectors.dogus = doguSelector
		selectors.doguPVCs = doguSelector
	}

	if len(components) > 0 {
		componentResources, err := selectorOf(backupScopeLabelKey, selection.Exists)
		if err != nil {
			return cleanupSelectors{}, err
		}
		componentRequirement, err := labels.NewRequirement(componentv1.ComponentNameLabelKey, selection.In, components)
		if err != nil {
			return cleanupSelectors{}, fmt.Errorf("failed to create label selector: %w", err)
		}
		selectors.componentResources = componentResources.Add(*componentRequirement)
	}

	return selectors, nil
}

func selectorOf(key string, operator selection.Operator, values ...string) (labels.Selector, error) {
	requirement, err := labels.NewRequirement(key, operator, values)
	if err != nil {
		return nil, fmt.Errorf("failed to create label selector: %w", err)
	}
	return labels.NewSelector().Add(*requirement), nil
}
