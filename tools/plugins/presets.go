// Package plugins provides Hypergravity's built-in composable bash plugins.
// Any plugin can be omitted or replaced with custom kernel.Plugin implementations.
package plugins

import (
	"flag"

	"github.com/catnaut/hypergravity/core/kernel"
)

type Options struct {
	DefaultTimeoutS, MaxTimeoutS, DetachedTTLS                                               float64
	InlineLimit, PreviewBytes, MaxImages, MaxImageBytes, MaxImageTotalBytes                  int
	NoTimeoutParam, NoDetach, NoImgcat, NoAwait, NoAlarm, NoMeter, NoHostCall, Deterministic bool
}

// BindFlags registers all built-in plugin CLI flags onto fs and returns the populated Options.
func BindFlags(fs *flag.FlagSet) *Options {
	o := &Options{}
	fs.Float64Var(&o.DefaultTimeoutS, "default-timeout", 120, "default foreground wait timeout in seconds")
	fs.Float64Var(&o.MaxTimeoutS, "max-timeout", 0, "maximum timeout in seconds (0 = uncapped)")
	fs.Float64Var(&o.DetachedTTLS, "detached-ttl", 0, "optional hard deadline in seconds after detach (0 = none)")
	fs.IntVar(&o.InlineLimit, "inline-limit", 40_000, "inline text output byte budget")
	fs.IntVar(&o.PreviewBytes, "preview-bytes", 8_000, "head/tail preview bytes when truncated")
	fs.IntVar(&o.MaxImages, "max-images", 4, "maximum images extracted per call")
	fs.IntVar(&o.MaxImageBytes, "max-image-bytes", 4*1024*1024, "maximum bytes per image")
	fs.IntVar(&o.MaxImageTotalBytes, "max-image-total-bytes", 10*1024*1024, "maximum total raw image bytes per call (0 = max-images * max-image-bytes)")
	fs.BoolVar(&o.NoTimeoutParam, "no-timeout-param", false, "disable timeout_s parameter")
	fs.BoolVar(&o.NoDetach, "no-detach", false, "disable auto-detach on foreground timeout")
	fs.BoolVar(&o.NoImgcat, "no-imgcat", false, "disable imgcat plugin")
	fs.BoolVar(&o.NoAwait, "no-await", false, "disable await plugin")
	fs.BoolVar(&o.NoAlarm, "no-alarm", false, "disable alarm plugin")
	fs.BoolVar(&o.NoMeter, "no-meter", false, "disable meter plugin")
	fs.BoolVar(&o.NoHostCall, "no-host-call", false, "disable host-call plugin")
	fs.BoolVar(&o.Deterministic, "deterministic", false, "omit wall-clock timing from meter footers for reproducible outputs")
	return o
}

func Defaults(o Options, wait WaitFunc) []kernel.Plugin {
	var ps []kernel.Plugin
	ps = append(ps, TimeoutWithParam(o.DefaultTimeoutS, o.MaxTimeoutS, !o.NoTimeoutParam))
	if !o.NoDetach {
		ps = append(ps, Detach(o.DetachedTTLS))
	}
	if !o.NoImgcat {
		ps = append(ps, Imgcat(o.MaxImages, o.MaxImageBytes, o.MaxImageTotalBytes))
	}
	if !o.NoAwait {
		ps = append(ps, Await(wait))
	}
	if !o.NoAlarm {
		ps = append(ps, Alarm())
	}
	if !o.NoHostCall {
		ps = append(ps, HostCall())
	}
	ps = append(ps, Output(o.InlineLimit, o.PreviewBytes))
	if !o.NoMeter {
		if o.Deterministic {
			ps = append(ps, DeterministicMeter())
		} else {
			ps = append(ps, Meter())
		}
	}
	return ps
}
