// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package decltype derives bounded Kubernetes CEL DeclTypes from Go structs via reflection.
package decltype

import (
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiservercel "k8s.io/apiserver/pkg/cel"
	"sigs.k8s.io/yaml"

	crdefs "github.com/openriti-platform/openriti/config/crd"
	"github.com/openriti-platform/openriti/internal/limits"
)

const (
	maxListSize = limits.DefaultDeclTypeMaxItems
	maxMapSize  = limits.DefaultDeclTypeMaxProperties

	// Default string limit for platform fields (Kubernetes name limit = 253)
	defaultStringLimit = limits.MaxKubernetesNameLength
	// DNS label string limit for namespace/label fields (Kubernetes DNS label limit = 63)
	dnsLabelStringLimit = limits.MaxDNSLabelLength
)

var timeType = reflect.TypeFor[time.Time]()

// WorkloadCRDBounds holds collection and string bounds extracted from the embedded
// openriti.dev_workloads.yaml CRD schema at package init.
type WorkloadCRDBounds struct {
	ImageLength            int64
	Commands               int64
	Args                   int64
	EnvVars                int64
	FileVars               int64
	Endpoints              int64
	Visibilities           int64
	EndpointDependencies   int64
	ResourceDependencies   int64
	DependencyEnvBindings  int64
	DependencyFileBindings int64
}

var workloadBounds = mustExtractWorkloadCRDBounds()

func mustExtractWorkloadCRDBounds() WorkloadCRDBounds {
	data, err := crdefs.FS.ReadFile("bases/openriti.dev_workloads.yaml")
	if err != nil {
		panic(fmt.Sprintf("reading embedded openriti.dev_workloads.yaml: %v", err))
	}

	var crd extv1.CustomResourceDefinition
	if err := yaml.Unmarshal(data, &crd); err != nil {
		panic(fmt.Sprintf("unmarshaling embedded Workload CRD: %v", err))
	}

	if len(crd.Spec.Versions) == 0 || crd.Spec.Versions[0].Schema == nil || crd.Spec.Versions[0].Schema.OpenAPIV3Schema == nil {
		panic("embedded Workload CRD has no openAPIV3Schema")
	}

	specSchema := mustProp(*crd.Spec.Versions[0].Schema.OpenAPIV3Schema, "openAPIV3Schema", "spec")
	container := mustProp(specSchema, "spec", "container")
	endpoints := mustProp(specSchema, "spec", "endpoints")
	if endpoints.AdditionalProperties == nil || endpoints.AdditionalProperties.Schema == nil {
		panic("embedded Workload CRD missing additionalProperties.schema on spec.endpoints")
	}
	vis := mustProp(*endpoints.AdditionalProperties.Schema, "spec.endpoints.*", "visibility")
	deps := mustProp(specSchema, "spec", "dependencies")
	depResources := mustProp(deps, "spec.dependencies", "resources")
	if depResources.Items == nil || depResources.Items.Schema == nil {
		panic("embedded Workload CRD missing items.schema on spec.dependencies.resources")
	}

	return WorkloadCRDBounds{
		ImageLength:            mustBound(mustProp(container, "spec.container", "image").MaxLength, "spec.container.image", "maxLength"),
		Commands:               mustBound(mustProp(container, "spec.container", "command").MaxItems, "spec.container.command", "maxItems"),
		Args:                   mustBound(mustProp(container, "spec.container", "args").MaxItems, "spec.container.args", "maxItems"),
		EnvVars:                mustBound(mustProp(container, "spec.container", "env").MaxItems, "spec.container.env", "maxItems"),
		FileVars:               mustBound(mustProp(container, "spec.container", "files").MaxItems, "spec.container.files", "maxItems"),
		Endpoints:              mustBound(endpoints.MaxProperties, "spec.endpoints", "maxProperties"),
		Visibilities:           mustBound(vis.MaxItems, "spec.endpoints.*.visibility", "maxItems"),
		EndpointDependencies:   mustBound(mustProp(deps, "spec.dependencies", "endpoints").MaxItems, "spec.dependencies.endpoints", "maxItems"),
		ResourceDependencies:   mustBound(depResources.MaxItems, "spec.dependencies.resources", "maxItems"),
		DependencyEnvBindings:  mustBound(mustProp(*depResources.Items.Schema, "spec.dependencies.resources[]", "envBindings").MaxProperties, "spec.dependencies.resources[].envBindings", "maxProperties"),
		DependencyFileBindings: mustBound(mustProp(*depResources.Items.Schema, "spec.dependencies.resources[]", "fileBindings").MaxProperties, "spec.dependencies.resources[].fileBindings", "maxProperties"),
	}
}

