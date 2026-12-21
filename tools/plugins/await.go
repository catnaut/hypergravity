package plugins

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/catnaut/hypergravity/core/kernel"
)

// WaitFunc observes a job ID, external PID, or timer.
type WaitFunc = func(ctx context.Context, jobID string, pid int, timeoutS float64) (reason string, waitedS float64, err error)

// Await registers both the `await` BusyBox shim and the `hypergravity/wait` daemon RPC method.
// Unplugging Await truly disables both the shim and `hypergravity/wait`.
func Await(wait WaitFunc) kernel.Plugin {
	return kernel.PluginFunc{PluginName: "await", Fn: func(h *kernel.Hooks) {
		h.AddShim("await", runAwaitShim)
		h.AddDescription("Use await <job-id> for a zero-token wait without polling.")
		h.OnRPC("hypergravity/wait", func(c *kernel.RPCContext, params map[string]any) (any, error) {
			if wait == nil {
				return nil, errors.New("wait is not supported by this runtime")
			}
			jobID, _ := params["job"].(string)
			pid := 0
			if v, ok := params["pid"].(float64); ok {
				pid = int(v)
			}
			timeoutS := 0.0
			if v, ok := params["timeout_s"].(float64); ok {
				timeoutS = v
			} else if v, ok := params["after_s"].(float64); ok {
				timeoutS = v
			}
			reason, waited, err := wait(c.Ctx, jobID, pid, timeoutS)
			if err != nil {
				return nil, err
			}
			return map[string]any{"reason": reason, "waited_s": waited}, nil
		})
	}}
}

func runAwaitShim(ctx context.Context, args []string, env kernel.ShimEnv) int {
	var jobID string
	var pid int
	var timeoutS float64
	haveTimeout := false

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--job" && i+1 < len(args):
			i++
			jobID = args[i]
		case a == "--pid" && i+1 < len(args):
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n <= 0 {
				fmt.Fprintln(env.Stderr, "hyg wait: invalid --pid")
				return 2
			}
			pid = n
		case a == "--timeout" && i+1 < len(args):
			i++
			v, err := strconv.ParseFloat(args[i], 64)
			if err != nil || v < 0 {
				fmt.Fprintln(env.Stderr, "hyg wait: invalid timeout")
				return 2
			}
			timeoutS = v
			haveTimeout = true
		case !strings.HasPrefix(a, "-"):
			if v, err := strconv.ParseFloat(a, 64); err == nil {
				if v < 0 || haveTimeout {
					fmt.Fprintln(env.Stderr, "hyg wait: invalid seconds")
					return 2
				}
				timeoutS = v
				haveTimeout = true
			} else if jobID == "" {
				jobID = a
			} else {
				fmt.Fprintf(env.Stderr, "hyg wait: unexpected argument %q\n", a)
				return 2
			}
		default:
			fmt.Fprintf(env.Stderr, "hyg wait: unexpected argument %q\n", a)
			return 2
		}
	}
	if env.Sock == "" {
		fmt.Fprintln(env.Stderr, "hyg wait: missing HYPERGRAVITY_SOCK")
		return 1
	}
	if jobID == "" && pid == 0 && !haveTimeout {
		fmt.Fprintln(env.Stderr, "usage: await [job-id] [seconds] [--pid PID] [--timeout S]")
		return 2
	}
	if !haveTimeout {
		if envT := os.Getenv("HYPERGRAVITY_TIMEOUT_S"); envT != "" {
			if limit, err := strconv.ParseFloat(envT, 64); err == nil && limit > 0 {
				margin := min(1.5, limit*0.25)
				timeoutS = max(0.05, limit-margin)
				haveTimeout = true
			}
		}
	}
	if !haveTimeout && (jobID != "" || pid > 0) {
		timeoutS = 3600
	}

	params := map[string]any{"timeout_s": timeoutS}
	if jobID != "" {
		params["job"] = jobID
	}
	if pid > 0 {
		params["pid"] = pid
	}
	res, err := env.CallRPC(ctx, "hypergravity/wait", params)
	if err != nil {
		fmt.Fprintln(env.Stderr, "hyg wait:", err)
		return 1
	}
	m, _ := res.(map[string]any)
	reason, _ := m["reason"].(string)
	waited, _ := m["waited_s"].(float64)
	fmt.Fprintf(env.Stdout, "[woke: %s | waited=%.1fs]\n", reason, waited)
	return 0
}
