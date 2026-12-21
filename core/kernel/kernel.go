// Package kernel provides Hypergravity's domain-agnostic single-bash plugin microkernel.
// External callers can compose built-in or custom plugins and build a single static binary.
package kernel

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
)

// Order controls deterministic Koa-style onion middleware placement:
// OrderOuter wraps OrderMiddle wraps OrderInner wraps leaf.
// Before leaf: Outer -> Middle -> Inner -> leaf.
// After leaf:  leaf -> Inner -> Middle -> Outer.
type Order int

const (
	OrderOuter Order = iota
	OrderMiddle
	OrderInner
)

// ContentBlock is a generic payload block returned to the caller.
type ContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// ControlSignal is a structured out-of-band signal emitted from the environment to the outer loop.
type ControlSignal struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data,omitempty"`
}

// ToolOutput is the normalized wire result of one bash tool invocation.
type ToolOutput struct {
	Content []ContentBlock  `json:"content"`
	IsError bool            `json:"isError,omitempty"`
	Signals []ControlSignal `json:"signals,omitempty"`
}

// HostCaller invokes a host-authorized capability over a full-duplex transport without
// placing host credentials inside the sandbox.
type HostCaller func(ctx context.Context, method string, params map[string]any) (any, error)

// ShimEnv gives a plugin's BusyBox CLI shim access to stdio and the session $HYPERGRAVITY_SOCK RPCs.
type ShimEnv struct {
	Sock    string
	CallID  string
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	CallRPC func(ctx context.Context, method string, params map[string]any) (any, error)
}

// ShimFunc executes when a plugin's BusyBox symlink shim is invoked inside bash.
type ShimFunc func(ctx context.Context, args []string, env ShimEnv) int

// RPCContext provides plugin-registered daemon RPC handlers access to engine capabilities
// and the active CallContext (resolved automatically from params["call_id"], or nil if inactive).
type RPCContext struct {
	Ctx    context.Context
	Engine *Engine
	Call   *CallContext
}

// RPCHandler handles a plugin-registered JSON-RPC method (e.g. `hypergravity/imgcat`, `hypergravity/alarm`, `hypergravity/wait`, `hypergravity/host_call`).
type RPCHandler func(c *RPCContext, params map[string]any) (any, error)

var (
	ErrHostCallUnsupported = errors.New("host/call is not supported by the current transport")
	ErrNextCalledTwice     = errors.New("middleware called next() more than once")
	ErrMethodNotFound      = errors.New("method not found")
)

// ParamSpec declares an optional parameter contributed by a plugin to the bash tool schema.
type ParamSpec struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Description string `json:"description"`
	Required    bool   `json:"required,omitempty"`
}

// ToolSpec describes the single composable `bash` tool exposed by the kernel.
type ToolSpec struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	EnvNote     string      `json:"envNote,omitempty"`
	Params      []ParamSpec `json:"params"`
}

// SystemPrompt returns the minimal, plugin-composed system prompt exposed via MCP initialize.instructions.
func (s ToolSpec) SystemPrompt() string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are a coding agent with a single `%s` tool.", s.Name)
	if s.Description != "" {
		b.WriteString("\n\n")
		b.WriteString(s.Description)
	}
	if s.EnvNote != "" {
		b.WriteString("\n\n")
		b.WriteString(s.EnvNote)
	}
	return b.String()
}

