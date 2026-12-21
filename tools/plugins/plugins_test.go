package plugins

import (
	"context"
	"encoding/base64"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/catnaut/hypergravity/core/kernel"
)

func engine(t *testing.T, leaf kernel.Next, ps ...kernel.Plugin) *kernel.Engine {
	t.Helper()
	e, err := kernel.NewEngine(leaf, ps)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func run(t *testing.T, e *kernel.Engine, args map[string]any) kernel.ToolOutput {
	t.Helper()
	out, err := e.Exec(context.Background(), kernel.Request{CallID: "c1", Command: "true", Args: args}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDefaults(t *testing.T) {
	e := engine(t, func(c *kernel.CallContext) error {
		if c.Req.WaitS != 120 || !c.Req.Detach {
			t.Fatal(c.Req)
		}
		code := 0
		c.Res.ExitCode = &code
		c.Res.ElapsedS = .21
		return nil
	}, Defaults(Options{}, nil)...)
	if len(e.Spec.Params) != 3 || e.Spec.Params[1].Name != "timeout_s" || e.Spec.Params[2].Name != "allow_host_call" || len(e.Shims()) != 4 {
		t.Fatal(e.Spec, e.Shims())
	}
	if out := run(t, e, nil); out.Content[0].Text != "[exit=0 | 0.2s]" {
		t.Fatal(out)
	}
	ps := Defaults(Options{NoTimeoutParam: true, NoDetach: true, NoImgcat: true, NoAlarm: true, NoAwait: true, NoHostCall: true, NoMeter: true, DefaultTimeoutS: 7}, nil)
	if len(ps) != 2 || ps[0].Name() != "timeout" || ps[1].Name() != "output" {
		t.Fatal(ps)
	}
	eNoParam := engine(t, func(c *kernel.CallContext) error {
		if c.Req.WaitS != 7 || c.Req.Env["HYPERGRAVITY_TIMEOUT_S"] != "7" {
			t.Fatalf("expected default timeout 7, got %v %q", c.Req.WaitS, c.Req.Env["HYPERGRAVITY_TIMEOUT_S"])
		}
		return nil
	}, ps...)
	if len(eNoParam.Spec.Params) != 1 || eNoParam.Spec.Params[0].Name != "command" {
		t.Fatalf("expected timeout_s omitted, got %+v", eNoParam.Spec.Params)
	}
	run(t, eNoParam, map[string]any{"timeout_s": 999})
}

func TestTimeoutDetach(t *testing.T) {
	for _, tc := range []struct {
		arg  any
		want float64
		env  string
	}{
		{nil, 2, "2"}, {0, 2, "2"}, {-1, 2, "2"}, {math.NaN(), 2, "2"}, {.25, .25, "0.25"}, {100, 3, "3"},
	} {
		e := engine(t, func(c *kernel.CallContext) error {
			if c.Req.WaitS != tc.want || c.Req.Env["HYPERGRAVITY_TIMEOUT_S"] != tc.env || !c.Req.Detach || c.Req.Deadline != 30 {
				t.Fatal(c.Req)
			}
			c.Res = kernel.Result{Detached: true, JobID: "j1", LogPath: "/log", Text: "working"}
			return nil
		}, Meter(), Detach(30), Timeout(2, 3))
		out := run(t, e, map[string]any{"timeout_s": tc.arg})
		if out.Content[0].Text != "[detached job=j1 log=/log]\nworking" || out.Content[1].Text != "[0.0s | detached]" {
			t.Fatal(out)
		}
	}
}

func TestAlarmRPC(t *testing.T) {
	var seen []kernel.ControlSignal
	var e *kernel.Engine
	var err error
	e, err = kernel.NewEngine(func(c *kernel.CallContext) error {
		args := []string{"2.5", "--job", "abc", "--pid", "42", "check", "this"}
		if c.Req.Args["clear"] == true {
			args = []string{"clear"}
		}
		payload, err := ParseAlarmPayload(args)
		if err != nil {
			return err
		}
		payload["call_id"] = c.Req.CallID
		_, err = e.HandleRPC(c.Ctx, "hypergravity/alarm", payload)
		return err
	}, []kernel.Plugin{Alarm()}, kernel.WithSignalSink(func(s kernel.ControlSignal) { seen = append(seen, s) }))
	if err != nil {
		t.Fatal(err)
	}
	wake := run(t, e, nil)
	clear := run(t, e, map[string]any{"clear": true})
	want := []kernel.ControlSignal{{Type: "wake", Data: map[string]any{"after_s": 2.5, "job": "abc", "pid": 42, "note": "check this"}}, {Type: "clear_wake"}}
	if !reflect.DeepEqual(seen, want) || !reflect.DeepEqual(wake.Signals, want[:1]) || !reflect.DeepEqual(clear.Signals, want[1:]) {
		t.Fatal(seen, wake, clear)
	}
	for _, args := range [][]string{nil, {"clear", "1"}, {"-1"}, {"NaN"}, {"Inf"}, {"1", "--job"}, {"1", "--pid", "0"}, {"1", "--bad", "7"}} {
		if _, err := ParseAlarmPayload(args); err == nil {
			t.Fatal(args)
		}
	}
}

const png = "\x89PNG\r\n\x1a\n"
const jpeg = "\xff\xd8\xff\xe0"

func TestImagesAndOutputRPC(t *testing.T) {
	dir := t.TempDir()
	writeFile := func(name, data string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p1 := writeFile("1.png", png)
	p2 := writeFile("2.jpg", jpeg)
	p3 := writeFile("3.gif", "GIF89a")
	pBad := writeFile("bad.png", "not-an-image")

	var e *kernel.Engine
	var err error
	e, err = kernel.NewEngine(func(c *kernel.CallContext) error {
		badPayloads, err := ReadImgcatPayloads([]string{pBad}, 1024)
		if err != nil {
			return err
		}
		badPayloads[0]["call_id"] = c.Req.CallID
		if _, err := e.HandleRPC(c.Ctx, "hypergravity/imgcat", badPayloads[0]); err == nil {
			t.Fatal("daemon accepted invalid image")
		}
		payloads, err := ReadImgcatPayloads([]string{p1, p2, p3}, 1024)
		if err != nil {
			return err
		}
		for _, pl := range payloads {
			pl["call_id"] = c.Req.CallID
			if _, err := e.HandleRPC(c.Ctx, "hypergravity/imgcat", pl); err != nil {
				return err
			}
		}
		c.Res.Text = strings.Repeat("你好", 100)
		c.Res.LogPath = "/log"
		return nil
	}, []kernel.Plugin{Meter(), Output(64, 5), Imgcat(2, 1024)})
	if err != nil {
		t.Fatal(err)
	}
	blocks := run(t, e, nil).Content
	if got := blocks[0].Text; !utf8.ValidString(got) || !strings.Contains(got, "[truncated log=/log — inspect with grep -n / sed -n]") || !strings.HasPrefix(got, "你") || !strings.HasSuffix(got, "好") {
		t.Fatal(got)
	}
	if blocks[1].Text != "[0.0s | images=2]" || len(blocks) != 4 {
		t.Fatal(blocks)
	}
	for i, b := range []string{png, jpeg} {
		img := blocks[i+2]
		if img.Type != "image" || img.MimeType != []string{"image/png", "image/jpeg"}[i] || img.Data != base64.StdEncoding.EncodeToString([]byte(b)) {
			t.Fatal(img)
		}
	}
}

func TestOutputCarriageReturnAndLineBoundaryAndAliases(t *testing.T) {
	e := engine(t, func(c *kernel.CallContext) error {
		if c.Req.Command != "alias-ok" || c.Req.WaitS != 9 {
			t.Fatalf("expected alias command/timeout, got %q %v", c.Req.Command, c.Req.WaitS)
		}
		c.Res.Text = "10%\r50%\r100%\nline-2\nline-3\n"
		return nil
	}, Timeout(120, 0), Output(40000, 8000))
	out, err := e.Exec(context.Background(), kernel.Request{CallID: "c1", Args: map[string]any{"cmd": "alias-ok", "timeoutSeconds": 9}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Content[0].Text != "100%\nline-2\nline-3\n" {
		t.Fatalf("unexpected CR-collapsed output: %q", out.Content[0].Text)
	}
}

func TestOutputPreTruncatedSnapshot(t *testing.T) {
	e := engine(t, func(c *kernel.CallContext) error {
		c.Res.Text = "HEAD1234TAIL5678"
		c.Res.RawBytes = 50000
		c.Res.LogPath = "/tmp/job.log"
		return nil
	}, Output(40000, 8000))
	got := run(t, e, nil).Content[0].Text
	if !strings.Contains(got, "[truncated 50000 bytes log=/tmp/job.log — inspect with grep -n / sed -n]") || !strings.HasPrefix(got, "HEAD") || !strings.HasSuffix(got, "5678") {
		t.Fatalf("expected truncation banner on pre-truncated snapshot, got %q", got)
	}
}

func TestHostCallTokenGuard(t *testing.T) {
	hostCaller := func(_ context.Context, method string, params map[string]any) (any, error) {
		return map[string]any{"method": method, "params": params}, nil
	}

	var e *kernel.Engine
	var err error
	var stolenToken string

	e, err = kernel.NewEngine(func(c *kernel.CallContext) error {
		mode, _ := c.Req.Args["mode"].(string)
		switch mode {
		case "default_denied":
			if _, ok := c.Req.Env[hostTokenEnv]; ok {
				t.Fatalf("HYPERGRAVITY_HOST_TOKEN must not be injected by default")
			}
			if _, err := e.HandleRPC(c.Ctx, "hypergravity/host_call", map[string]any{
				"call_id": c.Req.CallID,
				"method":  "secret",
			}); err == nil || !strings.Contains(err.Error(), "not authorized") {
				t.Fatalf("expected default rejection, got %v", err)
			}
		case "allowed_ok":
			tok := c.Req.Env[hostTokenEnv]
			if len(tok) != 64 {
				t.Fatalf("expected 64-char hex token, got %q", tok)
			}
			stolenToken = tok
			// 1. Missing token rejected.
			if _, err := e.HandleRPC(c.Ctx, "hypergravity/host_call", map[string]any{
				"call_id": c.Req.CallID,
				"method":  "secret",
			}); err == nil {
				t.Fatalf("expected missing token to be rejected")
			}
			// 2. Wrong token rejected.
			if _, err := e.HandleRPC(c.Ctx, "hypergravity/host_call", map[string]any{
				"call_id": c.Req.CallID,
				"token":   strings.Repeat("0", 64),
				"method":  "secret",
			}); err == nil {
				t.Fatalf("expected wrong token to be rejected")
			}
			// 3. Matching (call_id, token) succeeds.
			res, err := e.HandleRPC(c.Ctx, "hypergravity/host_call", map[string]any{
				"call_id": c.Req.CallID,
				"token":   tok,
				"method":  "secret",
				"params":  map[string]any{"k": "v"},
			})
			if err != nil {
				t.Fatalf("expected valid token to succeed, got %v", err)
			}
			m, _ := res.(map[string]any)
			if m["method"] != "secret" {
				t.Fatalf("unexpected host_call result: %+v", res)
			}
		case "cross_call_mismatch":
			// Another authorized call must reject stolenToken from an earlier call.
			if _, err := e.HandleRPC(c.Ctx, "hypergravity/host_call", map[string]any{
				"call_id": c.Req.CallID,
				"token":   stolenToken,
				"method":  "secret",
			}); err == nil {
				t.Fatalf("expected cross-call token to be rejected")
			}
		}
		return nil
	}, []kernel.Plugin{HostCall()}, kernel.WithHostCaller(hostCaller))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default (allow_host_call omitted/false): denied & no HYPERGRAVITY_HOST_TOKEN.
	if _, err := e.Exec(context.Background(), kernel.Request{
		CallID: "call-1", Command: "true", Args: map[string]any{"mode": "default_denied"},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// 2. Explicit allow_host_call=true: valid token works, wrong/missing rejected.
	if _, err := e.Exec(context.Background(), kernel.Request{
		CallID: "call-2", Command: "true", Args: map[string]any{"mode": "allowed_ok", "allow_host_call": true},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// 3. After call-2 ends, its token is immediately invalidated.
	if _, err := e.HandleRPC(context.Background(), "hypergravity/host_call", map[string]any{
		"call_id": "call-2",
		"token":   stolenToken,
		"method":  "secret",
	}); err == nil {
		t.Fatal("expected finished call token to be rejected")
	}

	// 4. Cross-call token reuse against a new active call is rejected.
	if _, err := e.Exec(context.Background(), kernel.Request{
		CallID: "call-3", Command: "true", Args: map[string]any{"mode": "cross_call_mismatch", "allow_host_call": true},
	}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestDeterministicMeterOmitsTimingAndCleanExitFooter(t *testing.T) {
	e, err := kernel.NewEngine(func(c *kernel.CallContext) error {
		c.Res.Text = "OUT"
		c.Res.ElapsedS = 1.23
		code := 0
		if c.Req.Command == "fail" {
			code = 2
		}
		c.Res.ExitCode = &code
		return nil
	}, []kernel.Plugin{DeterministicMeter()})
	if err != nil {
		t.Fatal(err)
	}
	okOut, err := e.Exec(context.Background(), kernel.Request{Args: map[string]any{"command": "ok"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(okOut.Content) != 1 || okOut.Content[0].Text != "OUT" {
		t.Fatalf("clean exit should omit meter footer, got %+v", okOut.Content)
	}
	failOut, err := e.Exec(context.Background(), kernel.Request{Args: map[string]any{"command": "fail"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(failOut.Content) != 2 || failOut.Content[0].Text != "OUT" || failOut.Content[1].Text != "[exit=2]" {
		t.Fatalf("non-zero exit should emit exit footer without elapsed time, got %+v", failOut.Content)
	}
}