func mustProp(s extv1.JSONSchemaProps, parentPath, key string) extv1.JSONSchemaProps {
	p, ok := s.Properties[key]
	if !ok {
		panic(fmt.Sprintf("embedded Workload CRD missing property %s.%s", parentPath, key))
	}
	return p
}

func mustBound(val *int64, path, kind string) int64 {
	if val == nil {
		panic(fmt.Sprintf("embedded Workload CRD missing %s on %s", kind, path))
	}
	return *val
}

// StringTypeWithLimit returns a string DeclType with the given max element bound.
func StringTypeWithLimit(maxChars int64) *apiservercel.DeclType {
	t := apiservercel.NewSimpleTypeWithMinSize("string", cel.StringType, types.String(""), apiservercel.MinStringSize)
	t.MaxElements = maxChars
	return t
}

// FromGoType converts a Go type to a CEL DeclType using reflection.
// This is used for fixed-structure types like MetadataContext, WorkloadData, etc.
// Cyclic struct/slice/map references break cleanly to DynType so the resulting
// DeclType tree is always acyclic and safe for MaybeAssignTypeName / DeclTypeProvider.
func FromGoType(t reflect.Type) *apiservercel.DeclType {
	return typeToDecl(t, make(map[reflect.Type]bool))
}

func unwrapPtrType(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	return t
}

func typeToDecl(t reflect.Type, inProgress map[reflect.Type]bool) *apiservercel.DeclType {
	t = unwrapPtrType(t)
	if t == nil {
		return apiservercel.DynType
	}
	if t == timeType {
		// encoding/json marshals time.Time as an RFC3339 string.
		return apiservercel.StringType
	}
	if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
		// encoding/json marshals []byte as a base64-encoded string.
		return apiservercel.StringType
	}

	switch t.Kind() {
	case reflect.String:
		return apiservercel.StringType
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return apiservercel.IntType
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return apiservercel.UintType
	case reflect.Float32, reflect.Float64:
		return apiservercel.DoubleType
	case reflect.Bool:
		return apiservercel.BoolType
	case reflect.Slice:
		if inProgress[t] {
			return apiservercel.DynType
		}
		inProgress[t] = true
		defer delete(inProgress, t)
		return apiservercel.NewListType(typeToDecl(t.Elem(), inProgress), maxListSize)
	case reflect.Array:
		if inProgress[t] {
			return apiservercel.DynType
		}
		inProgress[t] = true
		defer delete(inProgress, t)
		return apiservercel.NewListType(typeToDecl(t.Elem(), inProgress), int64(t.Len()))
	case reflect.Map:
		if inProgress[t] {
			return apiservercel.DynType
		}
		inProgress[t] = true
		defer delete(inProgress, t)
		return apiservercel.NewMapType(typeToDecl(t.Key(), inProgress), typeToDecl(t.Elem(), inProgress), maxMapSize)
	case reflect.Struct:
		if inProgress[t] {
			return apiservercel.DynType
		}
		inProgress[t] = true
		defer delete(inProgress, t)
		return structToDecl(t, inProgress)
	default:
		return apiservercel.DynType
	}
}