func (s ToolSpec) InputSchema() map[string]any {
	props := make(map[string]any, len(s.Params))
	var required []string
	for _, p := range s.Params {
		props[p.Name] = map[string]any{"type": p.Type, "description": p.Description}
		if p.Required {
			required = append(required, p.Name)
		}
	}
	schema := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// Request carries the execution parameters for one bash call.
type Request struct {
	CallID       string
	Command      string
	Args         map[string]any
	Cwd          string
	Env          map[string]string
	WaitS        float64
	Deadline     float64
	Detach       bool
	MaxLogBytes  int
	PreviewBytes int
}

// Result carries the domain-agnostic execution result shaped by the middleware chain.
type Result struct {
	JobID    string
	Detached bool
	ExitCode *int
	LogPath  string
	RawBytes int64
	ElapsedS float64
	Text     string
	Banners  []string
	Footers  []string
	Blocks   []ContentBlock
	Signals  []ControlSignal
	IsError  bool
}

// CallContext flows through the single ordered onion middleware chain.
type CallContext struct {
	Ctx context.Context
	Req Request
	Res Result

	mu       sync.Mutex
	sealed   bool
	values   map[string]any
	hostCall HostCaller
	onSignal func(ControlSignal)
}

func (c *CallContext) seal() {
	c.mu.Lock()
	c.sealed = true
	c.mu.Unlock()
}

func (c *CallContext) Set(key string, val any) {
	c.mu.Lock()
	if c.values == nil {
		c.values = make(map[string]any)
	}
	c.values[key] = val
	c.mu.Unlock()
}

func (c *CallContext) Get(key string) (any, bool) {
	c.mu.Lock()
	v, ok := c.values[key]
	c.mu.Unlock()
	return v, ok
}

func (c *CallContext) Emit(sig ControlSignal) {
	c.mu.Lock()
	if c.sealed {
		c.mu.Unlock()
		return
	}
	c.Res.Signals = append(c.Res.Signals, sig)
	sink := c.onSignal
	c.mu.Unlock()
	if sink != nil {
		sink(sig)
	}
}

func (c *CallContext) AppendBlock(b ContentBlock) {
	c.mu.Lock()
	if c.sealed {
		c.mu.Unlock()
		return
	}
	c.Res.Blocks = append(c.Res.Blocks, b)
	c.mu.Unlock()
}

func (c *CallContext) HostCall(method string, params map[string]any) (any, error) {
	return c.HostCallContext(c.Ctx, method, params)
}

// HostCallContext invokes the call's HostCaller bound to both ctx and the owning call's context.
func (c *CallContext) HostCallContext(ctx context.Context, method string, params map[string]any) (any, error) {
	if c.hostCall == nil {
		return nil, ErrHostCallUnsupported
	}
	if ctx == nil {
		ctx = c.Ctx
	} else if c.Ctx != nil && ctx != c.Ctx {
		merged, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(c.Ctx, cancel)
		defer stop()
		ctx = merged
	}
	return c.hostCall(ctx, method, params)
}

type Next func(*CallContext) error
type Middleware func(c *CallContext, next Next) error

type orderedMiddleware struct {
	order Order
	fn    Middleware
}

// Plugin registers parameters, shims, RPC methods, middleware, and cleanup hooks.
type Plugin interface {
	Name() string
	Register(h *Hooks)
}

type PluginFunc struct {
	PluginName string
	Fn         func(h *Hooks)
}

func (p PluginFunc) Name() string      { return p.PluginName }
func (p PluginFunc) Register(h *Hooks) { p.Fn(h) }

// Hooks is passed to each plugin's Register method during startup.
type Hooks struct {
	params       map[string]ParamSpec
	paramOrder   []string
	shims        map[string]ShimFunc
	rpcs         map[string]RPCHandler
	descriptions []string
	middlewares  []orderedMiddleware
	onClose      []func(context.Context) error
	err          error
}

func (h *Hooks) AddParam(p ParamSpec) {
	if h.err != nil {
		return
	}
	if p.Name == "" || p.Name == "command" {
		h.err = fmt.Errorf("invalid or reserved param name %q", p.Name)
		return
	}
	if _, exists := h.params[p.Name]; exists {
		h.err = fmt.Errorf("duplicate plugin param %q", p.Name)
		return
	}
	h.params[p.Name] = p
	h.paramOrder = append(h.paramOrder, p.Name)
}

func (h *Hooks) AddShim(name string, fn ShimFunc) {
	if h.err != nil {
		return
	}
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") || fn == nil {
		h.err = fmt.Errorf("invalid shim %q", name)
		return
	}
	if _, exists := h.shims[name]; exists {
		h.err = fmt.Errorf("duplicate plugin shim %q", name)
		return
	}
	h.shims[name] = fn
}

