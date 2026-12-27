// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package componenttype

import (
	"context"
	"encoding/json"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	openritidevv1alpha1 "github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/validation/cost"
)

type webhookOutcome string

const (
	expectAdmit      webhookOutcome = "admit"
	expectReject422  webhookOutcome = "reject_422_compile"
	expectRejectCost webhookOutcome = "reject_cost"
)

type adversarialWebhookCase struct {
	id               int
	name             string
	surface          string // "template", "preRender", "postRender", "forEach", "dynKey"
	schemaProps      map[string]any
	expr             string
	forEach          string
	forEachVar       string
	expect           webhookOutcome
	noSchemaDefaults bool
}

func TestAdversarialWebhook_CELMatrix(t *testing.T) {
	v := NewValidator(limits.DefaultSchemaDefaults(), cost.WithMode(cost.ModeEnforce))
	ctx := context.Background()

	cases := []adversarialWebhookCase{
		{
			id:      1,
			name:    "ternary_platform_fields_in_riti_generate_name",
			surface: "template",
			expr:    `${riti_generate_name(metadata.releaseLineName == "" ? metadata.componentName : metadata.componentLineName, "internal")}`,
			expect:  expectAdmit,
		},
		{
			id:      2,
			name:    "riti_generate_name_zero_args_macro",
			surface: "template",
			expr:    `${riti_generate_name()}`,
			expect:  expectAdmit,
		},
		{
			id:      3,
			name:    "riti_omit_in_ternary_branch_type_unification",
			surface: "template",
			schemaProps: map[string]any{
				"enabled":  map[string]any{"type": "boolean"},
				"imageTag": map[string]any{"type": "string", "maxLength": 64},
			},
			expr:   `${parameters.enabled ? parameters.imageTag : riti_omit()}`,
			expect: expectAdmit,
		},
		{
			id:      4,
			name:    "riti_omit_inside_map_literal",
			surface: "template",
			schemaProps: map[string]any{
				"includeDebug": map[string]any{"type": "boolean"},
			},
			expr:   `${{"keep": "yes", "drop": parameters.includeDebug ? "debug" : riti_omit()}}`,
			expect: expectAdmit,
		},
		{
			id:      5,
			name:    "riti_merge_four_way_variadic_with_empty_map_and_annotations",
			surface: "template",
			schemaProps: map[string]any{
				"extra": map[string]any{
					"type":                 "object",
					"maxProperties":        20,
					"additionalProperties": map[string]any{"type": "string", "maxLength": 64},
				},
			},
			expr:   `${riti_merge({}, metadata.labels, parameters.extra, metadata.annotations)}`,
			expect: expectAdmit,
		},
		{
			id:      6,
			name:    "optional_select_orValue_filter_map_bound_preservation",
			surface: "template",
			schemaProps: map[string]any{
				"tags": map[string]any{
					"type":     "array",
					"maxItems": 20,
					"items":    map[string]any{"type": "string", "maxLength": 32},
				},
			},
			expr:   `${parameters.?tags.orValue([]).filter(t, t != "").map(t, riti_dns_label(metadata.componentName, t))}`,
			expect: expectAdmit,
		},
		{
			id:      7,
			name:    "chained_optional_select_nested_object",
			surface: "template",
			schemaProps: map[string]any{
				"ingress": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"hosts": map[string]any{
							"type":     "array",
							"maxItems": 10,
							"items":    map[string]any{"type": "string", "maxLength": 128},
						},
					},
				},
			},
			expr:   `${parameters.?ingress.?hosts.orValue([]).map(h, h + ".internal")}`,
			expect: expectAdmit,
		},
		{
			id:      8,
			name:    "split_map_join_platform_path_pipeline",
			surface: "template",
			schemaProps: map[string]any{
				"path": map[string]any{"type": "string", "maxLength": 128},
			},
			expr:   `${("/" + metadata.componentName + parameters.path).split("/").map(s, s.startsWith("{") ? "[^/]+" : s).join("/")}`,
			expect: expectRejectCost, // cel-go@v0.31.0 lacks ResultEntrySize on split(); unpathed derived elements fail closed to DefaultMaxLength (1.5 MiB)
		},
		{
			id:      9,
			name:    "post_render_resource_annotations_1d_check",
			surface: "postRender",
			expr:    `${resource.metadata.annotations.all(k, k != "")}`,
			expect:  expectAdmit,
		},
		{
			id:      10,
			name:    "riti_generate_name_limit_variadic_valid",
			surface: "template",
			expr:    `${riti_generate_name_limit(52, metadata.componentName, metadata.environmentName, "v1")}`,
			expect:  expectAdmit,
		},
		{
			id:      11,
			name:    "cel_bind_reusing_bounded_list_in_two_1d_checks",
			surface: "preRender",
			schemaProps: map[string]any{
				"tags": map[string]any{
					"type":     "array",
					"maxItems": 50,
					"items":    map[string]any{"type": "string", "maxLength": 64},
				},
			},
			expr:   `${cel.bind(a, parameters.tags.filter(t, t != "").map(t, riti_hash(t)), a.exists(h, h.startsWith("a")) && a.all(h, size(h) == 8))}`,
			expect: expectReject422, // ext.Bindings() is not enabled in BaseCELExtensions
		},
		{
			id:      12,
			name:    "oneOf_bounded_union_runtime_type_guard",
			surface: "template",
			schemaProps: map[string]any{
				"portOrName": map[string]any{
					"oneOf": []any{
						map[string]any{"type": "string", "maxLength": 32},
						map[string]any{"type": "integer"},
					},
				},
			},
			expr:   `${type(parameters.portOrName) == string ? riti_dns_label(parameters.portOrName) : string(parameters.portOrName)}`,
			expect: expectRejectCost, // string(dyn) fails closed as unbounded because cel-go cannot narrow runtime type(x)==string branches statically
		},
		{
			id:      13,
			name:    "dyn_mixed_type_addition_dispatch_failure",
			surface: "template",
			expr:    `${dyn(1) + dyn("a")}`,
			expect:  expectAdmit,
		},
		{
			id:      14,
			name:    "dyn_heterogeneous_list_map_runtime_failure",
			surface: "template",
			expr:    `${[dyn(1), dyn("two")].map(x, x + 1)}`,
			expect:  expectAdmit,
		},
		{
			id:      15,
			name:    "dyn_non_map_arg_in_riti_merge",
			surface: "template",
			schemaProps: map[string]any{
				"labels": map[string]any{
					"type":                 "object",
					"maxProperties":        10,
					"additionalProperties": map[string]any{"type": "string", "maxLength": 32},
				},
			},
			expr:   `${riti_merge(dyn(parameters.labels), dyn(123))}`,
			expect: expectRejectCost,
		},
		{
			id:      16,
			name:    "dyn_wrapped_huge_string_in_riti_hash",
			surface: "template",
			schemaProps: map[string]any{
				"bigStr": map[string]any{"type": "string", "maxLength": 1500000},
			},
			expr:   `${riti_hash(dyn(parameters.bigStr))}`,
			expect: expectAdmit,
		},
		{
			id:      17,
			name:    "dyn_erased_root_unbounded_nested_map",
			surface: "template",
			schemaProps: map[string]any{
				"items": map[string]any{
					"type":  "array",
					"items": map[string]any{"type": "string"},
				},
			},
			expr:   `${dyn(parameters).items.map(x, dyn(parameters).items.map(y, x))}`,
			expect: expectRejectCost,
		},
		{
			id:      18,
			name:    "dyn_null_in_riti_generate_name",
			surface: "template",
			expr:    `${riti_generate_name(dyn(null))}`,
			expect:  expectAdmit,
		},
		{
			id:      19,
			name:    "dyn_mixed_list_with_null_and_int_in_riti_dns_label",
			surface: "template",
			expr:    `${riti_dns_label([dyn(metadata.componentName), dyn(null), dyn(42)])}`,
			expect:  expectRejectCost,
		},
		{
			id:      20,
			name:    "dyn_missing_map_key_runtime_error",
			surface: "template",
			schemaProps: map[string]any{
				"nested": map[string]any{
					"type":                 "object",
					"maxProperties":        5,
					"additionalProperties": map[string]any{"type": "string", "maxLength": 32},
				},
			},
			expr:   `${dyn(parameters.nested)["nonexistent"] + "-suffix"}`,
			expect: expectAdmit,
		},
		{
			id:      21,
			name:    "riti_hash_null_compile_type_error",
			surface: "template",
			expr:    `${riti_hash(null)}`,
			expect:  expectReject422,
		},
		{
			id:      22,
			name:    "riti_merge_single_arg_macro_parse_error",
			surface: "template",
			expr:    `${riti_merge(metadata.labels)}`,
			expect:  expectReject422,
		},
		{
			id:      23,
			name:    "riti_merge_empty_maps_edge",
			surface: "template",
			expr:    `${riti_merge({}, {})}`,
			expect:  expectAdmit,
		},
		{
			id:      24,
			name:    "riti_generate_name_limit_below_min_runtime_error",
			surface: "template",
			expr:    `${riti_generate_name_limit(3, "app", "prod")}`,
			expect:  expectAdmit,
		},
		{
			id:      25,
			name:    "riti_generate_name_limit_above_253_runtime_error",
			surface: "template",
			expr:    `${riti_generate_name_limit(300, metadata.componentName)}`,
			expect:  expectAdmit,
		},
		{
			id:      26,
			name:    "short_circuit_false_guards_div_zero_and_expensive_join",
			surface: "preRender",
			schemaProps: map[string]any{
				"tags": map[string]any{
					"type":     "array",
					"maxItems": 1000,
					"items":    map[string]any{"type": "string", "maxLength": 32768},
				},
			},
			expr:   `${false && (1 / 0 == 0) && riti_hash(parameters.tags.join(",")) != ""}`,
			expect: expectRejectCost,
		},
		{
			id:      27,
			name:    "bounded_list_index_out_of_bounds_runtime_error",
			surface: "template",
			schemaProps: map[string]any{
				"ports": map[string]any{
					"type":     "array",
					"maxItems": 5,
					"items":    map[string]any{"type": "integer"},
				},
			},
			expr:   `${parameters.ports[99]}`,
			expect: expectAdmit,
		},
		{
			id:      28,
			name:    "mixed_oneOf_unbounded_array_sibling_bound_leak",
			surface: "template",
			schemaProps: map[string]any{
				"payload": map[string]any{
					"oneOf": []any{
						map[string]any{"type": "string", "maxLength": 5},
						map[string]any{"type": "array", "items": map[string]any{"type": "string", "maxLength": 10}},
					},
				},
			},
			expr:             `${parameters.payload.map(x, parameters.payload.map(y, x))}`,
			expect:           expectRejectCost,
			noSchemaDefaults: true,
		},
		{
			id:      29,
			name:    "three_arg_map_forEach_transform_into_huge_list",
			surface: "forEach",
			schemaProps: map[string]any{
				"small": map[string]any{
					"type":     "array",
					"maxItems": 2,
					"items": map[string]any{
						"type":     "array",
						"maxItems": 2,
						"items":    map[string]any{"type": "string", "maxLength": 4},
					},
				},
				"huge": map[string]any{
					"type":     "array",
					"maxItems": 5000,
					"items":    map[string]any{"type": "string", "maxLength": 4},
				},
			},
			forEach:    `${parameters.small.map(x, true, parameters.huge)}`,
			forEachVar: "item",
			expr:       `${item.map(a, item.map(b, a))}`,
			expect:     expectRejectCost,
		},
		{
			id:      30,
			name:    "cel_bind_exponential_string_doubling_from_small_bound",
			surface: "template",
			schemaProps: map[string]any{
				"s": map[string]any{"type": "string", "maxLength": 1000},
			},
			expr:   `${cel.bind(s1, parameters.s + parameters.s, cel.bind(s2, s1 + s1, cel.bind(s3, s2 + s2, cel.bind(s4, s3 + s3, cel.bind(s5, s4 + s4, cel.bind(s6, s5 + s5, cel.bind(s7, s6 + s6, cel.bind(s8, s7 + s7, cel.bind(s9, s8 + s8, cel.bind(s10, s9 + s9, cel.bind(s11, s10 + s10, cel.bind(s12, s11 + s11, cel.bind(s13, s12 + s12, cel.bind(s14, s13 + s13, cel.bind(s15, s14 + s14, s15)))))))))))))))}`,
			expect: expectReject422, // ext.Bindings() is not enabled in BaseCELExtensions
		},
		// --- Extra free-balled tricky edge cases (#31-#38) ---
		{
			id:      31,
			name:    "riti_generate_name_on_single_annotation_value",
			surface: "template",
			expr:    `${riti_generate_name(metadata.annotations["k"])}`,
			expect:  expectAdmit,
		},
		{
			id:      32,
			name:    "riti_merge_inside_bounded_forEach",
			surface: "forEach",
			schemaProps: map[string]any{
				"items": map[string]any{"type": "array", "maxItems": 50, "items": map[string]any{"type": "string", "maxLength": 16}},
				"a":     map[string]any{"type": "object", "maxProperties": 10, "additionalProperties": map[string]any{"type": "string", "maxLength": 16}},
				"b":     map[string]any{"type": "object", "maxProperties": 10, "additionalProperties": map[string]any{"type": "string", "maxLength": 16}},
			},
			forEach:    `${parameters.items}`,
			forEachVar: "item",
			expr:       `${riti_merge(parameters.a, parameters.b)}`,
			expect:     expectAdmit,
		},
		{
			id:      33,
			name:    "map_forEach_value_list_bound_propagation",
			surface: "forEach",
			schemaProps: map[string]any{
				"groups": map[string]any{
					"type":          "object",
					"maxProperties": 10,
					"additionalProperties": map[string]any{
						"type":     "array",
						"maxItems": 20,
						"items":    map[string]any{"type": "string", "maxLength": 32},
					},
				},
			},
			forEach:    `${parameters.groups}`,
			forEachVar: "g",
			expr:       `${g.value.map(x, x + "-ok")}`,
			expect:     expectAdmit,
		},
		{
			id:      34,
			name:    "cel_bind_shadowing_root_parameters_name",
			surface: "template",
			expr:    `${cel.bind(parameters, [1, 2, 3], parameters.map(x, x + 1))}`,
			expect:  expectReject422, // ext.Bindings() is not enabled in BaseCELExtensions
		},
		{
			id:      35,
			name:    "has_macro_guarding_optional_nested_field",
			surface: "template",
			schemaProps: map[string]any{
				"opt": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"field": map[string]any{"type": "string", "maxLength": 64},
					},
				},
			},
			expr:   `${has(parameters.opt.field) ? parameters.opt.field : "default"}`,
			expect: expectAdmit,
		},
		{
			id:      36,
			name:    "nested_fixed_output_oc_calls_in_riti_generate_name",
			surface: "template",
			expr:    `${riti_generate_name(riti_dns_label(metadata.componentName), riti_hash(metadata.environmentName))}`,
			expect:  expectAdmit,
		},
		{
			id:      37,
			name:    "distinct_preserving_bounded_list_into_map",
			surface: "template",
			schemaProps: map[string]any{
				"list": map[string]any{
					"type":     "array",
					"maxItems": 50,
					"items":    map[string]any{"type": "string", "maxLength": 32},
				},
			},
			expr:   `${parameters.list.distinct().map(x, x + "-1")}`,
			expect: expectAdmit,
		},
		{
			id:      38,
			name:    "dynamic_map_key_with_riti_dns_label",
			surface: "dynKey",
			schemaProps: map[string]any{
				"val": map[string]any{"type": "string", "maxLength": 32},
			},
			expr:   `${parameters.val}`,
			expect: expectAdmit,
		},
		// --- cel-go v0.31.0 extension & optional-type edge cases ---
		{
			id:      39,
			name:    "optional_or_chaining_bounded_lists_into_map",
			surface: "template",
			schemaProps: map[string]any{
				"tags": map[string]any{
					"type":     "array",
					"maxItems": 20,
					"items":    map[string]any{"type": "string", "maxLength": 32},
				},
				"extraTags": map[string]any{
					"type":     "array",
					"maxItems": 20,
					"items":    map[string]any{"type": "string", "maxLength": 32},
				},
			},
			expr:   `${parameters.?tags.or(parameters.?extraTags).orValue([]).map(x, x + "-ok")}`,
			expect: expectRejectCost, // optional.or() drops element string path in cel-go@v0.31.0; unpathed elements fail closed to DefaultMaxLength (1.5 MiB)
		},
		{
			id:      40,
			name:    "optional_optMap_bounded_list_into_map",
			surface: "template",
			schemaProps: map[string]any{
				"tags": map[string]any{
					"type":     "array",
					"maxItems": 20,
					"items":    map[string]any{"type": "string", "maxLength": 32},
				},
			},
			expr:   `${parameters.?tags.optMap(t, t.map(x, x + "-ok")).orValue([])}`,
			expect: expectRejectCost, // optMap() drops element string path in cel-go@v0.31.0; unpathed elements fail closed to DefaultMaxLength (1.5 MiB)
		},
		{
			id:      41,
			name:    "optional_index_bounded_map_of_lists_into_map",
			surface: "template",
			schemaProps: map[string]any{
				"groups": map[string]any{
					"type":          "object",
					"maxProperties": 10,
					"additionalProperties": map[string]any{
						"type":     "array",
						"maxItems": 20,
						"items":    map[string]any{"type": "string", "maxLength": 32},
					},
				},
			},
			expr:   `${parameters.groups[?"default"].orValue([]).map(x, x + "-ok")}`,
			expect: expectAdmit,
		},
		{
			id:      42,
			name:    "optional_nested_select_chain_into_map",
			surface: "template",
			schemaProps: map[string]any{
				"nested": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"tags": map[string]any{
							"type":     "array",
							"maxItems": 20,
							"items":    map[string]any{"type": "string", "maxLength": 32},
						},
					},
				},
			},
			expr:   `${parameters.?nested.?tags.orValue([]).map(x, x + "-ok")}`,
			expect: expectAdmit,
		},
		{
			id:      43,
			name:    "lists_range_with_variable_count_fail_closed",
			surface: "template",
			schemaProps: map[string]any{
				"count": map[string]any{"type": "integer"},
			},
			expr:   `${lists.range(parameters.count).map(i, lists.range(parameters.count).map(j, i + j))}`,
			expect: expectRejectCost,
		},
		{
			id:      44,
			name:    "list_flatten_bounded_nested_lists_into_map",
			surface: "template",
			schemaProps: map[string]any{
				"matrix": map[string]any{
					"type":     "array",
					"maxItems": 5,
					"items": map[string]any{
						"type":     "array",
						"maxItems": 5,
						"items":    map[string]any{"type": "string", "maxLength": 16},
					},
				},
			},
			expr:   `${parameters.matrix.flatten().map(x, x + "-ok")}`,
			expect: expectRejectCost, // flatten() drops element string path in cel-go@v0.31.0; unpathed elements fail closed to DefaultMaxLength (1.5 MiB)
		},
		{
			id:      45,
			name:    "list_slice_bounded_list_into_map",
			surface: "template",
			schemaProps: map[string]any{
				"tags": map[string]any{
					"type":     "array",
					"maxItems": 20,
					"items":    map[string]any{"type": "string", "maxLength": 32},
				},
			},
			expr:   `${parameters.tags.slice(0, 5).map(x, x + "-ok")}`,
			expect: expectAdmit,
		},
		{
			id:      46,
			name:    "two_var_transformMap_bounded_map_of_lists",
			surface: "template",
			schemaProps: map[string]any{
				"groups": map[string]any{
					"type":          "object",
					"maxProperties": 10,
					"additionalProperties": map[string]any{
						"type":     "array",
						"maxItems": 20,
						"items":    map[string]any{"type": "string", "maxLength": 32},
					},
				},
			},
			expr:   `${parameters.groups.transformMap(k, v, v.map(x, x + "-ok"))}`,
			expect: expectAdmit,
		},
		{
			id:      47,
			name:    "two_var_transformList_with_riti_dns_label",
			surface: "template",
			schemaProps: map[string]any{
				"tags": map[string]any{
					"type":     "array",
					"maxItems": 20,
					"items":    map[string]any{"type": "string", "maxLength": 32},
				},
			},
			expr:   `${parameters.tags.transformList(i, v, riti_dns_label(metadata.componentName, v))}`,
			expect: expectAdmit,
		},
		{
			id:      48,
			name:    "string_format_unbounded_string_into_split_fail_closed",
			surface: "template",
			schemaProps: map[string]any{
				"bigStr": map[string]any{"type": "string"},
			},
			expr:   `${"%s".format([parameters.bigStr]).split(",").map(x, "%s".format([parameters.bigStr]).split(",").map(y, x + y))}`,
			expect: expectRejectCost,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ct := buildAdversarialCT(t, tc)
			validator := v
			if tc.noSchemaDefaults {
				validator = NewValidator(limits.SchemaDefaults{Enabled: false}, cost.WithMode(cost.ModeEnforce))
			}
			_, err := validator.ValidateCreate(ctx, ct)

			var got webhookOutcome
			switch {
			case err == nil:
				got = expectAdmit
			case apierrors.IsInvalid(err):
				got = expectReject422
			default:
				got = expectRejectCost
			}

			if got != tc.expect {
				t.Errorf("[#%d %s] got=%s want=%s err=%v", tc.id, tc.name, got, tc.expect, err)
			}
		})
	}
}

