package handler

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/Azure/operation-cache-controller/api/v1alpha1"
	ctrlutils "github.com/Azure/operation-cache-controller/internal/utils/controller"
	"github.com/Azure/operation-cache-controller/internal/utils/ptr"
)

const ownerCheckNamespace = "default"

func ownerCheckScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, v1alpha1.AddToScheme(s))
	return s
}

func controllerRef(kind, name string, uid string) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: v1alpha1.GroupVersion.String(),
		Kind:       kind,
		Name:       name,
		UID:        types.UID(uid),
		Controller: ptr.Of(true),
	}
}

func newOwnerCheckRequirement() *v1alpha1.Requirement {
	const name = "rq-a"
	rq := validRequirement.DeepCopy()
	rq.TypeMeta = metav1.TypeMeta{APIVersion: v1alpha1.GroupVersion.String(), Kind: "Requirement"}
	rq.Name = name
	rq.Namespace = ownerCheckNamespace
	rq.UID = types.UID(name + "-uid")
	return rq
}

func newOwnerCheckOperation(name string, owners ...metav1.OwnerReference) *v1alpha1.Operation {
	op := validOperation.DeepCopy()
	op.Name = name
	op.Namespace = ownerCheckNamespace
	op.UID = ""
	op.ResourceVersion = ""
	op.OwnerReferences = owners
	return op
}

func TestRequirementHandler_OperationNotControlledByRequirement(t *testing.T) {
	ctx := context.Background()
	logger := log.FromContext(ctx)

	t.Run("operating phase does not adopt an operation controlled by another requirement", func(t *testing.T) {
		rq := newOwnerCheckRequirement()
		rq.Status.Phase = v1alpha1.RequirementPhaseOperating
		rq.Status.OperationName = rq.Name
		other := newOwnerCheckOperation(rq.Name, controllerRef("Requirement", "rq-b", "rq-b-uid"))
		other.Status.Phase = v1alpha1.OperationPhaseReconciled
		other.Status.OperationID = "other-operation-id"

		c := fake.NewClientBuilder().WithScheme(ownerCheckScheme(t)).WithObjects(rq, other).WithStatusSubresource(rq, other).Build()
		h := NewRequirementHandler(ctx, rq, logger, c, record.NewFakeRecorder(10))

		_, err := h.EnsureOperationReady(ctx)
		assert.ErrorIs(t, err, ErrOperationNotOwned)
		assert.Equal(t, v1alpha1.RequirementPhaseOperating, rq.Status.Phase)
		assert.Empty(t, rq.Status.OperationId)
	})

	t.Run("ready phase does not update the spec of an operation controlled by another requirement", func(t *testing.T) {
		rq := newOwnerCheckRequirement()
		rq.Status.Phase = v1alpha1.RequirementPhaseReady
		rq.Status.OperationName = "shared-op"
		rq.Status.CacheKey = "stale-cache-key"
		other := newOwnerCheckOperation("shared-op", controllerRef("Requirement", "rq-b", "rq-b-uid"))
		other.Spec = v1alpha1.OperationSpec{}

		c := fake.NewClientBuilder().WithScheme(ownerCheckScheme(t)).WithObjects(rq, other).WithStatusSubresource(rq, other).Build()
		h := NewRequirementHandler(ctx, rq, logger, c, record.NewFakeRecorder(10))

		_, err := h.EnsureOperationReady(ctx)
		assert.ErrorIs(t, err, ErrOperationNotOwned)

		got := &v1alpha1.Operation{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(other), got))
		assert.Empty(t, got.Spec.Applications)
	})

	t.Run("cache checking does not acquire an operation that is not controlled by a cache", func(t *testing.T) {
		rq := newOwnerCheckRequirement()
		rq.Status.Phase = v1alpha1.RequirementPhaseCacheChecking
		rq.Status.CacheKey = "key"
		rq.Status.OperationName = "plain-op"
		plain := newOwnerCheckOperation("plain-op", controllerRef("Requirement", "rq-b", "rq-b-uid"))

		c := fake.NewClientBuilder().WithScheme(ownerCheckScheme(t)).WithObjects(rq, plain).WithStatusSubresource(rq).Build()
		h := NewRequirementHandler(ctx, rq, logger, c, record.NewFakeRecorder(10))

		_, err := h.EnsureCachedOperationAcquired(ctx)
		assert.NoError(t, err)
		assert.Equal(t, v1alpha1.RequirementPhaseOperating, rq.Status.Phase)

		got := &v1alpha1.Operation{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(plain), got))
		assert.NotContains(t, got.Annotations, v1alpha1.OperationAcquiredAnnotationKey)
		assert.False(t, metav1.IsControlledBy(got, rq))
	})

	t.Run("cache checking acquires an unacquired cache operation without annotations", func(t *testing.T) {
		rq := newOwnerCheckRequirement()
		rq.Status.Phase = v1alpha1.RequirementPhaseCacheChecking
		rq.Status.CacheKey = "key"
		rq.Status.OperationName = "cached-op"
		cached := newOwnerCheckOperation("cached-op", controllerRef("Cache", "cache-key", "cache-uid"))
		cached.Annotations = nil

		c := fake.NewClientBuilder().WithScheme(ownerCheckScheme(t)).WithObjects(rq, cached).WithStatusSubresource(rq).Build()
		h := NewRequirementHandler(ctx, rq, logger, c, record.NewFakeRecorder(10))

		_, err := h.EnsureCachedOperationAcquired(ctx)
		assert.NoError(t, err)
		assert.Equal(t, v1alpha1.RequirementPhaseReady, rq.Status.Phase)

		got := &v1alpha1.Operation{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cached), got))
		assert.Contains(t, got.Annotations, v1alpha1.OperationAcquiredAnnotationKey)
		assert.True(t, metav1.IsControlledBy(got, rq))
	})

	t.Run("cache miss sets the cached operation acquired condition to false", func(t *testing.T) {
		rq := newOwnerCheckRequirement()
		rq.Status.Phase = v1alpha1.RequirementPhaseCacheChecking

		c := fake.NewClientBuilder().WithScheme(ownerCheckScheme(t)).WithObjects(rq).WithStatusSubresource(rq).Build()
		h := NewRequirementHandler(ctx, rq, logger, c, record.NewFakeRecorder(10))

		_, err := h.EnsureCachedOperationAcquired(ctx)
		assert.NoError(t, err)
		cond := meta.FindStatusCondition(rq.Status.Conditions, v1alpha1.RequirementConditionCachedOperationAcquired)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.True(t, ctrlutils.NewRequirementHelper().IsCacheMissed(rq))
	})
}

