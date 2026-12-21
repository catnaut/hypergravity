package kernel_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/catnaut/hypergravity/core/kernel"
)

func TestMiddlewareOrderingShimAndRPC(t *testing.T) {
	var trace []string
	p1 := kernel.PluginFunc{PluginName: "p1", Fn: func(h *kernel.Hooks) {
		h.AddParam(kernel.ParamSpec{Name: "alpha", Type: "string", Description: "a"})
		h.AddShim("myshim", func(_ context.Context, args []string, _ kernel.ShimEnv) int {
			if len(args) == 1 && args[0] == "ok" {
				return 0
			}
			return 2
		})
		h.OnRPC("custom/ping", func(c *kernel.RPCContext, payload map[string]any) (any, error) {
			if c.Call == nil {
				return nil, errors.New("call not active")
			}
			c.Call.Set("seen", true)
			c.Call.Emit(kernel.ControlSignal{Type: "pong", Data: payload})
			return map[string]any{"ok": true}, nil
		})
		h.OnRPC("custom/echo", func(c *kernel.RPCContext, params map[string]any) (any, error) {
			if c.Call != nil {
				return nil, errors.New("expected nil Call when call_id is absent")
			}
			return params, nil
		})
		h.Use(kernel.OrderInner, func(c *kernel.CallContext, next kernel.Next) error {
			trace = append(trace, "inner-in")
			err := next(c)
			if v, ok := c.Get("seen"); !ok || v != true {
				t.Fatalf("expected c.Get(seen)==true")
			}
			trace = append(trace, "inner-out")
			return err
		})
	}}
	p2 := kernel.PluginFunc{PluginName: "p2", Fn: func(h *kernel.Hooks) {
		h.Use(kernel.OrderOuter, func(c *kernel.CallContext, next kernel.Next) error {
			trace = append(trace, "outer-in")
			err := next(c)
			trace = append(trace, "outer-out")
			return err
		})
	}}

	var eng *kernel.Engine
	var err error
	eng, err = kernel.NewEngine(func(c *kernel.CallContext) error {
		trace = append(trace, "leaf")
		if _, err := eng.HandleRPC(c.Ctx, "custom/ping", map[string]any{"call_id": c.Req.CallID, "k": "v"}); err != nil {
			return err
		}
		c.Res.Text = "ok"
		return nil
	}, []kernel.Plugin{p1, p2})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(eng.Shims(), []string{"myshim"}) {
		t.Fatalf("unexpected shims: %v", eng.Shims())
	}
	if code, ok := eng.DispatchShim(context.Background(), "myshim", []string{"ok"}, kernel.ShimEnv{}); !ok || code != 0 {
		t.Fatalf("DispatchShim failed: ok=%v code=%d", ok, code)
	}
	if _, err := eng.HandleRPC(context.Background(), "custom/echo", map[string]any{"a": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.HandleRPC(context.Background(), "custom/missing", nil); !errors.Is(err, kernel.ErrMethodNotFound) {
		t.Fatalf("expected ErrMethodNotFound, got %v", err)
	}
	out, err := eng.Exec(context.Background(), kernel.Request{CallID: "c1", Args: map[string]any{"command": "echo hi"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"outer-in", "inner-in", "leaf", "inner-out", "outer-out"}
	if !slices.Equal(trace, want) {
		t.Fatalf("order mismatch: got %v want %v", trace, want)
	}
	if len(out.Signals) != 1 || out.Signals[0].Type != "pong" {
		t.Fatalf("expected sideband signal, got %+v", out.Signals)
	}
}

func TestConflictDetectionFailFast(t *testing.T) {
	leaf := func(*kernel.CallContext) error { return nil }
	_, err := kernel.NewEngine(leaf, []kernel.Plugin{
		kernel.PluginFunc{PluginName: "a", Fn: func(h *kernel.Hooks) { h.AddParam(kernel.ParamSpec{Name: "x", Type: "string"}) }},
		kernel.PluginFunc{PluginName: "b", Fn: func(h *kernel.Hooks) { h.AddParam(kernel.ParamSpec{Name: "x", Type: "string"}) }},
	})
	if err == nil {
		t.Fatal("expected duplicate param error")
	}
	_, err = kernel.NewEngine(leaf, []kernel.Plugin{
		kernel.PluginFunc{PluginName: "a", Fn: func(h *kernel.Hooks) {
			h.AddShim("foo", func(context.Context, []string, kernel.ShimEnv) int { return 0 })
		}},
		kernel.PluginFunc{PluginName: "b", Fn: func(h *kernel.Hooks) {
			h.AddShim("foo", func(context.Context, []string, kernel.ShimEnv) int { return 0 })
		}},
	})
	if err == nil {
		t.Fatal("expected duplicate shim error")
	}
	eng, err := kernel.NewEngine(leaf, []kernel.Plugin{
		kernel.PluginFunc{PluginName: "bad", Fn: func(h *kernel.Hooks) {
			h.Use(kernel.OrderMiddle, func(c *kernel.CallContext, next kernel.Next) error {
				_ = next(c)
				return next(c)
			})
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.Exec(context.Background(), kernel.Request{Command: "true"}, nil)
	if !errors.Is(err, kernel.ErrNextCalledTwice) {
		t.Fatalf("expected ErrNextCalledTwice, got %v", err)
	}
}

func TestSystemPromptWithEnvNote(t *testing.T) {
	leaf := func(*kernel.CallContext) error { return nil }
	eng, err := kernel.NewEngine(leaf, nil, kernel.WithEnvNote("  Environment: Linux microVM (XFS).  "))
	if err != nil {
		t.Fatal(err)
	}
	sp := eng.Spec.SystemPrompt()
	if !strings.Contains(sp, "single `bash` tool") || !strings.HasSuffix(sp, "\n\nEnvironment: Linux microVM (XFS).") {
		t.Fatalf("unexpected system prompt: %q", sp)
	}
}
