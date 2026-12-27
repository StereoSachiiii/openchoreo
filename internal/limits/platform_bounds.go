// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package limits

// Enforced Kubernetes & OpenRiti CRD Context Bounds (single source of truth for
// decltype/reflect.go and static cost estimators).
const (
	// ExplicitZeroBound is stored in apiservercel.DeclType.MaxElements when an OpenAPI
	// schema explicitly declares maxItems: 0, maxProperties: 0, or maxLength: 0.
	// DeclType.MaxElements == 0 means "omitted / unbounded" (apiservercel's zero value),
	// so ExplicitZeroBound (-1) distinguishes an explicit empty bound from a missing bound.
	ExplicitZeroBound int64 = -1

	// DefaultDeclTypeMaxItems and DefaultDeclTypeMaxProperties are fallback collection sizes
	// used when reflecting Go slices/maps into CEL DeclTypes (decltype/reflect.go) and for
	// post-render resource.* collections (cost/decltype_estimator.go).
	// They are NOT OpenAPI schema defaults.
	DefaultDeclTypeMaxItems      int64 = 2_500
	DefaultDeclTypeMaxProperties int64 = 2_500

	MaxKubernetesObjectSize  int64 = 1_572_864                                         // Kubernetes etcd max object size (1.5 MiB)
	MaxKubernetesNameLength  int64 = 253
	MaxDNSLabelLength        int64 = 63
	MaxQualifiedNameLength   int64 = MaxKubernetesNameLength + 1 + MaxDNSLabelLength   // Kubernetes qualified annotation/label key max (317)
	MaxAnnotationValueLength int64 = 256 * 1024                                        // Kubernetes TotalAnnotationSizeLimitB (256 KiB)
	// Exact maximum number of valid Kubernetes annotations fitting within TotalAnnotationSizeLimitB (256 KiB):
	// apivalidation.ValidateAnnotationsSize sums raw len(k)+len(v) <= 262,144; IsQualifiedName permits at most
	// 62 1-byte keys (62 B), 62*62=3,844 2-byte keys (7,688 B), and floor((262,144-7,750)/3)=84,798 3-byte keys -> 88,704.
	MaxAnnotationEntries int64 = 62 + 62*62 + (MaxAnnotationValueLength-62-62*62*2)/3 // 88,704
	MaxMetadataLabels          int64 = 16
	MaxMetadataPodSelectors    int64 = 9   // 7 base keys + ReleaseLine + ReleaseLineUID + ReleaseLineComponentUID - ComponentUID = 9
	MaxConfigVolumeMounts      int64 = 512 // base Workload (256 files) + ReleaseBinding override (256 files) = 512 total files
	MaxEndpointBackendRefs     int64 = 16
	MaxEndpointRules           int64 = 17 // up to 16 match rules + 1 default rule
	MaxEndpointRuleMatches     int64 = 1
	MaxEndpointMirrors         int64 = 16
	MaxEndpointMatchConditions int64 = 9 // up to 8 headers + 1 cookie
	MaxEndpointMatchHeaders    int64 = 8
	MaxEndpointMatchCookies    int64 = 1
	MaxContainerEnvFromEntries int64 = 2
	MaxEnvsByContainerEntries  int64 = 1
	MaxAppliedResources        int64 = 100
	MaxWorkflowExternalRefs    int64 = 100
)
