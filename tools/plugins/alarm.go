package plugins

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/catnaut/hypergravity/core/kernel"
)

var alarmUsage = errors.New("usage: alarm <seconds> [--pid PID] [--job ID] [note] | alarm clear")

func Alarm() kernel.Plugin {
	return kernel.PluginFunc{PluginName: "alarm", Fn: func(h *kernel.Hooks) {
		h.AddShim("alarm", func(ctx context.Context, args []string, env kernel.ShimEnv) int {
			if env.Sock == "" || env.CallID == "" {
				fmt.Fprintln(env.Stderr, "alarm: missing HYPERGRAVITY_SOCK or HYPERGRAVITY_CALL_ID")
				return 1
			}
			pl, err := ParseAlarmPayload(args)
			if err != nil {
				fmt.Fprintln(env.Stderr, err)
				return 1
			}
			if _, err := env.CallRPC(ctx, "hypergravity/alarm", pl); err != nil {
				fmt.Fprintln(env.Stderr, "alarm:", err)
				return 1
			}
			return 0
		})
		h.AddDescription("Request a wake with alarm <seconds> [--pid PID] [--job ID] [note], or cancel with alarm clear.")
		h.OnRPC("hypergravity/alarm", func(c *kernel.RPCContext, payload map[string]any) (any, error) {
			if c.Call == nil {
				return nil, errors.New("alarm: call is not active")
			}
			if clear, _ := payload["clear"].(bool); clear {
				c.Call.Emit(kernel.ControlSignal{Type: "clear_wake"})
				return map[string]any{"ok": true}, nil
			}
			after, ok := payload["after_s"].(float64)
			if !ok || after < 0 {
				return nil, alarmUsage
			}
			data := map[string]any{"after_s": after}
			if pidF, ok := payload["pid"].(float64); ok && pidF > 0 {
				data["pid"] = int(pidF)
			} else if pidI, ok := payload["pid"].(int); ok && pidI > 0 {
				data["pid"] = pidI
			}
			if job, ok := payload["job"].(string); ok && job != "" {
				data["job"] = job
			}
			if note, ok := payload["note"].(string); ok && note != "" {
				data["note"] = note
			}
			c.Call.Emit(kernel.ControlSignal{Type: "wake", Data: data})
			return map[string]any{"ok": true}, nil
		})
	}}
}

// ParseAlarmPayload parses CLI arguments for `alarm` into a $HYPERGRAVITY_SOCK RPC payload.
func ParseAlarmPayload(args []string) (map[string]any, error) {
	if len(args) == 0 {
		return nil, alarmUsage
	}
	if len(args) == 1 && args[0] == "clear" {
		return map[string]any{"clear": true}, nil
	}
	seconds, err := strconv.ParseFloat(args[0], 64)
	if err != nil || seconds < 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return nil, alarmUsage
	}
	out := map[string]any{"after_s": seconds}
	args = args[1:]
	for len(args) > 0 && strings.HasPrefix(args[0], "--") {
		if len(args) < 2 {
			return nil, alarmUsage
		}
		switch args[0] {
		case "--pid":
			pid, err := strconv.Atoi(args[1])
			if err != nil || pid <= 0 {
				return nil, alarmUsage
			}
			out["pid"] = pid
		case "--job":
			out["job"] = args[1]
		default:
			return nil, alarmUsage
		}
		args = args[2:]
	}
	if note := strings.Join(args, " "); note != "" {
		out["note"] = note
	}
	return out, nil
}
