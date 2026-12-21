package backup

import (
	"context"
	"testing"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func Test_defaultReconciler_ensureProviderBackupDeleted(t *testing.T) {
	unit := func(name string, phase velerov1.BackupPhase) *velerov1.Backup {
		return &velerov1.Backup{
			Name: name, Namespace: testNamespace,
			Labels: map[string]string{backupv1.BackupLabelKey: testBackupName},
			Status: velerov1.BackupStatus{Phase: phase},
		}
	}
	legacy := func() *velerov1.Backup {
		return &velerov1.Backup{Name: testBackupName, Namespace: testNamespace, Status: velerov1.BackupStatus{Phase: velerov1.BackupPhaseCompleted}}
	}
	request := func(name string, phase velerov1.DeleteBackupRequestPhase, errs ...string) *velerov1.DeleteBackupRequest {
		return &velerov1.DeleteBackupRequest{
			Name: name, Namespace: testNamespace,
			Spec:   velerov1.DeleteBackupRequestSpec{BackupName: name},
			Status: velerov1.DeleteBackupRequestStatus{Phase: phase, Errors: errs},
		}
	}
	patchFailure := interceptor.Funcs{
		SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
			return assert.AnError
		},
	}
	deleteFailure := interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return assert.AnError
		},
	}
	type event struct{ kind, reason, action, message string }
	deleting := event{corev1.EventTypeNormal, reasonProviderBackupDeletion, actionDeleteProviderBackup, "The provider backup deletion is still in progress"}
	waiting := event{corev1.EventTypeNormal, reasonProviderBackupDeletion, actionDeleteProviderBackup, "Waiting for the provider backup to complete"}
	tests := []struct {
		name          string
		active        bool
		objects       []client.Object
		interceptors  interceptor.Funcs
		wantEvents    []event
		wantAction    action
		wantErr       string
		wantFinalized bool
		wantReason    string
		wantMessages  []string
		wantRequests  []*velerov1.DeleteBackupRequest
	}{
		{
			name:         "mark active backup as not deleting",
			active:       true,
			objects:      []client.Object{unit("unit", velerov1.BackupPhaseCompleted)},
			wantAction:   Next,
			wantReason:   reasonBackupNotDeleting,
			wantMessages: []string{"Backup is not deleting."},
		},
		{
			name:         "fail to patch active backup",
			active:       true,
			interceptors: patchFailure,
			wantAction:   Abort,
			wantErr:      "patch condition to mark backup as not deleting",
		},
		{
			name: "fail to list provider backups",
			interceptors: interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*velerov1.BackupList); ok {
					return assert.AnError
				}
				return c.List(ctx, list, opts...)
			}},
			wantEvents: []event{{corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteBackup, "Failed to list provider unit backups"}},
			wantAction: Abort,
			wantErr:    "list velero unit backups for deletion of test-backup",
		},
		{
			name: "fail to get legacy backup",
			interceptors: interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*velerov1.Backup); ok {
					return assert.AnError
				}
				return c.Get(ctx, key, obj, opts...)
			}},
			wantEvents: []event{{corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteBackup, "Failed to get legacy provider backup"}},
			wantAction: Abort,
			wantErr:    "get the velero legacy backup resource for deletion of test-backup",
		},
		{
			name: "remove finalizer when only unrelated backups remain",
			objects: []client.Object{
				&velerov1.Backup{Name: "other", Namespace: testNamespace, Labels: map[string]string{backupv1.BackupLabelKey: "other"}},
				&velerov1.Backup{Name: "unit", Namespace: "other", Labels: map[string]string{backupv1.BackupLabelKey: testBackupName}},
			},
			wantEvents:    []event{{corev1.EventTypeNormal, reasonBackupDeleting, actionDeleteBackup, "Removed finalizer - deletion completed"}},
			wantAction:    Abort,
			wantFinalized: true,
		},
		{
			name: "fail to remove finalizer",
			interceptors: interceptor.Funcs{Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
				return assert.AnError
			}},
			wantEvents: []event{{corev1.EventTypeWarning, reasonBackupDeletingFailed, actionDeleteBackup, "Failed to remove backup finalizer"}},
			wantAction: Abort,
			wantErr:    "update backup after removing finalizer",
		},
		{
			name:         "create legacy deletion request",
			objects:      []client.Object{legacy()},
			wantEvents:   []event{deleting},
			wantAction:   Retry,
			wantReason:   reasonBackupDeleting,
			wantMessages: []string{"Provider backup test-backup is deleting (phase: )"},
			wantRequests: []*velerov1.DeleteBackupRequest{request(testBackupName, "")},
		},
		{
			name:         "keep legacy request with empty phase",
			objects:      []client.Object{legacy(), request(testBackupName, "")},
			wantEvents:   []event{deleting},
			wantAction:   Retry,
			wantReason:   reasonBackupDeleting,
			wantMessages: []string{"Provider backup test-backup is deleting (phase: )"},
			wantRequests: []*velerov1.DeleteBackupRequest{request(testBackupName, "")},
		},
		{
			name:         "keep new legacy request",
			objects:      []client.Object{legacy(), request(testBackupName, velerov1.DeleteBackupRequestPhaseNew)},
			wantEvents:   []event{deleting},
			wantAction:   Retry,
			wantReason:   reasonBackupDeleting,
			wantMessages: []string{"Provider backup test-backup is deleting (phase: New)"},
			wantRequests: []*velerov1.DeleteBackupRequest{request(testBackupName, velerov1.DeleteBackupRequestPhaseNew)},
		},
		{
			name:    "fail to get legacy deletion request",
			objects: []client.Object{legacy()},
			interceptors: interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*velerov1.DeleteBackupRequest); ok {
					return assert.AnError
				}
				return c.Get(ctx, key, obj, opts...)
			}},
			wantEvents:   []event{deleting, {corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteProviderBackup, "Failed to create provider delete request"}},
			wantAction:   Retry,
			wantErr:      "get velero delete backup request",
			wantMessages: []string{"Errors:", "get velero delete backup request"},
		},
		{
			name: "request unit deletion and keep existing legacy deletion request",
			objects: []client.Object{
				unit("unit", velerov1.BackupPhaseCompleted),
				legacy(),
				request(testBackupName, velerov1.DeleteBackupRequestPhaseInProgress),
			},
			wantEvents:   []event{deleting, deleting},
			wantAction:   Retry,
			wantReason:   reasonBackupDeleting,
			wantMessages: []string{"Provider backup unit is deleting (phase: )", "Provider backup test-backup is deleting (phase: InProgress)"},
			wantRequests: []*velerov1.DeleteBackupRequest{request("unit", ""), request(testBackupName, velerov1.DeleteBackupRequestPhaseInProgress)},
		},
		{
			name:         "withdraw request for running unit while deleting completed unit",
			objects:      []client.Object{unit("running", velerov1.BackupPhaseInProgress), request("running", ""), unit("finished", velerov1.BackupPhaseCompleted)},
			wantEvents:   []event{waiting, deleting},
			wantAction:   Retry,
			wantReason:   reasonWaitingForProviderBackupCompletion,
			wantMessages: []string{"Waiting for the following provider backups to complete before deleting them: [running]", "Provider backup finished is deleting (phase: )"},
			wantRequests: []*velerov1.DeleteBackupRequest{request("finished", "")},
		},
		{
			name:         "drop processed request and report provider errors",
			objects:      []client.Object{unit("unit", velerov1.BackupPhaseCompleted), request("unit", velerov1.DeleteBackupRequestPhaseProcessed, "first", "second")},
			wantEvents:   []event{deleting, {corev1.EventTypeWarning, reasonProviderBackupDeletionRetried, actionDeleteProviderBackup, "The provider processed the deletion request for unit without deleting the backup (provider errors: first; second)"}},
			wantAction:   Retry,
			wantReason:   reasonProviderBackupDeletionRetried,
			wantMessages: []string{"The provider processed the deletion request for unit without deleting the backup (provider errors: first; second)"},
		},
		{
			name:         "prioritize ongoing deletion over retrying a processed request",
			objects:      []client.Object{unit("failed", velerov1.BackupPhaseFailed), request("failed", velerov1.DeleteBackupRequestPhaseProcessed), unit("finished", velerov1.BackupPhaseCompleted)},
			wantEvents:   []event{deleting, deleting, {corev1.EventTypeWarning, reasonProviderBackupDeletionRetried, actionDeleteProviderBackup, "The provider processed the deletion request for failed without deleting the backup (provider errors: none reported)"}},
			wantAction:   Retry,
			wantReason:   reasonBackupDeleting,
			wantMessages: []string{"The provider processed the deletion request for failed without deleting the backup (provider errors: none reported)", "Provider backup finished is deleting (phase: )"},
			wantRequests: []*velerov1.DeleteBackupRequest{request("finished", "")},
		},
		{
			name:         "fail to withdraw request for running unit",
			objects:      []client.Object{unit("running", velerov1.BackupPhaseInProgress), request("running", "")},
			interceptors: deleteFailure,
			wantEvents:   []event{waiting},
			wantAction:   Retry,
			wantErr:      "delete velero delete backup request",
			wantReason:   reasonWaitingForProviderBackupCompletion,
			wantMessages: []string{"Errors:", "delete velero delete backup request", "Waiting for the following provider backups to complete before deleting them: [running]"},
			wantRequests: []*velerov1.DeleteBackupRequest{request("running", "")},
		},
		{
			name:         "fail to remove processed request",
			objects:      []client.Object{unit("unit", velerov1.BackupPhaseCompleted), request("unit", velerov1.DeleteBackupRequestPhaseProcessed)},
			interceptors: deleteFailure,
			wantEvents:   []event{deleting, {corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteProviderBackup, "Failed to delete the processed provider delete request"}},
			wantAction:   Retry,
			wantErr:      "delete velero delete backup request",
			wantMessages: []string{"Errors:", "delete velero delete backup request"},
			wantRequests: []*velerov1.DeleteBackupRequest{request("unit", velerov1.DeleteBackupRequestPhaseProcessed)},
		},
		{
			name:    "continue deleting other units after request creation fails",
			objects: []client.Object{unit("broken", velerov1.BackupPhaseCompleted), unit("finished", velerov1.BackupPhaseCompleted)},
			interceptors: interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetName() == "broken" {
					return assert.AnError
				}
				return c.Create(ctx, obj, opts...)
			}},
			wantEvents:   []event{deleting, deleting, {corev1.EventTypeWarning, reasonProviderBackupDeletionFailed, actionDeleteProviderBackup, "Failed to create provider delete request"}},
			wantAction:   Retry,
			wantErr:      "create velero delete backup request",
			wantReason:   reasonBackupDeleting,
			wantMessages: []string{"Errors:", "create velero delete backup request", "Provider backup finished is deleting (phase: )"},
			wantRequests: []*velerov1.DeleteBackupRequest{request("finished", "")},
		},
		{
			name:         "fail to patch deletion status after requesting deletion",
			objects:      []client.Object{unit("unit", velerov1.BackupPhaseCompleted)},
			interceptors: patchFailure,
			wantEvents:   []event{deleting},
			wantAction:   Retry,
			wantErr:      "patch conditions for backup deletion",
			wantRequests: []*velerov1.DeleteBackupRequest{request("unit", "")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backup := &backupv1.Backup{Name: testBackupName, Namespace: testNamespace, Finalizers: []string{backupv1.BackupFinalizer, "example.org/other"}}
			if !tt.active {
				now := metav1.Now()
				backup.DeletionTimestamp = &now
			}
			fakeClient := newFakeClientBuilder(t).WithObjects(backup).WithObjects(tt.objects...).WithStatusSubresource(backup).WithInterceptorFuncs(tt.interceptors).Build()
			recorder := newMockEventRecorder(t)
			for _, e := range tt.wantEvents {
				recorder.EXPECT().Eventf(backup, mock.Anything, e.kind, e.reason, e.action, e.message).Once()
			}
			c := &defaultReconciler{client: fakeClient, recorder: recorder}

			got, err := c.ensureProviderBackupDeleted(t.Context(), backup)
			assert.Equal(t, tt.wantAction, got)
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, assert.AnError)
				assert.ErrorContains(t, err, tt.wantErr)
			}

			actual := &backupv1.Backup{}
			require.NoError(t, fakeClient.Get(t.Context(), backup.GetNamespacedName(), actual))
			if tt.wantFinalized {
				assert.Equal(t, []string{"example.org/other"}, actual.Finalizers)
			} else {
				assert.ElementsMatch(t, []string{backupv1.BackupFinalizer, "example.org/other"}, actual.Finalizers)
			}
			condition := meta.FindStatusCondition(actual.Status.Conditions, backupv1.ConditionDeleting)
			if len(tt.wantMessages) == 0 {
				assert.Nil(t, condition)
			} else {
				require.NotNil(t, condition)
				if tt.active {
					assert.Equal(t, metav1.ConditionFalse, condition.Status)
				} else {
					assert.Equal(t, metav1.ConditionTrue, condition.Status)
				}
				assert.Equal(t, tt.wantReason, condition.Reason)
				for _, message := range tt.wantMessages {
					assert.Contains(t, condition.Message, message)
				}
			}
			requests := &velerov1.DeleteBackupRequestList{}
			require.NoError(t, fakeClient.List(t.Context(), requests))
			assert.Len(t, requests.Items, len(tt.wantRequests))
			for _, want := range tt.wantRequests {
				actualRequest := &velerov1.DeleteBackupRequest{}
				require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(want), actualRequest))
				assert.Equal(t, want.Spec, actualRequest.Spec)
				assert.Equal(t, want.Status, actualRequest.Status)
			}
		})
	}
}