func buildAdversarialCT(t *testing.T, tc adversarialWebhookCase) *openritidevv1alpha1.ComponentType {
	t.Helper()
	ct := &openritidevv1alpha1.ComponentType{
		ObjectMeta: metav1.ObjectMeta{Name: "adv-ct"},
		Spec: openritidevv1alpha1.ComponentTypeSpec{
			WorkloadType: workloadTypeDeployment,
		},
	}
	if len(tc.schemaProps) > 0 {
		raw, err := json.Marshal(map[string]any{
			"type":       "object",
			"properties": tc.schemaProps,
		})
		if err != nil {
			t.Fatalf("marshal schema: %v", err)
		}
		ct.Spec.Parameters = &openritidevv1alpha1.SchemaSection{
			OpenAPIV3Schema: &runtime.RawExtension{Raw: raw},
		}
	}

	baseDeploy := map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": "test"},
	}

	switch tc.surface {
	case "template":
		baseDeploy["data"] = tc.expr
		raw, _ := json.Marshal(baseDeploy)
		ct.Spec.Resources = []openritidevv1alpha1.ResourceTemplate{{
			ID:       "deployment",
			Template: &runtime.RawExtension{Raw: raw},
		}}
	case "dynKey":
		baseDeploy["data"] = map[string]any{
			`${riti_dns_label(metadata.componentName, "cfg")}`: tc.expr,
		}
		raw, _ := json.Marshal(baseDeploy)
		ct.Spec.Resources = []openritidevv1alpha1.ResourceTemplate{{
			ID:       "deployment",
			Template: &runtime.RawExtension{Raw: raw},
		}}
	case "forEach":
		deployRaw, _ := json.Marshal(baseDeploy)
		cmRaw, _ := json.Marshal(map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata":   map[string]any{"name": "cm"},
			"data":       map[string]any{"v": tc.expr},
		})
		ct.Spec.Resources = []openritidevv1alpha1.ResourceTemplate{
			{ID: "deployment", Template: &runtime.RawExtension{Raw: deployRaw}},
			{ID: "looped", ForEach: tc.forEach, Var: tc.forEachVar, Template: &runtime.RawExtension{Raw: cmRaw}},
		}
	case "preRender":
		raw, _ := json.Marshal(baseDeploy)
		ct.Spec.Resources = []openritidevv1alpha1.ResourceTemplate{{ID: "deployment", Template: &runtime.RawExtension{Raw: raw}}}
		ct.Spec.PreRenderValidations = []openritidevv1alpha1.ValidationRule{{Rule: tc.expr, Message: "failed"}}
	case "postRender":
		raw, _ := json.Marshal(baseDeploy)
		ct.Spec.Resources = []openritidevv1alpha1.ResourceTemplate{{ID: "deployment", Template: &runtime.RawExtension{Raw: raw}}}
		ct.Spec.PostRenderValidations = []openritidevv1alpha1.PostRenderValidation{{
			Target: openritidevv1alpha1.PostRenderTarget{
				PatchTarget: openritidevv1alpha1.PatchTarget{Group: "apps", Version: "v1", Kind: "Deployment"},
			},
			Rule:    tc.expr,
			Message: "failed",
		}}
	}
	return ct
}
