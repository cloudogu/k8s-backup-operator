package restore

import (
	"context"
	"errors"
	"fmt"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	componentv1 "github.com/cloudogu/k8s-component-lib/api/v1"
	serviceaccountv2 "github.com/cloudogu/k8s-serviceaccount-lib/v2/api/v2"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type SAREProtector struct {
	namespace string
	client    k8sClient
}

func NewSAREProtector(client k8sClient, namespace string) *SAREProtector {
	return &SAREProtector{namespace: namespace, client: client}
}

func (s *SAREProtector) ProtectSARE(ctx context.Context, restoredDogus, restoredComponents []string) error {
	if len(restoredDogus) > 0 {
		inRestoredDogus, err := labels.NewRequirement(backupv1.DoguNameLabelKey, selection.In, restoredDogus)
		if err != nil {
			return fmt.Errorf("create dogus selector: %w", err)
		}

		doguSelector := labels.NewSelector().Add(*inRestoredDogus)
		err = s.protectSelected(ctx, doguSelector)
		if err != nil {
			return fmt.Errorf("protect dogu SAREs: %w", err)
		}
	}

	if len(restoredComponents) > 0 {
		inRestoredComponents, err := labels.NewRequirement(componentv1.ComponentNameLabelKey, selection.In, restoredComponents)
		if err != nil {
			return fmt.Errorf("create components selector: %w", err)
		}

		componentSelector := labels.NewSelector().Add(*inRestoredComponents)
		err = s.protectSelected(ctx, componentSelector)
		if err != nil {
			return fmt.Errorf("protect component SAREs: %w", err)
		}
	}

	return nil
}

func (s *SAREProtector) protectSelected(ctx context.Context, selector labels.Selector) error {
	sareList := serviceaccountv2.ServiceAccountRequestList{}
	err := s.client.List(ctx, &sareList, client.InNamespace(s.namespace), client.MatchingLabelsSelector{Selector: selector})
	if err != nil {
		return fmt.Errorf("list SAREs with selector %q: %w", selector, err)
	}

	var errs []error
	for _, sare := range sareList.Items {
		if annotationValue := sare.Annotations[serviceaccountv2.DeletionPolicyAnnotationKey]; annotationValue == serviceaccountv2.DeletionPolicyKeepServiceAccountValue {
			continue
		}

		patch := client.MergeFrom(sare.DeepCopy())
		if sare.Annotations == nil {
			sare.Annotations = make(map[string]string, 1)
		}

		// this annotation causes the service account operator to keep the service account in the producer when the SARE is deleted
		sare.Annotations[serviceaccountv2.DeletionPolicyAnnotationKey] = serviceaccountv2.DeletionPolicyKeepServiceAccountValue

		err = s.client.Patch(ctx, &sare, patch)
		if err != nil {
			errs = append(errs, fmt.Errorf("patch SARE %s: %w", sare.Name, err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("add deletion policy: %w", errors.Join(errs...))
	}

	return nil
}
