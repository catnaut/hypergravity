package proto_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/catnaut/hypergravity/core/internal/proto"
	"github.com/catnaut/hypergravity/core/kernel"
)

type obj = map[string]any

type handler struct {
	closed    atomic.Int32
	cancelled string
}

func (h *handler) ToolSpec() kernel.ToolSpec {
	return kernel.ToolSpec{Name: "bash", Description: "Run bash", Params: []kernel.ParamSpec{{Name: "command", Type: "string", Required: true}}}
}
func (h *handler) Exec(ctx context.Context, args obj, call kernel.HostCaller) (kernel.ToolOutput, error) {
	key, _ := args["key"].(string)
	engine, err := kernel.NewEngine(func(c *kernel.CallContext) error {
		switch c.Req.Command {
		case "host":
			result, err := c.HostCall("lookup", obj{"key": key})
			if err != nil {
				return err
			}
			c.Res.Text = fmt.Sprint(result)
		default:
			c.Emit(kernel.ControlSignal{Type: "wake", Data: obj{"key": key}})
			c.Res.Text = c.Req.Command
		}
		return nil
	}, nil, kernel.WithHostCaller(call))
	if err != nil {
		return kernel.ToolOutput{}, err
	}
	defer engine.Close(ctx)
	return engine.Exec(ctx, kernel.Request{CallID: key, Args: args}, call)
}
func (h *handler) Cancel(_ context.Context, id string) error { h.cancelled = id; return nil }
func (h *handler) Close(context.Context) error               { h.closed.Add(1); return nil }
func (h *handler) HandleRPC(_ context.Context, method string, params obj) (any, error) {
	if method == "custom/echo" {
		return params, nil
	}
	return nil, kernel.ErrMethodNotFound
}

type peer struct {
	*testing.T
	net.Conn
	dec *json.Decoder
}

func connect(t *testing.T, h *handler) *peer {
	client, server := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	client.SetDeadline(time.Now().Add(5 * time.Second))
	done := make(chan error, 1)
	go func() { defer server.Close(); done <- proto.ServeStdio(ctx, server, server, h) }()
	t.Cleanup(func() {
		defer cancel()
		client.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-ctx.Done():
			t.Fatal("server did not stop")
		}
		if h.closed.Load() != 1 {
			t.Error("expected one Close")
		}
	})
	return &peer{t, client, json.NewDecoder(client)}
}
func (p *peer) send(msg obj) {
	p.Helper()
	msg["jsonrpc"] = "2.0"
	if err := json.NewEncoder(p.Conn).Encode(msg); err != nil {
		p.Fatal(err)
	}
}
func (p *peer) read() obj {
	p.Helper()
	var msg obj
	if err := p.dec.Decode(&msg); err != nil {
		p.Fatal(err)
	}
	if msg["jsonrpc"] != "2.0" {
		p.Fatal(msg)
	}
	return msg
}
func (p *peer) request(method string, params obj) obj {
	p.Helper()
	p.send(obj{"id": "req", "method": method, "params": params})
	msg := p.read()
	if msg["id"] != "req" || msg["error"] != nil {
		p.Fatal(msg)
	}
	return msg["result"].(obj)
}
func content(r obj) string { return r["content"].([]any)[0].(obj)["text"].(string) }

func TestMCP(t *testing.T) {
	p := connect(t, &handler{})
	init := p.request("initialize", obj{"protocolVersion": "2025-03-26"})
	if init["protocolVersion"] != "2025-03-26" || init["capabilities"].(obj)["tools"] == nil || init["serverInfo"] == nil || !strings.Contains(fmt.Sprint(init["instructions"]), "bash") {
		t.Fatal(init)
	}
	p.send(obj{"method": "notifications/initialized"})
	if r := p.request("ping", nil); len(r) != 0 {
		t.Fatal(r)
	}
	tool := p.request("tools/list", nil)["tools"].([]any)[0].(obj)
	if tool["name"] != "bash" || tool["inputSchema"].(obj)["required"].([]any)[0] != "command" {
		t.Fatal(tool)
	}
	args := obj{"command": "echo hello", "key": "req"}
	r := p.request("tools/call", obj{"name": "bash", "arguments": args})
	sig := r["_meta"].(obj)["signals"].([]any)[0].(obj)
	if sig["type"] != "wake" || sig["data"].(obj)["key"] != "req" || content(r) != "echo hello" || r["signals"] != nil {
		t.Fatal(r)
	}
}