var stringBoundsByJSONName = map[string]int64{
	"namespace":          dnsLabelStringLimit,
	"namespaceName":      dnsLabelStringLimit,
	"componentNamespace": dnsLabelStringLimit,
	"endpointNamespace":  dnsLabelStringLimit,
}

var stringBoundsByStructAndJSONName = map[string]map[string]int64{
	"ContainerData":       {"image": workloadBounds.ImageLength},
	"Container":           {"image": workloadBounds.ImageLength},
	"HeaderMatch":         {"name": 256, "value": 4096},
	"PathMatch":           {"value": 1024, "regex": 4096},
	"CookieMatch":         {"name": 256, "value": 4096},
	"FileConfiguration":   {"value": limits.MaxKubernetesObjectSize},
	"ConfigFileListEntry": {"value": limits.MaxKubernetesObjectSize},
	"EnvConfiguration":    {"value": limits.MaxKubernetesObjectSize},
	"EnvVarEntry":         {"value": limits.MaxKubernetesObjectSize},
	"EndpointData":        {"basePath": limits.MaxKubernetesObjectSize},
	"Backend":             {"basePath": limits.MaxKubernetesObjectSize, "serviceURL": limits.MaxKubernetesObjectSize},
}

func lookupStringBound(t reflect.Type, jsonName string) int64 {
	if fields, ok := stringBoundsByStructAndJSONName[t.Name()]; ok {
		if limit, ok := fields[jsonName]; ok {
			return limit
		}
	}
	if limit, ok := stringBoundsByJSONName[jsonName]; ok {
		return limit
	}
	return defaultStringLimit
}

// Merged container env/file ceilings: base Workload + ReleaseBinding.spec.workloadOverrides
// (each capped at workloadBounds.EnvVars / workloadBounds.FileVars in their respective CRDs).
var (
	mergedContainerEnvMax  = workloadBounds.EnvVars * 2
	mergedContainerFileMax = workloadBounds.FileVars * 2
	// Dependencies flatten up to ResourceDependencies*DependencyEnvBindings + EndpointDependencies*4 env vars
	// and ResourceDependencies*DependencyFileBindings volume mounts/volumes.
	dependencyEnvVarsMax = workloadBounds.ResourceDependencies*workloadBounds.DependencyEnvBindings + workloadBounds.EndpointDependencies*4
	dependencyFilesMax   = workloadBounds.ResourceDependencies * workloadBounds.DependencyFileBindings
)

// sliceBoundsByStructAndJSONName scopes per-item collection bounds that differ from
// flattened context-level slices sharing the same JSON field name.
var sliceBoundsByStructAndJSONName = map[string]map[string]int64{
	"ConnectionItem": {
		"envVars": 4, // ConnectionEnvBindings has at most 4 fields (host, port, basePath, address)
	},
	"ResourceDependencyItem": {
		"envVars":      workloadBounds.DependencyEnvBindings,
		"volumeMounts": workloadBounds.DependencyFileBindings,
		"volumes":      workloadBounds.DependencyFileBindings,
	},
}

