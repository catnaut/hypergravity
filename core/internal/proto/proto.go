// Package proto serves newline-delimited JSON-RPC over a bidirectional stream.
package proto

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/catnaut/hypergravity/core/kernel"
)

// ServerVersion is reported in MCP initialize serverInfo.version.
var ServerVersion = "dev"

type Handler interface {
	ToolSpec() kernel.ToolSpec
	Exec(ctx context.Context, args map[string]any, hostCall kernel.HostCaller) (kernel.ToolOutput, error)
	Cancel(ctx context.Context, id string) error
	Close(ctx context.Context) error
}

// RPCHandler is the minimal interface exposed to local child-shim plugins over `$HYPERGRAVITY_SOCK`.
type RPCHandler interface {
	HandleRPC(ctx context.Context, method string, params map[string]any) (any, error)
}

type object = map[string]any
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("rpc %d: %s", e.Code, e.Message) }

type frame struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

func parse(line []byte) (frame, *rpcError) {
	var f frame
	if err := json.Unmarshal(line, &f); err != nil {
		var syn *json.SyntaxError
		if errors.As(err, &syn) {
			return frame{}, &rpcError{-32700, "Parse error"}
		}
		return frame{}, &rpcError{-32600, "Invalid Request"}
	}
	if f.Version != "2.0" {
		return frame{}, &rpcError{-32600, "Invalid Request"}
	}
	return f, nil
}

func (f frame) value() (any, error) {
	if f.Error != nil {
		return nil, f.Error
	}
	var v any
	err := json.Unmarshal(f.Result, &v)
	return v, err
}

func response(id json.RawMessage, result any, err error) object {
	msg := object{"jsonrpc": "2.0", "id": id}
	if err == nil {
		msg["result"] = result
		return msg
	}
	var e *rpcError
	if !errors.As(err, &e) {
		code := -32603
		if errors.Is(err, context.Canceled) {
			code = -32800
		}
		e = &rpcError{code, err.Error()}
	}
	msg["error"] = e
	return msg
}

func dispatch(ctx context.Context, h Handler, f frame, call kernel.HostCaller) (any, error) {
	var p object
	if len(f.Params) > 0 && json.Unmarshal(f.Params, &p) != nil {
		return nil, &rpcError{-32602, "Invalid params"}
	}
	if p == nil {
		p = object{}
	}
	switch f.Method {
	case "initialize":
		version, _ := p["protocolVersion"].(string)
		if version == "" {
			version = "2025-11-25"
		}
		return object{
			"protocolVersion": version,
			"capabilities":    object{"tools": object{}},
			"serverInfo":      object{"name": "hypergravity", "version": ServerVersion, "maxFrameBytes": frameLimit()},
			"instructions":    h.ToolSpec().SystemPrompt(),
		}, nil
	case "ping":
		return object{}, nil
	case "tools/list":
		spec := h.ToolSpec()
		return object{"tools": []object{{"name": spec.Name, "description": spec.Description, "inputSchema": spec.InputSchema()}}}, nil
	case "tools/call":
		if p["name"] != h.ToolSpec().Name {
			return nil, &rpcError{-32602, "Unknown tool"}
		}
		args := object{}
		if v, exists := p["arguments"]; exists && v != nil {
			var ok bool
			args, ok = v.(object)
			if !ok {
				return nil, &rpcError{-32602, "Expected arguments object"}
			}
		}
		out, err := h.Exec(ctx, args, call)
		if err != nil {
			return nil, err
		}
		if out.Content == nil {
			out.Content = []kernel.ContentBlock{}
		}
		result := object{"content": out.Content, "isError": out.IsError}
		if len(out.Signals) > 0 {
			result["_meta"] = object{"signals": out.Signals}
		}
		return result, nil
	case "hypergravity/cancel":
		id, _ := p["id"].(string)
		if id == "" {
			return nil, &rpcError{-32602, "Missing id"}
		}
		return object{}, h.Cancel(ctx, id)
	default:
		if rh, ok := h.(RPCHandler); ok {
			res, err := rh.HandleRPC(ctx, f.Method, p)
			if errors.Is(err, kernel.ErrMethodNotFound) {
				return nil, &rpcError{-32601, "Method not found"}
			}
			return res, err
		}
		return nil, &rpcError{-32601, "Method not found"}
	}
}
