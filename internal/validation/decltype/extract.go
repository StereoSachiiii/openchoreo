// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package decltype

import (
	"reflect"
	"strings"

	apiservercel "k8s.io/apiserver/pkg/cel"
)

// FieldInfo holds metadata about a struct field for CEL type registration.
type FieldInfo struct {
	Name     string
	DeclType *apiservercel.DeclType
}

// ExtractFields extracts field metadata from a struct type for CEL registration.
// Embedded/inline struct fields are promoted to match encoding/json.
// Fields in skip are excluded from the result.
func ExtractFields(t reflect.Type, skip map[string]bool) []FieldInfo {
	reflected := collectStructFields(t)
	fields := make([]FieldInfo, 0, len(reflected))
	for _, rf := range reflected {
		if skip[rf.jsonName] {
			continue
		}

		fieldType := applyFieldBounds(rf.ownerType, rf.field, rf.jsonName, FromGoType(rf.field.Type))
		fieldType = fieldType.MaybeAssignTypeName(capitalizeFirst(rf.jsonName))

		fields = append(fields, FieldInfo{Name: rf.jsonName, DeclType: fieldType})
	}
	return fields
}

func capitalizeFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
