package plugins

import (
	"fmt"
	"math"
	"strconv"

	"github.com/catnaut/hypergravity/core/kernel"
)

func Timeout(defaultS, maxS float64) kernel.Plugin {
	return TimeoutWithParam(defaultS, maxS, true)
}

func TimeoutWithParam(defaultS, maxS float64, exposeParam bool) kernel.Plugin {
	if !(defaultS > 0) || math.IsInf(defaultS, 1) {
		defaultS = 120
	}
	return kernel.PluginFunc{PluginName: "timeout", Fn: func(h *kernel.Hooks) {
		if exposeParam {
			h.AddParam(kernel.ParamSpec{Name: "timeout_s", Type: "number", Description: "Foreground wait in seconds."})
		}
		h.Use(kernel.OrderOuter, func(c *kernel.CallContext, next kernel.Next) error {
			s := c.Req.WaitS
			if exposeParam {
				for _, k := range []string{"timeout_s", "timeout", "timeout_seconds", "timeoutSeconds"} {
					if v, ok := c.Req.Args[k]; ok {
						s, _ = strconv.ParseFloat(fmt.Sprint(v), 64)
						break
					}
				}
			}
			if !(s > 0) || math.IsInf(s, 1) {
				s = defaultS
			}
			if maxS > 0 {
				s = min(s, maxS)
			}
			c.Req.WaitS = s
			c.Req.Env["HYPERGRAVITY_TIMEOUT_S"] = strconv.FormatFloat(c.Req.WaitS, 'f', -1, 64)
			return next(c)
		})
	}}
}
