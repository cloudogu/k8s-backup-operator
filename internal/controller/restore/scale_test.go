package restore

import (
	"context"
	"fmt"
	"testing"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	componentv1 "github.com/cloudogu/k8s-component-lib/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func emptyList(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return nil
}

func TestNewManager(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		// given
		clientMock := newMockK8sClient(t)

		// when
		manager := NewScaleManager(clientMock, testNamespace)

		// then
		require.NotNil(t, manager)
	})
}

func TestDefaultManager_ScaleDown(t *testing.T) {
	type args struct {
		dogus      []string
		components []string
	}
	type want struct {
		err                    assert.ErrorAssertionFunc
		deployments            []appsv1.Deployment
		statefulSets           []appsv1.StatefulSet
		replicaSets            []appsv1.ReplicaSet
		replicationControllers []corev1.ReplicationController
	}
	for _, tt := range []struct {
		name   string
		client k8sClient
		args   args
		want   want
	}{
		{
			name: "should scale down deployments",
			client: fake.NewClientBuilder().WithObjects(&appsv1.Deployment{
				Name:      "test-deploy",
				Namespace: testNamespace,
				Labels: map[string]string{
					backupv1.DoguNameLabelKey: "test-dogu",
				},
				Spec: appsv1.DeploymentSpec{
					Replicas: new(int32(3)),
				},
			}).Build(),
			args: args{dogus: []string{"test-dogu"}},
			want: want{
				err: assert.NoError,
				deployments: []appsv1.Deployment{{
					Name:            "test-deploy",
					Namespace:       testNamespace,
					ResourceVersion: "1000",
					Labels: map[string]string{
						backupv1.DoguNameLabelKey: "test-dogu",
						labelScaledownReplicas:    "3",
					},
					Spec: appsv1.DeploymentSpec{
						Replicas: new(int32(0)),
					},
				}},
			},
		},
		{
			name: "should scale down replicasets",
			client: fake.NewClientBuilder().WithObjects(&appsv1.ReplicaSet{
				Name:      "test-rs",
				Namespace: testNamespace,
				Labels: map[string]string{
					componentv1.ComponentNameLabelKey: "test-component",
				},
				Spec: appsv1.ReplicaSetSpec{
					Replicas: new(int32(2)),
				},
			}).Build(),
			args: args{components: []string{"test-component"}},
			want: want{
				err: assert.NoError,
				replicaSets: []appsv1.ReplicaSet{{
					Name:            "test-rs",
					Namespace:       testNamespace,
					ResourceVersion: "1000",
					Labels: map[string]string{
						componentv1.ComponentNameLabelKey: "test-component",
						labelScaledownReplicas:            "2",
					},
					Spec: appsv1.ReplicaSetSpec{
						Replicas: new(int32(0)),
					},
				}},
			},
		},
		{
			name: "should scale down statefulsets",
			client: fake.NewClientBuilder().WithObjects(&appsv1.StatefulSet{
				Name:      "test-sts",
				Namespace: testNamespace,
				Labels: map[string]string{
					componentv1.ComponentNameLabelKey: "test-component",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(2)),
				},
			}).Build(),
			args: args{components: []string{"test-component"}},
			want: want{
				err: assert.NoError,
				statefulSets: []appsv1.StatefulSet{{
					Name:            "test-sts",
					Namespace:       testNamespace,
					ResourceVersion: "1000",
					Labels: map[string]string{
						componentv1.ComponentNameLabelKey: "test-component",
						labelScaledownReplicas:            "2",
					},
					Spec: appsv1.StatefulSetSpec{
						Replicas: new(int32(0)),
					},
				}},
			},
		},
		{
			name: "should skip replicasets with owner references",
			client: fake.NewClientBuilder().WithObjects(&appsv1.ReplicaSet{
				Name:      "test-rs",
				Namespace: testNamespace,
				Labels: map[string]string{
					backupv1.DoguNameLabelKey: "test-dogu",
				},
				OwnerReferences: []metav1.OwnerReference{
					{Name: "parent-deploy", Kind: "Deployment"},
				},
				Spec: appsv1.ReplicaSetSpec{
					Replicas: new(int32(3)),
				},
			}).Build(),
			args: args{dogus: []string{"test-dogu"}},
			want: want{
				err: assert.NoError,
				replicaSets: []appsv1.ReplicaSet{{
					Name:            "test-rs",
					Namespace:       testNamespace,
					ResourceVersion: "999",
					Labels: map[string]string{
						backupv1.DoguNameLabelKey: "test-dogu",
					},
					OwnerReferences: []metav1.OwnerReference{
						{Name: "parent-deploy", Kind: "Deployment"},
					},
					Spec: appsv1.ReplicaSetSpec{
						Replicas: new(int32(3)),
					},
				}},
			},
		},
		{
			name: "should default to replicas to 0 when nil",
			client: fake.NewClientBuilder().WithObjects(&appsv1.Deployment{
				Name:      "test-deploy",
				Namespace: testNamespace,
				Labels: map[string]string{
					backupv1.DoguNameLabelKey: "test-dogu",
				},
				Spec: appsv1.DeploymentSpec{
					Replicas: nil,
				},
			}).Build(),
			args: args{dogus: []string{"test-dogu"}},
			want: want{
				err: assert.NoError,
				deployments: []appsv1.Deployment{{
					Name:            "test-deploy",
					Namespace:       testNamespace,
					ResourceVersion: "1000",
					Labels: map[string]string{
						backupv1.DoguNameLabelKey: "test-dogu",
						labelScaledownReplicas:    "0",
					},
					Spec: appsv1.DeploymentSpec{
						Replicas: new(int32(0)),
					},
				}},
			},
		},
		{
			name: "should return error on deployment list failure",
			client: fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, client client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				// opts are empty for validating wants
				// not beautiful, but it works ;)
				if _, isDeploy := list.(*appsv1.DeploymentList); len(opts) > 0 && isDeploy {
					return assert.AnError
				}
				return client.List(ctx, list, opts...)
			}}).Build(),
			args: args{dogus: []string{"test-dogu"}},
			want: want{
				err: func(t assert.TestingT, err error, i ...any) bool {
					return assert.ErrorIs(t, err, assert.AnError, i) &&
						assert.ErrorContains(t, err, "list deployments for scaledown", i)
				},
			},
		},
		{
			name: "should return error on deployment update failure",
			client: fake.NewClientBuilder().WithObjects(&appsv1.Deployment{
				Name:      "test-deploy",
				Namespace: testNamespace,
				Labels: map[string]string{
					backupv1.DoguNameLabelKey: "test-dogu",
				},
				Spec: appsv1.DeploymentSpec{
					Replicas: new(int32(3)),
				},
			}).WithInterceptorFuncs(interceptor.Funcs{Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				return assert.AnError
			}}).Build(),
			args: args{dogus: []string{"test-dogu"}},
			want: want{
				err: func(t assert.TestingT, err error, i ...any) bool {
					return assert.ErrorIs(t, err, assert.AnError, i) &&
						assert.ErrorContains(t, err, "scale down dogus: scale down Deployments: scale down deployment test-deploy", i)
				},
				deployments: []appsv1.Deployment{{
					Name:            "test-deploy",
					Namespace:       testNamespace,
					ResourceVersion: "999",
					Labels: map[string]string{
						backupv1.DoguNameLabelKey: "test-dogu",
					},
					Spec: appsv1.DeploymentSpec{
						Replicas: new(int32(3)),
					},
				}},
			},
		},
		{
			name: "should scale down replication-controllers",
			client: fake.NewClientBuilder().WithObjects(&corev1.ReplicationController{
				Name:      "test-rc",
				Namespace: testNamespace,
				Labels: map[string]string{
					componentv1.ComponentNameLabelKey: "test-component",
				},
				Spec: corev1.ReplicationControllerSpec{
					Replicas: new(int32(5)),
				},
			}).Build(),
			args: args{components: []string{"test-component"}},
			want: want{
				err: assert.NoError,
				replicationControllers: []corev1.ReplicationController{{
					Name:            "test-rc",
					Namespace:       testNamespace,
					ResourceVersion: "1000",
					Labels: map[string]string{
						componentv1.ComponentNameLabelKey: "test-component",
						labelScaledownReplicas:            "5",
					},
					Spec: corev1.ReplicationControllerSpec{
						Replicas: new(int32(0)),
					},
				}},
			},
		},
		{
			name:   "should succeed with no resources",
			client: fake.NewClientBuilder().Build(),
			args:   args{dogus: []string{"test-dogu"}, components: []string{"test-component"}},
			want: want{
				err: assert.NoError,
			},
		},
		{
			name: "should scale down standalone replicaset",
			client: fake.NewClientBuilder().WithObjects(&appsv1.ReplicaSet{
				Name:      "test-rc",
				Namespace: testNamespace,
				Labels: map[string]string{
					componentv1.ComponentNameLabelKey: "test-component",
				},
				Spec: appsv1.ReplicaSetSpec{
					Replicas: new(int32(4)),
				},
			}).Build(),
			args: args{components: []string{"test-component"}},
			want: want{
				err: assert.NoError,
				replicaSets: []appsv1.ReplicaSet{{
					Name:            "test-rc",
					Namespace:       testNamespace,
					ResourceVersion: "1000",
					Labels: map[string]string{
						componentv1.ComponentNameLabelKey: "test-component",
						labelScaledownReplicas:            "4",
					},
					Spec: appsv1.ReplicaSetSpec{
						Replicas: new(int32(0)),
					},
				}},
			},
		},
		{
			name: "should return error on statefulset list failure",
			client: fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, client client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				// opts are empty for validating wants
				// not beautiful, but it works ;)
				if _, isStatefulSet := list.(*appsv1.StatefulSetList); len(opts) > 0 && isStatefulSet {
					return assert.AnError
				}
				return client.List(ctx, list, opts...)
			}}).Build(),
			args: args{dogus: []string{"test-dogu"}},
			want: want{
				err: func(t assert.TestingT, err error, i ...any) bool {
					return assert.ErrorIs(t, err, assert.AnError, i) &&
						assert.ErrorContains(t, err, "list statefulsets for scaledown", i)
				},
			},
		},
		{
			name: "should return error on replicaset list failure",
			client: fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, client client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				// opts are empty for validating wants
				// not beautiful, but it works ;)
				if _, isReplicaSet := list.(*appsv1.ReplicaSetList); len(opts) > 0 && isReplicaSet {
					return assert.AnError
				}
				return client.List(ctx, list, opts...)
			}}).Build(),
			args: args{dogus: []string{"test-dogu"}},
			want: want{
				err: func(t assert.TestingT, err error, i ...any) bool {
					return assert.ErrorIs(t, err, assert.AnError, i) &&
						assert.ErrorContains(t, err, "list replicasets for scaledown", i)
				},
			},
		},
		{
			name: "should return error on replication-controller list failure",
			client: fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, client client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				// opts are empty for validating wants
				// not beautiful, but it works ;)
				if _, isReplicationController := list.(*corev1.ReplicationControllerList); len(opts) > 0 && isReplicationController {
					return assert.AnError
				}
				return client.List(ctx, list, opts...)
			}}).Build(),
			args: args{dogus: []string{"test-dogu"}},
			want: want{
				err: func(t assert.TestingT, err error, i ...any) bool {
					return assert.ErrorIs(t, err, assert.AnError, i) &&
						assert.ErrorContains(t, err, "list replicationcontrollers for scaledown", i)
				},
			},
		},
		{
			name: "should return error on statefulset update failure",
			client: fake.NewClientBuilder().WithObjects(&appsv1.StatefulSet{
				Name:      "test-sts",
				Namespace: testNamespace,
				Labels: map[string]string{
					backupv1.DoguNameLabelKey: "test-dogu",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(3)),
				},
			}).WithInterceptorFuncs(interceptor.Funcs{Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				return assert.AnError
			}}).Build(),
			args: args{dogus: []string{"test-dogu"}},
			want: want{
				err: func(t assert.TestingT, err error, i ...any) bool {
					return assert.ErrorIs(t, err, assert.AnError, i) &&
						assert.ErrorContains(t, err, "scale down dogus: scale down StatefulSets: scale down statefulset test-sts", i)
				},
				statefulSets: []appsv1.StatefulSet{{
					Name:            "test-sts",
					Namespace:       testNamespace,
					ResourceVersion: "999",
					Labels: map[string]string{
						backupv1.DoguNameLabelKey: "test-dogu",
					},
					Spec: appsv1.StatefulSetSpec{
						Replicas: new(int32(3)),
					},
				}},
			},
		},
		{
			name: "should return error on replicaset update failure",
			client: fake.NewClientBuilder().WithObjects(&appsv1.ReplicaSet{
				Name:      "test-rs",
				Namespace: testNamespace,
				Labels: map[string]string{
					backupv1.DoguNameLabelKey: "test-dogu",
				},
				Spec: appsv1.ReplicaSetSpec{
					Replicas: new(int32(3)),
				},
			}).WithInterceptorFuncs(interceptor.Funcs{Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				return assert.AnError
			}}).Build(),
			args: args{dogus: []string{"test-dogu"}},
			want: want{
				err: func(t assert.TestingT, err error, i ...any) bool {
					return assert.ErrorIs(t, err, assert.AnError, i) &&
						assert.ErrorContains(t, err, "scale down dogus: scale down ReplicaSets: scale down replicaset test-rs", i)
				},
				replicaSets: []appsv1.ReplicaSet{{
					Name:            "test-rs",
					Namespace:       testNamespace,
					ResourceVersion: "999",
					Labels: map[string]string{
						backupv1.DoguNameLabelKey: "test-dogu",
					},
					Spec: appsv1.ReplicaSetSpec{
						Replicas: new(int32(3)),
					},
				}},
			},
		},
		{
			name: "should return error on replication-controller update failure",
			client: fake.NewClientBuilder().WithObjects(&corev1.ReplicationController{
				Name:      "test-rc",
				Namespace: testNamespace,
				Labels: map[string]string{
					backupv1.DoguNameLabelKey: "test-dogu",
				},
				Spec: corev1.ReplicationControllerSpec{
					Replicas: new(int32(3)),
				},
			}).WithInterceptorFuncs(interceptor.Funcs{Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				return assert.AnError
			}}).Build(),
			args: args{dogus: []string{"test-dogu"}},
			want: want{
				err: func(t assert.TestingT, err error, i ...any) bool {
					return assert.ErrorIs(t, err, assert.AnError, i) &&
						assert.ErrorContains(t, err, "scale down dogus: scale down ReplicationControllers: scale down replicationcontroller test-rc", i)
				},
				replicationControllers: []corev1.ReplicationController{{
					Name:            "test-rc",
					Namespace:       testNamespace,
					ResourceVersion: "999",
					Labels: map[string]string{
						backupv1.DoguNameLabelKey: "test-dogu",
					},
					Spec: corev1.ReplicationControllerSpec{
						Replicas: new(int32(3)),
					},
				}},
			},
		},
		{
			name: "should only scale down if in dogus or components list",
			client: fake.NewClientBuilder().WithObjects(&appsv1.Deployment{
				Name:      "test-deploy",
				Namespace: testNamespace,
				Labels: map[string]string{
					backupv1.DoguNameLabelKey: "other",
				},
				Spec: appsv1.DeploymentSpec{
					Replicas: new(int32(3)),
				},
			}, &appsv1.StatefulSet{
				Name:      "test-sts",
				Namespace: testNamespace,
				// no label
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(3)),
				},
			}, &appsv1.ReplicaSet{
				Name:      "test-rs1",
				Namespace: testNamespace,
				Labels: map[string]string{
					componentv1.ComponentNameLabelKey: "other",
				},
				Spec: appsv1.ReplicaSetSpec{
					Replicas: new(int32(3)),
				},
			}, &appsv1.ReplicaSet{
				Name:      "test-rs2",
				Namespace: testNamespace,
				Labels: map[string]string{
					componentv1.ComponentNameLabelKey: "test-component",
				},
				Spec: appsv1.ReplicaSetSpec{
					Replicas: new(int32(3)),
				},
			}, &corev1.ReplicationController{
				Name:      "test-rc",
				Namespace: testNamespace,
				Labels: map[string]string{
					backupv1.DoguNameLabelKey: "test-dogu",
				},
				Spec: corev1.ReplicationControllerSpec{
					Replicas: new(int32(3)),
				},
			}).Build(),
			args: args{dogus: []string{"test-dogu"}, components: []string{"test-component"}},
			want: want{
				err: assert.NoError,
				deployments: []appsv1.Deployment{{
					Name:            "test-deploy",
					Namespace:       testNamespace,
					ResourceVersion: "999",
					Labels: map[string]string{
						backupv1.DoguNameLabelKey: "other",
					},
					Spec: appsv1.DeploymentSpec{
						Replicas: new(int32(3)),
					},
				}},
				statefulSets: []appsv1.StatefulSet{{
					Name:            "test-sts",
					Namespace:       testNamespace,
					ResourceVersion: "999",
					Spec: appsv1.StatefulSetSpec{
						Replicas: new(int32(3)),
					},
				}},
				replicaSets: []appsv1.ReplicaSet{
					{
						Name:            "test-rs1",
						Namespace:       testNamespace,
						ResourceVersion: "999",
						Labels: map[string]string{
							componentv1.ComponentNameLabelKey: "other",
						},
						Spec: appsv1.ReplicaSetSpec{
							Replicas: new(int32(3)),
						},
					},
					{
						Name:            "test-rs2",
						Namespace:       testNamespace,
						ResourceVersion: "1000",
						Labels: map[string]string{
							componentv1.ComponentNameLabelKey: "test-component",
							labelScaledownReplicas:            "3",
						},
						Spec: appsv1.ReplicaSetSpec{
							Replicas: new(int32(0)),
						},
					},
				},
				replicationControllers: []corev1.ReplicationController{{
					Name:            "test-rc",
					Namespace:       testNamespace,
					ResourceVersion: "1000",
					Labels: map[string]string{
						backupv1.DoguNameLabelKey: "test-dogu",
						labelScaledownReplicas:    "3",
					},
					Spec: corev1.ReplicationControllerSpec{
						Replicas: new(int32(0)),
					},
				}},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sut := NewScaleManager(tt.client, testNamespace)

			tt.want.err(t, sut.ScaleDown(t.Context(), tt.args.dogus, tt.args.components))

			actualDeployments := appsv1.DeploymentList{}
			err := tt.client.List(t.Context(), &actualDeployments)
			assert.NoError(t, err)
			assert.ElementsMatch(t, tt.want.deployments, actualDeployments.Items)

			actualStatefulSets := appsv1.StatefulSetList{}
			err = tt.client.List(t.Context(), &actualStatefulSets)
			assert.NoError(t, err)
			assert.ElementsMatch(t, tt.want.statefulSets, actualStatefulSets.Items)

			actualReplicaSets := appsv1.ReplicaSetList{}
			err = tt.client.List(t.Context(), &actualReplicaSets)
			assert.NoError(t, err)
			assert.ElementsMatch(t, tt.want.replicaSets, actualReplicaSets.Items)

			actualReplicationControllers := corev1.ReplicationControllerList{}
			err = tt.client.List(t.Context(), &actualReplicationControllers)
			assert.NoError(t, err)
			assert.ElementsMatch(t, tt.want.replicationControllers, actualReplicationControllers.Items)
		})
	}
}

