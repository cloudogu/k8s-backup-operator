package cleanup

import (
	"context"
	"fmt"

	"github.com/cloudogu/k8s-backup-operator/internal/logging"
	k8sErr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// deleteMatching deletes all resources of the given kind in the namespace that match the selector.
// It adds the wait for each deletion to the wait group.
func (c *DefaultCleanupManager) deleteMatching(ctx context.Context, gvk schema.GroupVersionKind, selector labels.Selector) (done bool, err error) {
	logging.Info(ctx, "deleting resources before restore...", "kind", gvk.Kind, "selector", selector.String())

	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk)
	if err := c.client.List(ctx, list, client.InNamespace(c.namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return false, fmt.Errorf("failed to list %s: %w", gvk.Kind, err)
	}

	for _, item := range list.Items {
		// The items of a list do not necessarily carry their kind.
		item.SetGroupVersionKind(gvk)
		key := client.ObjectKeyFromObject(&item)

		// Delete in foreground, so that all depending resources are deleted before the resource.
		err := c.client.Delete(ctx, &item, client.PropagationPolicy(metav1.DeletePropagationForeground))
		if k8sErr.IsNotFound(err) {
			logging.Debug(ctx, "resource was already deleted", "kind", gvk.Kind, "name", key.Name)
			continue
		} else if err != nil {
			return false, fmt.Errorf("failed to delete %s %q: %w", gvk.Kind, key.Name, err)
		}
	}

	return len(list.Items) == 0, nil
}