func (h *Hooks) OnRPC(method string, fn RPCHandler) {
	if h.err != nil {
		return
	}
	if method == "" || fn == nil {
		h.err = fmt.Errorf("invalid RPC handler %q", method)
		return
	}
	if _, exists := h.rpcs[method]; exists {
		h.err = fmt.Errorf("duplicate RPC handler %q", method)
		return
	}
	h.rpcs[method] = fn
}

func (h *Hooks) AddDescription(line string) {
	if line != "" {
		h.descriptions = append(h.descriptions, line)
	}
}

func (h *Hooks) Use(order Order, fn Middleware) {
	if fn != nil {
		h.middlewares = append(h.middlewares, orderedMiddleware{order: order, fn: fn})
	}
}

func (h *Hooks) OnClose(fn func(context.Context) error) {
	if fn != nil {
		h.onClose = append(h.onClose, fn)
	}
}

// Engine is the domain-agnostic microkernel owning one composed `bash` tool.
type Engine struct {
	Spec ToolSpec

	shims    map[string]ShimFunc
	shimList []string
	rpcs     map[string]RPCHandler
	chain    Next
	onClose  []func(context.Context) error
	hostCall HostCaller
	onSignal func(ControlSignal)

	callsMu     sync.RWMutex
	activeCalls map[string]*CallContext
}

type EngineOption func(*Engine)

func WithHostCaller(fn HostCaller) EngineOption          { return func(e *Engine) { e.hostCall = fn } }
func WithSignalSink(fn func(ControlSignal)) EngineOption { return func(e *Engine) { e.onSignal = fn } }
func WithEnvNote(note string) EngineOption {
	return func(e *Engine) { e.Spec.EnvNote = strings.TrimSpace(note) }
}

func NewEngine(leaf Next, plugins []Plugin, opts ...EngineOption) (*Engine, error) {
	if leaf == nil {
		return nil, errors.New("missing leaf executor")
	}
	h := &Hooks{
		params: make(map[string]ParamSpec),
		shims:  make(map[string]ShimFunc),
		rpcs:   make(map[string]RPCHandler),
	}
	seenNames := make(map[string]struct{}, len(plugins))
	for _, p := range plugins {
		if p == nil {
			continue
		}
		name := p.Name()
		if name == "" {
			return nil, errors.New("plugin has empty name")
		}
		if _, dup := seenNames[name]; dup {
			return nil, fmt.Errorf("duplicate plugin name %q", name)
		}
		seenNames[name] = struct{}{}
		p.Register(h)
		if h.err != nil {
			return nil, fmt.Errorf("plugin %q: %w", name, h.err)
		}
	}

	params := []ParamSpec{{Name: "command", Type: "string", Description: "Shell command to execute", Required: true}}
	for _, name := range h.paramOrder {
		params = append(params, h.params[name])
	}
	desc := "Run a bash command."
	if len(h.descriptions) > 0 {
		desc += "\n" + strings.Join(h.descriptions, "\n")
	}

	sorted := h.middlewares
	slices.SortStableFunc(sorted, func(a, b orderedMiddleware) int {
		return cmp.Compare(a.order, b.order)
	})

	shimList := make([]string, 0, len(h.shims))
	for name := range h.shims {
		shimList = append(shimList, name)
	}
	slices.Sort(shimList)

	e := &Engine{
		Spec:        ToolSpec{Name: "bash", Description: desc, Params: params},
		shims:       h.shims,
		shimList:    shimList,
		rpcs:        h.rpcs,
		onClose:     h.onClose,
		activeCalls: make(map[string]*CallContext),
	}
	e.chain = func(c *CallContext) error {
		idx := -1
		var dispatch func(i int, cc *CallContext) error
		dispatch = func(i int, cc *CallContext) error {
			if i <= idx {
				return ErrNextCalledTwice
			}
			idx = i
			if i >= len(sorted) {
				// Scope activeCalls strictly to leaf execution and seal cc on exit so
				// post-leaf middleware (Output, Meter) never races with late child RPCs.
				if cc.Req.CallID != "" {
					e.callsMu.Lock()
					e.activeCalls[cc.Req.CallID] = cc
					e.callsMu.Unlock()
					defer func() {
						e.callsMu.Lock()
						delete(e.activeCalls, cc.Req.CallID)
						e.callsMu.Unlock()
						cc.seal()
					}()
				} else {
					defer cc.seal()
				}
				return leaf(cc)
			}
			return sorted[i].fn(cc, func(nextCtx *CallContext) error {
				return dispatch(i+1, nextCtx)
			})
		}
		return dispatch(0, c)
	}
	for _, opt := range opts {
		opt(e)
	}
	return e, nil
}