var sliceBoundsByJSONName = map[string]int64{
	"items":                  workloadBounds.EndpointDependencies,
	"resources":              workloadBounds.ResourceDependencies,
	"envVars":                dependencyEnvVarsMax,
	"envs":                   mergedContainerEnvMax,
	"env":                    mergedContainerEnvMax,
	"dependencyEnvVars":      dependencyEnvVarsMax,
	"configEnvs":             limits.MaxEnvsByContainerEntries,
	"secretEnvs":             limits.MaxEnvsByContainerEntries,
	"files":                  mergedContainerFileMax,
	"configFileList":         mergedContainerFileMax,
	"secretFileList":         mergedContainerFileMax,
	"volumeMounts":           dependencyFilesMax,
	"volumes":                dependencyFilesMax,
	"dependencyVolumeMounts": dependencyFilesMax,
	"dependencyVolumes":      dependencyFilesMax,
	"configVolumeMounts":     limits.MaxConfigVolumeMounts,
	"configVolumes":          limits.MaxConfigVolumeMounts,
	"containerEnvFrom":       limits.MaxContainerEnvFromEntries,
	"servicePorts":           workloadBounds.Endpoints,
	"visibility":             workloadBounds.Visibilities,
	"backends":               limits.MaxEndpointBackendRefs,
	"backendRefs":            limits.MaxEndpointBackendRefs,
	"rules":                  limits.MaxEndpointRules,
	"matches":                limits.MaxEndpointRuleMatches,
	"mirrors":                limits.MaxEndpointMirrors,
	"conditions":             limits.MaxEndpointMatchConditions,
	"headers":                limits.MaxEndpointMatchHeaders,
	"cookies":                limits.MaxEndpointMatchCookies,
	"command":                workloadBounds.Commands,
	"args":                   workloadBounds.Args,
}

func lookupSliceBound(t reflect.Type, jsonName string) (int64, bool) {
	if fields, ok := sliceBoundsByStructAndJSONName[t.Name()]; ok {
		if limit, ok := fields[jsonName]; ok {
			return limit, true
		}
	}
	limit, ok := sliceBoundsByJSONName[jsonName]
	return limit, ok
}

func applyFieldBounds(t reflect.Type, field reflect.StructField, jsonName string, fieldType *apiservercel.DeclType) *apiservercel.DeclType {
	ft := unwrapPtrType(field.Type)
	if ft == nil {
		return fieldType
	}
	switch ft.Kind() {
	case reflect.String:
		return StringTypeWithLimit(lookupStringBound(t, jsonName))
	case reflect.Slice:
		if ft.Elem().Kind() == reflect.Uint8 {
			return fieldType
		}
		if limit, ok := lookupSliceBound(t, jsonName); ok && fieldType.ElemType != nil {
			return apiservercel.NewListType(fieldType.ElemType, limit)
		}
		return fieldType
	case reflect.Map:
		return applyMapFieldBounds(t, jsonName, fieldType)
	default:
		return fieldType
	}
}

func applyMapFieldBounds(t reflect.Type, jsonName string, fieldType *apiservercel.DeclType) *apiservercel.DeclType {
	switch jsonName {
	case "endpoints":
		return apiservercel.NewMapType(StringTypeWithLimit(defaultStringLimit), fieldType.ElemType, workloadBounds.Endpoints)
	case "labels":
		keyType := StringTypeWithLimit(limits.MaxQualifiedNameLength)
		valType := StringTypeWithLimit(limits.MaxDNSLabelLength)
		if t.Name() == "WorkflowMetadataContext" {
			return apiservercel.NewMapType(keyType, valType, 0)
		}
		if strings.HasSuffix(t.Name(), "MetadataContext") {
			return apiservercel.NewMapType(keyType, valType, limits.MaxMetadataLabels)
		}
	case "annotations":
		if strings.HasSuffix(t.Name(), "MetadataContext") || t.Name() == "DataPlaneData" {
			return apiservercel.NewMapType(
				StringTypeWithLimit(limits.MaxQualifiedNameLength),
				StringTypeWithLimit(limits.MaxAnnotationValueLength),
				limits.MaxAnnotationEntries,
			)
		}
	case "podSelectors":
		return apiservercel.NewMapType(
			StringTypeWithLimit(limits.MaxQualifiedNameLength),
			StringTypeWithLimit(limits.MaxDNSLabelLength),
			limits.MaxMetadataPodSelectors,
		)
	case "endpointResources":
		if fieldType.ElemType != nil && fieldType.ElemType.IsList() {
			elemList := apiservercel.NewListType(fieldType.ElemType.ElemType, limits.MaxEndpointResourcesPerEp)
			return apiservercel.NewMapType(StringTypeWithLimit(defaultStringLimit), elemList, workloadBounds.Endpoints)
		}
	case "externalRefs":
		// WorkflowSpec.ExternalRefs has no CRD maxItems cap; leave unbounded (0) unless the
		// domain estimator overrides it with the exact declared len(spec.ExternalRefs).
		return apiservercel.NewMapType(fieldType.KeyType, fieldType.ElemType, 0)
	}
	return fieldType
}