func TestDefaultManager_ScaleUp(t *testing.T) {
	t.Run("should scale up deployments", func(t *testing.T) {
		// given
		deploy := appsv1.Deployment{
			Name:      "test-deploy",
			Namespace: testNamespace,
			Labels: map[string]string{
				labelScaledownReplicas: "3",
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: new(int32(0)),
			},
		}

		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				list.(*appsv1.DeploymentList).Items = []appsv1.Deployment{deploy}
				return nil
			})
		clientMock.EXPECT().Update(t.Context(), mock.MatchedBy(func(obj client.Object) bool {
			d, ok := obj.(*appsv1.Deployment)
			if !ok {
				return false
			}
			_, hasReplicasLabel := d.Labels[labelScaledownReplicas]
			return d.Name == "test-deploy" && *d.Spec.Replicas == 3 && hasReplicasLabel
		})).Return(nil)
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				return nil
			})
		clientMock.EXPECT().List(t.Context(), &appsv1.ReplicaSetList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				return nil
			})
		clientMock.EXPECT().List(t.Context(), &corev1.ReplicationControllerList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				return nil
			})

		sut := NewScaleManager(clientMock, testNamespace)

		// when
		err := sut.ScaleUp(t.Context())

		// then
		require.NoError(t, err)
	})

	t.Run("should skip resources without replicas label", func(t *testing.T) {
		// given
		deploy := appsv1.Deployment{
			Name:      "test-deploy",
			Namespace: testNamespace,
			Spec: appsv1.DeploymentSpec{
				Replicas: new(int32(1)),
			},
		}

		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				list.(*appsv1.DeploymentList).Items = []appsv1.Deployment{deploy}
				return nil
			})
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				return nil
			})
		clientMock.EXPECT().List(t.Context(), &appsv1.ReplicaSetList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				return nil
			})
		clientMock.EXPECT().List(t.Context(), &corev1.ReplicationControllerList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				return nil
			})

		sut := NewScaleManager(clientMock, testNamespace)

		// when
		err := sut.ScaleUp(t.Context())

		// then
		require.NoError(t, err)
		// No Update should have been called
	})

	t.Run("should not update workloads that already have their target replicas", func(t *testing.T) {
		deployment := appsv1.Deployment{
			Labels: map[string]string{
				labelScaledownReplicas: "3",
			},
			Spec: appsv1.DeploymentSpec{Replicas: new(int32(3))},
		}
		statefulSet := appsv1.StatefulSet{
			Labels: map[string]string{
				labelScaledownReplicas: "2",
			},
			Spec: appsv1.StatefulSetSpec{Replicas: new(int32(2))},
		}
		replicaSet := appsv1.ReplicaSet{
			Labels: map[string]string{
				labelScaledownReplicas: "4",
			},
			Spec: appsv1.ReplicaSetSpec{Replicas: new(int32(4))},
		}
		replicationController := corev1.ReplicationController{
			Labels: map[string]string{
				labelScaledownReplicas: "5",
			},
			Spec: corev1.ReplicationControllerSpec{Replicas: new(int32(5))},
		}

		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
				list.(*appsv1.DeploymentList).Items = []appsv1.Deployment{deployment}
				return nil
			})
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
				list.(*appsv1.StatefulSetList).Items = []appsv1.StatefulSet{statefulSet}
				return nil
			})
		clientMock.EXPECT().List(t.Context(), &appsv1.ReplicaSetList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
				list.(*appsv1.ReplicaSetList).Items = []appsv1.ReplicaSet{replicaSet}
				return nil
			})
		clientMock.EXPECT().List(t.Context(), &corev1.ReplicationControllerList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
				list.(*corev1.ReplicationControllerList).Items = []corev1.ReplicationController{replicationController}
				return nil
			})

		err := NewScaleManager(clientMock, testNamespace).ScaleUp(t.Context())

		require.NoError(t, err)
	})

	t.Run("should return error on invalid replicas label", func(t *testing.T) {
		// given
		deploy := appsv1.Deployment{
			Name:      "test-deploy",
			Namespace: testNamespace,
			Labels: map[string]string{
				labelScaledownReplicas: "invalid",
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: new(int32(0)),
			},
		}

		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				list.(*appsv1.DeploymentList).Items = []appsv1.Deployment{deploy}
				return nil
			})

		sut := NewScaleManager(clientMock, testNamespace)

		// when
		err := sut.ScaleUp(t.Context())

		// then
		require.Error(t, err)
		assert.ErrorContains(t, err, "parse stored replica count for deployment test-deploy")
	})

	t.Run("should return error on list failure", func(t *testing.T) {
		// given
		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).Return(assert.AnError)

		sut := NewScaleManager(clientMock, testNamespace)

		// when
		err := sut.ScaleUp(t.Context())

		// then
		require.Error(t, err)
		assert.ErrorContains(t, err, "deployments for scaleup")
		assert.ErrorIs(t, err, assert.AnError)
	})

	t.Run("should return error on update failure", func(t *testing.T) {
		// given
		deploy := appsv1.Deployment{
			Name:      "test-deploy",
			Namespace: testNamespace,
			Labels: map[string]string{
				labelScaledownReplicas: "3",
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: new(int32(0)),
			},
		}

		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				list.(*appsv1.DeploymentList).Items = []appsv1.Deployment{deploy}
				return nil
			})
		clientMock.EXPECT().Update(t.Context(), mock.Anything).Return(assert.AnError)

		sut := NewScaleManager(clientMock, testNamespace)

		// when
		err := sut.ScaleUp(t.Context())

		// then
		require.Error(t, err)
		assert.ErrorContains(t, err, "scale up deployment test-deploy")
		assert.ErrorIs(t, err, assert.AnError)
	})

	t.Run("should scale up statefulsets", func(t *testing.T) {
		// given
		sts := appsv1.StatefulSet{
			Name:   "test-sts",
			Labels: map[string]string{labelScaledownReplicas: "2"},
			Spec:   appsv1.StatefulSetSpec{Replicas: new(int32(0))},
		}

		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				list.(*appsv1.StatefulSetList).Items = []appsv1.StatefulSet{sts}
				return nil
			})
		clientMock.EXPECT().Update(t.Context(), mock.MatchedBy(func(obj client.Object) bool {
			s, ok := obj.(*appsv1.StatefulSet)
			if !ok {
				return false
			}
			_, hasLabel := s.Labels[labelScaledownReplicas]
			return s.Name == "test-sts" && *s.Spec.Replicas == 2 && hasLabel
		})).Return(nil)
		clientMock.EXPECT().List(t.Context(), &appsv1.ReplicaSetList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &corev1.ReplicationControllerList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)

		// when
		err := NewScaleManager(clientMock, testNamespace).ScaleUp(t.Context())

		// then
		require.NoError(t, err)
	})

	t.Run("should scale up replicasets", func(t *testing.T) {
		// given
		rs := appsv1.ReplicaSet{
			Name:   "test-rs",
			Labels: map[string]string{labelScaledownReplicas: "4"},
			Spec:   appsv1.ReplicaSetSpec{Replicas: new(int32(0))},
		}

		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.ReplicaSetList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				list.(*appsv1.ReplicaSetList).Items = []appsv1.ReplicaSet{rs}
				return nil
			})
		clientMock.EXPECT().Update(t.Context(), mock.MatchedBy(func(obj client.Object) bool {
			r, ok := obj.(*appsv1.ReplicaSet)
			if !ok {
				return false
			}
			_, hasLabel := r.Labels[labelScaledownReplicas]
			return r.Name == "test-rs" && *r.Spec.Replicas == 4 && hasLabel
		})).Return(nil)
		clientMock.EXPECT().List(t.Context(), &corev1.ReplicationControllerList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)

		// when
		err := NewScaleManager(clientMock, testNamespace).ScaleUp(t.Context())

		// then
		require.NoError(t, err)
	})

	t.Run("should return error on statefulset list failure during scaleup", func(t *testing.T) {
		// given
		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).Return(assert.AnError)

		// when
		err := NewScaleManager(clientMock, testNamespace).ScaleUp(t.Context())

		// then
		require.Error(t, err)
		assert.ErrorContains(t, err, "scale up StatefulSets")
	})

	t.Run("should return error on replicaset list failure during scaleup", func(t *testing.T) {
		// given
		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.ReplicaSetList{}, mock.Anything, mock.Anything).Return(assert.AnError)

		// when
		err := NewScaleManager(clientMock, testNamespace).ScaleUp(t.Context())

		// then
		require.Error(t, err)
		assert.ErrorContains(t, err, "scale up ReplicaSets")
	})

	t.Run("should return error on replicationcontroller list failure during scaleup", func(t *testing.T) {
		// given
		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.ReplicaSetList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &corev1.ReplicationControllerList{}, mock.Anything, mock.Anything).Return(assert.AnError)

		// when
		err := NewScaleManager(clientMock, testNamespace).ScaleUp(t.Context())

		// then
		require.Error(t, err)
		assert.ErrorContains(t, err, "scale up ReplicationControllers")
	})

	t.Run("should return error on statefulset parse failure during scaleup", func(t *testing.T) {
		// given
		sts := appsv1.StatefulSet{
			Name:   "test-sts",
			Labels: map[string]string{labelScaledownReplicas: "invalid"},
		}

		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				list.(*appsv1.StatefulSetList).Items = []appsv1.StatefulSet{sts}
				return nil
			})

		// when
		err := NewScaleManager(clientMock, testNamespace).ScaleUp(t.Context())

		// then
		require.Error(t, err)
		assert.ErrorContains(t, err, "parse stored replica count for statefulset test-sts")
	})

	t.Run("should return error on replicaset parse failure during scaleup", func(t *testing.T) {
		// given
		rs := appsv1.ReplicaSet{
			Name:   "test-rs",
			Labels: map[string]string{labelScaledownReplicas: "invalid"},
		}

		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.ReplicaSetList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				list.(*appsv1.ReplicaSetList).Items = []appsv1.ReplicaSet{rs}
				return nil
			})

		// when
		err := NewScaleManager(clientMock, testNamespace).ScaleUp(t.Context())

		// then
		require.Error(t, err)
		assert.ErrorContains(t, err, "parse stored replica count for replicaset test-rs")
	})

	t.Run("should return error on replicationcontroller parse failure during scaleup", func(t *testing.T) {
		// given
		rc := corev1.ReplicationController{
			Name:   "test-rc",
			Labels: map[string]string{labelScaledownReplicas: "invalid"},
		}

		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.ReplicaSetList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &corev1.ReplicationControllerList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				list.(*corev1.ReplicationControllerList).Items = []corev1.ReplicationController{rc}
				return nil
			})

		// when
		err := NewScaleManager(clientMock, testNamespace).ScaleUp(t.Context())

		// then
		require.Error(t, err)
		assert.ErrorContains(t, err, "parse stored replica count for replicationcontroller test-rc")
	})

	t.Run("should return error on statefulset update failure during scaleup", func(t *testing.T) {
		// given
		sts := appsv1.StatefulSet{
			Name:   "test-sts",
			Labels: map[string]string{labelScaledownReplicas: "2"},
		}

		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				list.(*appsv1.StatefulSetList).Items = []appsv1.StatefulSet{sts}
				return nil
			})
		clientMock.EXPECT().Update(t.Context(), mock.Anything).Return(assert.AnError)

		// when
		err := NewScaleManager(clientMock, testNamespace).ScaleUp(t.Context())

		// then
		require.Error(t, err)
		assert.ErrorContains(t, err, "scale up statefulset test-sts")
	})

	t.Run("should return error on replicaset update failure during scaleup", func(t *testing.T) {
		// given
		rs := appsv1.ReplicaSet{
			Name:   "test-rs",
			Labels: map[string]string{labelScaledownReplicas: "4"},
		}

		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.ReplicaSetList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				list.(*appsv1.ReplicaSetList).Items = []appsv1.ReplicaSet{rs}
				return nil
			})
		clientMock.EXPECT().Update(t.Context(), mock.Anything).Return(assert.AnError)

		// when
		err := NewScaleManager(clientMock, testNamespace).ScaleUp(t.Context())

		// then
		require.Error(t, err)
		assert.ErrorContains(t, err, "scale up replicaset test-rs")
	})

	t.Run("should return error on replicationcontroller update failure during scaleup", func(t *testing.T) {
		// given
		rc := corev1.ReplicationController{
			Name:   "test-rc",
			Labels: map[string]string{labelScaledownReplicas: "5"},
		}

		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &appsv1.ReplicaSetList{}, mock.Anything, mock.Anything).RunAndReturn(emptyList)
		clientMock.EXPECT().List(t.Context(), &corev1.ReplicationControllerList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				list.(*corev1.ReplicationControllerList).Items = []corev1.ReplicationController{rc}
				return nil
			})
		clientMock.EXPECT().Update(t.Context(), mock.Anything).Return(assert.AnError)

		// when
		err := NewScaleManager(clientMock, testNamespace).ScaleUp(t.Context())

		// then
		require.Error(t, err)
		assert.ErrorContains(t, err, "scale up replicationcontroller test-rc")
	})

	t.Run("should scale up replicationcontrollers", func(t *testing.T) {
		// given
		rc := corev1.ReplicationController{
			Name:      "test-rc",
			Namespace: testNamespace,
			Labels: map[string]string{
				labelScaledownReplicas: "5",
			},
			Spec: corev1.ReplicationControllerSpec{
				Replicas: new(int32(0)),
			},
		}

		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().List(t.Context(), &appsv1.DeploymentList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				return nil
			})
		clientMock.EXPECT().List(t.Context(), &appsv1.StatefulSetList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				return nil
			})
		clientMock.EXPECT().List(t.Context(), &appsv1.ReplicaSetList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				return nil
			})
		clientMock.EXPECT().List(t.Context(), &corev1.ReplicationControllerList{}, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				list.(*corev1.ReplicationControllerList).Items = []corev1.ReplicationController{rc}
				return nil
			})
		clientMock.EXPECT().Update(t.Context(), mock.MatchedBy(func(obj client.Object) bool {
			r, ok := obj.(*corev1.ReplicationController)
			if !ok {
				return false
			}
			_, hasReplicasLabel := r.Labels[labelScaledownReplicas]
			return r.Name == "test-rc" && *r.Spec.Replicas == 5 && hasReplicasLabel
		})).Return(nil)

		sut := NewScaleManager(clientMock, testNamespace)

		// when
		err := sut.ScaleUp(t.Context())

		// then
		require.NoError(t, err)
	})
}

