// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package cost

import (
	"fmt"
	"math"
	"testing"
	"unicode/utf8"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/interpreter"
	apiservercel "k8s.io/apiserver/pkg/cel"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openchoreo/openchoreo/internal/limits"
	"github.com/openchoreo/openchoreo/internal/template"
)

func buildFuzzViolations(data []byte) []Violation {
	if len(data) == 0 {
		return nil
	}
	n := int(data[0]%8) + 1
	vs := make([]Violation, 0, n)
	kinds := []ViolationKind{
		ViolationKindExprOverBudget,
		ViolationKindExprOverBudget,
		ViolationKindExprOverBudget,
		ViolationKindTotalBudget,
		ViolationKindRenderCap,
		ViolationKindPatchCap,
	}
	for i := range n {
		b := data[(i*3+1)%len(data)]
		kind := kinds[int(b)%len(kinds)]
		var key string
		switch kind {
		case ViolationKindTotalBudget:
			key = "template:budget"
		case ViolationKindRenderCap:
			key = "template:renderCap"
		case ViolationKindPatchCap:
			key = "template:patchCap"
		default:
			key = fmt.Sprintf("expr:res%d:field%d", b%4, (b>>2)%4)
		}
		b2 := data[(i*3+2)%len(data)]
		var actual uint64
		switch b2 % 5 {
		case 0:
			actual = math.MaxUint64
		case 1:
			actual = 2_000_001
		default:
			actual = 2_000_000 + uint64(b2)*1000
		}
		expr := ""
		if kind == ViolationKindExprOverBudget {
			expr = fmt.Sprintf("expr_%d", data[(i*3+3)%len(data)]%5)
		}
		vs = append(vs, Violation{
			Key:        key,
			Kind:       kind,
			Expression: expr,
			Actual:     actual,
			Limit:      2_000_000,
		})
	}
	return vs
}

func makeEstimateFromViolations(vs []Violation) TemplateEstimate {
	var total, bounded, unbounded uint64
	for _, v := range vs {
		if v.Kind == ViolationKindExprOverBudget {
			if v.Actual == math.MaxUint64 {
				unbounded++
				total = math.MaxUint64
			} else {
				bounded = satAdd(bounded, v.Actual)
				total = satAdd(total, v.Actual)
			}
		}
	}
	return TemplateEstimate{
		TotalCost:        total,
		BoundedTotalCost: bounded,
		UnboundedCount:   unbounded,
		Verdict:          VerdictOverBudget,
		Violations:       vs,
	}
}

// FuzzRegressions_Invariants checks reflexivity, monotonicity, and list-shift stability
// across all 4 passes of matchViolations and TemplateEstimate.Regressions.
func FuzzRegressions_Invariants(f *testing.F) {
	f.Add([]byte{3, 0, 0, 1, 1, 2, 2, 3, 4, 5})
	f.Add([]byte{5, 0, 0, 0, 0, 0, 1, 3, 0, 2})
	f.Fuzz(func(t *testing.T, data []byte) {
		vs := buildFuzzViolations(data)
		if len(vs) == 0 {
			return
		}
		est := makeEstimateFromViolations(vs)

		// 1. Reflexivity: est.Regressions(est) must always be empty.
		if regs := est.Regressions(est); len(regs) != 0 {
			t.Fatalf("reflexivity violated: got %d regressions for identical estimate: %+v", len(regs), regs)
		}

		// 2. Monotonicity (lowering Actual, including MaxUint64 -> finite, never regresses).
		lowered := make([]Violation, len(vs))
		copy(lowered, vs)
		for i := range lowered {
			if lowered[i].Actual == math.MaxUint64 {
				lowered[i].Actual = 2_000_001
			} else if lowered[i].Actual > 1 {
				lowered[i].Actual--
			}
		}
		loweredEst := makeEstimateFromViolations(lowered)
		if regs := loweredEst.Regressions(est); len(regs) != 0 {
			t.Fatalf("monotonicity (lower Actual) violated: got %d regressions: %+v", len(regs), regs)
		}

		// 3. Monotonicity (deleting a violation never regresses).
		if len(vs) > 1 {
			deleted := make([]Violation, len(vs)-1)
			copy(deleted, vs[1:])
			deletedEst := makeEstimateFromViolations(deleted)
			if regs := deletedEst.Regressions(est); len(regs) != 0 {
				t.Fatalf("monotonicity (delete violation) violated: got %d regressions: %+v", len(regs), regs)
			}
		}

		// 4. List-shift stability: re-indexing EXPR_OVER_BUDGET keys never regresses.
		shifted := make([]Violation, len(vs))
		copy(shifted, vs)
		for i := range shifted {
			if shifted[i].Kind == ViolationKindExprOverBudget {
				shifted[i].Key = fmt.Sprintf("expr:shifted:%d", i)
			}
		}
		shiftedEst := makeEstimateFromViolations(shifted)
		if regs := shiftedEst.Regressions(est); len(regs) != 0 {
			t.Fatalf("list-shift stability violated: got %d regressions: %+v", len(regs), regs)
		}
	})
}

