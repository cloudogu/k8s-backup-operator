package restore

import (
	"context"
	"testing"
	"time"

	backupv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestReconcileEnsureActiveRestoreLease(t *testing.T) {
	t.Run("should create a lease for a restore when none exists", func(t *testing.T) {
		restore := newParentRestore()
		recorderMock := newMockEventRecorder(t)
		recorderMock.EXPECT().Eventf(
			matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonRestoreStarted, actionStartRestore, "The restore has started",
		).Return()
		clientMock := newMockK8sClient(t)
		clientMock.EXPECT().Get(t.Context(), leaseKey(), mock.Anything).Return(leaseNotFound())
		clientMock.EXPECT().Create(t.Context(), mock.Anything).
			Run(func(_ context.Context, object client.Object, _ ...client.CreateOption) {
				lease, ok := object.(*coordinationv1.Lease)
				require.True(t, ok)
				assert.Equal(t, restoreLeaseName, lease.Name)
				assert.Equal(t, testNamespace, lease.Namespace)
				assert.Equal(t, string(restore.UID), ptr.Deref(lease.Spec.HolderIdentity, ""))
				assert.Equal(t, restore.Name, lease.Annotations[restoreLeaseHolderNameAnnotation])
				assert.NotNil(t, lease.Spec.AcquireTime)
				assert.NotNil(t, lease.Spec.RenewTime)
				assert.Equal(t, int32(1), ptr.Deref(lease.Spec.LeaseTransitions, 0))
			}).
			Return(nil)
		sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace, recorder: recorderMock}

		actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

		assert.Same(t, restore, actualRestore)
		assert.Equal(t, retryAfter(defaultRequeueDelay), actualOutcome)
	})

	for _, test := range []struct {
		name          string
		getError      error
		createError   error
		wantRetry     bool
		wantErrorText string
	}{
		{
			name:        "should retry when another restore creates the lease first",
			getError:    leaseNotFound(),
			createError: apierrors.NewAlreadyExists(leaseResource(), restoreLeaseName),
			wantRetry:   true,
		},
		{
			name:          "should return an error when reading the lease fails",
			getError:      assert.AnError,
			wantErrorText: "failed to get lease",
		},
		{
			name:          "should return an error when creating the lease fails",
			getError:      leaseNotFound(),
			createError:   assert.AnError,
			wantErrorText: "failed to create lease",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			restore := newParentRestore()
			clientMock := newMockK8sClient(t)
			clientMock.EXPECT().Get(t.Context(), leaseKey(), mock.Anything).Return(test.getError)
			if apierrors.IsNotFound(test.getError) {
				clientMock.EXPECT().Create(t.Context(), mock.Anything).Return(test.createError)
			}
			sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace}

			actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

			assert.Same(t, restore, actualRestore)
			if test.wantRetry {
				assert.Equal(t, retryAfter(defaultRequeueDelay), actualOutcome)
			} else {
				require.Error(t, actualOutcome.err)
				assert.ErrorIs(t, actualOutcome.err, assert.AnError)
				assert.ErrorContains(t, actualOutcome.err, test.wantErrorText)
			}
		})
	}

	t.Run("should continue when the restore already holds the lease", func(t *testing.T) {
		restore := newParentRestore()
		restore.Status.StartTimestamp = metav1.Now()
		clientMock := newMockK8sClient(t)
		expectLeaseRead(t, clientMock, newRestoreLease(restore))
		sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace}

		actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

		assert.Same(t, restore, actualRestore)
		assert.Equal(t, next(), actualOutcome)
	})

	t.Run("should persist the start timestamp once the restore holds the lease", func(t *testing.T) {
		restore := newParentRestore()
		clientMock := newMockK8sClient(t)
		expectLeaseRead(t, clientMock, newRestoreLease(restore))
		statusClient := newRestoreStatusClientWithoutStart(t, interceptor.Funcs{}, restore)
		expectRestoreReadAndStatusWrite(t, clientMock, statusClient)
		sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace}
		before := metav1.Now().Rfc3339Copy()

		actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

		assert.Equal(t, retryAfter(defaultRequeueDelay), actualOutcome)
		persisted := &backupv1.Restore{}
		require.NoError(t, statusClient.Get(t.Context(), client.ObjectKeyFromObject(restore), persisted))
		assert.False(t, persisted.Status.StartTimestamp.IsZero())
		assert.False(t, persisted.Status.StartTimestamp.Before(&before))
		assert.Equal(t, persisted.Status.StartTimestamp.Unix(), actualRestore.Status.StartTimestamp.Unix())
	})

	t.Run("should keep a start timestamp that a concurrent writer persisted", func(t *testing.T) {
		restore := newParentRestore()
		clientMock := newMockK8sClient(t)
		expectLeaseRead(t, clientMock, newRestoreLease(restore))
		concurrentStart := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
		stored := restore.DeepCopy()
		stored.Status.StartTimestamp = concurrentStart
		writes := &clientWrites{}
		statusClient := newTestClient(t, writes.interceptor(), stored)
		clientMock.EXPECT().Get(t.Context(), client.ObjectKeyFromObject(restore), mock.Anything).
			RunAndReturn(func(ctx context.Context, key client.ObjectKey, object client.Object, _ ...client.GetOption) error {
				return statusClient.Get(ctx, key, object)
			})
		sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace}

		// The in-memory restore is stale: it does not know the start timestamp yet.
		actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

		assert.Equal(t, retryAfter(defaultRequeueDelay), actualOutcome)
		assert.True(t, concurrentStart.Equal(&actualRestore.Status.StartTimestamp))
		assert.Equal(t, 0, writes.total())
	})

	t.Run("should return an error when persisting the start timestamp fails", func(t *testing.T) {
		restore := newParentRestore()
		clientMock := newMockK8sClient(t)
		expectLeaseRead(t, clientMock, newRestoreLease(restore))
		statusClient := newRestoreStatusClientWithoutStart(t, failingStatusUpdate(assert.AnError), restore)
		expectRestoreReadAndStatusWrite(t, clientMock, statusClient)
		sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace}

		actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

		assert.Same(t, restore, actualRestore)
		require.ErrorIs(t, actualOutcome.err, assert.AnError)
		assert.ErrorContains(t, actualOutcome.err, "failed to persist the start timestamp of restore test-restore")
	})

	t.Run("should report lease acquisition after waiting for another restore", func(t *testing.T) {
		restore := newParentRestore()
		restore.Status.StartTimestamp = metav1.Now()
		applyConditions(restore, []metav1.Condition{{
			Type: backupv1.ConditionSucceeded, Status: metav1.ConditionUnknown, Reason: ReasonWaitingForActiveRestore,
		}})
		clientMock := newMockK8sClient(t)
		expectLeaseRead(t, clientMock, newRestoreLease(restore))
		statusClient := newTestClient(t, interceptor.Funcs{}, restore.DeepCopy())
		err := statusClient.Get(t.Context(), client.ObjectKeyFromObject(restore), restore)
		require.NoError(t, err)
		clientMock.EXPECT().Status().Return(statusClient.Status())
		sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace}

		actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

		assert.Equal(t, retryAfter(defaultRequeueDelay), actualOutcome)
		condition := findSuccessfulCondition(actualRestore)
		require.NotNil(t, condition)
		assert.Equal(t, metav1.ConditionUnknown, condition.Status)
		assert.Equal(t, ReasonRestoreLeaseAcquired, condition.Reason)
		assert.Contains(t, condition.Message, "holds the namespace-wide restore lease")
	})

	t.Run("should return an error when reporting lease acquisition fails", func(t *testing.T) {
		restore := newParentRestore()
		restore.Status.StartTimestamp = metav1.Now()
		applyConditions(restore, []metav1.Condition{{
			Type: backupv1.ConditionSucceeded, Status: metav1.ConditionUnknown, Reason: ReasonWaitingForActiveRestore,
		}})
		clientMock := newMockK8sClient(t)
		expectLeaseRead(t, clientMock, newRestoreLease(restore))
		statusClient := newTestClient(t, failingStatusUpdate(assert.AnError), restore.DeepCopy())
		err := statusClient.Get(t.Context(), client.ObjectKeyFromObject(restore), restore)
		require.NoError(t, err)
		clientMock.EXPECT().Status().Return(statusClient.Status())
		sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace}

		actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

		assert.Same(t, restore, actualRestore)
		require.Error(t, actualOutcome.err)
		assert.ErrorIs(t, actualOutcome.err, assert.AnError)
		assert.ErrorContains(t, actualOutcome.err, "failed to report lease acquisition")
	})

	t.Run("should clear an invalid lease condition after manual recovery", func(t *testing.T) {
		restore := newParentRestore()
		restore.Status.StartTimestamp = metav1.Now()
		applyConditions(restore, []metav1.Condition{{
			Type: backupv1.ConditionSucceeded, Status: metav1.ConditionUnknown, Reason: ReasonInvalidRestoreLease,
		}})
		clientMock := newMockK8sClient(t)
		expectLeaseRead(t, clientMock, newRestoreLease(restore))
		statusClient := newTestClient(t, interceptor.Funcs{}, restore.DeepCopy())
		err := statusClient.Get(t.Context(), client.ObjectKeyFromObject(restore), restore)
		require.NoError(t, err)
		clientMock.EXPECT().Status().Return(statusClient.Status())
		sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace}

		actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

		assert.Equal(t, retryAfter(defaultRequeueDelay), actualOutcome)
		condition := findSuccessfulCondition(actualRestore)
		require.NotNil(t, condition)
		assert.Equal(t, ReasonRestoreLeaseAcquired, condition.Reason)
	})

	t.Run("should report a lease without holder information as invalid", func(t *testing.T) {
		restore := newParentRestore()
		lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: restoreLeaseName, Namespace: testNamespace}}
		clientMock := newMockK8sClient(t)
		expectLeaseRead(t, clientMock, lease)
		statusClient := newTestClient(t, interceptor.Funcs{}, restore.DeepCopy())
		err := statusClient.Get(t.Context(), client.ObjectKeyFromObject(restore), restore)
		require.NoError(t, err)
		clientMock.EXPECT().Status().Return(statusClient.Status())
		sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace}

		actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

		require.Error(t, actualOutcome.err)
		assert.ErrorContains(t, actualOutcome.err, "without a resolvable holder")
		condition := findSuccessfulCondition(actualRestore)
		require.NotNil(t, condition)
		assert.Equal(t, metav1.ConditionUnknown, condition.Status)
		assert.Equal(t, ReasonInvalidRestoreLease, condition.Reason)
		assert.Contains(t, condition.Message, "Delete the lease")
	})

	t.Run("should return an error when reporting an invalid lease fails", func(t *testing.T) {
		restore := newParentRestore()
		lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: restoreLeaseName, Namespace: testNamespace}}
		clientMock := newMockK8sClient(t)
		expectLeaseRead(t, clientMock, lease)
		statusClient := newTestClient(t, failingStatusUpdate(assert.AnError), restore.DeepCopy())
		err := statusClient.Get(t.Context(), client.ObjectKeyFromObject(restore), restore)
		require.NoError(t, err)
		clientMock.EXPECT().Status().Return(statusClient.Status())
		sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace}

		actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

		assert.Same(t, restore, actualRestore)
		require.Error(t, actualOutcome.err)
		assert.ErrorIs(t, actualOutcome.err, assert.AnError)
		assert.ErrorContains(t, actualOutcome.err, "failed to report invalid restore lease")
	})

	t.Run("should wait and report the active restore holding the lease", func(t *testing.T) {
		restore := newParentRestore()
		holder := restoreWithIdentity("active-restore", types.UID("active-uid"))
		clientMock := newMockK8sClient(t)
		expectLeaseRead(t, clientMock, newRestoreLease(holder))
		expectRestoreRead(t, clientMock, holder)
		statusClient := newTestClient(t, interceptor.Funcs{}, restore.DeepCopy())
		err := statusClient.Get(t.Context(), client.ObjectKeyFromObject(restore), restore)
		require.NoError(t, err)
		clientMock.EXPECT().Status().Return(statusClient.Status())
		sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace}

		actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

		assert.Equal(t, retryAfter(defaultRequeueDelay), actualOutcome)
		condition := findSuccessfulCondition(actualRestore)
		require.NotNil(t, condition)
		assert.Equal(t, metav1.ConditionUnknown, condition.Status)
		assert.Equal(t, ReasonWaitingForActiveRestore, condition.Reason)
		assert.Contains(t, condition.Message, holder.Name)
	})

	for _, test := range []struct {
		name        string
		prepareMock func(*testing.T, *mockK8sClient, *backupv1.Restore)
	}{
		{
			name: "holder no longer exists",
			prepareMock: func(t *testing.T, clientMock *mockK8sClient, holder *backupv1.Restore) {
				key := client.ObjectKey{Namespace: testNamespace, Name: holder.Name}
				clientMock.EXPECT().Get(t.Context(), key, mock.Anything).
					Return(apierrors.NewNotFound(restoreResource(), holder.Name))
			},
		},
		{
			name: "holder name was reused with another UID",
			prepareMock: func(t *testing.T, clientMock *mockK8sClient, holder *backupv1.Restore) {
				replacement := holder.DeepCopy()
				replacement.UID = types.UID("replacement-uid")
				expectRestoreRead(t, clientMock, replacement)
			},
		},
		{
			name: "holder reached a terminal state",
			prepareMock: func(t *testing.T, clientMock *mockK8sClient, holder *backupv1.Restore) {
				terminal := holder.DeepCopy()
				applyConditions(terminal, []metav1.Condition{{
					Type: backupv1.ConditionSucceeded, Status: metav1.ConditionFalse,
					Reason: ReasonProviderRestoreFailed,
				}})
				expectRestoreRead(t, clientMock, terminal)
			},
		},
	} {
		t.Run("should take over the lease when the "+test.name, func(t *testing.T) {
			restore := newParentRestore()
			holder := restoreWithIdentity("previous-restore", types.UID("previous-uid"))
			lease := newRestoreLease(holder)
			lease.ResourceVersion = "7"
			recorderMock := newMockEventRecorder(t)
			recorderMock.EXPECT().Eventf(
				matchesCloudoguRestoreNamed(testRestore), nil, corev1.EventTypeNormal, ReasonRestoreStarted, actionStartRestore, "The restore has started",
			).Return()
			clientMock := newMockK8sClient(t)
			expectLeaseRead(t, clientMock, lease)
			test.prepareMock(t, clientMock, holder)
			clientMock.EXPECT().Update(t.Context(), mock.Anything).
				Run(func(_ context.Context, object client.Object, _ ...client.UpdateOption) {
					updatedLease, ok := object.(*coordinationv1.Lease)
					require.True(t, ok)
					assert.Equal(t, "7", updatedLease.ResourceVersion)
					assert.Equal(t, string(restore.UID), ptr.Deref(updatedLease.Spec.HolderIdentity, ""))
					assert.Equal(t, restore.Name, updatedLease.Annotations[restoreLeaseHolderNameAnnotation])
					assert.Equal(t, int32(2), ptr.Deref(updatedLease.Spec.LeaseTransitions, 0))
				}).
				Return(nil)
			sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace, recorder: recorderMock}

			actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

			assert.Same(t, restore, actualRestore)
			assert.Equal(t, retryAfter(defaultRequeueDelay), actualOutcome)
		})
	}

	t.Run("should return an error when checking the holder fails", func(t *testing.T) {
		restore := newParentRestore()
		holder := restoreWithIdentity("previous-restore", types.UID("previous-uid"))
		clientMock := newMockK8sClient(t)
		expectLeaseRead(t, clientMock, newRestoreLease(holder))
		holderKey := client.ObjectKey{Namespace: testNamespace, Name: holder.Name}
		clientMock.EXPECT().Get(t.Context(), holderKey, mock.Anything).Return(assert.AnError)
		sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace}

		actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

		assert.Same(t, restore, actualRestore)
		require.Error(t, actualOutcome.err)
		assert.ErrorIs(t, actualOutcome.err, assert.AnError)
		assert.ErrorContains(t, actualOutcome.err, "failed to resolve holder")
	})

	for _, test := range []struct {
		name        string
		updateError error
		wantError   bool
	}{
		{
			name:        "should retry on a conflicting takeover",
			updateError: apierrors.NewConflict(leaseResource(), restoreLeaseName, assert.AnError),
		},
		{
			name:        "should return an error when taking over the lease fails",
			updateError: assert.AnError,
			wantError:   true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			restore := newParentRestore()
			holder := restoreWithIdentity("previous-restore", types.UID("previous-uid"))
			clientMock := newMockK8sClient(t)
			expectLeaseRead(t, clientMock, newRestoreLease(holder))
			holderKey := client.ObjectKey{Namespace: testNamespace, Name: holder.Name}
			clientMock.EXPECT().Get(t.Context(), holderKey, mock.Anything).
				Return(apierrors.NewNotFound(restoreResource(), holder.Name))
			clientMock.EXPECT().Update(t.Context(), mock.Anything).Return(test.updateError)
			sut := &restoreReconciler{k8sClient: clientMock, namespace: testNamespace}

			actualRestore, actualOutcome := sut.ensureActiveRestoreLease(t.Context(), restore)

			assert.Same(t, restore, actualRestore)
			if test.wantError {
				require.Error(t, actualOutcome.err)
				assert.ErrorIs(t, actualOutcome.err, test.updateError)
				assert.ErrorContains(t, actualOutcome.err, "failed to take over stale lease")
			} else {
				assert.Equal(t, retryAfter(defaultRequeueDelay), actualOutcome)
			}
		})
	}
}