func TestStoredTargetReplicasIfPresent(t *testing.T) {
	t.Run("returns absent target without error", func(t *testing.T) {
		target, exists, err := storedTargetReplicasIfPresent(nil, "deployment", "test-deploy")

		require.NoError(t, err)
		assert.False(t, exists)
		assert.Zero(t, target)
	})

	t.Run("returns stored target", func(t *testing.T) {
		target, exists, err := storedTargetReplicasIfPresent(
			map[string]string{labelScaledownReplicas: "3"},
			"deployment",
			"test-deploy",
		)

		require.NoError(t, err)
		assert.True(t, exists)
		assert.Equal(t, int32(3), target)
	})

	t.Run("reports malformed stored target", func(t *testing.T) {
		target, exists, err := storedTargetReplicasIfPresent(
			map[string]string{labelScaledownReplicas: "invalid"},
			"deployment",
			"test-deploy",
		)

		require.Error(t, err)
		assert.True(t, exists)
		assert.Zero(t, target)
		assert.ErrorContains(t, err, "parse stored replica count for deployment test-deploy")
	})
}

func TestFinalizeScaleUpRemovesReplicaLabelsFromEverySupportedWorkload(t *testing.T) {
	testClient := newTestClient(t, interceptor.Funcs{}, readyWorkloads()...)
	manager := NewScaleManager(testClient, testNamespace)

	err := manager.FinalizeScaleUp(t.Context())

	require.NoError(t, err)
	workloads := []client.Object{
		&appsv1.Deployment{},
		&appsv1.StatefulSet{},
		&appsv1.ReplicaSet{},
		&corev1.ReplicationController{},
	}
	names := []string{"deployment", "statefulset", "replicaset", "replicationcontroller"}
	for i, workload := range workloads {
		require.NoError(t, testClient.Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: names[i]}, workload))
		_, hasStoredReplicas := workload.GetLabels()[labelScaledownReplicas]
		assert.False(t, hasStoredReplicas)
	}

	ready, readyErr := manager.AreWorkloadsReady(t.Context())
	require.NoError(t, readyErr)
	assert.True(t, ready, "scope workloads must remain observable after their replica labels were removed")
}

