// Copyright 2025 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package decltype derives bounded Kubernetes CEL DeclTypes from Go structs via reflection.
package decltype

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiservercel "k8s.io/apiserver/pkg/cel"
	"sigs.k8s.io/yaml"

	crdefs "github.com/openchoreo/openchoreo/config/crd"
	"github.com/openchoreo/openchoreo/internal/limits"
)

const (
	maxListSize = limits.DefaultDeclTypeMaxItems
	maxMapSize  = limits.DefaultDeclTypeMaxProperties

	// Default string limit for platform fields (Kubernetes name limit = 253)
	defaultStringLimit = limits.MaxKubernetesNameLength
	// DNS label string limit for namespace/label fields (Kubernetes DNS label limit = 63)
	dnsLabelStringLimit = limits.MaxDNSLabelLength
)

// WorkloadCRDBounds holds collection and string bounds extracted from the embedded
// openchoreo.dev_workloads.yaml CRD schema at package init.
type WorkloadCRDBounds struct {
	ImageLength          int64
	Commands             int64
	Args                 int64
	EnvVars              int64
	FileVars             int64
	Endpoints            int64
	Visibilities         int64
	EndpointDependencies int64
	ResourceDependencies int64
}

var workloadBounds = mustExtractWorkloadCRDBounds()