func expectLeaseRead(t *testing.T, clientMock *mockK8sClient, lease *coordinationv1.Lease) {
	t.Helper()
	clientMock.EXPECT().Get(t.Context(), leaseKey(), mock.Anything).
		Run(func(_ context.Context, _ types.NamespacedName, object client.Object, _ ...client.GetOption) {
			actual, ok := object.(*coordinationv1.Lease)
			require.True(t, ok)
			lease.DeepCopyInto(actual)
		}).
		Return(nil)
}

func expectRestoreRead(t *testing.T, clientMock *mockK8sClient, restore *backupv1.Restore) {
	t.Helper()
	key := client.ObjectKey{Namespace: testNamespace, Name: restore.Name}
	clientMock.EXPECT().Get(t.Context(), key, mock.Anything).
		Run(func(_ context.Context, _ types.NamespacedName, object client.Object, _ ...client.GetOption) {
			actual, ok := object.(*backupv1.Restore)
			require.True(t, ok)
			restore.DeepCopyInto(actual)
		}).
		Return(nil)
}

func restoreWithIdentity(name string, uid types.UID) *backupv1.Restore {
	restore := newParentRestore()
	restore.Name = name
	restore.UID = uid
	return restore
}

func leaseKey() client.ObjectKey {
	return client.ObjectKey{Namespace: testNamespace, Name: restoreLeaseName}
}