func TestFinalizeScaleUpIsIdempotent(t *testing.T) {
	testClient := newTestClient(t, interceptor.Funcs{}, readyWorkloads()...)
	manager := NewScaleManager(testClient, testNamespace)

	require.NoError(t, manager.FinalizeScaleUp(t.Context()))
	require.NoError(t, manager.FinalizeScaleUp(t.Context()))
}

func TestFinalizeScaleUpCanFinishAPartiallyFailedLabelRemoval(t *testing.T) {
	failStatefulSetOnce := true
	failingUpdate := interceptor.Funcs{
		Update: func(ctx context.Context, wrapped client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
			if _, isStatefulSet := object.(*appsv1.StatefulSet); isStatefulSet && failStatefulSetOnce {
				failStatefulSetOnce = false
				return assert.AnError
			}

			return wrapped.Update(ctx, object, opts...)
		},
	}
	testClient := newTestClient(t, failingUpdate, readyWorkloads()...)
	manager := NewScaleManager(testClient, testNamespace)

	firstErr := manager.FinalizeScaleUp(t.Context())

	require.ErrorIs(t, firstErr, assert.AnError)
	assert.ErrorContains(t, firstErr, "finalize scale-up for statefulset statefulset")

	require.NoError(t, manager.FinalizeScaleUp(t.Context()))
	for _, workload := range []client.Object{
		&appsv1.Deployment{}, &appsv1.StatefulSet{}, &appsv1.ReplicaSet{}, &corev1.ReplicationController{},
	} {
		listKey := client.ObjectKey{Namespace: testNamespace}
		switch workload.(type) {
		case *appsv1.Deployment:
			listKey.Name = "deployment"
		case *appsv1.StatefulSet:
			listKey.Name = "statefulset"
		case *appsv1.ReplicaSet:
			listKey.Name = "replicaset"
		case *corev1.ReplicationController:
			listKey.Name = "replicationcontroller"
		}
		require.NoError(t, testClient.Get(t.Context(), listKey, workload))
		_, hasStoredReplicas := workload.GetLabels()[labelScaledownReplicas]
		assert.False(t, hasStoredReplicas)
	}
}

