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
	maxListSize = limits.DefaultSchemaMaxItems
	maxMapSize  = limits.DefaultSchemaMaxProperties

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

// ActiveWorkloadCRDBounds returns the bounds extracted from the embedded Workload CRD.
func ActiveWorkloadCRDBounds() WorkloadCRDBounds {
	return workloadBounds
}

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

	specSchema := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	b := WorkloadCRDBounds{
		ImageLength:          limits.MaxContainerImageLength,
		Commands:             limits.MaxContainerCommands,
		Args:                 limits.MaxContainerArgs,
		EnvVars:              limits.MaxWorkloadEnvVars,
		FileVars:             limits.MaxWorkloadFileVars,
		Endpoints:            limits.MaxWorkloadEndpoints,
		Visibilities:         limits.MaxEndpointVisibilities,
		EndpointDependencies: limits.MaxWorkloadDependencies,
		ResourceDependencies: limits.MaxWorkloadDependencies,
	}

	if container, ok := specSchema.Properties["container"]; ok {
		if img, ok := container.Properties["image"]; ok && img.MaxLength != nil {
			b.ImageLength = *img.MaxLength
		}
		if cmd, ok := container.Properties["command"]; ok && cmd.MaxItems != nil {
			b.Commands = *cmd.MaxItems
		}
		if args, ok := container.Properties["args"]; ok && args.MaxItems != nil {
			b.Args = *args.MaxItems
		}
		if env, ok := container.Properties["env"]; ok && env.MaxItems != nil {
			b.EnvVars = *env.MaxItems
		}
		if files, ok := container.Properties["files"]; ok && files.MaxItems != nil {
			b.FileVars = *files.MaxItems
		}
	}

	if endpoints, ok := specSchema.Properties["endpoints"]; ok {
		if endpoints.MaxProperties != nil {
			b.Endpoints = *endpoints.MaxProperties
		}
		if endpoints.AdditionalProperties != nil && endpoints.AdditionalProperties.Schema != nil {
			if vis, ok := endpoints.AdditionalProperties.Schema.Properties["visibility"]; ok && vis.MaxItems != nil {
				b.Visibilities = *vis.MaxItems
			}
		}
	}

	if deps, ok := specSchema.Properties["dependencies"]; ok {
		if eps, ok := deps.Properties["endpoints"]; ok && eps.MaxItems != nil {
			b.EndpointDependencies = *eps.MaxItems
		}
		if res, ok := deps.Properties["resources"]; ok && res.MaxItems != nil {
			b.ResourceDependencies = *res.MaxItems
		}
	}

	return b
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

// fromGoType is an internal alias for FromGoType.
func fromGoType(t reflect.Type) *apiservercel.DeclType {
	return FromGoType(t)
}

func typeToDecl(t reflect.Type, seen map[reflect.Type]*apiservercel.DeclType) *apiservercel.DeclType {
	// Handle pointers
	if t.Kind() == reflect.Ptr {
		return typeToDecl(t.Elem(), seen)
	}

	// Handle cycles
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
		elemType := typeToDecl(t.Elem(), seen)
		sliceLimit := maxListSize
		switch t.Elem().Name() {
		case "EnvVar", "EnvConfiguration", "EnvVarEntry":
			sliceLimit = workloadBounds.EnvVars
		case "FileVar", "ConfigFileListEntry", "SecretFileListEntry", "FileConfiguration", "VolumeMountEntry", "VolumeEntry":
			sliceLimit = workloadBounds.FileVars
		case "EnvsByContainerEntry":
			sliceLimit = limits.MaxEnvsByContainerEntries
		case "EndpointVisibility":
			sliceLimit = workloadBounds.Visibilities
		case "Backend", "EndpointBackendRef":
			sliceLimit = limits.MaxEndpointBackendRefs
		case "ServicePortEntry":
			sliceLimit = workloadBounds.Endpoints
		case "ConnectionItem":
			sliceLimit = workloadBounds.EndpointDependencies
		case "ResourceDependencyItem":
			sliceLimit = workloadBounds.ResourceDependencies
		}
		return apiservercel.NewListType(elemType, sliceLimit)

	case reflect.Map:
		keyType := typeToDecl(t.Key(), seen)
		elemType := typeToDecl(t.Elem(), seen)
		mapLimit := maxMapSize
		if t.Elem().Name() == "WorkloadEndpoint" || t.Elem().Name() == "EndpointData" {
			mapLimit = workloadBounds.Endpoints
		}
		return apiservercel.NewMapType(keyType, elemType, mapLimit)

	case reflect.Struct:
		return structToDecl(t, seen)

	case reflect.Interface:
		// interface{} or any → DynType
		return apiservercel.DynType

	default:
		return apiservercel.DynType
	}
}