type reflectedField struct {
	ownerType reflect.Type
	field     reflect.StructField
	jsonName  string
}

// collectStructFields returns the JSON-visible fields of struct t, promoting fields
// from anonymous embedded structs and json:",inline" structs in breadth-first order
// (matching encoding/json and sigs.k8s.io/yaml, including exported fields of unexported
// embedded structs).
func collectStructFields(t reflect.Type) []reflectedField {
	t = unwrapPtrType(t)
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}

	var result []reflectedField
	seenNames := make(map[string]bool)
	visitedStructs := map[reflect.Type]bool{t: true}
	currentLevel := []reflect.Type{t}

	for len(currentLevel) > 0 {
		var nextLevel []reflect.Type
		for _, cur := range currentLevel {
			for i := 0; i < cur.NumField(); i++ {
				f := cur.Field(i)
				tag := f.Tag.Get("json")
				if tag == "-" {
					continue
				}
				tagName, opts, _ := strings.Cut(tag, ",")
				inline := hasJSONOption(opts, "inline")

				ft := unwrapPtrType(f.Type)
				isEmbedded := (f.Anonymous && tagName == "") || inline
				if isEmbedded && ft != nil && ft.Kind() == reflect.Struct && ft != timeType {
					if !visitedStructs[ft] {
						visitedStructs[ft] = true
						nextLevel = append(nextLevel, ft)
					}
					continue
				}

				if !f.IsExported() {
					continue
				}
				jsonName := getJSONFieldName(f)
				if jsonName == "" || jsonName == "-" || seenNames[jsonName] {
					continue
				}
				seenNames[jsonName] = true
				result = append(result, reflectedField{
					ownerType: cur,
					field:     f,
					jsonName:  jsonName,
				})
			}
		}
		currentLevel = nextLevel
	}

	return result
}

func structToDecl(t reflect.Type, inProgress map[reflect.Type]bool) *apiservercel.DeclType {
	reflected := collectStructFields(t)
	fields := make(map[string]*apiservercel.DeclField, len(reflected))
	for _, rf := range reflected {
		fieldType := typeToDecl(rf.field.Type, inProgress)
		fieldType = applyFieldBounds(rf.ownerType, rf.field, rf.jsonName, fieldType)
		required := !isOmitempty(rf.field)
		fields[rf.jsonName] = apiservercel.NewDeclField(rf.jsonName, fieldType, required, nil, nil)
	}

	// Anonymous inline structs have t.Name() == ""; use "object" so MaybeAssignTypeName
	// assigns them unique qualified names (e.g. "Parent.first", "Parent.second").
	typeName := t.Name()
	if typeName == "" {
		typeName = "object"
	}
	objType := apiservercel.NewObjectType(typeName, fields)
	if typeName != "object" {
		objType = objType.MaybeAssignTypeName(typeName)
	}
	return objType
}

func getJSONFieldName(field reflect.StructField) string {
	tag := field.Tag.Get("json")
	if tag == "" {
		return field.Name
	}
	name, _, _ := strings.Cut(tag, ",")
	if name == "" {
		return field.Name
	}
	return name
}

func isOmitempty(field reflect.StructField) bool {
	tag := field.Tag.Get("json")
	_, opts, found := strings.Cut(tag, ",")
	if !found {
		return false
	}
	return hasJSONOption(opts, "omitempty") || hasJSONOption(opts, "omitzero")
}

func hasJSONOption(opts, target string) bool {
	if opts == "" {
		return false
	}
	for opt := range strings.SplitSeq(opts, ",") {
		if opt == target {
			return true
		}
	}
	return false
}
