package plugins

import (
	"fmt"

	"github.com/catnaut/hypergravity/core/kernel"
)

func Detach(ttlS float64) kernel.Plugin {
	return kernel.PluginFunc{PluginName: "detach", Fn: func(h *kernel.Hooks) {
		h.Use(kernel.OrderOuter, func(c *kernel.CallContext, next kernel.Next) error {
			c.Req.Detach = true
			c.Req.Deadline = ttlS
			if err := next(c); err != nil {
				return err
			}
			if c.Res.Detached {
				c.Res.Banners = append(c.Res.Banners, fmt.Sprintf("[detached job=%s log=%s]", c.Res.JobID, c.Res.LogPath))
			}
			return nil
		})
	}}
}
