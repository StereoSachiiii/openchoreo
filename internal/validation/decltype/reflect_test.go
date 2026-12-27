// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package decltype

import (
	"reflect"
	"testing"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	apiservercel "k8s.io/apiserver/pkg/cel"

	"github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
)

// Test types that exercise various reflection scenarios

type SimpleStruct struct {
	Name      string `json:"name"`
	Count     int    `json:"count"`
	IsEnabled bool   `json:"isEnabled"`
}

type StructWithOptionalFields struct {
	Required string `json:"required"`
	Optional string `json:"optional,omitempty"`
}

type StructWithMapFields struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type StructWithSliceFields struct {
	Commands []string `json:"commands"`
	Args     []string `json:"args,omitempty"`
}

type NestedChild struct {
	Value string `json:"value"`
}

type StructWithNestedStruct struct {
	Child    NestedChild  `json:"child"`
	ChildPtr *NestedChild `json:"childPtr,omitempty"`
}

type StructWithMapOfStructs struct {
	Items map[string]NestedChild `json:"items"`
}

type StructWithSliceOfStructs struct {
	Children []NestedChild `json:"children"`
}

type StructWithPointerField struct {
	Name     string  `json:"name"`
	AliasPtr *string `json:"aliasPtr,omitempty"`
}

type unexportedFieldStruct struct {
	Exported   string `json:"exported"`
	unexported string //nolint:unused // intentionally unexported for testing
}

func Test_FromGoType_SimpleStruct(t *testing.T) {
	declType := FromGoType(reflect.TypeOf(SimpleStruct{}))

	require.NotNil(t, declType)
	assert.Equal(t, "SimpleStruct", declType.TypeName())

	fields := declType.Fields
	assert.Len(t, fields, 3)

	// Verify field types
	assert.Equal(t, StringTypeWithLimit(defaultStringLimit), fields["name"].Type)
	assert.Equal(t, apiservercel.IntType, fields["count"].Type)
	assert.Equal(t, apiservercel.BoolType, fields["isEnabled"].Type)

	// All fields should be required (no omitempty)
	assert.True(t, fields["name"].Required)
	assert.True(t, fields["count"].Required)
	assert.True(t, fields["isEnabled"].Required)
}

func Test_FromGoType_OptionalFields(t *testing.T) {
	declType := FromGoType(reflect.TypeOf(StructWithOptionalFields{}))

	require.NotNil(t, declType)
	fields := declType.Fields

	assert.True(t, fields["required"].Required, "field without omitempty should be required")
	assert.False(t, fields["optional"].Required, "field with omitempty should not be required")
}

func Test_FromGoType_MapFields(t *testing.T) {
	declType := FromGoType(reflect.TypeOf(StructWithMapFields{}))

	require.NotNil(t, declType)
	fields := declType.Fields

	labelsField := fields["labels"]
	assert.True(t, labelsField.Type.IsMap(), "labels should be a map")
	assert.Equal(t, apiservercel.StringType, labelsField.Type.KeyType)
	assert.Equal(t, apiservercel.StringType, labelsField.Type.ElemType)
	assert.Equal(t, maxMapSize, labelsField.Type.MaxElements)
}

func Test_FromGoType_SliceFields(t *testing.T) {
	declType := FromGoType(reflect.TypeOf(StructWithSliceFields{}))

	require.NotNil(t, declType)
	fields := declType.Fields

	commandsField := fields["commands"]
	assert.True(t, commandsField.Type.IsList(), "commands should be a list")
	assert.Equal(t, apiservercel.StringType, commandsField.Type.ElemType)
	assert.Equal(t, maxListSize, commandsField.Type.MaxElements)
}

