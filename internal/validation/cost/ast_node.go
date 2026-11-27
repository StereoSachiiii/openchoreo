// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"github.com/google/cel-go/checker"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/types"
)

// pathAstNode implements checker.AstNode for path-based and typed size lookups.
type pathAstNode struct {
	pathParts []string
	nodeType  *types.Type
}

var _ checker.AstNode = pathAstNode{}

func (p pathAstNode) Path() []string                      { return p.pathParts }
func (p pathAstNode) Type() *types.Type                   { return p.nodeType }
func (p pathAstNode) Expr() celast.Expr                   { return nil }
func (p pathAstNode) ComputedSize() *checker.SizeEstimate { return nil }

func newPathAstNode(path ...string) checker.AstNode {
	return pathAstNode{pathParts: path}
}

func newTypedAstNode(t *types.Type, path ...string) checker.AstNode {
	return pathAstNode{pathParts: path, nodeType: t}
}
