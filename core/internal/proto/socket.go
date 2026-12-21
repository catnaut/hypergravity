package proto

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/catnaut/hypergravity/core/kernel"
)

// ServeUnix serves local child-shim plugin RPCs (`imgcat`, `alarm`, `await`, `host-call`)
// over the session Unix domain socket (`$HYPERGRAVITY_SOCK`) using newline-delimited JSON-RPC.
//
// Compile-time least privilege: accepts ONLY RPCHandler (never Handler), so child processes
// inside bash physically cannot invoke `tools/call` or `hypergravity/cancel` over `$HYPERGRAVITY_SOCK`.
func ServeUnix(ctx context.Context, path string, h RPCHandler) (func() error, error) {
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = ln.Close()
		return nil, err
	}

	srvCtx, cancelSrv := context.WithCancel(ctx)
	stopClose := context.AfterFunc(srvCtx, func() { _ = ln.Close() })
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.AcceptUnix()
			if err != nil {
				if srvCtx.Err() != nil || errors.Is(err, net.ErrClosed) {
					return
				}
				time.Sleep(10 * time.Millisecond)
				continue
			}
			wg.Add(1)
			go func(c *net.UnixConn) {
				defer wg.Done()
				defer c.Close()
				serveUnixConn(srvCtx, c, h)
			}(conn)
		}
	}()

	var once sync.Once
	var stopErr error
	return func() error {
		once.Do(func() {
			cancelSrv()
			stopClose()
			if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				stopErr = err
			}
			wg.Wait()
		})
		return stopErr
	}, nil
}

func serveUnixConn(ctx context.Context, c *net.UnixConn, h RPCHandler) {
	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()
	stopWatch := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stopWatch()

	sc := scanner(c)
	if !sc.Scan() {
		if errors.Is(sc.Err(), bufio.ErrTooLong) {
			writeUnixResp(c, response(nil, nil, &rpcError{-32600, "Request too large"}))
		}
		return
	}
	f, rpcErr := parse(sc.Bytes())
	if rpcErr != nil {
		writeUnixResp(c, response(nil, nil, rpcErr))
		return
	}
	if f.ID == nil || f.Method == "" {
		return
	}
	var p object
	if len(f.Params) > 0 && json.Unmarshal(f.Params, &p) != nil {
		writeUnixResp(c, response(f.ID, nil, &rpcError{-32602, "Invalid params"}))
		return
	}
	if p == nil {
		p = object{}
	}
	res, err := h.HandleRPC(connCtx, f.Method, p)
	if errors.Is(err, kernel.ErrMethodNotFound) {
		err = &rpcError{-32601, "Method not found"}
	}
	writeUnixResp(c, response(f.ID, res, err))
}

func writeUnixResp(w io.Writer, msg object) {
	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}
	_, _ = w.Write(append(raw, '\n'))
}

// CallUnix invokes a single plugin JSON-RPC method on the session Unix socket (`$HYPERGRAVITY_SOCK`).
func CallUnix(ctx context.Context, sockPath, method string, params map[string]any) (any, error) {
	msg := object{
		"jsonrpc": "2.0",
		"id":      "c",
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	rawReq, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	defer conn.Close()
	stopWatch := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopWatch()

	if _, err := conn.Write(append(rawReq, '\n')); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	sc := scanner(conn)
	if !sc.Scan() {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if sc.Err() != nil {
			return nil, sc.Err()
		}
		return nil, io.EOF
	}
	f, rpcErr := parse(sc.Bytes())
	if rpcErr != nil {
		return nil, rpcErr
	}
	return f.value()
}