func structToDecl(t reflect.Type, seen map[reflect.Type]*apiservercel.DeclType) *apiservercel.DeclType {
	// Create placeholder to handle cycles
	placeholder := &apiservercel.DeclType{}
	seen[t] = placeholder

	fields := make(map[string]*apiservercel.DeclField)

	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)

		// Skip unexported fields
		if !field.IsExported() {
			continue
		}

		// Get JSON tag name
		jsonName := getJSONFieldName(field)
		if jsonName == "-" {
			continue
		}

		fieldType := typeToDecl(field.Type, seen)

		// Default bounds for struct fields when no explicit cel:"..." tag is present
		if field.Type.Kind() == reflect.String || (field.Type.Kind() == reflect.Ptr && field.Type.Elem().Kind() == reflect.String) {
			switch jsonName {
			case "namespace", "componentNamespace", "projectName", "environmentName":
				fieldType = StringTypeWithLimit(dnsLabelStringLimit)
			case "image":
				fieldType = StringTypeWithLimit(workloadBounds.ImageLength)
			default:
				fieldType = StringTypeWithLimit(defaultStringLimit)
			}
		} else if field.Type.Kind() == reflect.Slice {
			switch jsonName {
			case "envs", "env", "dependencyEnvVars":
				fieldType = apiservercel.NewListType(fieldType.ElemType, workloadBounds.EnvVars)
			case "configEnvs", "secretEnvs":
				fieldType = apiservercel.NewListType(fieldType.ElemType, limits.MaxEnvsByContainerEntries)
			case "files", "configFileList", "secretFileList", "dependencyVolumeMounts", "dependencyVolumes":
				fieldType = apiservercel.NewListType(fieldType.ElemType, workloadBounds.FileVars)
			case "configVolumeMounts", "configVolumes":
				fieldType = apiservercel.NewListType(fieldType.ElemType, limits.MaxConfigVolumeMounts)
			case "containerEnvFrom":
				fieldType = apiservercel.NewListType(fieldType.ElemType, limits.MaxContainerEnvFromEntries)
			case "servicePorts":
				fieldType = apiservercel.NewListType(fieldType.ElemType, workloadBounds.Endpoints)
			case "visibility":
				fieldType = apiservercel.NewListType(fieldType.ElemType, workloadBounds.Visibilities)
			case "backends", "backendRefs":
				fieldType = apiservercel.NewListType(fieldType.ElemType, limits.MaxEndpointBackendRefs)
			case "command":
				fieldType = apiservercel.NewListType(fieldType.ElemType, workloadBounds.Commands)
			case "args":
				fieldType = apiservercel.NewListType(fieldType.ElemType, workloadBounds.Args)
			}
		} else if field.Type.Kind() == reflect.Map {
			switch jsonName {
			case "labels", "annotations":
				if strings.HasSuffix(t.Name(), "MetadataContext") {
					// Kubernetes metadata.labels and metadata.annotations have no element-count bound (0 = unbounded).
					fieldType = apiservercel.NewMapType(fieldType.KeyType, fieldType.ElemType, 0)
				}
			case "podSelectors":
				fieldType = apiservercel.NewMapType(fieldType.KeyType, fieldType.ElemType, limits.MaxMetadataPodSelectors)
			case "endpointResources":
				elemList := apiservercel.NewListType(fieldType.ElemType.ElemType, limits.MaxEndpointResourcesPerEp)
				fieldType = apiservercel.NewMapType(fieldType.KeyType, elemList, workloadBounds.Endpoints)
			}
		}

		required := !isOmitempty(field)

		fields[jsonName] = apiservercel.NewDeclField(jsonName, fieldType, required, nil, nil)
	}

	objType := apiservercel.NewObjectType(t.Name(), fields)

	// Update placeholder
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
