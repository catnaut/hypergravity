package plugins

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/catnaut/hypergravity/core/kernel"
)

const (
	hostTokenKey = "host-call.token"
	hostTokenEnv = "HYPERGRAVITY_HOST_TOKEN"
)

// HostCall registers the `allow_host_call` tool parameter (default false),
// the `host-call` BusyBox shim, and the `hypergravity/host_call` daemon RPC.
//
// By default (`allow_host_call` omitted or false), no token is minted and
// `hypergravity/host_call` is rejected for that call so untrusted child processes
// (e.g. `npm install`, `pytest`) inheriting `$HYPERGRAVITY_SOCK` cannot impersonate
// the agent. Only when `allow_host_call: true` is passed does OrderOuter mint
// a 32-byte single-call random token injected via `HYPERGRAVITY_HOST_TOKEN` and verified
// with constant-time comparison against the active call's token.
func HostCall() kernel.Plugin {
	return kernel.PluginFunc{PluginName: "host-call", Fn: func(h *kernel.Hooks) {
		h.AddParam(kernel.ParamSpec{
			Name:        "allow_host_call",
			Type:        "boolean",
			Description: "Set true to authorize host-call inside this bash command (default: false).",
		})
		h.AddShim("host-call", runHostCallShim)
		h.Use(kernel.OrderOuter, func(c *kernel.CallContext, next kernel.Next) error {
			allowed := false
			if raw, exists := c.Req.Args["allow_host_call"]; exists && raw != nil {
				b, ok := raw.(bool)
				if !ok {
					return errors.New("allow_host_call must be a boolean")
				}
				allowed = b
			}
			if allowed {
				var buf [32]byte
				if _, err := rand.Read(buf[:]); err != nil {
					return fmt.Errorf("host-call: failed to mint token: %w", err)
				}
				tok := hex.EncodeToString(buf[:])
				c.Set(hostTokenKey, tok)
				c.Req.Env[hostTokenEnv] = tok
			}
			return next(c)
		})
		h.OnRPC("hypergravity/host_call", func(c *kernel.RPCContext, params map[string]any) (any, error) {
			if c.Call == nil {
				return nil, errors.New("host-call: call is not active")
			}
			v, ok := c.Call.Get(hostTokenKey)
			expected, _ := v.(string)
			if !ok || expected == "" {
				return nil, errors.New("host-call is not authorized for this command (pass allow_host_call=true)")
			}
			token, _ := params["token"].(string)
			if subtle.ConstantTimeCompare([]byte(token), []byte(expected)) != 1 {
				return nil, errors.New("host-call: invalid or missing token")
			}
			method, _ := params["method"].(string)
			callParams, _ := params["params"].(map[string]any)
			if method == "" {
				return nil, errors.New("missing method")
			}
			return c.Call.HostCallContext(c.Ctx, method, callParams)
		})
	}}
}

func runHostCallShim(ctx context.Context, args []string, env kernel.ShimEnv) int {
	if env.Sock == "" {
		fmt.Fprintln(env.Stderr, "hyg host-call: HYPERGRAVITY_SOCK is not set")
		return 1
	}
	if len(args) < 1 {
		fmt.Fprintln(env.Stderr, "usage: host-call <method> [json-params]")
		return 2
	}
	params := map[string]any{}
	if len(args) >= 2 && strings.TrimSpace(args[1]) != "" {
		if err := json.Unmarshal([]byte(args[1]), &params); err != nil {
			fmt.Fprintln(env.Stderr, "hyg host-call: invalid JSON params:", err)
			return 2
		}
	}
	res, err := env.CallRPC(ctx, "hypergravity/host_call", map[string]any{
		"call_id": env.CallID,
		"token":   os.Getenv(hostTokenEnv),
		"method":  args[0],
		"params":  params,
	})
	if err != nil {
		fmt.Fprintln(env.Stderr, "hyg host-call:", err)
		return 1
	}
	_ = json.NewEncoder(env.Stdout).Encode(res)
	return 0
}
