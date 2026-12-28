// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"fmt"
	"slices"
	"strings"

	"github.com/openriti-platform/openriti/internal/limits"
)

// ResolveRefs inlines all local #/$defs/* references in a JSON Schema without mutating input.
// Rejects remote refs, circular refs, excessive nesting depth, and oversized expansions.
func ResolveRefs(schema map[string]any) (map[string]any, error) {
	if schema == nil {
		return nil, nil
	}

	// Copy the input with depth protection (without charging $ref expansion budget on $ref-free schemas).
	copied, err := copyMapWithBudget(schema, 0, nil)
	if err != nil {
		return nil, err
	}

	expandedNodes := 0
	defs := extractDefs(copied)
	resolved, err := resolveNode(copied, defs, nil, 0, &expandedNodes)
	if err != nil {
		return nil, err
	}

	out := resolved.(map[string]any)
	delete(out, "$defs")
	return out, nil
}

func extractDefs(schema map[string]any) map[string]any {
	if defs, ok := schema["$defs"].(map[string]any); ok {
		return defs
	}
	return nil
}

// chargeNode increments expandedNodes (when non-nil) and fails above limits.MaxRefExpandedNodes.
func chargeNode(expandedNodes *int) error {
	if expandedNodes == nil {
		return nil
	}
	*expandedNodes++
	if *expandedNodes > limits.MaxRefExpandedNodes {
		return fmt.Errorf("$ref expansion exceeded maximum size of %d schema nodes", limits.MaxRefExpandedNodes)
	}
	return nil
}

// copyMapWithBudget deep-copies a map with depth protection, optionally charging every
// map, slice, and element (including enum/default/examples payloads) against MaxRefExpandedNodes.
func copyMapWithBudget(m map[string]any, depth int, expandedNodes *int) (map[string]any, error) {
	if depth > limits.MaxRefDepth {
		return nil, fmt.Errorf("$ref resolution exceeded maximum depth of %d", limits.MaxRefDepth)
	}
	if err := chargeNode(expandedNodes); err != nil {
		return nil, err
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		cv, err := copyValueWithBudget(v, depth+1, expandedNodes)
		if err != nil {
			return nil, err
		}
		out[k] = cv
	}
	return out, nil
}

func copyValueWithBudget(v any, depth int, expandedNodes *int) (any, error) {
	if depth > limits.MaxRefDepth {
		return nil, fmt.Errorf("$ref resolution exceeded maximum depth of %d", limits.MaxRefDepth)
	}
	switch val := v.(type) {
	case map[string]any:
		return copyMapWithBudget(val, depth, expandedNodes)
	case []any:
		if err := chargeNode(expandedNodes); err != nil {
			return nil, err
		}
		out := make([]any, len(val))
		for i, item := range val {
			ci, err := copyValueWithBudget(item, depth+1, expandedNodes)
			if err != nil {
				return nil, err
			}
			out[i] = ci
		}
		return out, nil
	default:
		if err := chargeNode(expandedNodes); err != nil {
			return nil, err
		}
		return val, nil
	}
}

