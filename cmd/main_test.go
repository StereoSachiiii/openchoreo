// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/validation/cost"
)

func TestGetEnvDuration(t *testing.T) {
	t.Run("unset uses default", func(t *testing.T) {
		t.Setenv("TEST_RENDER_TIMEOUT", "")
		got, err := getEnvDuration("TEST_RENDER_TIMEOUT", 5*time.Second)
		if err != nil || got != 5*time.Second {
			t.Fatalf("getEnvDuration() = %s, %v; want 5s, nil", got, err)
		}
	})

	t.Run("valid duration", func(t *testing.T) {
		t.Setenv("TEST_RENDER_TIMEOUT", "1m30s")
		got, err := getEnvDuration("TEST_RENDER_TIMEOUT", 0)
		if err != nil || got != 90*time.Second {
			t.Fatalf("getEnvDuration() = %s, %v; want 1m30s, nil", got, err)
		}
	})

	t.Run("malformed duration is rejected", func(t *testing.T) {
		t.Setenv("TEST_RENDER_TIMEOUT", "eventually")
		if _, err := getEnvDuration("TEST_RENDER_TIMEOUT", 0); err == nil {
			t.Fatal("getEnvDuration() accepted a malformed duration")
		}
	})
}

func TestGetEnvUint(t *testing.T) {
	t.Run("unset uses default", func(t *testing.T) {
		t.Setenv("TEST_CEL_COST_LIMIT", "")
		got, err := getEnvUint("TEST_CEL_COST_LIMIT", 42)
		if err != nil || got != 42 {
			t.Fatalf("getEnvUint() = %d, %v; want 42, nil", got, err)
		}
	})

	t.Run("valid value", func(t *testing.T) {
		t.Setenv("TEST_CEL_COST_LIMIT", "2000000")
		got, err := getEnvUint("TEST_CEL_COST_LIMIT", 0)
		if err != nil || got != 2_000_000 {
			t.Fatalf("getEnvUint() = %d, %v; want 2000000, nil", got, err)
		}
	})

	// Silently falling back to the default here would leave an operator running with a cost
	// limit they did not choose and no signal that their setting was discarded.
	t.Run("malformed value is rejected", func(t *testing.T) {
		t.Setenv("TEST_CEL_COST_LIMIT", "two million")
		if _, err := getEnvUint("TEST_CEL_COST_LIMIT", 0); err == nil {
			t.Fatal("getEnvUint() accepted a malformed value")
		}
	})
}

func TestGetEnvBoolStrict(t *testing.T) {
	t.Run("unset uses default", func(t *testing.T) {
		t.Setenv("TEST_REFERENCED_CONFIG_ROLLOUT", "")
		got, err := getEnvBoolStrict("TEST_REFERENCED_CONFIG_ROLLOUT", true)
		if err != nil || !got {
			t.Fatalf("getEnvBoolStrict() = %t, %v; want true, nil", got, err)
		}
	})

	t.Run("valid value", func(t *testing.T) {
		t.Setenv("TEST_REFERENCED_CONFIG_ROLLOUT", "true")
		got, err := getEnvBoolStrict("TEST_REFERENCED_CONFIG_ROLLOUT", false)
		if err != nil || !got {
			t.Fatalf("getEnvBoolStrict() = %t, %v; want true, nil", got, err)
		}
	})

	t.Run("malformed value is rejected", func(t *testing.T) {
		t.Setenv("TEST_REFERENCED_CONFIG_ROLLOUT", "ture")
		if _, err := getEnvBoolStrict("TEST_REFERENCED_CONFIG_ROLLOUT", false); err == nil {
			t.Fatal("getEnvBoolStrict() accepted a malformed value")
		}
	})
}

func TestValidateRenderTimeout(t *testing.T) {
	for _, timeout := range []time.Duration{0, time.Nanosecond, time.Minute} {
		if err := validateRenderTimeout(timeout); err != nil {
			t.Fatalf("validateRenderTimeout(%s) returned %v", timeout, err)
		}
	}
	if err := validateRenderTimeout(-time.Second); err == nil {
		t.Fatal("validateRenderTimeout() accepted a negative duration")
	}
}

func TestValidateRequeueInterval(t *testing.T) {
	for _, interval := range []time.Duration{time.Nanosecond, 10 * time.Second, 5 * time.Minute} {
		if err := validateRequeueInterval(interval); err != nil {
			t.Fatalf("validateRequeueInterval(%s) returned %v", interval, err)
		}
	}
	// spec.interval: 0 turns the requeue off for one release; a zero controller default
	// would do that for every release that does not set it, so it is rejected.
	for _, interval := range []time.Duration{0, -time.Second} {
		if err := validateRequeueInterval(interval); err == nil {
			t.Fatalf("validateRequeueInterval(%s) accepted a non-positive interval", interval)
		}
	}
}

