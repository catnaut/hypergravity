// Package core exposes Hypergravity's domain-agnostic runtime entrypoint.
// External Go applications can import `github.com/catnaut/hypergravity/core`, `github.com/catnaut/hypergravity/core/kernel`, and
// `github.com/catnaut/hypergravity/tools/plugins`, unplug or swap any built-in plugin, add custom plugins
// with their own BusyBox shims and RPC handlers, and `go build` a single static binary.
package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/catnaut/hypergravity/core/internal/job"
	"github.com/catnaut/hypergravity/core/internal/proto"
	"github.com/catnaut/hypergravity/core/kernel"
)

const (
	Version  = "0.4.0"
	Protocol = 1
)

func init() {
	proto.ServerVersion = Version
}

// WaitFunc observes a job ID, external PID, or timer inside the runtime.
type WaitFunc = func(ctx context.Context, jobID string, pid int, timeoutS float64) (reason string, waitedS float64, err error)

// PluginBinder registers any plugin-specific CLI flags onto fs and returns a
// builder that produces the plugin slice once the runtime's WaitFunc is ready.
// When fs is nil (during BusyBox argv[0] shim dispatch), it returns a default builder.
type PluginBinder func(fs *flag.FlagSet) func(wait WaitFunc) []kernel.Plugin

type runtimeFlags struct {
	stateDir        string
	workdir         string
	envNote         string
	maxFrameBytes   int
	maxDiskLogBytes int64
}