func resolveNode(node any, defs map[string]any, visiting []string, depth int, expandedNodes *int) (any, error) {
	if depth > limits.MaxRefDepth {
		return nil, fmt.Errorf("$ref resolution exceeded maximum depth of %d", limits.MaxRefDepth)
	}

	obj, ok := node.(map[string]any)
	if !ok {
		if arr, ok := node.([]any); ok {
			resolved := make([]any, len(arr))
			for i, item := range arr {
				r, err := resolveNode(item, defs, visiting, depth+1, expandedNodes)
				if err != nil {
					return nil, err
				}
				resolved[i] = r
			}
			return resolved, nil
		}
		return node, nil
	}

	if ref, hasRef := obj["$ref"]; hasRef {
		refStr, ok := ref.(string)
		if !ok {
			return nil, fmt.Errorf("$ref must be a string, got %T", ref)
		}
		return resolveRef(refStr, obj, defs, visiting, depth, expandedNodes)
	}

	for _, key := range schemaKeywords() {
		val, exists := obj[key]
		if !exists {
			continue
		}
		resolved, err := resolveNode(val, defs, visiting, depth+1, expandedNodes)
		if err != nil {
			return nil, err
		}
		obj[key] = resolved
	}

	if props, ok := obj["properties"].(map[string]any); ok {
		for k, v := range props {
			resolved, err := resolveNode(v, defs, visiting, depth+1, expandedNodes)
			if err != nil {
				return nil, err
			}
			props[k] = resolved
		}
	}

	if pp, ok := obj["patternProperties"].(map[string]any); ok {
		for k, v := range pp {
			resolved, err := resolveNode(v, defs, visiting, depth+1, expandedNodes)
			if err != nil {
				return nil, err
			}
			pp[k] = resolved
		}
	}

	return obj, nil
}

func schemaKeywords() []string {
	return []string{
		"items", "additionalProperties", "not",
		"if", "then", "else",
		"allOf", "oneOf", "anyOf",
	}
}

func resolveRef(ref string, node map[string]any, defs map[string]any, visiting []string, depth int, expandedNodes *int) (any, error) {
	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		return nil, fmt.Errorf("only local $ref supported, got %q", ref)
	}

	defName, err := parseLocalRef(ref)
	if err != nil {
		return nil, err
	}

	if slices.Contains(visiting, defName) {
		cycle := append(slices.Clone(visiting), defName)
		return nil, fmt.Errorf("circular $ref: %s", strings.Join(cycle, " → "))
	}

	if defs == nil {
		return nil, fmt.Errorf("$ref %q not found: no definitions available", ref)
	}

	defSchema, exists := defs[defName]
	if !exists {
		return nil, fmt.Errorf("$ref %q not found in definitions", ref)
	}

	defMap, ok := defSchema.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("$ref %q resolved to non-object type", ref)
	}

	resolved, err := copyMapWithBudget(defMap, depth+1, expandedNodes)
	if err != nil {
		return nil, err
	}

	newVisiting := make([]string, len(visiting)+1)
	copy(newVisiting, visiting)
	newVisiting[len(visiting)] = defName

	resolvedNode, err := resolveNode(resolved, defs, newVisiting, depth+1, expandedNodes)
	if err != nil {
		return nil, err
	}
	resolved = resolvedNode.(map[string]any)

	// Resolve only sibling keys without re-walking resolved target.
	// Keep visiting (not newVisiting) so non-recursive sibling reuse of defName is allowed
	// while true cycles from any enclosing $def remain detected.
	if siblings := collectSiblings(node); len(siblings) > 0 {
		resolvedSiblings, err := resolveNode(siblings, defs, visiting, depth+1, expandedNodes)
		if err != nil {
			return nil, err
		}
		for k, v := range resolvedSiblings.(map[string]any) {
			resolved[k] = v
		}
	}

	return resolved, nil
}

func collectSiblings(node map[string]any) map[string]any {
	if len(node) <= 1 {
		return nil
	}
	siblings := make(map[string]any, len(node)-1)
	for k, v := range node {
		if k == "$ref" {
			continue
		}
		siblings[k] = v
	}
	return siblings
}

// parseLocalRef extracts the definition name from a #/$defs/<Name> path.
func parseLocalRef(ref string) (string, error) {
	if !strings.HasPrefix(ref, "#/") {
		return "", fmt.Errorf("only local $ref supported (must start with #/), got %q", ref)
	}

	parts := strings.Split(ref[2:], "/")
	if len(parts) != 2 || parts[0] != "$defs" {
		return "", fmt.Errorf("unsupported $ref path %q: expected #/$defs/Name", ref)
	}

	if parts[1] == "" {
		return "", fmt.Errorf("empty definition name in $ref %q", ref)
	}

	return parts[1], nil
}