func TestCELLimitFlags(t *testing.T) {
	t.Run("defaults resolve to built-in constants", func(t *testing.T) {
		var f celLimitFlags
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		f.bind(fs)
		if err := fs.Parse(nil); err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		got, err := f.resolve()
		if err != nil {
			t.Fatalf("resolve failed: %v", err)
		}
		if got != (limits.CELExecutionLimits{}).Resolve() {
			t.Fatalf("got %+v, want defaults %+v", got, (limits.CELExecutionLimits{}).Resolve())
		}
	})

	t.Run("rejects item limit greater than cumulative limit", func(t *testing.T) {
		var f celLimitFlags
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		f.bind(fs)
		if err := fs.Parse([]string{"--cel-foreach-item-limit=200", "--cel-foreach-limit=100"}); err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		if _, err := f.resolve(); err == nil {
			t.Fatal("expected error when item limit exceeds cumulative limit")
		}
	})

	t.Run("rejects lists range limit above MaxInt64", func(t *testing.T) {
		var f celLimitFlags
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		f.bind(fs)
		over := strconv.FormatUint(uint64(math.MaxInt64)+1, 10)
		if err := fs.Parse([]string{"--cel-lists-range-limit=" + over}); err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		if _, err := f.resolve(); err == nil {
			t.Fatal("expected error when lists range limit exceeds MaxInt64")
		}
	})

	t.Run("rejects item limit greater than default cumulative limit", func(t *testing.T) {
		var f celLimitFlags
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		f.bind(fs)
		if err := fs.Parse([]string{"--cel-foreach-item-limit=50000"}); err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		if _, err := f.resolve(); err == nil {
			t.Fatal("expected error when explicit item limit exceeds default cumulative limit")
		}
	})

	t.Run("rejects malformed env var even when flag is set", func(t *testing.T) {
		t.Setenv("CEL_FOREACH_ITEM_LIMIT", "not-a-number")
		var f celLimitFlags
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		f.bind(fs)
		if err := fs.Parse([]string{"--cel-foreach-item-limit=50"}); err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		if _, err := f.resolve(); err == nil {
			t.Fatal("expected malformed env var to fail resolution")
		}
	})

	t.Run("rejects out-of-range CEL_LISTS_RANGE_LIMIT env var even when flag overrides", func(t *testing.T) {
		t.Setenv("CEL_LISTS_RANGE_LIMIT", strconv.FormatUint(uint64(math.MaxInt64)+1, 10))
		var f celLimitFlags
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		f.bind(fs)
		if err := fs.Parse([]string{"--cel-lists-range-limit=100"}); err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		if _, err := f.resolve(); err == nil {
			t.Fatal("expected out-of-range env var to fail resolution even when flag is passed")
		}
	})
}

func TestCELCostFlags(t *testing.T) {
	t.Run("unset uses defaults", func(t *testing.T) {
		t.Setenv("CEL_COST_MODE", "")
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		var f celCostFlags
		f.bind(fs)
		if err := fs.Parse(nil); err != nil {
			t.Fatalf("Parse() error: %v", err)
		}
		_, mode, _, err := f.resolve()
		if err != nil || mode != cost.ModeWarn {
			t.Fatalf("resolve() mode = %q, %v; want %q, nil", mode, err, cost.ModeWarn)
		}
	})

	t.Run("valid CEL_COST_MODE env", func(t *testing.T) {
		for _, envMode := range []string{"warn", "enforce", "off", "ENFORCE"} {
			t.Setenv("CEL_COST_MODE", envMode)
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			var f celCostFlags
			f.bind(fs)
			if err := fs.Parse(nil); err != nil {
				t.Fatalf("Parse() error: %v", err)
			}
			if _, _, _, err := f.resolve(); err != nil {
				t.Fatalf("resolve(%q) returned unexpected error: %v", envMode, err)
			}
		}
	})

	t.Run("malformed CEL_COST_MODE env is rejected even when flag is set", func(t *testing.T) {
		t.Setenv("CEL_COST_MODE", "enforec")
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		var f celCostFlags
		f.bind(fs)
		if err := fs.Parse([]string{"-cel-cost-mode=warn"}); err != nil {
			t.Fatalf("Parse() error: %v", err)
		}
		if _, _, _, err := f.resolve(); err == nil {
			t.Fatal("resolve() accepted a malformed CEL_COST_MODE env")
		}
	})

	t.Run("negative lists range limit is rejected", func(t *testing.T) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		var f celCostFlags
		f.bind(fs)
		if err := fs.Parse([]string{"-cel-lists-range-limit=-1"}); err == nil {
			if _, _, _, err := f.resolve(); err == nil {
				t.Fatal("celCostFlags accepted a negative lists range limit")
			}
		}
	})

	t.Run("whitespace-only CEL_COST_MODE env var is rejected", func(t *testing.T) {
		t.Setenv("CEL_COST_MODE", "   ")
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		var f celCostFlags
		f.bind(fs)
		if err := fs.Parse(nil); err != nil {
			t.Fatalf("Parse() error: %v", err)
		}
		if _, _, _, err := f.resolve(); err == nil {
			t.Fatal("resolve() accepted a whitespace-only CEL_COST_MODE env")
		}
	})

	t.Run("empty --cel-cost-mode flag is rejected even when CEL_COST_MODE=enforce", func(t *testing.T) {
		t.Setenv("CEL_COST_MODE", "enforce")
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		var f celCostFlags
		f.bind(fs)
		if err := fs.Parse([]string{"--cel-cost-mode="}); err != nil {
			t.Fatalf("Parse() error: %v", err)
		}
		if _, _, _, err := f.resolve(); err == nil {
			t.Fatal("resolve() accepted empty --cel-cost-mode flag")
		}
	})
}

func TestParseCostModeFlag(t *testing.T) {
	for _, valid := range []string{"warn", "enforce", "off", "ENFORCE"} {
		if _, err := parseCostModeFlag(valid); err != nil {
			t.Fatalf("parseCostModeFlag(%q) returned unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "   ", "invalid"} {
		if _, err := parseCostModeFlag(invalid); err == nil {
			t.Fatalf("parseCostModeFlag(%q) accepted invalid value", invalid)
		}
	}
}