func TestFinalizeScaleUpReturnsListErrors(t *testing.T) {
	failingList := interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
			if _, isDeploymentList := list.(*appsv1.DeploymentList); isDeploymentList {
				return assert.AnError
			}
			return nil
		},
	}
	manager := NewScaleManager(newTestClient(t, failingList), testNamespace)

	err := manager.FinalizeScaleUp(t.Context())

	require.ErrorIs(t, err, assert.AnError)
	assert.ErrorContains(t, err, "list deployments for scale-up finalization")
}

func recoveryLabels(target string) map[string]string {
	return map[string]string{
		labelScaledownReplicas: target,
	}
}

func readyWorkloads() []client.Object {
	return []client.Object{
		&appsv1.Deployment{
			Name: "deployment", Namespace: testNamespace, Generation: 2, Labels: recoveryLabels("3"),
			Spec: appsv1.DeploymentSpec{Replicas: new(int32(3))},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: 2, Replicas: 3, UpdatedReplicas: 3, ReadyReplicas: 3, AvailableReplicas: 3,
			},
		},
		&appsv1.StatefulSet{
			Name: "statefulset", Namespace: testNamespace, Generation: 2, Labels: recoveryLabels("2"),
			Spec: appsv1.StatefulSetSpec{Replicas: new(int32(2))},
			Status: appsv1.StatefulSetStatus{
				ObservedGeneration: 2, Replicas: 2, ReadyReplicas: 2, AvailableReplicas: 2,
			},
		},
		&appsv1.ReplicaSet{
			Name: "replicaset", Namespace: testNamespace, Generation: 2, Labels: recoveryLabels("4"),
			Spec: appsv1.ReplicaSetSpec{Replicas: new(int32(4))},
			Status: appsv1.ReplicaSetStatus{
				ObservedGeneration: 2, Replicas: 4, ReadyReplicas: 4, AvailableReplicas: 4,
			},
		},
		&corev1.ReplicationController{
			Name: "replicationcontroller", Namespace: testNamespace, Generation: 2, Labels: recoveryLabels("5"),
			Spec: corev1.ReplicationControllerSpec{Replicas: new(int32(5))},
			Status: corev1.ReplicationControllerStatus{
				ObservedGeneration: 2, Replicas: 5, ReadyReplicas: 5, AvailableReplicas: 5,
			},
		},
	}
}

