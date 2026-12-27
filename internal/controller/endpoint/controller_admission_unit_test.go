// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package endpoint

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	openritiv1alpha1 "github.com/openriti-platform/openriti/api/v1alpha1"
)

func TestReconcile_EndpointReleaseAdmissionRejectionIsTerminal(t *testing.T) {
	cases := []struct {
		name      string
		createErr error
	}{
		{
			name: "422 Invalid",
			createErr: apierrors.NewInvalid(
				schema.GroupKind{Group: "openriti.dev", Kind: "EndpointRelease"},
				"ep-release",
				field.ErrorList{field.Invalid(field.NewPath("spec", "parameters"), field.OmitValueType{}, "invalid parameter")},
			),
		},
		{
			name: "403 Validating Webhook Forbidden",
			createErr: &apierrors.StatusError{
				ErrStatus: metav1.Status{
					Status:  metav1.StatusFailure,
					Reason:  metav1.StatusReasonForbidden,
					Message: `admission webhook "vendpointrelease-v1alpha1.kb.io" denied the request: spec.parameters: Invalid value: bad`,
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, openritiv1alpha1.AddToScheme(scheme))

			project := &openritiv1alpha1.Project{
				ObjectMeta: metav1.ObjectMeta{Name: "proj", Namespace: "ns", UID: "proj-uid"},
			}
			cet := &openritiv1alpha1.ClusterEndpointType{
				ObjectMeta: metav1.ObjectMeta{Name: "http"},
				Spec: openritiv1alpha1.ClusterEndpointTypeSpec{
					Resources: []openritiv1alpha1.ResourceTemplate{{
						ID:       "route",
						Template: &runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"x"}}`)},
					}},
				},
			}
			ep := &openritiv1alpha1.Endpoint{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "my-ep",
					Namespace:  "ns",
					Finalizers: []string{EndpointFinalizer},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: openritiv1alpha1.GroupVersion.String(),
						Kind:       "Project",
						Name:       project.Name,
						UID:        project.UID,
					}},
				},
				Spec: openritiv1alpha1.EndpointSpec{
					Owner: openritiv1alpha1.EndpointOwner{ProjectName: project.Name},
					Type: openritiv1alpha1.EndpointTypeRef{
						Kind: openritiv1alpha1.EndpointTypeRefKindClusterEndpointType,
						Name: cet.Name,
					},
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(project, cet, ep).
				WithStatusSubresource(ep).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, ok := obj.(*openritiv1alpha1.EndpointRelease); ok {
							return tc.createErr
						}
						return cl.Create(ctx, obj, opts...)
					},
				}).Build()

			res, err := (&Reconciler{Client: c, Scheme: scheme}).Reconcile(
				context.Background(),
				reconcile.Request{NamespacedName: client.ObjectKeyFromObject(ep)},
			)
			require.NoError(t, err, "permanent EndpointRelease admission rejection must not return error for backoff retry")
			assert.Zero(t, res)

			got := &openritiv1alpha1.Endpoint{}
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(ep), got))
			ready := meta.FindStatusCondition(got.Status.Conditions, string(ConditionReady))
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionFalse, ready.Status)
			assert.Equal(t, string(ReasonReleaseAdmissionFailed), ready.Reason)
			assert.Contains(t, ready.Message, "EndpointRelease admission failed")
		})
	}
}
