// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"encoding/json"
	"testing"

	"github.com/openriti-platform/openriti/internal/limits"
)

// FuzzSchemaRefsAndDefaultBounds fuzzes ResolveRefs and InjectDefaultBounds with arbitrary
// OpenAPI JSON schemas (nested oneOf/anyOf/allOf, $ref cycles, hybrid objects, minItems > 500)
// and asserts no panics or infinite loops.
func FuzzSchemaRefsAndDefaultBounds(f *testing.F) {
	f.Add(`{"type":"object","$defs":{"A":{"$ref":"#/$defs/B"},"B":{"$ref":"#/$defs/A"}},"properties":{"x":{"$ref":"#/$defs/A"}}}`)
	f.Add(`{"type":"object","properties":{"a":{"type":"array","minItems":600,"items":{"type":"string"}},"u":{"oneOf":[{"type":"string"},{"type":"array"}]}}}`)
	f.Add(`{"type":"object","properties":{"h":{"type":"object","properties":{"a":{"type":"string"}},"additionalProperties":true}}}`)
	f.Fuzz(func(t *testing.T, raw string) {
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil || m == nil {
			return
		}
		resolved, err := ResolveRefs(m)
		if err == nil && resolved != nil {
			_ = InjectDefaultBounds(resolved, limits.DefaultSchemaDefaults())
		}
	})
}
