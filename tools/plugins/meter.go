package plugins

import (
	"fmt"
	"strings"

	"github.com/catnaut/hypergravity/core/kernel"
)

// Meter appends a compact execution footer (exit code, elapsed time, image count, detach status).
// Runs in OrderOuter so it observes the final post-processed Result without coupling to any image plugin.
func Meter() kernel.Plugin { return meterPlugin(false) }

// DeterministicMeter omits wall-clock elapsed time and stays silent on clean exit=0 commands
// so repeated runs produce identical tool outputs for RL and KV-cache determinism.
func DeterministicMeter() kernel.Plugin { return meterPlugin(true) }

func meterPlugin(deterministic bool) kernel.Plugin {
	return kernel.PluginFunc{PluginName: "meter", Fn: func(h *kernel.Hooks) {
		h.Use(kernel.OrderOuter, func(c *kernel.CallContext, next kernel.Next) error {
			if err := next(c); err != nil {
				return err
			}
			var parts []string
			if c.Res.ExitCode != nil && (!deterministic || *c.Res.ExitCode != 0) {
				parts = append(parts, fmt.Sprintf("exit=%d", *c.Res.ExitCode))
			}
			if !deterministic {
				parts = append(parts, fmt.Sprintf("%.1fs", c.Res.ElapsedS))
			}
			images := 0
			for _, b := range c.Res.Blocks {
				if b.Type == "image" {
					images++
				}
			}
			if images > 0 {
				parts = append(parts, fmt.Sprintf("images=%d", images))
			}
			if c.Res.Detached {
				parts = append(parts, "detached")
			}
			if len(parts) > 0 {
				c.Res.Footers = append(c.Res.Footers, "["+strings.Join(parts, " | ")+"]")
			}
			return nil
		})
	}}
}
