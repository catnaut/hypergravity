package proto

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

// MaxFrameBytes is the maximum JSON-RPC frame size in bytes (configurable via --max-frame-bytes).
var MaxFrameBytes = 16 << 20

func frameLimit() int {
	if MaxFrameBytes <= 0 {
		return 16 << 20
	}
	return MaxFrameBytes
}

func scanner(r io.Reader) *bufio.Scanner {
	s := bufio.NewScanner(r)
	s.Buffer(nil, frameLimit()+1)
	return s
}

type stream struct {
	writeMu sync.Mutex
	w       io.Writer
	fail    context.CancelCauseFunc
	closed  chan struct{}
	seq     atomic.Uint64
	pending sync.Map // reverse request ID -> chan frame
	active  sync.Map // forward request ID -> context.CancelFunc
	workers sync.WaitGroup
}

func (s *stream) send(msg object) error {
	_, isReq := msg["method"]
	raw, err := json.Marshal(msg)
	if err != nil {
		if isReq {
			return err
		}
		id, _ := msg["id"].(json.RawMessage)
		raw, err = json.Marshal(response(id, nil, &rpcError{-32603, "failed to encode response: " + err.Error()}))
		if err != nil {
			return err
		}
	}
	limit := frameLimit()
	if len(raw) > limit {
		// For outbound reverse requests (e.g. host/call), return an error directly instead of
		// writing an id:null error frame and leaving s.call() waiting forever.
		if isReq {
			return fmt.Errorf("outbound request exceeded %d byte frame limit", limit)
		}
		id, _ := msg["id"].(json.RawMessage)
		raw, _ = json.Marshal(response(id, nil, &rpcError{-32603, fmt.Sprintf("response exceeded %d byte frame limit", limit)}))
	}
	raw = append(raw, '\n')
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.w.Write(raw)
	if err != nil {
		s.fail(err)
	}
	return err
}

func (s *stream) call(ctx context.Context, method string, params object) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-s.closed:
		return nil, io.EOF
	default:
	}
	id := fmt.Sprintf("hc-%d", s.seq.Add(1))
	pendingKey := `"` + id + `"`
	ch := make(chan frame, 1)
	s.pending.Store(pendingKey, ch)
	defer s.pending.Delete(pendingKey)
	if err := s.send(object{"jsonrpc": "2.0", "id": id, "method": "host/call", "params": object{"method": method, "params": params}}); err != nil {
		return nil, err
	}
	select {
	case f := <-ch:
		return f.value()
	case <-ctx.Done():
		select {
		case <-s.closed:
			return nil, io.EOF
		default:
			return nil, ctx.Err()
		}
	case <-s.closed:
		// The final reply can be immediately followed by EOF.
		select {
		case f := <-ch:
			return f.value()
		default:
			return nil, io.EOF
		}
	}
}

func (s *stream) route(ctx context.Context, h Handler, f frame) {
	if f.Method == "" {
		if ch, ok := s.pending.LoadAndDelete(string(f.ID)); ok {
			ch.(chan frame) <- f
		}
		return
	}
	if f.ID == nil {
		if f.Method == "notifications/cancelled" {
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(f.Params, &p) == nil {
				if cancel, ok := s.active.Load(string(p.RequestID)); ok {
					cancel.(context.CancelFunc)()
				}
			}
		}
		return
	}
	key := string(f.ID)
	ctx, cancel := context.WithCancel(ctx)
	s.active.Store(key, cancel)
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		defer cancel()
		result, err := dispatch(ctx, h, f, s.call)
		s.active.Delete(key)
		_ = s.send(response(f.ID, result, err))
	}()
}

// ServeStdio serves full-duplex newline-delimited JSON-RPC over a single session stream
// and closes h on exit.
func ServeStdio(ctx context.Context, r io.Reader, w io.Writer, h Handler) error {
	err := serveStream(ctx, r, w, h)
	return errors.Join(err, h.Close(context.WithoutCancel(ctx)))
}

func serveStream(ctx context.Context, r io.Reader, w io.Writer, h Handler) error {
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()
	s := &stream{w: w, fail: fail, closed: make(chan struct{})}
	lines := make(chan []byte)
	go func() {
		defer close(lines)
		in := scanner(r)
		for in.Scan() {
			select {
			case lines <- append([]byte(nil), in.Bytes()...):
			case <-ctx.Done():
				return
			}
		}
		if in.Err() != nil {
			fail(in.Err())
		}
	}()
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case line, ok := <-lines:
			if !ok {
				break loop
			}
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			f, e := parse(line)
			if e != nil {
				_ = s.send(response(nil, nil, e))
				continue
			}
			s.route(workCtx, h, f)
		}
	}
	close(s.closed)
	cancelWork()
	s.workers.Wait()
	return context.Cause(ctx)
}
