package restore

import (
	"context"
	"testing"

	serviceaccountv2 "github.com/cloudogu/k8s-serviceaccount-lib/v2/api/v2"
	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestSAREProtector_ProtectSARE(t *testing.T) {
	type args struct {
		restoredDogus      []string
		restoredComponents []string
	}
	tests := []struct {
		name      string
		client    k8sClient
		args      args
		wantErr   assert.ErrorAssertionFunc
		wantSAREs []serviceaccountv2.ServiceAccountRequest
	}{
		{
			name:   "succeed with no restored dogus or components",
			client: newTestClient(t, interceptor.Funcs{}),
			args: args{
				restoredDogus:      nil,
				restoredComponents: nil,
			},
			wantErr:   assert.NoError,
			wantSAREs: []serviceaccountv2.ServiceAccountRequest{},
		},
		{
			name:   "fail to create dogu selector",
			client: newTestClient(t, interceptor.Funcs{}),
			args: args{
				restoredDogus:      []string{",invalid"},
				restoredComponents: nil,
			},
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorContains(t, err, "create dogus selector", i)
			},
			wantSAREs: []serviceaccountv2.ServiceAccountRequest{},
		},
		{
			name:   "fail to create component selector",
			client: newTestClient(t, interceptor.Funcs{}),
			args: args{
				restoredDogus:      nil,
				restoredComponents: []string{",invalid"},
			},
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorContains(t, err, "create components selector", i)
			},
			wantSAREs: []serviceaccountv2.ServiceAccountRequest{},
		},
		{
			name: "fail to list dogu SAREs",
			client: newTestClient(t, interceptor.Funcs{List: func(ctx context.Context, client client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if len(opts) > 0 {
					return assert.AnError
				}
				return client.List(ctx, list, opts...)
			}}),
			args: args{
				restoredDogus:      []string{"test-dogu"},
				restoredComponents: nil,
			},
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorIs(t, err, assert.AnError) &&
					assert.ErrorContains(t, err, "list SAREs with selector \"k8s.cloudogu.com/dogu.name in (test-dogu)\"", i) &&
					assert.ErrorContains(t, err, "protect dogu SAREs", i)
			},
			wantSAREs: []serviceaccountv2.ServiceAccountRequest{},
		},
		{
			name: "fail to list component SAREs",
			client: newTestClient(t, interceptor.Funcs{List: func(ctx context.Context, client client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if len(opts) > 0 {
					return assert.AnError
				}
				return client.List(ctx, list, opts...)
			}}),
			args: args{
				restoredDogus:      nil,
				restoredComponents: []string{"test-component"},
			},
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorIs(t, err, assert.AnError) &&
					assert.ErrorContains(t, err, "list SAREs with selector \"k8s.cloudogu.com/component.name in (test-component)\"", i) &&
					assert.ErrorContains(t, err, "protect component SAREs", i)
			},
			wantSAREs: []serviceaccountv2.ServiceAccountRequest{},
		},
		{
			name:   "succeed for no SAREs found",
			client: newTestClient(t, interceptor.Funcs{}),
			args: args{
				restoredDogus:      []string{"test-dogu"},
				restoredComponents: []string{"test-component"},
			},
			wantErr:   assert.NoError,
			wantSAREs: []serviceaccountv2.ServiceAccountRequest{},
		},
		{
			name: "fail to patch dogu SARE",
			client: newTestClient(t, interceptor.Funcs{Patch: func(ctx context.Context, client client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				return assert.AnError
			}}, &serviceaccountv2.ServiceAccountRequest{
				Name: "test-sare", Namespace: testNamespace,
				Labels: map[string]string{"k8s.cloudogu.com/dogu.name": "test-dogu"},
			}),
			args: args{
				restoredDogus:      []string{"test-dogu"},
				restoredComponents: nil,
			},
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorIs(t, err, assert.AnError) &&
					assert.ErrorContains(t, err, "patch SARE test-sare", i) &&
					assert.ErrorContains(t, err, "add deletion policy", i) &&
					assert.ErrorContains(t, err, "protect dogu SAREs", i)
			},
			wantSAREs: []serviceaccountv2.ServiceAccountRequest{{
				Name: "test-sare", Namespace: testNamespace, ResourceVersion: "999",
				Labels: map[string]string{"k8s.cloudogu.com/dogu.name": "test-dogu"},
			}},
		},
		{
			name: "fail to patch component SARE",
			client: newTestClient(t, interceptor.Funcs{Patch: func(ctx context.Context, client client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				return assert.AnError
			}}, &serviceaccountv2.ServiceAccountRequest{
				Name: "test-sare", Namespace: testNamespace,
				Labels: map[string]string{"k8s.cloudogu.com/component.name": "test-component"},
			}),
			args: args{
				restoredDogus:      nil,
				restoredComponents: []string{"test-component"},
			},
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorIs(t, err, assert.AnError) &&
					assert.ErrorContains(t, err, "patch SARE test-sare", i) &&
					assert.ErrorContains(t, err, "add deletion policy", i) &&
					assert.ErrorContains(t, err, "protect component SAREs", i)
			},
			wantSAREs: []serviceaccountv2.ServiceAccountRequest{{
				Name: "test-sare", Namespace: testNamespace, ResourceVersion: "999",
				Labels: map[string]string{"k8s.cloudogu.com/component.name": "test-component"},
			}},
		},
		{
			name: "succeed to add annotation to matching SAREs",
			client: newTestClient(t, interceptor.Funcs{},
				&serviceaccountv2.ServiceAccountRequest{
					Name: "test-sare1", Namespace: testNamespace,
					Labels: map[string]string{"k8s.cloudogu.com/component.name": "test-component"},
				},
				&serviceaccountv2.ServiceAccountRequest{
					Name: "test-sare2", Namespace: testNamespace,
					Labels: map[string]string{"k8s.cloudogu.com/dogu.name": "test-dogu"},
				},
				&serviceaccountv2.ServiceAccountRequest{
					Name: "test-sare3", Namespace: testNamespace,
					Labels: map[string]string{"k8s.cloudogu.com/component.name": "other"},
				},
				&serviceaccountv2.ServiceAccountRequest{
					Name: "test-sare4", Namespace: testNamespace,
					Labels: map[string]string{"k8s.cloudogu.com/dogu.name": "other"},
				},
				&serviceaccountv2.ServiceAccountRequest{
					Name: "test-sare5", Namespace: testNamespace,
					// no labels
				},
				&serviceaccountv2.ServiceAccountRequest{
					Name: "test-sare6", Namespace: testNamespace,
					Labels:      map[string]string{"k8s.cloudogu.com/component.name": "test-component"},
					Annotations: map[string]string{serviceaccountv2.DeletionPolicyAnnotationKey: serviceaccountv2.DeletionPolicyKeepServiceAccountValue},
				},
			),
			args: args{
				restoredDogus:      []string{"test-dogu"},
				restoredComponents: []string{"test-component"},
			},
			wantErr: assert.NoError,
			wantSAREs: []serviceaccountv2.ServiceAccountRequest{
				{
					Name: "test-sare1", Namespace: testNamespace, ResourceVersion: "1000",
					Labels:      map[string]string{"k8s.cloudogu.com/component.name": "test-component"},
					Annotations: map[string]string{"k8s.cloudogu.com/deletion-policy": "keep-service-account"},
				},
				{
					Name: "test-sare2", Namespace: testNamespace, ResourceVersion: "1000",
					Labels:      map[string]string{"k8s.cloudogu.com/dogu.name": "test-dogu"},
					Annotations: map[string]string{"k8s.cloudogu.com/deletion-policy": "keep-service-account"},
				},
				{
					Name: "test-sare3", Namespace: testNamespace, ResourceVersion: "999",
					Labels: map[string]string{"k8s.cloudogu.com/component.name": "other"},
				},
				{
					Name: "test-sare4", Namespace: testNamespace, ResourceVersion: "999",
					Labels: map[string]string{"k8s.cloudogu.com/dogu.name": "other"},
				},
				{
					Name: "test-sare5", Namespace: testNamespace, ResourceVersion: "999",
				},
				{
					Name: "test-sare6", Namespace: testNamespace, ResourceVersion: "999", // 999 means not updated
					Labels:      map[string]string{"k8s.cloudogu.com/component.name": "test-component"},
					Annotations: map[string]string{"k8s.cloudogu.com/deletion-policy": "keep-service-account"},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &SAREProtector{
				namespace: testNamespace,
				client:    tt.client,
			}

			tt.wantErr(t, s.ProtectSARE(t.Context(), tt.args.restoredDogus, tt.args.restoredComponents))

			actualSAREs := serviceaccountv2.ServiceAccountRequestList{}
			err := tt.client.List(t.Context(), &actualSAREs)
			assert.NoError(t, err)
			assert.ElementsMatch(t, tt.wantSAREs, actualSAREs.Items)
		})
	}
}