func TestAppDeploymentHandler_JobNotControlledByAppDeployment(t *testing.T) {
	ctx := context.Background()
	logger := log.FromContext(ctx)

	newAD := func(phase string) *v1alpha1.AppDeployment {
		ad := validAppDeployment.DeepCopy()
		ad.Name = "app"
		ad.Namespace = ownerCheckNamespace
		ad.UID = "app-uid"
		ad.Status.Phase = phase
		return ad
	}
	newJob := func(name string, status batchv1.JobStatus) *batchv1.Job {
		return &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:            name,
				Namespace:       ownerCheckNamespace,
				UID:             "foreign-job-uid",
				OwnerReferences: []metav1.OwnerReference{controllerRef("AppDeployment", "other-app", "other-app-uid")},
			},
			Spec:   newTestJobSpec(),
			Status: status,
		}
	}

	t.Run("failed provision job controlled by someone else is not deleted or replaced", func(t *testing.T) {
		ad := newAD(v1alpha1.AppDeploymentPhaseDeploying)
		job := newJob(ctrlutils.GetProvisionJobName(ad), batchv1.JobStatus{Failed: 1})

		c := fake.NewClientBuilder().WithScheme(ownerCheckScheme(t)).WithObjects(ad, job).WithStatusSubresource(ad).Build()
		h := NewAppDeploymentHandler(ctx, ad, logger, c, record.NewFakeRecorder(10))

		_, err := h.EnsureDeployingFinished(ctx)
		assert.ErrorIs(t, err, ErrJobNotOwned)

		got := &batchv1.Job{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(job), got))
		assert.Equal(t, job.UID, got.UID)
		assert.False(t, metav1.IsControlledBy(got, ad))
	})

	t.Run("succeeded teardown job controlled by someone else is not deleted", func(t *testing.T) {
		ad := newAD(v1alpha1.AppDeploymentPhaseDeleting)
		job := newJob(ctrlutils.GetTeardownJobName(ad), batchv1.JobStatus{Succeeded: 1})

		c := fake.NewClientBuilder().WithScheme(ownerCheckScheme(t)).WithObjects(ad, job).WithStatusSubresource(ad).Build()
		h := NewAppDeploymentHandler(ctx, ad, logger, c, record.NewFakeRecorder(10))

		_, err := h.EnsureTeardownFinished(ctx)
		assert.ErrorIs(t, err, ErrJobNotOwned)
		assert.Equal(t, v1alpha1.AppDeploymentPhaseDeleting, ad.Status.Phase)

		got := &batchv1.Job{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(job), got))
		assert.Equal(t, job.UID, got.UID)
	})
}