func leaseNotFound() error {
	return apierrors.NewNotFound(leaseResource(), restoreLeaseName)
}

func leaseResource() schema.GroupResource {
	return schema.GroupResource{Group: coordinationv1.GroupName, Resource: "leases"}
}

func restoreResource() schema.GroupResource {
	return schema.GroupResource{Group: backupv1.GroupVersion.Group, Resource: "restores"}
}

// newRestoreStatusClientWithoutStart stores a restore that holds the lease but has no start timestamp
// yet. The test client would otherwise set one, because a restore holding the lease has started.
func newRestoreStatusClientWithoutStart(t *testing.T, funcs interceptor.Funcs, restore *backupv1.Restore) client.WithWatch {
	t.Helper()

	stored := restore.DeepCopy()
	statusClient := newTestClient(t, interceptor.Funcs{}, stored)
	stored.Status.StartTimestamp = metav1.Time{}
	require.NoError(t, statusClient.Status().Update(t.Context(), stored))
	if funcs.SubResourceUpdate == nil {
		return statusClient
	}

	return interceptor.NewClient(statusClient, funcs)
}

func expectRestoreReadAndStatusWrite(t *testing.T, clientMock *mockK8sClient, statusClient client.Client) {
	t.Helper()

	clientMock.EXPECT().Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: testRestore}, mock.Anything).
		RunAndReturn(func(ctx context.Context, key client.ObjectKey, object client.Object, _ ...client.GetOption) error {
			return statusClient.Get(ctx, key, object)
		})
	clientMock.EXPECT().Status().Return(statusClient.Status())
}