func mustExtractWorkloadCRDBounds() WorkloadCRDBounds {
	data, err := crdefs.FS.ReadFile("bases/openchoreo.dev_workloads.yaml")
	if err != nil {
		panic(fmt.Sprintf("reading embedded openchoreo.dev_workloads.yaml: %v", err))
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

	return WorkloadCRDBounds{
		ImageLength:          mustBound(mustProp(container, "spec.container", "image").MaxLength, "spec.container.image", "maxLength"),
		Commands:             mustBound(mustProp(container, "spec.container", "command").MaxItems, "spec.container.command", "maxItems"),
		Args:                 mustBound(mustProp(container, "spec.container", "args").MaxItems, "spec.container.args", "maxItems"),
		EnvVars:              mustBound(mustProp(container, "spec.container", "env").MaxItems, "spec.container.env", "maxItems"),
		FileVars:             mustBound(mustProp(container, "spec.container", "files").MaxItems, "spec.container.files", "maxItems"),
		Endpoints:            mustBound(endpoints.MaxProperties, "spec.endpoints", "maxProperties"),
		Visibilities:         mustBound(vis.MaxItems, "spec.endpoints.*.visibility", "maxItems"),
		EndpointDependencies: mustBound(mustProp(deps, "spec.dependencies", "endpoints").MaxItems, "spec.dependencies.endpoints", "maxItems"),
		ResourceDependencies: mustBound(mustProp(deps, "spec.dependencies", "resources").MaxItems, "spec.dependencies.resources", "maxItems"),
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
func FromGoType(t reflect.Type) *apiservercel.DeclType {
	return typeToDecl(t, make(map[reflect.Type]*apiservercel.DeclType))
}

func typeToDecl(t reflect.Type, seen map[reflect.Type]*apiservercel.DeclType) *apiservercel.DeclType {
	if t.Kind() == reflect.Ptr {
		return typeToDecl(t.Elem(), seen)
	}
	if existing, ok := seen[t]; ok {
		return existing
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
		return apiservercel.NewListType(typeToDecl(t.Elem(), seen), maxListSize)
	case reflect.Map:
		return apiservercel.NewMapType(typeToDecl(t.Key(), seen), typeToDecl(t.Elem(), seen), maxMapSize)
	case reflect.Struct:
		return structToDecl(t, seen)
	default:
		return apiservercel.DynType
	}
}

var stringBoundsByJSONName = map[string]int64{
	"namespace":          dnsLabelStringLimit,
	"namespaceName":      dnsLabelStringLimit,
	"componentNamespace": dnsLabelStringLimit,
	"endpointNamespace":  dnsLabelStringLimit,
	"projectName":        dnsLabelStringLimit,
	"environmentName":    dnsLabelStringLimit,
}

var stringBoundsByStructAndJSONName = map[string]map[string]int64{
	"ContainerData": {"image": workloadBounds.ImageLength},
	"Container":     {"image": workloadBounds.ImageLength},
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

var sliceBoundsByJSONName = map[string]int64{
	"items":                  workloadBounds.EndpointDependencies,
	"resources":              workloadBounds.ResourceDependencies,
	"envVars":                workloadBounds.EnvVars,
	"envs":                   workloadBounds.EnvVars,
	"env":                    workloadBounds.EnvVars,
	"dependencyEnvVars":      workloadBounds.EnvVars,
	"configEnvs":             limits.MaxEnvsByContainerEntries,
	"secretEnvs":             limits.MaxEnvsByContainerEntries,
	"files":                  workloadBounds.FileVars,
	"configFileList":         workloadBounds.FileVars,
	"secretFileList":         workloadBounds.FileVars,
	"volumeMounts":           workloadBounds.FileVars,
	"volumes":                workloadBounds.FileVars,
	"dependencyVolumeMounts": workloadBounds.FileVars,
	"dependencyVolumes":      workloadBounds.FileVars,
	"configVolumeMounts":     limits.MaxConfigVolumeMounts,
	"configVolumes":          limits.MaxConfigVolumeMounts,
	"containerEnvFrom":       limits.MaxContainerEnvFromEntries,
	"servicePorts":           workloadBounds.Endpoints,
	"visibility":             workloadBounds.Visibilities,
	"backends":               limits.MaxEndpointBackendRefs,
	"backendRefs":            limits.MaxEndpointBackendRefs,
	"command":                workloadBounds.Commands,
	"args":                   workloadBounds.Args,
}

func applyFieldBounds(t reflect.Type, field reflect.StructField, jsonName string, fieldType *apiservercel.DeclType) *apiservercel.DeclType {
	k := field.Type.Kind()
	if k == reflect.String || (k == reflect.Ptr && field.Type.Elem().Kind() == reflect.String) {
		return StringTypeWithLimit(lookupStringBound(t, jsonName))
	}
	if k == reflect.Slice {
		if limit, ok := sliceBoundsByJSONName[jsonName]; ok {
			return apiservercel.NewListType(fieldType.ElemType, limit)
		}
		return fieldType
	}
	if k == reflect.Map {
		return applyMapFieldBounds(t, jsonName, fieldType)
	}
	return fieldType
}

func applyMapFieldBounds(t reflect.Type, jsonName string, fieldType *apiservercel.DeclType) *apiservercel.DeclType {
	switch jsonName {
	case "endpoints":
		return apiservercel.NewMapType(fieldType.KeyType, fieldType.ElemType, workloadBounds.Endpoints)
	case "labels":
		if t.Name() == "WorkflowMetadataContext" {
			return apiservercel.NewMapType(fieldType.KeyType, fieldType.ElemType, 0)
		}
		if strings.HasSuffix(t.Name(), "MetadataContext") {
			return apiservercel.NewMapType(fieldType.KeyType, fieldType.ElemType, limits.MaxMetadataLabels)
		}
	case "annotations":
		if strings.HasSuffix(t.Name(), "MetadataContext") || t.Name() == "DataPlaneData" {
			return apiservercel.NewMapType(fieldType.KeyType, StringTypeWithLimit(limits.MaxAnnotationValueLength), limits.MaxAnnotationEntries)
		}
	case "podSelectors":
		return apiservercel.NewMapType(fieldType.KeyType, fieldType.ElemType, limits.MaxMetadataPodSelectors)
	case "endpointResources":
		elemList := apiservercel.NewListType(fieldType.ElemType.ElemType, limits.MaxEndpointResourcesPerEp)
		return apiservercel.NewMapType(fieldType.KeyType, elemList, workloadBounds.Endpoints)
	case "externalRefs":
		return apiservercel.NewMapType(fieldType.KeyType, fieldType.ElemType, limits.MaxWorkflowExternalRefs)
	}
	return fieldType
}

func structToDecl(t reflect.Type, seen map[reflect.Type]*apiservercel.DeclType) *apiservercel.DeclType {
	placeholder := &apiservercel.DeclType{}
	seen[t] = placeholder

	fields := make(map[string]*apiservercel.DeclField)
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}
		jsonName := getJSONFieldName(field)
		if jsonName == "-" {
			continue
		}

		fieldType := typeToDecl(field.Type, seen)
		fieldType = applyFieldBounds(t, field, jsonName, fieldType)
		required := !isOmitempty(field)
		fields[jsonName] = apiservercel.NewDeclField(jsonName, fieldType, required, nil, nil)
	}

	objType := apiservercel.NewObjectType(t.Name(), fields)
	*placeholder = *objType
	return placeholder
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
	return strings.Contains(tag, "omitempty")
}