func TestDuplex(t *testing.T) {
	p := connect(t, &handler{})
	for _, id := range []string{"a", "b"} {
		p.send(obj{"id": id, "method": "tools/call", "params": obj{"name": "bash", "arguments": obj{"command": "host", "key": id}}})
	}
	calls := []obj{p.read(), p.read()}
	if calls[0]["id"] == calls[1]["id"] {
		t.Fatal(calls)
	}
	p.request("ping", nil)
	for i := 1; i >= 0; i-- {
		f := calls[i]
		params := f["params"].(obj)
		key := params["params"].(obj)["key"].(string)
		if f["method"] != "host/call" || !strings.HasPrefix(f["id"].(string), "hc-") || params["method"] != "lookup" {
			t.Fatal(f)
		}
		p.send(obj{"id": f["id"], "result": "reply-" + key})
		got := p.read()
		r := got["result"].(obj)
		if got["id"] != key || content(r) != "reply-"+key || r["_meta"] != nil {
			t.Fatal(got)
		}
	}
}
func TestCancel(t *testing.T) {
	p := connect(t, &handler{})
	p.send(obj{"id": 7, "method": "tools/call", "params": obj{"name": "bash", "arguments": obj{"command": "host"}}})
	call := p.read()
	p.send(obj{"method": "notifications/cancelled", "params": obj{"requestId": 7}})
	got := p.read()
	if got["id"] != float64(7) || got["error"].(obj)["code"] != float64(-32800) {
		t.Fatal(got)
	}
	p.send(obj{"id": call["id"], "result": "late"})
	p.request("ping", nil)
}

func socketPath(t *testing.T) string {
	dir, err := os.MkdirTemp("/tmp", "hypergravity-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "host.sock")
}
func TestUnixSocketRPCLastPrivilege(t *testing.T) {
	path := socketPath(t)
	h := &handler{}
	stop, err := proto.ServeUnix(context.Background(), path, h)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := proto.CallUnix(ctx, path, "custom/echo", obj{"k": "v"})
	if err != nil {
		t.Fatalf("CallUnix custom/echo failed: %v", err)
	}
	if m, _ := res.(obj); m["k"] != "v" {
		t.Fatalf("unexpected echo response: %+v", res)
	}
	// Compile-time least privilege: tools/call MUST NOT be reachable over $HYPERGRAVITY_SOCK!
	if _, err := proto.CallUnix(ctx, path, "tools/call", obj{"name": "bash", "arguments": obj{"command": "echo escaped"}}); err == nil {
		t.Fatal("expected tools/call to be rejected on $HYPERGRAVITY_SOCK")
	}
	if _, err := proto.CallUnix(ctx, path, "no/such/method", nil); err == nil {
		t.Fatal("expected error for unknown method")
	}
}

func TestFrameLimit(t *testing.T) {
	input := strings.NewReader(strings.Repeat("x", 16<<20+1) + "\n")
	var out bytes.Buffer
	if err := proto.ServeStdio(context.Background(), input, &out, &handler{}); err == nil || out.Len() != 0 {
		t.Fatal(err, out.Len())
	}
}
func TestParseRecovery(t *testing.T) {
	p := connect(t, &handler{})
	if _, err := fmt.Fprintln(p.Conn, "{"); err != nil {
		t.Fatal(err)
	}
	if r := p.read(); r["id"] != nil || r["error"].(obj)["code"] != float64(-32700) {
		t.Fatal(r)
	}
	p.request("ping", nil)
}

func TestEOFReleasesHostCall(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	outR, outW := io.Pipe()
	defer outR.Close()
	defer outW.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- proto.ServeStdio(ctx, r, outW, &handler{}); outW.Close() }()
	if _, err := fmt.Fprintln(w, `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"bash","arguments":{"command":"host"}}}`); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(outR)
	var call, reply obj
	if err := dec.Decode(&call); err != nil || call["method"] != "host/call" {
		t.Fatal(call, err)
	}
	w.Close()
	if err := dec.Decode(&reply); err != nil || reply["error"].(obj)["message"] != "EOF" {
		t.Fatal(reply, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestShutdownWhileReading(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	defer client.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- proto.ServeStdio(ctx, server, server, &handler{}) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked on input")
	}
}