func bindRuntimeFlags(fs *flag.FlagSet) *runtimeFlags {
	f := &runtimeFlags{}
	fs.StringVar(&f.stateDir, "state", os.Getenv("HYPERGRAVITY_STATE_DIR"), "session directory for socket and on-demand logs (default: temp dir)")
	fs.StringVar(&f.workdir, "workdir", "", "working directory for commands")
	fs.StringVar(&f.envNote, "env-note", os.Getenv("HYPERGRAVITY_ENV_NOTE"), "short environment note appended to MCP initialize.instructions")
	fs.IntVar(&f.maxFrameBytes, "max-frame-bytes", 16<<20, "maximum JSON-RPC frame size in bytes")
	fs.Int64Var(&f.maxDiskLogBytes, "max-disk-log-bytes", job.DefaultMaxDiskLogBytes, "maximum spilled log size per job in bytes (0 = uncapped)")
	return f
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("hypergravity: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

func selfBinary() string {
	if exe, err := os.Executable(); err == nil {
		return exe
	}
	return os.Args[0]
}

type sessionRuntime struct {
	runDir     string
	ownsDir    bool
	sockDir    string
	binDir     string
	oneShotCLI bool
	keepLogs   bool
	sessionID  string
	sockPath   string
	workdir    string
	jobs       *job.Manager
	engine     *kernel.Engine
	seq        atomic.Int64

	stopUnix  func() error
	closeOnce sync.Once
	closeErr  error
}

func newRuntime(ctx context.Context, f *runtimeFlags, build func(WaitFunc) []kernel.Plugin) (*sessionRuntime, error) {
	rt := &sessionRuntime{
		sessionID: randomHex(4),
	}
	ok := false
	defer func() {
		if !ok {
			_ = rt.Close(context.Background())
		}
	}()

	if f.stateDir == "" {
		tmp, err := os.MkdirTemp("", "hypergravity-")
		if err != nil {
			return nil, err
		}
		rt.runDir = tmp
		rt.ownsDir = true
	} else {
		abs, err := filepath.Abs(f.stateDir)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(abs, 0700); err != nil {
			return nil, err
		}
		rt.runDir = abs
	}

	rt.sockPath = filepath.Join(rt.runDir, "hypergravity.sock")
	if len(rt.sockPath) > 96 {
		sd, err := os.MkdirTemp("/tmp", "hypergravity-s-")
		if err != nil {
			return nil, err
		}
		rt.sockDir = sd
		rt.sockPath = filepath.Join(sd, "s.sock")
	}

	if f.maxFrameBytes > 0 {
		proto.MaxFrameBytes = f.maxFrameBytes
	}
	rt.workdir = f.workdir
	if rt.workdir == "" {
		rt.workdir, _ = os.Getwd()
	} else {
		_ = os.MkdirAll(rt.workdir, 0755)
	}
	rt.jobs = job.NewManager(filepath.Join(rt.runDir, "logs"), f.maxDiskLogBytes)

	leaf := func(c *kernel.CallContext) error {
		c.Req.Env["HYPERGRAVITY_SOCK"] = rt.sockPath
		c.Req.Env["HYPERGRAVITY_CALL_ID"] = c.Req.CallID

		cwd := c.Req.Cwd
		if cwd == "" {
			cwd = rt.workdir
		}
		jobID := fmt.Sprintf("j-%s-%d", rt.sessionID, rt.seq.Add(1))
		detach := c.Req.Detach && !rt.oneShotCLI
		res, err := rt.jobs.Run(c.Ctx, job.RunOptions{
			JobID:        jobID,
			Command:      c.Req.Command,
			Cwd:          cwd,
			BinDir:       rt.binDir,
			Env:          c.Req.Env,
			WaitS:        c.Req.WaitS,
			DeadlineS:    c.Req.Deadline,
			Detach:       detach,
			MaxLogBytes:  c.Req.MaxLogBytes,
			PreviewBytes: c.Req.PreviewBytes,
		})
		if err != nil {
			return err
		}
		c.Res.JobID = res.State.ID
		c.Res.Detached = res.State.Detached
		c.Res.ExitCode = res.State.Exit
		c.Res.LogPath = res.Output.LogPath
		c.Res.RawBytes = res.Output.Bytes
		c.Res.ElapsedS = res.ElapsedS
		c.Res.Text = string(res.Output.Head) + string(res.Output.Tail)
		if res.Output.Truncated && rt.oneShotCLI {
			rt.keepLogs = true
		}
		if res.State.Phase == job.PhaseTimedOut {
			code := 124
			c.Res.ExitCode = &code
			c.Res.IsError = true
			c.Res.Footers = append(c.Res.Footers, fmt.Sprintf("[timed out after %gs; killed process group]", c.Req.WaitS))
		} else if res.State.Phase == job.PhaseCancelled {
			c.Res.IsError = true
		} else if res.State.Exit != nil && *res.State.Exit != 0 {
			c.Res.IsError = true
		}
		return nil
	}

	eng, err := kernel.NewEngine(leaf, build(rt.jobs.Wait), kernel.WithEnvNote(f.envNote))
	if err != nil {
		return nil, err
	}
	rt.engine = eng

	binDir, err := os.MkdirTemp("", "hypergravity-bin-")
	if err != nil {
		return nil, err
	}
	rt.binDir = binDir
	if err := job.InstallSymlinks(binDir, selfBinary(), eng.Shims()); err != nil {
		return nil, err
	}

	stopUnix, err := proto.ServeUnix(ctx, rt.sockPath, rt)
	if err != nil {
		return nil, err
	}
	rt.stopUnix = stopUnix
	ok = true
	return rt, nil
}

func (r *sessionRuntime) ToolSpec() kernel.ToolSpec { return r.engine.Spec }

func (r *sessionRuntime) Exec(ctx context.Context, args map[string]any, hostCall kernel.HostCaller) (kernel.ToolOutput, error) {
	return r.engine.Exec(ctx, kernel.Request{
		CallID: "call-" + randomHex(8),
		Args:   args,
		Cwd:    r.workdir,
	}, hostCall)
}

func (r *sessionRuntime) HandleRPC(ctx context.Context, method string, params map[string]any) (any, error) {
	return r.engine.HandleRPC(ctx, method, params)
}

func (r *sessionRuntime) Cancel(_ context.Context, id string) error {
	return r.jobs.Cancel(id)
}

func (r *sessionRuntime) Close(ctx context.Context) error {
	r.closeOnce.Do(func() {
		var err error
		if r.stopUnix != nil {
			err = errors.Join(err, r.stopUnix())
			r.stopUnix = nil
		}
		if r.jobs != nil {
			r.jobs.Close()
		}
		if r.engine != nil {
			err = errors.Join(err, r.engine.Close(ctx))
		}
		if r.sockDir != "" {
			err = errors.Join(err, os.RemoveAll(r.sockDir))
		}
		if r.binDir != "" {
			err = errors.Join(err, os.RemoveAll(r.binDir))
		}
		if r.ownsDir && !r.keepLogs && r.runDir != "" {
			err = errors.Join(err, os.RemoveAll(r.runDir))
		}
		r.closeErr = err
	})
	return r.closeErr
}

func buildShimEnv(sock, callID string, stdin io.Reader, stdout, stderr io.Writer) kernel.ShimEnv {
	return kernel.ShimEnv{
		Sock:   sock,
		CallID: callID,
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
		CallRPC: func(ctx context.Context, method string, params map[string]any) (any, error) {
			p := make(map[string]any, len(params)+1)
			for k, v := range params {
				p[k] = v
			}
			if callID != "" {
				if _, ok := p["call_id"]; !ok {
					p["call_id"] = callID
				}
			}
			return proto.CallUnix(ctx, sock, method, p)
		},
	}
}

func bindPlugins(bind PluginBinder, fs *flag.FlagSet) func(WaitFunc) []kernel.Plugin {
	if bind == nil {
		return func(WaitFunc) []kernel.Plugin { return nil }
	}
	build := bind(fs)
	if build == nil {
		return func(WaitFunc) []kernel.Plugin { return nil }
	}
	return build
}

func runExec(ctx context.Context, args []string, bind PluginBinder, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	fs.SetOutput(stderr)
	f := bindRuntimeFlags(fs)
	jsonOut := fs.Bool("json", false, "output structured JSON ToolOutput")
	build := bindPlugins(bind, fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	cmd := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if cmd == "" {
		fmt.Fprintln(stderr, "usage: hyg exec [flags] <command>")
		return 2
	}
	rt, err := newRuntime(ctx, f, build)
	if err != nil {
		fmt.Fprintln(stderr, "hyg:", err)
		return 1
	}
	rt.oneShotCLI = true
	defer rt.Close(context.Background())

	out, err := rt.Exec(ctx, map[string]any{"command": cmd}, nil)
	if err != nil {
		fmt.Fprintln(stderr, "hyg:", err)
		return 1
	}
	if *jsonOut {
		_ = json.NewEncoder(stdout).Encode(out)
	} else {
		for _, b := range out.Content {
			if b.Type == "text" && b.Text != "" {
				fmt.Fprintln(stdout, b.Text)
			} else if b.Type == "image" {
				fmt.Fprintf(stdout, "[image %s (%d base64 chars)]\n", b.MimeType, len(b.Data))
			}
		}
	}
	if out.IsError {
		return 1
	}
	return 0
}

func runDaemon(ctx context.Context, args []string, bind PluginBinder, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	fs.SetOutput(stderr)
	f := bindRuntimeFlags(fs)
	build := bindPlugins(bind, fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "hyg daemon: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	rt, err := newRuntime(ctx, f, build)
	if err != nil {
		fmt.Fprintln(stderr, "hyg:", err)
		return 1
	}
	defer rt.Close(context.Background())
	err = proto.ServeStdio(ctx, stdin, stdout, rt)
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(stderr, "hyg:", err)
		return 1
	}
	return 0
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "Hypergravity (`hyg`) — environment-resident single-bash agent runtime")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  hyg daemon [flags]                Run full-duplex JSON-RPC / MCP over stdio")
	fmt.Fprintln(w, "  hyg exec [flags] <command>        Run one command directly")
	fmt.Fprintln(w, "  hyg wait [job-id] [seconds]       0-token wait for job/PID/timer over $HYPERGRAVITY_SOCK")
	fmt.Fprintln(w, "  hyg host-call METHOD [JSON]       Invoke host-authorized capability via $HYPERGRAVITY_SOCK")
	fmt.Fprintln(w, "  hyg probe                         Verify shell execution inside this environment")
	fmt.Fprintln(w, "  hyg version                       Print version and protocol")
}

func dispatchPluginShim(ctx context.Context, bind PluginBinder, name string, args []string) (int, bool) {
	shimEng, err := kernel.NewEngine(func(*kernel.CallContext) error { return nil }, bindPlugins(bind, nil)(nil))
	if err != nil {
		return 0, false
	}
	defer shimEng.Close(context.Background())
	return shimEng.DispatchShim(
		ctx,
		name,
		args,
		buildShimEnv(os.Getenv("HYPERGRAVITY_SOCK"), os.Getenv("HYPERGRAVITY_CALL_ID"), os.Stdin, os.Stdout, os.Stderr),
	)
}

// Run executes the Hypergravity CLI with caller-supplied plugins and optional CLI flags.
// BusyBox argv[0] shim dispatch is resolved dynamically from the registered plugins.
func Run(args []string, bind PluginBinder) int {
	if len(args) == 0 {
		usage(os.Stderr)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	base := filepath.Base(args[0])
	if base != "hyg" && base != "hypergravity" {
		if code, handled := dispatchPluginShim(ctx, bind, base, args[1:]); handled {
			return code
		}
	}

	if len(args) < 2 {
		usage(os.Stderr)
		return 2
	}

	switch args[1] {
	case "version", "--version", "-v":
		fmt.Printf("hyg %s (protocol %d)\n", Version, Protocol)
		return 0
	case "help", "--help", "-h":
		usage(os.Stdout)
		return 0
	case "probe":
		if err := job.Probe(); err != nil {
			fmt.Fprintln(os.Stderr, "hyg probe:", err)
			return 1
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
			"protocol": Protocol,
			"version":  Version,
			"platform": goruntime.GOOS + "-" + goruntime.GOARCH,
		})
		return 0
	case "daemon":
		return runDaemon(ctx, args[2:], bind, os.Stdin, os.Stdout, os.Stderr)
	case "exec":
		return runExec(ctx, args[2:], bind, os.Stdout, os.Stderr)
	default:
		sub := args[1]
		if sub == "wait" {
			sub = "await"
		}
		if code, handled := dispatchPluginShim(ctx, bind, sub, args[2:]); handled {
			return code
		}
		fmt.Fprintf(os.Stderr, "hyg: unknown subcommand %q\n", args[1])
		usage(os.Stderr)
		return 2
	}
}
