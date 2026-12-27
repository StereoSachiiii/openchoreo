// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package releaseline

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	openritiv1alpha1 "github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/controller"
	"github.com/openriti-platform/openriti/internal/controller/component"
)

func TestIndexTraits(t *testing.T) {
	line := &openritiv1alpha1.ReleaseLine{Spec: openritiv1alpha1.ReleaseLineSpec{Traits: []openritiv1alpha1.ComponentTrait{
		{Name: "alert", InstanceName: "a"},
		{Kind: openritiv1alpha1.TraitRefKindClusterTrait, Name: "health-probes", InstanceName: "h"},
	}}}
	assert.Equal(t, []string{"Trait:alert", "ClusterTrait:health-probes"}, indexTraits(line))
}

func TestReconcileWritesStatusAfterAConcurrentWrite(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, openritiv1alpha1.AddToScheme(scheme))
	line := &openritiv1alpha1.ReleaseLine{
		ObjectMeta: metav1.ObjectMeta{Name: "next", Namespace: "ns", Finalizers: []string{ReleaseLineFinalizer}},
		Spec: openritiv1alpha1.ReleaseLineSpec{
			Owner: openritiv1alpha1.ReleaseLineOwner{ProjectName: "proj", ComponentName: "missing"},
		},
	}
	key := client.ObjectKeyFromObject(line)

	touched := false
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(line).WithStatusSubresource(line).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := cl.Get(ctx, k, obj, opts...); err != nil {
					return err
				}
				if _, ok := obj.(*openritiv1alpha1.ReleaseLine); !ok || touched {
					return nil
				}
				// Another writer changes the line after the reconciler has read it.
				touched = true
				latest := &openritiv1alpha1.ReleaseLine{}
				if err := cl.Get(ctx, k, latest); err != nil {
					return err
				}
				latest.Labels = map[string]string{"touched": "true"}
				return cl.Update(ctx, latest)
			},
		}).Build()

	_, err := (&Reconciler{Client: c, Scheme: scheme}).Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
	require.NoError(t, err)

	got := &openritiv1alpha1.ReleaseLine{}
	require.NoError(t, c.Get(context.Background(), key, got))
	assert.Equal(t, "true", got.Labels["touched"])
	ready := meta.FindStatusCondition(got.Status.Conditions, string(ConditionReady))
	require.NotNil(t, ready)
	assert.Equal(t, string(ReasonComponentNotFound), ready.Reason)
}

func TestReconcile_AutoDeployWebhookRejectionFormattedAndEventTruncated(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, openritiv1alpha1.AddToScheme(scheme))

	longDetail := strings.Repeat("x", 2000)
	webhookErr := &apierrors.StatusError{
		ErrStatus: metav1.Status{
			Status:  metav1.StatusFailure,
			Reason:  metav1.StatusReasonForbidden,
			Message: `admission webhook "vcomponentrelease-v1alpha1.kb.io" denied the request: ComponentRelease.openriti.dev "cr-1" is invalid: spec.componentProfile.parameters.tags: Invalid value: ` + longDetail,
		},
	}

	autoDeploy := true
	project := &openritiv1alpha1.Project{
		ObjectMeta: metav1.ObjectMeta{Name: "proj", Namespace: "ns"},
		Spec:       openritiv1alpha1.ProjectSpec{DeploymentPipelineRef: openritiv1alpha1.DeploymentPipelineRef{Name: "pipe"}},
	}
	pipeline := &openritiv1alpha1.DeploymentPipeline{
		ObjectMeta: metav1.ObjectMeta{Name: "pipe", Namespace: "ns"},
		Spec: openritiv1alpha1.DeploymentPipelineSpec{
			PromotionPaths: []openritiv1alpha1.PromotionPath{{
				SourceEnvironmentRef: openritiv1alpha1.EnvironmentRef{Name: "dev"},
			}},
		},
	}
	ct := &openritiv1alpha1.ComponentType{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns"},
		Spec:       openritiv1alpha1.ComponentTypeSpec{WorkloadType: "deployment"},
	}
	comp := &openritiv1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "ns"},
		Spec: openritiv1alpha1.ComponentSpec{
			Owner:         openritiv1alpha1.ComponentOwner{ProjectName: "proj"},
			ComponentType: openritiv1alpha1.ComponentTypeRef{Name: "deployment/svc"},
			AutoDeploy:    true,
		},
	}
	wl := &openritiv1alpha1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "app-wl", Namespace: "ns"},
		Spec: openritiv1alpha1.WorkloadSpec{
			Owner: openritiv1alpha1.WorkloadOwner{ProjectName: "proj", ComponentName: "app", ReleaseLine: "next"},
			WorkloadTemplateSpec: openritiv1alpha1.WorkloadTemplateSpec{
				Container: openritiv1alpha1.Container{Image: "nginx:1.25"},
			},
		},
	}
	line := &openritiv1alpha1.ReleaseLine{
		ObjectMeta: metav1.ObjectMeta{Name: "next", Namespace: "ns", Finalizers: []string{ReleaseLineFinalizer}},
		Spec: openritiv1alpha1.ReleaseLineSpec{
			Owner:      openritiv1alpha1.ReleaseLineOwner{ProjectName: "proj", ComponentName: "app"},
			AutoDeploy: &autoDeploy,
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(project, pipeline, ct, comp, wl, line).
		WithStatusSubresource(line).
		WithIndex(&openritiv1alpha1.Workload{}, "spec.owner", func(o client.Object) []string {
			w := o.(*openritiv1alpha1.Workload)
			return []string{w.Spec.Owner.ProjectName + "/" + w.Spec.Owner.ComponentName}
		}).
		WithIndex(&openritiv1alpha1.ReleaseBinding{}, controller.IndexKeyReleaseBindingOwnerComponentName, func(o client.Object) []string {
			return []string{o.(*openritiv1alpha1.ReleaseBinding).Spec.Owner.ComponentName}
		}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*openritiv1alpha1.ComponentRelease); ok {
					return webhookErr
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).Build()

	recorder := record.NewFakeRecorder(4)
	r := &Reconciler{
		Client:   c,
		Scheme:   scheme,
		Recorder: recorder,
		steps:    component.NewSteps(c, scheme, recorder),
	}

	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(line)})
	require.NoError(t, err, "validating webhook 403 must be treated as permanent rejection without retry")

	got := &openritiv1alpha1.ReleaseLine{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(line), got))
	ready := meta.FindStatusCondition(got.Status.Conditions, string(ConditionReady))
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Equal(t, string(ReasonAutoDeployFailed), ready.Reason)
	assert.Contains(t, ready.Message, "Component parameters don't match the ComponentType's rules:")
	assert.Contains(t, ready.Message, "spec.parameters.tags:")

	select {
	case ev := <-recorder.Events:
		// Format is "Warning AutoDeployFailed <message>"
		parts := strings.SplitN(ev, " ", 3)
		require.Len(t, parts, 3)
		assert.LessOrEqual(t, len(parts[2]), 1024, "Warning Event message must be capped at 1024 bytes")
		assert.Contains(t, parts[2], "Component parameters don't match the ComponentType's rules:")
	default:
		t.Fatal("expected Warning Event on permanent validating webhook rejection")
	}
}