// FuzzStaticVsRuntime_Differential generates bounded schemas, CEL expressions, and worst-case
// inputs, asserting runtimeCost <= staticEstimate.Max.
func FuzzStaticVsRuntime_Differential(f *testing.F) {
	f.Add(uint8(0), uint8(5), uint8(8))
	f.Add(uint8(1), uint8(3), uint8(10))
	f.Add(uint8(2), uint8(4), uint8(6))
	f.Add(uint8(3), uint8(2), uint8(12))
	f.Add(uint8(4), uint8(5), uint8(4))
	f.Add(uint8(5), uint8(3), uint8(8))

	exprs := []string{
		`parameters.tags.filter(t, t != "").map(t, t + "-ok")`,
		`parameters.tags.map(t, oc_hash(t))`,
		`parameters.tags.map(t, oc_dns_label(t, "x"))`,
		`parameters.tags.join(",")`,
		`oc_merge(parameters.labels, {"a": "b"})`,
		`parameters.?tags.orValue([]).map(t, oc_generate_name(t))`,
	}

	f.Fuzz(func(t *testing.T, exprIdx, nItems, strLen uint8) {
		expr := exprs[int(exprIdx)%len(exprs)]
		n := int(nItems%6) + 1
		l := int(strLen%16) + 1

		tagElem := apiservercel.NewSimpleTypeWithMinSize("string", types.StringType, nil, 0)
		tagElem.MaxElements = int64(l)
		tagsDT := apiservercel.NewListType(tagElem, int64(n))

		valElem := apiservercel.NewSimpleTypeWithMinSize("string", types.StringType, nil, 0)
		valElem.MaxElements = int64(l)
		labelsDT := apiservercel.NewMapType(apiservercel.StringType, valElem, int64(n))

		paramsDT := apiservercel.NewObjectType("Parameters", map[string]*apiservercel.DeclField{
			"tags":   apiservercel.NewDeclField("tags", tagsDT, true, nil, nil),
			"labels": apiservercel.NewDeclField("labels", labelsDT, true, nil, nil),
		})

		provider := apiservercel.NewDeclTypeProvider(paramsDT)
		envOpts := append([]cel.EnvOption{
			cel.Variable("parameters", paramsDT.CelType()),
		}, template.BaseCELExtensions(limits.CELExecutionLimits{})...)
		envOpts = append(envOpts, EnvOptions())
		baseEnv, err := cel.NewEnv()
		if err != nil {
			t.Fatalf("cel.NewEnv base: %v", err)
		}
		pOpts, err := provider.EnvOptions(baseEnv.CELTypeProvider())
		if err != nil {
			t.Fatalf("provider.EnvOptions: %v", err)
		}
		env, err := cel.NewEnv(append(envOpts, pOpts...)...)
		if err != nil {
			t.Fatalf("cel.NewEnv: %v", err)
		}

		ast, issues := env.Compile(expr)
		if issues != nil && issues.Err() != nil {
			t.Fatalf("compile %q: %v", expr, issues.Err())
		}

		coster := newDeclTypeCostEstimator(map[string]*apiservercel.DeclType{"parameters": paramsDT})
		coster.collectIterVarBounds(ast.NativeRep().Expr())
		staticEst, err := env.EstimateCost(ast, coster)
		if err != nil {
			t.Fatalf("EstimateCost %q: %v", expr, err)
		}

		// Build worst-case runtime input.
		s := string(make([]byte, l))
		tags := make([]any, n)
		labels := make(map[string]any, n)
		for i := range n {
			tags[i] = s
			labels[fmt.Sprintf("k%d", i)] = s
		}
		prg, err := env.Program(ast, cel.CostTracking(nil))
		if err != nil {
			t.Fatalf("Program %q: %v", expr, err)
		}
		_, details, err := prg.Eval(map[string]any{
			"parameters": map[string]any{"tags": tags, "labels": labels},
		})
		if err != nil {
			t.Fatalf("Eval %q: %v", expr, err)
		}
		if details == nil || details.ActualCost() == nil {
			return
		}
		var _ interpreter.ActualCostEstimator
		runtimeCost := *details.ActualCost()
		if runtimeCost > staticEst.Max {
			t.Fatalf("UNDERCOUNT expr=%q (n=%d, l=%d): runtimeCost=%d > staticEst.Max=%d",
				expr, n, l, runtimeCost, staticEst.Max)
		}
	})
}

// FuzzWalkTemplateAndWarnings guards walkTemplate, UnwrapCEL, splitAdmissionWarnings, and truncateUTF8
// against panics, non-determinism, invalid UTF-8, and Kubernetes header budget overflows.
func FuzzWalkTemplateAndWarnings(f *testing.F) {
	f.Add(`{"a":"${parameters.x}","b":["${1+1}"]}`, "line1\nline2\n日本語テスト文字列")
	f.Add(`{"nested":{"${k}":"${a} ${b}"}}`, string(make([]byte, 5000)))
	f.Fuzz(func(t *testing.T, rawJSON, warnMsg string) {
		_ = UnwrapCEL(rawJSON)

		// walkTemplate must never panic on arbitrary bytes.
		env, err := cel.NewEnv()
		if err != nil {
			t.Fatal(err)
		}
		est := NewSpecEstimator(nil)
		_ = est.walkTemplate(&runtime.RawExtension{Raw: []byte(rawJSON)}, "template", env, est.coster)

		// splitAdmissionWarnings invariants.
		w1 := splitAdmissionWarnings(warnMsg)
		w2 := splitAdmissionWarnings(warnMsg)
		if len(w1) != len(w2) {
			t.Fatalf("non-deterministic splitAdmissionWarnings length: %d vs %d", len(w1), len(w2))
		}
		total := 0
		validInput := utf8.ValidString(warnMsg)
		for i, line := range w1 {
			if line != w2[i] {
				t.Fatalf("non-deterministic warning line %d", i)
			}
			if len(line) > maxAdmissionWarningLineBytes {
				t.Fatalf("warning line exceeds %d bytes: len=%d", maxAdmissionWarningLineBytes, len(line))
			}
			if validInput && !utf8.ValidString(line) {
				t.Fatalf("invalid UTF-8 produced from valid UTF-8 input: %q", line)
			}
			total += len(line)
		}
		if total > maxAdmissionWarningTotalBytes {
			t.Fatalf("total warning bytes %d exceeds %d", total, maxAdmissionWarningTotalBytes)
		}
	})
}