func TestAreWorkloadsReadyReturnsTrueWhenEveryMarkedWorkloadReachedItsTarget(t *testing.T) {
	manager := NewScaleManager(newTestClient(t, interceptor.Funcs{}, readyWorkloads()...), testNamespace)

	ready, err := manager.AreWorkloadsReady(t.Context())

	require.NoError(t, err)
	assert.True(t, ready)
}

func TestAreWorkloadsReadyReturnsFalseForEverySupportedUnreadyWorkloadKind(t *testing.T) {
	for _, workload := range readyWorkloads() {
		t.Run(fmt.Sprintf("%T", workload), func(t *testing.T) {
			switch typed := workload.(type) {
			case *appsv1.Deployment:
				typed.Status.ReadyReplicas--
			case *appsv1.StatefulSet:
				typed.Status.ReadyReplicas--
			case *appsv1.ReplicaSet:
				typed.Status.ReadyReplicas--
			case *corev1.ReplicationController:
				typed.Status.ReadyReplicas--
			}

			manager := NewScaleManager(newTestClient(t, interceptor.Funcs{}, workload), testNamespace)

			ready, err := manager.AreWorkloadsReady(t.Context())

			require.NoError(t, err)
			assert.False(t, ready)
		})
	}
}

func TestAreWorkloadsReadyAppliesDeploymentSpecificReadinessChecks(t *testing.T) {
	for name, changeStatus := range map[string]func(*appsv1.DeploymentStatus){
		"not all replicas are updated": func(status *appsv1.DeploymentStatus) {
			status.UpdatedReplicas--
		},
		"replicas are unavailable": func(status *appsv1.DeploymentStatus) {
			status.UnavailableReplicas = 1
		},
	} {
		t.Run(name, func(t *testing.T) {
			deployment := readyWorkloads()[0].(*appsv1.Deployment)
			changeStatus(&deployment.Status)
			manager := NewScaleManager(newTestClient(t, interceptor.Funcs{}, deployment), testNamespace)

			ready, err := manager.AreWorkloadsReady(t.Context())

			require.NoError(t, err)
			assert.False(t, ready)
		})
	}
}

