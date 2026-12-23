// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package endpointrelease

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"

	openchoreodevv1alpha1 "github.com/openchoreo/openchoreo/api/v1alpha1"
	"github.com/openchoreo/openchoreo/internal/limits"
)

var _ = Describe("EndpointRelease Webhook", func() {
	var (
		ctx       context.Context
		validator Validator
	)

	BeforeEach(func() {
		ctx = context.Background()
		validator = Validator{}
	})

	// newRelease returns a release whose type declares a required string
	// parameter "host", and whose template renders the given metadata.name.
	newRelease := func(name string, params string) *openchoreodevv1alpha1.EndpointRelease {
		release := &openchoreodevv1alpha1.EndpointRelease{
			Spec: openchoreodevv1alpha1.EndpointReleaseSpec{
				Owner: openchoreodevv1alpha1.EndpointReleaseOwner{ProjectName: "p", EndpointName: "e"},
				EndpointType: openchoreodevv1alpha1.EndpointReleaseEndpointType{
					Kind: openchoreodevv1alpha1.EndpointTypeRefKindClusterEndpointType,
					Name: "http",
					Spec: openchoreodevv1alpha1.EndpointTypeSpec{
						Parameters: &openchoreodevv1alpha1.SchemaSection{OpenAPIV3Schema: &runtime.RawExtension{Raw: []byte(
							`{"type":"object","required":["host"],"properties":{"host":{"type":"string"}}}`)}},
						Resources: []openchoreodevv1alpha1.ResourceTemplate{{
							ID: "route",
							Template: &runtime.RawExtension{Raw: []byte(
								`{"apiVersion":"gateway.networking.k8s.io/v1","kind":"HTTPRoute","metadata":{"name":"` + name + `"}}`)},
						}},
					},
				},
			},
		}
		if params != "" {
			release.Spec.Parameters = &runtime.RawExtension{Raw: []byte(params)}
		}
		return release
	}

	It("admits a release whose parameters match the snapshot schema", func() {
		_, err := validator.ValidateCreate(ctx, newRelease("${metadata.name}", `{"host":"api.example.com"}`))
		Expect(err).ToNot(HaveOccurred())
	})

	It("rejects parameters that do not match the snapshot schema", func() {
		_, err := validator.ValidateCreate(ctx, newRelease("${metadata.name}", `{"host":42}`))
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("spec.parameters"))
		Expect(err.Error()).To(ContainSubstring(`ClusterEndpointType "http"`))
	})

	It("rejects missing required parameters", func() {
		_, err := validator.ValidateCreate(ctx, newRelease("${metadata.name}", ""))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("host"))
	})

	It("re-validates the embedded type spec", func() {
		_, err := validator.ValidateCreate(ctx, newRelease("${workload.name}", `{"host":"h"}`))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.endpointType.spec.resources[0].template"))
	})

	It("leaves updates to the CRD's immutability rule", func() {
		release := newRelease("${workload.name}", `{"host":42}`)
		_, err := validator.ValidateUpdate(ctx, release, release)
		Expect(err).ToNot(HaveOccurred())
	})

	It("enforces platform schemaDefaults when enabled and notes them on rejection", func() {
		release := newRelease("${metadata.name}", `{"host":"api.example.com","paths":["/a","/b","/c"]}`)
		release.Spec.EndpointType.Spec.Parameters = &openchoreodevv1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{Raw: []byte(
				`{"type":"object","required":["host"],"properties":{"host":{"type":"string"},"paths":{"type":"array","items":{"type":"string"}}}}`)},
		}

		// Disabled by default: 3 items admitted.
		_, err := validator.ValidateCreate(ctx, release)
		Expect(err).ToNot(HaveOccurred())

		// Enabled with MaxItems=2: 3 items rejected with 422 Invalid and platform default note.
		enforced := Validator{schemaDefaults: limits.SchemaDefaults{
			Enabled:       true,
			MaxItems:      2,
			MaxProperties: 500,
			MaxLength:     32768,
		}}
		_, err = enforced.ValidateCreate(ctx, release)
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("includes platform default bounds where omitted in the template schema"))
	})

	It("admits freeform object field access in snapshot when schemaDefaults is enabled", func() {
		enforced := Validator{schemaDefaults: limits.SchemaDefaults{
			Enabled:       true,
			MaxItems:      2,
			MaxProperties: 5,
			MaxLength:     100,
		}}
		release := newRelease("${parameters.config.key}", `{"config":{"key":"val"}}`)
		release.Spec.EndpointType.Spec.Parameters = &openchoreodevv1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{Raw: []byte(
				`{"type":"object","properties":{"config":{"type":"object"}}}`)},
		}
		_, err := enforced.ValidateCreate(ctx, release)
		Expect(err).ToNot(HaveOccurred())
	})

	It("omits platform default suffix when an author enum rule caused the rejection", func() {
		enforced := Validator{schemaDefaults: limits.SchemaDefaults{
			Enabled:       true,
			MaxItems:      2,
			MaxProperties: 5,
			MaxLength:     100,
		}}
		release := newRelease("${metadata.name}", `{"env":"invalid","note":"ok"}`)
		release.Spec.EndpointType.Spec.Parameters = &openchoreodevv1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{Raw: []byte(
				`{"type":"object","properties":{"env":{"type":"string","enum":["dev","prod"]},"note":{"type":"string"}}}`)},
		}
		_, err := enforced.ValidateCreate(ctx, release)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).ToNot(ContainSubstring("includes platform default bounds"))
	})
})
