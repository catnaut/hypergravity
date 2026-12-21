package main

import (
	"flag"
	"os"

	"github.com/catnaut/hypergravity"
	"github.com/catnaut/hypergravity/kernel"
	"github.com/catnaut/hypergravity/plugins"
)

func main() {
	os.Exit(hypergravity.Run(os.Args, func(fs *flag.FlagSet) func(hypergravity.WaitFunc) []kernel.Plugin {
		if fs == nil {
			return func(wait hypergravity.WaitFunc) []kernel.Plugin { return plugins.Defaults(plugins.Options{}, wait) }
		}
		opts := plugins.BindFlags(fs)
		return func(wait hypergravity.WaitFunc) []kernel.Plugin { return plugins.Defaults(*opts, wait) }
	}))
}