func TestAreWorkloadsReadyTreatsAnEmptyRecoverySetAsReady(t *testing.T) {
	manager := NewScaleManager(newTestClient(t, interceptor.Funcs{}), testNamespace)

	ready, err := manager.AreWorkloadsReady(t.Context())

	require.NoError(t, err)
	assert.True(t, ready)
}

func TestAreWorkloadsReadyAcceptsAConvergedZeroReplicaTarget(t *testing.T) {
	deployment := &appsv1.Deployment{
		Name: "deployment", Namespace: testNamespace, Generation: 2, Labels: recoveryLabels("0"),
		Spec:   appsv1.DeploymentSpec{Replicas: new(int32(0))},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 2},
	}
	manager := NewScaleManager(newTestClient(t, interceptor.Funcs{}, deployment), testNamespace)

	ready, err := manager.AreWorkloadsReady(t.Context())

	require.NoError(t, err)
	assert.True(t, ready)
}

func TestAreWorkloadsReadyRejectsAnInvalidStoredReplicaCount(t *testing.T) {
	deployment := &appsv1.Deployment{
		Name: "deployment", Namespace: testNamespace, Labels: recoveryLabels("invalid"),
	}
	manager := NewScaleManager(newTestClient(t, interceptor.Funcs{}, deployment), testNamespace)

	ready, err := manager.AreWorkloadsReady(t.Context())

	require.Error(t, err)
	assert.False(t, ready)
	assert.ErrorContains(t, err, "parse stored replica count for deployment deployment")
}

func TestAreWorkloadsReadyReturnsListErrors(t *testing.T) {
	failingList := interceptor.Funcs{
		List: func(ctx context.Context, wrapped client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, isDeploymentList := list.(*appsv1.DeploymentList); isDeploymentList {
				return assert.AnError
			}

			return wrapped.List(ctx, list, opts...)
		},
	}
	manager := NewScaleManager(newTestClient(t, failingList), testNamespace)

	ready, err := manager.AreWorkloadsReady(t.Context())

	require.Error(t, err)
	assert.False(t, ready)
	assert.ErrorIs(t, err, assert.AnError)
	assert.ErrorContains(t, err, "list deployments for readiness check")
}