func Test_FromGoType_NestedStruct(t *testing.T) {
	declType := FromGoType(reflect.TypeOf(StructWithNestedStruct{}))

	require.NotNil(t, declType)
	fields := declType.Fields

	// Direct nested struct
	childField := fields["child"]
	assert.True(t, childField.Type.IsObject(), "child should be an object")
	assert.Equal(t, "NestedChild", childField.Type.TypeName())
	assert.Contains(t, childField.Type.Fields, "value")

	// Pointer to struct (should unwrap to the struct type)
	childPtrField := fields["childPtr"]
	assert.True(t, childPtrField.Type.IsObject(), "childPtr should be an object")
	assert.Equal(t, "NestedChild", childPtrField.Type.TypeName())
	assert.False(t, childPtrField.Required, "pointer field with omitempty should not be required")
}

func Test_FromGoType_MapOfStructs(t *testing.T) {
	declType := FromGoType(reflect.TypeOf(StructWithMapOfStructs{}))

	require.NotNil(t, declType)
	fields := declType.Fields

	itemsField := fields["items"]
	assert.True(t, itemsField.Type.IsMap(), "items should be a map")
	assert.Equal(t, apiservercel.StringType, itemsField.Type.KeyType)

	// Value type should be NestedChild struct
	valueType := itemsField.Type.ElemType
	assert.True(t, valueType.IsObject(), "map value should be an object")
	assert.Equal(t, "NestedChild", valueType.TypeName())
	assert.Contains(t, valueType.Fields, "value")
}

func Test_FromGoType_SliceOfStructs(t *testing.T) {
	declType := FromGoType(reflect.TypeOf(StructWithSliceOfStructs{}))

	require.NotNil(t, declType)
	fields := declType.Fields

	childrenField := fields["children"]
	assert.True(t, childrenField.Type.IsList(), "children should be a list")

	// Element type should be NestedChild struct
	elemType := childrenField.Type.ElemType
	assert.True(t, elemType.IsObject(), "list element should be an object")
	assert.Equal(t, "NestedChild", elemType.TypeName())
}

func Test_FromGoType_UnexportedFields(t *testing.T) {
	declType := FromGoType(reflect.TypeOf(unexportedFieldStruct{}))

	require.NotNil(t, declType)
	fields := declType.Fields

	// Only exported field should be present
	assert.Contains(t, fields, "exported")
	assert.NotContains(t, fields, "unexported")
	assert.Len(t, fields, 1)
}

func Test_FromGoType_PrimitiveTypes(t *testing.T) {
	tests := []struct {
		name     string
		goType   reflect.Type
		expected *apiservercel.DeclType
	}{
		{"string", reflect.TypeOf(""), apiservercel.StringType},
		{"int", reflect.TypeOf(int(0)), apiservercel.IntType},
		{"int8", reflect.TypeOf(int8(0)), apiservercel.IntType},
		{"int16", reflect.TypeOf(int16(0)), apiservercel.IntType},
		{"int32", reflect.TypeOf(int32(0)), apiservercel.IntType},
		{"int64", reflect.TypeOf(int64(0)), apiservercel.IntType},
		{"uint", reflect.TypeOf(uint(0)), apiservercel.UintType},
		{"uint8", reflect.TypeOf(uint8(0)), apiservercel.UintType},
		{"uint16", reflect.TypeOf(uint16(0)), apiservercel.UintType},
		{"uint32", reflect.TypeOf(uint32(0)), apiservercel.UintType},
		{"uint64", reflect.TypeOf(uint64(0)), apiservercel.UintType},
		{"float32", reflect.TypeOf(float32(0)), apiservercel.DoubleType},
		{"float64", reflect.TypeOf(float64(0)), apiservercel.DoubleType},
		{"bool", reflect.TypeOf(true), apiservercel.BoolType},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			declType := FromGoType(tt.goType)
			assert.Equal(t, tt.expected, declType)
		})
	}
}

func Test_FromGoType_SliceTypes(t *testing.T) {
	tests := []struct {
		name         string
		goType       reflect.Type
		expectedElem *apiservercel.DeclType
	}{
		{"[]string", reflect.TypeOf([]string{}), apiservercel.StringType},
		{"[]int", reflect.TypeOf([]int{}), apiservercel.IntType},
		{"[]bool", reflect.TypeOf([]bool{}), apiservercel.BoolType},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			declType := FromGoType(tt.goType)
			assert.True(t, declType.IsList(), "should be a list")
			assert.Equal(t, tt.expectedElem, declType.ElemType)
			assert.Equal(t, maxListSize, declType.MaxElements)
		})
	}
}

