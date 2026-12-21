package main

import (
	"flag"
	"os"

	"github.com/catnaut/hypergravity/core"
	"github.com/catnaut/hypergravity/core/kernel"
	"github.com/catnaut/hypergravity/tools/plugins"
)

func main() {
	os.Exit(core.Run(os.Args, func(fs *flag.FlagSet) func(core.WaitFunc) []kernel.Plugin {
		if fs == nil {
			return func(wait core.WaitFunc) []kernel.Plugin { return plugins.Defaults(plugins.Options{}, wait) }
		}
		opts := plugins.BindFlags(fs)
		return func(wait core.WaitFunc) []kernel.Plugin { return plugins.Defaults(*opts, wait) }
	}))
}
