package backup

import (
	"context"
	"testing"
	"time"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	testBackupName = "test-backup"
	testNamespace  = "test-namespace"
)

func Test_defaultReconciler_ensureBackupIsCanceledAfterTimeWindowExpired(t *testing.T) {
	identClientBuilder := func(_ *testing.T, builder *fake.ClientBuilder) *fake.ClientBuilder {
		return builder
	}
	testTime := time.Unix(1797588133, 147560633)
	type fields struct {
		clientBuilder        func(t *testing.T, builder *fake.ClientBuilder) *fake.ClientBuilder
		recorder             func(t *testing.T) eventRecorder
		clock                func(t *testing.T) Clock
		retryTimeLimitGetter func(t *testing.T) retryTimeLimitGetter
	}
	tests := []struct {
		name               string
		fields             fields
		backup             *backupv1.Backup
		wantAction         action
		wantErr            assert.ErrorAssertionFunc
		wantBackupStatus   backupv1.BackupStatus
		wantDeleteRequests []velerov1.DeleteBackupRequest
	}{
		{
			name: "fail to get retry time",
			fields: fields{
				clientBuilder: identClientBuilder,
				recorder: func(t *testing.T) eventRecorder {
					m := newMockEventRecorder(t)
					return m
				},
				clock: func(t *testing.T) Clock {
					m := NewMockClock(t)
					return m
				},
				retryTimeLimitGetter: func(t *testing.T) retryTimeLimitGetter {
					m := newMockRetryTimeLimitGetter(t)
					m.EXPECT().GetRetryLimit(t.Context()).Return(0, assert.AnError)
					return m
				},
			},
			backup: &backupv1.Backup{
				Name:              testBackupName,
				Namespace:         testNamespace,
				CreationTimestamp: metav1.Time{Time: testTime},
			},
			wantAction: Abort,
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorIs(t, err, assert.AnError, i) &&
					assert.ErrorContains(t, err, "get backup retry time limit", i)
			},
		},
		{
			name: "fail to patch status not expired",
			fields: fields{
				clientBuilder: func(_ *testing.T, builder *fake.ClientBuilder) *fake.ClientBuilder {
					return builder.WithInterceptorFuncs(interceptor.Funcs{
						SubResourcePatch: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
							return assert.AnError
						},
					})
				},
				recorder: func(t *testing.T) eventRecorder {
					m := newMockEventRecorder(t)
					return m
				},
				clock: func(t *testing.T) Clock {
					m := NewMockClock(t)
					m.EXPECT().Now().Return(testTime.Add(10 * time.Minute))
					return m
				},
				retryTimeLimitGetter: func(t *testing.T) retryTimeLimitGetter {
					m := newMockRetryTimeLimitGetter(t)
					m.EXPECT().GetRetryLimit(t.Context()).Return(10*time.Minute, nil)
					return m
				},
			},
			backup: &backupv1.Backup{
				Name:              testBackupName,
				Namespace:         testNamespace,
				CreationTimestamp: metav1.Now(),
			},
			wantAction: Abort,
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorIs(t, err, assert.AnError, i) &&
					assert.ErrorContains(t, err, "patch status of backup test-backup to mark the canceled condition as 'time window not expired'", i)
			},
		},
		{
			name: "succeed to patch status not expired",
			fields: fields{
				clientBuilder: identClientBuilder,
				recorder: func(t *testing.T) eventRecorder {
					m := newMockEventRecorder(t)
					return m
				},
				clock: func(t *testing.T) Clock {
					m := NewMockClock(t)
					m.EXPECT().Now().Return(testTime.Add(10 * time.Minute))
					return m
				},
				retryTimeLimitGetter: func(t *testing.T) retryTimeLimitGetter {
					m := newMockRetryTimeLimitGetter(t)
					m.EXPECT().GetRetryLimit(t.Context()).Return(10*time.Minute, nil)
					return m
				},
			},
			backup: &backupv1.Backup{
				Name:              testBackupName,
				Namespace:         testNamespace,
				CreationTimestamp: metav1.Time{Time: testTime},
			},
			wantAction: Next,
			wantBackupStatus: backupv1.BackupStatus{
				Status: "in progress",
				Conditions: []metav1.Condition{{
					Type:    "Canceled",
					Status:  "False",
					Reason:  "TimeWindowNotExpired",
					Message: "The time window has not expired.",
				}},
			},
			wantErr: assert.NoError,
		},
		{
			name: "fail to list provider backups",
			fields: fields{
				clientBuilder: func(t *testing.T, builder *fake.ClientBuilder) *fake.ClientBuilder {
					return builder.WithInterceptorFuncs(interceptor.Funcs{
						List: func(ctx context.Context, client client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
							if _, ok := list.(*velerov1.BackupList); ok {
								return assert.AnError
							}
							return client.List(ctx, list, opts...)
						},
					})
				},
				recorder: func(t *testing.T) eventRecorder {
					m := newMockEventRecorder(t)
					return m
				},
				clock: func(t *testing.T) Clock {
					m := NewMockClock(t)
					m.EXPECT().Now().Return(testTime.Add(10*time.Minute + time.Nanosecond))
					return m
				},
				retryTimeLimitGetter: func(t *testing.T) retryTimeLimitGetter {
					m := newMockRetryTimeLimitGetter(t)
					m.EXPECT().GetRetryLimit(t.Context()).Return(10*time.Minute, nil)
					return m
				},
			},
			backup: &backupv1.Backup{
				Name:              testBackupName,
				Namespace:         testNamespace,
				CreationTimestamp: metav1.Time{Time: testTime},
				Status: backupv1.BackupStatus{
					StartTimestamp: metav1.Time{Time: testTime},
				},
			},
			wantAction: Abort,
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorIs(t, err, assert.AnError, i) &&
					assert.ErrorContains(t, err, "list velero backups of the canceled backup test-backup")
			},
		},
		{
			name: "fail to create DeleteBackupRequest for not started provider backup",
			fields: fields{
				clientBuilder: func(t *testing.T, builder *fake.ClientBuilder) *fake.ClientBuilder {
					objects := []client.Object{&velerov1.Backup{
						Name:      "not-started",
						Namespace: testNamespace,
						Labels: map[string]string{
							backupv1.BackupLabelKey: testBackupName,
						},
						Status: velerov1.BackupStatus{StartTimestamp: nil},
					}}
					return builder.WithObjects(objects...).WithStatusSubresource(objects...).
						WithInterceptorFuncs(interceptor.Funcs{
							Create: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
								assert.IsType(t, &velerov1.DeleteBackupRequest{}, obj)
								assert.Equal(t, "not-started", obj.GetName())
								return assert.AnError
							},
						})
				},
				recorder: func(t *testing.T) eventRecorder {
					m := newMockEventRecorder(t)
					m.EXPECT().Eventf(mock.Anything, mock.Anything, corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteProviderBackup, "Failed to create provider delete request for cancelled backup")
					return m
				},
				clock: func(t *testing.T) Clock {
					m := NewMockClock(t)
					m.EXPECT().Now().Return(testTime.Add(10*time.Minute + time.Nanosecond))
					return m
				},
				retryTimeLimitGetter: func(t *testing.T) retryTimeLimitGetter {
					m := newMockRetryTimeLimitGetter(t)
					m.EXPECT().GetRetryLimit(t.Context()).Return(10*time.Minute, nil)
					return m
				},
			},
			backup: &backupv1.Backup{
				Name:              testBackupName,
				Namespace:         testNamespace,
				CreationTimestamp: metav1.Time{Time: testTime},
				Status: backupv1.BackupStatus{
					StartTimestamp: metav1.Time{Time: testTime},
				},
			},
			wantAction: Abort,
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorIs(t, err, assert.AnError, i) &&
					assert.ErrorContains(t, err, "delete not started cancelled provider backup not-started")
			},
		},
		{
			name: "fail to patch canceled backup status",
			fields: fields{
				clientBuilder: func(t *testing.T, builder *fake.ClientBuilder) *fake.ClientBuilder {
					return builder.WithInterceptorFuncs(interceptor.Funcs{
						SubResourcePatch: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
							return assert.AnError
						},
					})
				},
				recorder: func(t *testing.T) eventRecorder {
					m := newMockEventRecorder(t)
					return m
				},
				clock: func(t *testing.T) Clock {
					m := NewMockClock(t)
					m.EXPECT().Now().Return(testTime.Add(10*time.Minute + time.Nanosecond))
					return m
				},
				retryTimeLimitGetter: func(t *testing.T) retryTimeLimitGetter {
					m := newMockRetryTimeLimitGetter(t)
					m.EXPECT().GetRetryLimit(t.Context()).Return(10*time.Minute, nil)
					return m
				},
			},
			backup: &backupv1.Backup{
				Name:              testBackupName,
				Namespace:         testNamespace,
				CreationTimestamp: metav1.Time{Time: testTime},
				Status: backupv1.BackupStatus{
					StartTimestamp: metav1.Time{Time: testTime},
				},
			},
			wantAction: Abort,
			wantErr: func(t assert.TestingT, err error, i ...any) bool {
				return assert.ErrorIs(t, err, assert.AnError, i) &&
					assert.ErrorContains(t, err, "patch status of backup test-backup to mark the canceled condition as 'time window expired'", i)
			},
		},
		{
			name: "succeed to handle canceled backup",
			fields: fields{
				clientBuilder: func(t *testing.T, builder *fake.ClientBuilder) *fake.ClientBuilder {
					objects := []client.Object{&velerov1.Backup{
						Name:      "not-started",
						Namespace: testNamespace,
						Labels: map[string]string{
							backupv1.BackupLabelKey:     testBackupName,
							backupv1.BackupTypeLabelKey: string(backupv1.UnitTypeDogu),
							backupv1.DoguNameLabelKey:   "not-started",
						},
						Annotations: map[string]string{
							backupv1.UnitsAnnotationKey: `[{"type": "dogu", "name": "not-started"},{"type": "dogu", "name": "baseline"},{"type": "dogu", "name": "cockpit"},{"type": "dogu", "name": "scm"},{"type": "doguv2"},{"type": "global-config"},{"type": "components"}]`,
						},
						Status: velerov1.BackupStatus{StartTimestamp: nil},
					}, &velerov1.Backup{
						Name:      "baseline",
						Namespace: testNamespace,
						Labels: map[string]string{
							backupv1.BackupLabelKey:      testBackupName,
							backupv1.BackupTypeLabelKey:  string(backupv1.UnitTypeDogu),
							backupv1.DoguNameLabelKey:    "baseline",
							backupv1.DoguVersionLabelKey: "1.2.3",
						},
						Annotations: map[string]string{
							backupv1.UnitsAnnotationKey: `[{"type": "dogu", "name": "not-started"},{"type": "dogu", "name": "baseline"},{"type": "dogu", "name": "cockpit"},{"type": "dogu", "name": "scm"},{"type": "doguv2"},{"type": "global-config"},{"type": "components"}]`,
						},
						Status: velerov1.BackupStatus{Phase: "InProgress", StartTimestamp: &metav1.Time{Time: testTime}},
					}, &velerov1.Backup{
						Name:      "cockpit",
						Namespace: testNamespace,
						Labels: map[string]string{
							backupv1.BackupLabelKey:     testBackupName,
							backupv1.BackupTypeLabelKey: string(backupv1.UnitTypeDogu),
							backupv1.DoguNameLabelKey:   "cockpit",
						},
						Annotations: map[string]string{
							backupv1.UnitsAnnotationKey: `[{"type": "dogu", "name": "not-started"},{"type": "dogu", "name": "baseline"},{"type": "dogu", "name": "cockpit"},{"type": "dogu", "name": "scm"},{"type": "doguv2"},{"type": "global-config"},{"type": "components"}]`,
						},
						Status: velerov1.BackupStatus{Phase: "InProgress", StartTimestamp: &metav1.Time{Time: testTime}},
					}, &velerov1.Backup{
						Name:      "doguv2",
						Namespace: testNamespace,
						Labels: map[string]string{
							backupv1.BackupLabelKey:     testBackupName,
							backupv1.BackupTypeLabelKey: string(backupv1.UnitTypeDoguV2),
						},
						Annotations: map[string]string{
							backupv1.UnitsAnnotationKey: `[{"type": "dogu", "name": "not-started"},{"type": "dogu", "name": "baseline"},{"type": "dogu", "name": "cockpit"},{"type": "dogu", "name": "scm"},{"type": "doguv2"},{"type": "global-config"},{"type": "components"}]`,
						},
						Status: velerov1.BackupStatus{Phase: "InProgress", StartTimestamp: &metav1.Time{Time: testTime}},
					}, &velerov1.Backup{
						Name:      "global-config",
						Namespace: testNamespace,
						Labels: map[string]string{
							backupv1.BackupLabelKey:     testBackupName,
							backupv1.BackupTypeLabelKey: string(backupv1.UnitTypeGlobalConfig),
						},
						Annotations: map[string]string{
							backupv1.UnitsAnnotationKey: `[{"type": "dogu", "name": "not-started"},{"type": "dogu", "name": "baseline"},{"type": "dogu", "name": "cockpit"},{"type": "dogu", "name": "scm"},{"type": "doguv2"},{"type": "global-config"},{"type": "components"}]`,
						},
						Status: velerov1.BackupStatus{Phase: "Failed", StartTimestamp: &metav1.Time{Time: testTime}},
					}, &velerov1.Backup{
						Name:      "components",
						Namespace: testNamespace,
						Labels: map[string]string{
							backupv1.BackupLabelKey:     testBackupName,
							backupv1.BackupTypeLabelKey: string(backupv1.UnitTypeComponents),
						},
						Annotations: map[string]string{
							backupv1.UnitsAnnotationKey: `[{"type": "dogu", "name": "not-started"},{"type": "dogu", "name": "baseline"},{"type": "dogu", "name": "cockpit"},{"type": "dogu", "name": "scm"},{"type": "doguv2"},{"type": "global-config"},{"type": "components"}]`,
						},
						Status: velerov1.BackupStatus{Phase: "Completed", StartTimestamp: &metav1.Time{Time: testTime}},
					}}
					return builder.WithObjects(objects...).WithStatusSubresource(objects...).
						WithInterceptorFuncs(interceptor.Funcs{
							Create: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
								assert.IsType(t, &velerov1.DeleteBackupRequest{}, obj)
								return client.Create(ctx, obj, opts...)
							},
						})
				},
				recorder: func(t *testing.T) eventRecorder {
					m := newMockEventRecorder(t)
					m.EXPECT().Eventf(mock.Anything, nil, corev1.EventTypeWarning, reasonTimeWindowExpired, actionCancelBackup,
						"Backup is being canceled - started provider backups might still be running")
					return m
				},
				clock: func(t *testing.T) Clock {
					m := NewMockClock(t)
					m.EXPECT().Now().Return(testTime.Add(10*time.Minute + time.Nanosecond))
					return m
				},
				retryTimeLimitGetter: func(t *testing.T) retryTimeLimitGetter {
					m := newMockRetryTimeLimitGetter(t)
					m.EXPECT().GetRetryLimit(t.Context()).Return(10*time.Minute, nil)
					return m
				},
			},
			backup: &backupv1.Backup{
				Name:              testBackupName,
				Namespace:         testNamespace,
				CreationTimestamp: metav1.Time{Time: testTime},
				Status: backupv1.BackupStatus{
					StartTimestamp: metav1.Time{Time: testTime},
					Dogus:          []backupv1.DoguUnitStatus{{Name: "cockpit", Version: "3.2.1"}},
					V2Dogus: &backupv1.V2DogusUnitStatus{
						State:       "",
						Reason:      "ProviderBackupInProgress",
						Message:     "provider backup is still in progress with status phase: Validating",
						ProviderRef: &backupv1.ProviderRef{Name: "doguv2"},
						Dogus:       []backupv1.DoguVersion{{Name: "my-dogu", Version: "5.4.3"}},
					},
					GlobalConfig: &backupv1.GlobalConfigStatus{
						State:       "",
						Reason:      "ProviderBackupInProgress",
						Message:     "provider backup is still in progress with status phase: Finalizing",
						ProviderRef: &backupv1.ProviderRef{Name: "global-config"},
						FQDN:        "test.example.com",
						Domain:      "example.com",
					},
					Components: &backupv1.ComponentsUnitStatus{
						State:       "",
						Reason:      "ProviderBackupInProgress",
						Message:     "provider backup is still in progress with status phase: Finalizing",
						ProviderRef: &backupv1.ProviderRef{Name: "components"},
						Components:  []backupv1.ComponentVersion{{Name: "lop-idp", Version: "3.2.3"}},
					},
				},
			},
			wantAction: Retry,
			wantBackupStatus: backupv1.BackupStatus{
				Status: "failed",
				Conditions: []metav1.Condition{{
					Type:    "Canceled",
					Status:  "True",
					Reason:  "TimeWindowExpired",
					Message: "The time window expired. Some provider backups might still run and backup inconsistent state.",
				}},
				Dogus: []backupv1.DoguUnitStatus{
					{
						Name:    "not-started",
						Version: "",
						State:   "Missing",
						Reason:  "TimeWindowExpired",
						Message: "The backup unit is missing as it was cancelled due to timeout.",
					},
					{
						Name:    "baseline",
						Version: "1.2.3",
						Reason:  "ProviderBackupInProgress",
						Message: "provider backup is in progress with status phase: InProgress",
						ProviderRef: &backupv1.ProviderRef{
							Name: "baseline",
						},
					},
					{
						Name:    "cockpit",
						Version: "3.2.1",
						Reason:  "ProviderBackupInProgress",
						Message: "provider backup is in progress with status phase: InProgress",
						ProviderRef: &backupv1.ProviderRef{
							Name: "cockpit",
						},
					},
					{
						Name:    "scm",
						Version: "",
						State:   "Missing",
						Reason:  "TimeWindowExpired",
						Message: "The backup unit is missing as it was cancelled due to timeout.",
					},
				},
				V2Dogus: &backupv1.V2DogusUnitStatus{
					State:       "",
					Reason:      "ProviderBackupInProgress",
					Message:     "provider backup is in progress with status phase: InProgress",
					ProviderRef: &backupv1.ProviderRef{Name: "doguv2"},
					Dogus:       []backupv1.DoguVersion{{Name: "my-dogu", Version: "5.4.3"}},
				},
				GlobalConfig: &backupv1.GlobalConfigStatus{
					State:       "Failed",
					Reason:      "ProviderBackupFailed",
					Message:     "provider backup failed with status phase: Failed",
					ProviderRef: &backupv1.ProviderRef{Name: "global-config"},
					FQDN:        "test.example.com",
					Domain:      "example.com",
				},
				Components: &backupv1.ComponentsUnitStatus{
					State:       "Succeeded",
					Reason:      "ProviderBackupSucceeded",
					Message:     "",
					ProviderRef: &backupv1.ProviderRef{Name: "components"},
					Components:  []backupv1.ComponentVersion{{Name: "lop-idp", Version: "3.2.3"}},
				},
			},
			wantErr: assert.NoError,
			wantDeleteRequests: []velerov1.DeleteBackupRequest{
				{
					Name:            "not-started",
					Namespace:       testNamespace,
					ResourceVersion: "1",
					Spec:            velerov1.DeleteBackupRequestSpec{BackupName: "not-started"},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := tt.fields.clientBuilder(t,
				newFakeClientBuilder(t).
					WithObjects(tt.backup).
					WithStatusSubresource(tt.backup),
			).Build()
			c := &defaultReconciler{
				client:               fakeClient,
				recorder:             tt.fields.recorder(t),
				clock:                tt.fields.clock(t),
				retryTimeLimitGetter: tt.fields.retryTimeLimitGetter(t),
			}

			got, err := c.ensureBackupIsCanceledAfterTimeWindowExpired(t.Context(), tt.backup)
			if !tt.wantErr(t, err) {
				return
			}

			assert.Equal(t, tt.wantAction, got)

			actualBackup := &backupv1.Backup{}
			err = fakeClient.Get(t.Context(), tt.backup.GetNamespacedName(), actualBackup)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantBackupStatus.Status, actualBackup.Status.Status)

			assert.Len(t, actualBackup.Status.Conditions, len(tt.wantBackupStatus.Conditions))
			for _, wantCondition := range tt.wantBackupStatus.Conditions {
				actualCondition := meta.FindStatusCondition(actualBackup.Status.Conditions, wantCondition.Type)
				assert.NotNil(t, actualCondition)
				assert.Equal(t, wantCondition.Status, actualCondition.Status)
				assert.Equal(t, wantCondition.Reason, actualCondition.Reason)
				assert.Equal(t, wantCondition.Message, actualCondition.Message)
			}

			assert.ElementsMatch(t, tt.wantBackupStatus.Dogus, actualBackup.Status.Dogus)
			assert.Equal(t, tt.wantBackupStatus.V2Dogus, actualBackup.Status.V2Dogus)
			assert.Equal(t, tt.wantBackupStatus.GlobalConfig, actualBackup.Status.GlobalConfig)
			assert.Equal(t, tt.wantBackupStatus.Components, actualBackup.Status.Components)

			actualDeleteRequests := &velerov1.DeleteBackupRequestList{}
			err = fakeClient.List(t.Context(), actualDeleteRequests)
			assert.NoError(t, err)
			assert.ElementsMatch(t, tt.wantDeleteRequests, actualDeleteRequests.Items)
		})
	}
}

func Test_defaultReconciler_ensureCanceledProviderBackupStatus(t *testing.T) {
	// TODO: implement
}