func (e *Engine) Shims() []string { return slices.Clone(e.shimList) }

// DispatchShim executes a plugin-registered BusyBox shim by argv[0] basename.
func (e *Engine) DispatchShim(ctx context.Context, name string, args []string, env ShimEnv) (int, bool) {
	fn, ok := e.shims[name]
	if !ok {
		return 0, false
	}
	return fn(ctx, args, env), true
}

// HandleRPC dispatches a plugin-registered daemon RPC method. Returns ErrMethodNotFound
// if no enabled plugin registered the method (true unplugging). If params["call_id"]
// matches an in-flight Exec call, RPCContext.Call is populated with that CallContext.
func (e *Engine) HandleRPC(ctx context.Context, method string, params map[string]any) (any, error) {
	fn, ok := e.rpcs[method]
	if !ok {
		return nil, ErrMethodNotFound
	}
	var cc *CallContext
	if callID, _ := params["call_id"].(string); callID != "" {
		e.callsMu.RLock()
		cc = e.activeCalls[callID]
		e.callsMu.RUnlock()
	}
	return fn(&RPCContext{Ctx: ctx, Engine: e, Call: cc}, params)
}

func (e *Engine) Exec(ctx context.Context, req Request, hostCall HostCaller) (ToolOutput, error) {
	if err := ctx.Err(); err != nil {
		return ToolOutput{}, err
	}
	if req.Command == "" {
		found := false
		for _, k := range []string{"command", "cmd", "script"} {
			if cmd, ok := req.Args[k].(string); ok {
				req.Command = cmd
				found = true
				break
			}
		}
		if !found {
			return ToolOutput{}, errors.New("command must be a string")
		}
	}
	if req.Env == nil {
		req.Env = map[string]string{}
	} else {
		req.Env = maps.Clone(req.Env)
	}
	if hostCall == nil {
		hostCall = e.hostCall
	}

	cc := &CallContext{
		Ctx:      ctx,
		Req:      req,
		hostCall: hostCall,
		onSignal: e.onSignal,
	}

	if err := e.chain(cc); err != nil {
		return ToolOutput{}, err
	}

	cc.mu.Lock()
	defer cc.mu.Unlock()
	out := ToolOutput{IsError: cc.Res.IsError, Signals: cc.Res.Signals}
	parts := append(cc.Res.Banners, cc.Res.Text)
	var nonEmpty []string
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	if len(nonEmpty) > 0 {
		out.Content = append(out.Content, ContentBlock{Type: "text", Text: strings.Join(nonEmpty, "\n")})
	}
	for _, f := range cc.Res.Footers {
		if f != "" {
			out.Content = append(out.Content, ContentBlock{Type: "text", Text: f})
		}
	}
	out.Content = append(out.Content, cc.Res.Blocks...)
	if len(out.Content) == 0 {
		out.Content = []ContentBlock{{Type: "text"}}
	}
	return out, nil
}

func (e *Engine) Close(ctx context.Context) error {
	var errs []error
	for _, fn := range e.onClose {
		if err := fn(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