func Test_FromGoType_MapTypes(t *testing.T) {
	tests := []struct {
		name         string
		goType       reflect.Type
		expectedKey  *apiservercel.DeclType
		expectedElem *apiservercel.DeclType
	}{
		{"map[string]string", reflect.TypeOf(map[string]string{}), apiservercel.StringType, apiservercel.StringType},
		{"map[string]int", reflect.TypeOf(map[string]int{}), apiservercel.StringType, apiservercel.IntType},
		{"map[string]bool", reflect.TypeOf(map[string]bool{}), apiservercel.StringType, apiservercel.BoolType},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			declType := FromGoType(tt.goType)
			assert.True(t, declType.IsMap(), "should be a map")
			assert.Equal(t, tt.expectedKey, declType.KeyType)
			assert.Equal(t, tt.expectedElem, declType.ElemType)
			assert.Equal(t, maxMapSize, declType.MaxElements)
		})
	}
}

func Test_FromGoType_PointerTypes(t *testing.T) {
	// Pointer to primitive should unwrap
	stringVal := ""
	declType := FromGoType(reflect.TypeOf(&stringVal))
	assert.Equal(t, apiservercel.StringType, declType)

	// Pointer to struct should unwrap
	structVal := SimpleStruct{}
	declType = FromGoType(reflect.TypeOf(&structVal))
	assert.True(t, declType.IsObject())
	assert.Equal(t, "SimpleStruct", declType.TypeName())
}

func Test_FromGoType_InterfaceType(t *testing.T) {
	// interface{} or any should become DynType
	var anyType any
	declType := FromGoType(reflect.TypeOf(&anyType).Elem())
	assert.Equal(t, apiservercel.DynType, declType)
}

func Test_FromGoType_TypeDefinition(t *testing.T) {
	// Type alias for map should work
	type StringMap map[string]string
	declType := FromGoType(reflect.TypeOf(StringMap{}))
	assert.True(t, declType.IsMap())
	assert.Equal(t, apiservercel.StringType, declType.KeyType)
	assert.Equal(t, apiservercel.StringType, declType.ElemType)
}

func TestGetJSONFieldName(t *testing.T) {
	type TestStruct struct {
		NoTag        string
		WithTag      string `json:"customName"`
		OmitEmpty    string `json:"name,omitempty"`
		Ignore       string `json:"-"`
		EmptyTagName string `json:",omitempty"`
	}

	typ := reflect.TypeOf(TestStruct{})

	tests := []struct {
		fieldName string
		expected  string
	}{
		{"NoTag", "NoTag"},
		{"WithTag", "customName"},
		{"OmitEmpty", "name"},
		{"Ignore", "-"},
		{"EmptyTagName", "EmptyTagName"},
	}

	for _, tt := range tests {
		t.Run(tt.fieldName, func(t *testing.T) {
			field, _ := typ.FieldByName(tt.fieldName)
			result := getJSONFieldName(field)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestIsOmitempty(t *testing.T) {
	type TestStruct struct {
		Required string `json:"required"`
		Optional string `json:"optional,omitempty"`
		MultiTag string `json:"multi,omitempty,string"`
		NoTag    string
	}

	typ := reflect.TypeOf(TestStruct{})

	tests := []struct {
		fieldName string
		expected  bool
	}{
		{"Required", false},
		{"Optional", true},
		{"MultiTag", true},
		{"NoTag", false},
	}

	for _, tt := range tests {
		t.Run(tt.fieldName, func(t *testing.T) {
			field, _ := typ.FieldByName(tt.fieldName)
			result := isOmitempty(field)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// TestPlatformBounds_CRDMarkersMatchLimits fails CI if any CRD-mirrored constant in
// internal/limits/limits.go drifts from the embedded Workload CRD schema.
func TestPlatformBounds_CRDMarkersMatchLimits(t *testing.T) {
	b := workloadBounds
	assert.Equal(t, int64(1024), b.ImageLength, "workload.container.image drift")
	assert.Equal(t, int64(128), b.Commands, "workload.container.command drift")
	assert.Equal(t, int64(512), b.Args, "workload.container.args drift")
	assert.Equal(t, int64(1024), b.EnvVars, "workload.container.env drift")
	assert.Equal(t, int64(256), b.FileVars, "workload.container.files drift")
	assert.Equal(t, int64(128), b.Endpoints, "workload.endpoints drift")
	assert.Equal(t, int64(4), b.Visibilities, "workload.endpoints.visibility drift")
	assert.Equal(t, int64(50), b.EndpointDependencies, "workload.dependencies.endpoints drift")
	assert.Equal(t, int64(50), b.ResourceDependencies, "workload.dependencies.resources drift")
}

func TestActiveWorkloadCRDBounds(t *testing.T) {
	b := workloadBounds
	assert.Positive(t, b.ImageLength)
	assert.Positive(t, b.Commands)
	assert.Positive(t, b.Args)
	assert.Positive(t, b.EnvVars)
	assert.Positive(t, b.FileVars)
	assert.Positive(t, b.Endpoints)
	assert.Positive(t, b.Visibilities)
	assert.Positive(t, b.EndpointDependencies)
	assert.Positive(t, b.ResourceDependencies)
}

func TestFromGoType_AnnotationValueBounds(t *testing.T) {
	type TestMetadataContext struct {
		Annotations map[string]string `json:"annotations,omitempty"`
	}
	type DataPlaneData struct {
		Annotations map[string]string `json:"annotations,omitempty"`
	}

	for _, typ := range []reflect.Type{reflect.TypeOf(TestMetadataContext{}), reflect.TypeOf(DataPlaneData{})} {
		t.Run(typ.Name(), func(t *testing.T) {
			dt := FromGoType(typ)
			ann := dt.Fields["annotations"].Type
			require.True(t, ann.IsMap())
			assert.Equal(t, limits.MaxAnnotationEntries, ann.MaxElements, "annotations map entry count must use Kubernetes 256 KiB entry cap")
			require.NotNil(t, ann.ElemType)
			assert.Equal(t, limits.MaxAnnotationValueLength, ann.ElemType.MaxElements)
		})
	}
}

func TestFromGoType_ImageBoundScopedToContainer(t *testing.T) {
	type ContainerData struct {
		Image string `json:"image,omitempty"`
	}
	type UnrelatedStruct struct {
		Image string `json:"image,omitempty"`
	}

	containerDT := FromGoType(reflect.TypeOf(ContainerData{}))
	assert.Equal(t, workloadBounds.ImageLength, containerDT.Fields["image"].Type.MaxElements)

	unrelatedDT := FromGoType(reflect.TypeOf(UnrelatedStruct{}))
	assert.Equal(t, defaultStringLimit, unrelatedDT.Fields["image"].Type.MaxElements)
}

func TestFromGoType_MergedAndDependencyAndEndpointBounds(t *testing.T) {
	type MockContext struct {
		Envs                   []string `json:"envs"`
		Files                  []string `json:"files"`
		DependencyEnvVars      []string `json:"dependencyEnvVars"`
		DependencyVolumeMounts []string `json:"dependencyVolumeMounts"`
		Rules                  []string `json:"rules"`
		Matches                []string `json:"matches"`
		Conditions             []string `json:"conditions"`
		PodSelectors           map[string]string `json:"podSelectors"`
	}
	dt := FromGoType(reflect.TypeOf(MockContext{}))
	assert.Equal(t, int64(2048), dt.Fields["envs"].Type.MaxElements, "envs must account for Workload + ReleaseBinding overrides")
	assert.Equal(t, int64(512), dt.Fields["files"].Type.MaxElements, "files must account for Workload + ReleaseBinding overrides")
	assert.Equal(t, int64(2700), dt.Fields["dependencyEnvVars"].Type.MaxElements, "dependencyEnvVars = 50*50 + 50*4")
	assert.Equal(t, int64(2500), dt.Fields["dependencyVolumeMounts"].Type.MaxElements, "dependencyVolumeMounts = 50*50")
	assert.Equal(t, limits.MaxEndpointRules, dt.Fields["rules"].Type.MaxElements)
	assert.Equal(t, limits.MaxEndpointRuleMatches, dt.Fields["matches"].Type.MaxElements)
	assert.Equal(t, limits.MaxEndpointMatchConditions, dt.Fields["conditions"].Type.MaxElements)
	assert.Equal(t, int64(9), dt.Fields["podSelectors"].Type.MaxElements)
}

func TestFromGoType_CyclicTypesAcyclicAndSafe(t *testing.T) {
	type TreeNode struct {
		Name     string     `json:"name"`
		Children []TreeNode `json:"children,omitempty"`
	}
	type LinkedNode struct {
		Value string      `json:"value"`
		Next  *LinkedNode `json:"next,omitempty"`
	}
	type CyclicWrapper struct {
		Root *LinkedNode `json:"root"`
	}
	type RecSlice []RecSlice
	type RecMap map[string]RecMap

	treeDT := FromGoType(reflect.TypeOf(TreeNode{}))
	et, err := treeDT.Fields["children"].Type.ExprType()
	require.NoError(t, err)
	assert.NotNil(t, et)

	linkedDT := FromGoType(reflect.TypeOf(LinkedNode{}))
	assert.NotNil(t, apiservercel.NewDeclTypeProvider(linkedDT))
	assert.NotEmpty(t, ExtractFields(reflect.TypeOf(CyclicWrapper{}), nil))

	recSliceDT := FromGoType(reflect.TypeOf(RecSlice{}))
	assert.True(t, recSliceDT.IsList())
	recMapDT := FromGoType(reflect.TypeOf(RecMap{}))
	assert.True(t, recMapDT.IsMap())
}

func TestFromGoType_EmbeddedAndAnonymousStructs(t *testing.T) {
	type unexportedEmbedded struct {
		Promoted string `json:"promoted"`
	}
	type withUnexported struct {
		unexportedEmbedded
		Extra string `json:"extra"`
	}
	type withAnonStructs struct {
		First struct {
			Alpha string `json:"alpha"`
		} `json:"first"`
		Second struct {
			Beta int `json:"beta"`
		} `json:"second"`
	}

	urlDT := FromGoType(reflect.TypeOf(v1alpha1.ResolvedEndpointURL{}))
	assert.Contains(t, urlDT.Fields, "host", "json:,inline embedded struct fields must be promoted")
	assert.Contains(t, urlDT.Fields, "scheme")

	unexpDT := FromGoType(reflect.TypeOf(withUnexported{}))
	assert.Contains(t, unexpDT.Fields, "promoted")
	assert.Contains(t, unexpDT.Fields, "extra")

	fields := ExtractFields(reflect.TypeOf(withAnonStructs{}), nil)
	dts := make([]*apiservercel.DeclType, 0, len(fields))
	opts := make([]cel.EnvOption, 0, len(fields)+2)
	for _, f := range fields {
		dts = append(dts, f.DeclType)
		opts = append(opts, cel.Variable(f.Name, f.DeclType.CelType()))
	}
	baseEnv, err := cel.NewEnv()
	require.NoError(t, err)
	prov := apiservercel.NewDeclTypeProvider(dts...)
	provOpts, err := prov.EnvOptions(baseEnv.CELTypeProvider())
	require.NoError(t, err)
	env, err := baseEnv.Extend(append(opts, provOpts...)...)
	require.NoError(t, err)
	_, iss1 := env.Compile("first.alpha")
	assert.NoError(t, iss1.Err())
	_, iss2 := env.Compile("second.beta")
	assert.NoError(t, iss2.Err())
}

func TestFromGoType_PointerCollectionsSpecialTypesAndScopedBounds(t *testing.T) {
	type TestMetadataContext struct {
		Command     *[]string          `json:"command,omitempty"`
		Annotations *map[string]string `json:"annotations,omitempty"`
		Namespace   **string           `json:"namespace,omitempty"`
		ProjectName string             `json:"projectName"`
		FixedArr    [4]string          `json:"fixedArr"`
		RawBytes    []byte             `json:"rawBytes"`
		CreatedAt   time.Time          `json:"createdAt"`
	}
	dt := FromGoType(reflect.TypeOf(TestMetadataContext{}))
	assert.Equal(t, workloadBounds.Commands, dt.Fields["command"].Type.MaxElements)
	assert.Equal(t, limits.MaxAnnotationEntries, dt.Fields["annotations"].Type.MaxElements)
	assert.Equal(t, limits.MaxQualifiedNameLength, dt.Fields["annotations"].Type.KeyType.MaxElements)
	assert.Equal(t, limits.MaxAnnotationValueLength, dt.Fields["annotations"].Type.ElemType.MaxElements)
	assert.Equal(t, limits.MaxDNSLabelLength, dt.Fields["namespace"].Type.MaxElements)
	assert.Equal(t, limits.MaxKubernetesNameLength, dt.Fields["projectName"].Type.MaxElements)
	assert.True(t, dt.Fields["fixedArr"].Type.IsList())
	assert.Equal(t, int64(4), dt.Fields["fixedArr"].Type.MaxElements)
	assert.Equal(t, "string", dt.Fields["rawBytes"].Type.TypeName())
	assert.Equal(t, "string", dt.Fields["createdAt"].Type.TypeName())

	type ConnectionItem struct {
		EnvVars []string `json:"envVars"`
	}
	type ResourceDependencyItem struct {
		EnvVars      []string `json:"envVars"`
		VolumeMounts []string `json:"volumeMounts"`
		Volumes      []string `json:"volumes"`
	}
	assert.Equal(t, int64(4), FromGoType(reflect.TypeOf(ConnectionItem{})).Fields["envVars"].Type.MaxElements)
	resDepDT := FromGoType(reflect.TypeOf(ResourceDependencyItem{}))
	assert.Equal(t, workloadBounds.DependencyEnvBindings, resDepDT.Fields["envVars"].Type.MaxElements)
	assert.Equal(t, workloadBounds.DependencyFileBindings, resDepDT.Fields["volumeMounts"].Type.MaxElements)
	assert.Equal(t, workloadBounds.DependencyFileBindings, resDepDT.Fields["volumes"].Type.MaxElements)
}

func TestMaxAnnotationEntriesMatchesK8sLimit(t *testing.T) {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	anns := make(map[string]string, 90000)
	totalBytes := 0
	limit := apivalidation.TotalAnnotationSizeLimitB
	for i := 0; i < len(chars) && totalBytes+1 <= limit; i++ {
		anns[string(chars[i])] = ""
		totalBytes++
	}
	for i := 0; i < len(chars) && totalBytes+2 <= limit; i++ {
		for j := 0; j < len(chars) && totalBytes+2 <= limit; j++ {
			anns[string([]byte{chars[i], chars[j]})] = ""
			totalBytes += 2
		}
	}
	for i := 0; i < len(chars) && totalBytes+3 <= limit; i++ {
		for j := 0; j < len(chars) && totalBytes+3 <= limit; j++ {
			for l := 0; l < len(chars) && totalBytes+3 <= limit; l++ {
				anns[string([]byte{chars[i], chars[j], chars[l]})] = ""
				totalBytes += 3
			}
		}
	}
	require.Empty(t, apivalidation.ValidateAnnotations(anns, field.NewPath("metadata", "annotations")))
	assert.LessOrEqual(t, int64(len(anns)), limits.MaxAnnotationEntries)
}
