package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func buildBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "hyg")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build hyg: %v\n%s", err, out)
	}
	return bin
}

func TestSingleBinaryExecImgcatAlarmTruncationAndNoTimeoutParam(t *testing.T) {
	hyg := buildBinary(t)
	work := t.TempDir()

	// 1. Standalone probe + exec with BusyBox symlink shims.
	out, err := exec.Command(hyg, "probe").CombinedOutput()
	if err != nil || !strings.Contains(string(out), `"protocol":1`) {
		t.Fatalf("probe failed: %v %s", err, out)
	}

	cmd := exec.Command(hyg, "exec", "echo hello-v4 && which imgcat && which await && which alarm")
	cmd.Dir = work
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "hello-v4") || !strings.Contains(string(out), "[exit=0") {
		t.Fatalf("exec failed: %v\n%s", err, out)
	}

	// 2. Sideband imgcat > 50KB PNG over $HYPERGRAVITY_SOCK (zero temp files!).
	pngBytes := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, bytes.Repeat([]byte("A"), 55_000)...)
	pngBytes = append(pngBytes, 0x00, 0x00, 0x00, 0x00, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82)
	imgPath := filepath.Join(work, "big.png")
	if err := os.WriteFile(imgPath, pngBytes, 0600); err != nil {
		t.Fatal(err)
	}
	out, err = exec.Command(hyg, "exec", "--json", "imgcat "+imgPath).CombinedOutput()
	if err != nil || !strings.Contains(string(out), `"type":"image"`) || !strings.Contains(string(out), `"mimeType":"image/png"`) {
		t.Fatalf("imgcat failed: %v\n%.300s", err, out)
	}

	// 2b. Configurable --max-image-bytes / --max-image-total-bytes / --max-frame-bytes (no hardcoded 4 MiB / 10 MiB / 16 MiB).
	bigPng := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, bytes.Repeat([]byte("Z"), 5<<20)...)
	bigPath := filepath.Join(work, "5mb.png")
	if err := os.WriteFile(bigPath, bigPng, 0600); err != nil {
		t.Fatal(err)
	}
	out, err = exec.Command(hyg, "exec", "--json", "--max-image-bytes", "6291456", "--max-image-total-bytes", "0", "--max-frame-bytes", "33554432", "imgcat "+bigPath).CombinedOutput()
	if err != nil || !strings.Contains(string(out), `"type":"image"`) {
		t.Fatalf("configurable 5 MiB imgcat failed: %v\n%.300s", err, out)
	}

	// 3. Alarm over $HYPERGRAVITY_SOCK emits structured wake signal.
	out, err = exec.Command(hyg, "exec", "--json", `alarm 15 "check build"`).CombinedOutput()
	if err != nil || !strings.Contains(string(out), `"type":"wake"`) || !strings.Contains(string(out), `"check build"`) {
		t.Fatalf("alarm failed: %v\n%s", err, out)
	}

	// 4. Long output spills lazily and emits readable log=<path>.
	out, err = exec.Command(hyg, "exec", "--inline-limit", "200", "--preview-bytes", "40",
		`python3 -c 'print("B"*2000)'`).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "[truncated ") || !strings.Contains(string(out), "log=") {
		t.Fatalf("truncation failed: %v\n%s", err, out)
	}
	logIdx := strings.Index(string(out), "log=")
	logRest := string(out)[logIdx+4:]
	logPath := logRest[:strings.IndexAny(logRest, "]\n ")]
	logData, err := os.ReadFile(logPath)
	if err != nil || len(logData) < 2000 {
		t.Fatalf("spilled log unreadable: path=%q err=%v len=%d", logPath, err, len(logData))
	}
	_ = os.RemoveAll(filepath.Dir(filepath.Dir(logPath)))

	// 5. --no-timeout-param still enforces --default-timeout, and `hyg exec` does not falsely detach.
	start := time.Now()
	marker := filepath.Join(work, "no-false-detach")
	out, err = exec.Command(hyg, "exec", "--no-timeout-param", "--default-timeout", "0.3", "sleep 1.2; touch "+marker).CombinedOutput()
	if err == nil || time.Since(start) > 2500*time.Millisecond || strings.Contains(string(out), "[detached") {
		t.Fatalf("hyg exec timeout/no-detach failed: err=%v elapsed=%v out=%s", err, time.Since(start), out)
	}
	time.Sleep(1100 * time.Millisecond)
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("timed-out hyg exec leaked marker")
	}
}

func TestStdioDetachAwaitAndTTL(t *testing.T) {
	hyg := buildBinary(t)
	srv := exec.Command(hyg, "daemon", "--default-timeout", "0.3", "--detached-ttl", "0.15")
	in, err := srv.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	outPipe, err := srv.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = in.Close()
		_ = srv.Wait()
	}()
	sc := bufio.NewScanner(outPipe)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

	call := func(frame string) string {
		t.Helper()
		if _, err := in.Write([]byte(frame + "\n")); err != nil {
			t.Fatal(err)
		}
		if !sc.Scan() {
			t.Fatalf("missing response: %v", sc.Err())
		}
		return sc.Text()
	}

	// 1. Fast-path call returns cleanly over stdio.
	r1 := call(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bash","arguments":{"command":"echo stdio-ok && which host-call"}}}`)
	if !strings.Contains(r1, "stdio-ok") || !strings.Contains(r1, "host-call") {
		t.Fatalf("unexpected r1: %s", r1)
	}

	// 2. Detached job stays alive in daemon memory; `await <job-id>` wakes on completion!
	rDet := call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bash","arguments":{"command":"sleep 0.7; echo bg-done"}}}`)
	if !strings.Contains(rDet, "[detached job=") {
		t.Fatalf("expected detach, got: %s", rDet)
	}
	idx := strings.Index(rDet, "job=")
	jobID := strings.Fields(rDet[idx+4:])[0]
	rAwait := call(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"bash","arguments":{"command":"await ` + jobID + `","timeout_s":3}}}`)
	if !strings.Contains(rAwait, "[woke: job_done") {
		t.Fatalf("await <job-id> failed: %s", rAwait)
	}

	// 3. Detached-ttl timeout kills grandchild trapping SIGTERM BEFORE publishing timed_out.
	ttlMarker := filepath.Join(t.TempDir(), "ttl-orphan-leak")
	rTTL := call(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"bash","arguments":{"command":"(trap \"\" TERM; sleep 0.7; touch ` + ttlMarker + `) >/dev/null 2>&1 & wait"}}}`)
	if !strings.Contains(rTTL, "[detached job=") {
		t.Fatalf("expected detach for TTL test, got: %s", rTTL)
	}
	ttlIdx := strings.Index(rTTL, "job=")
	ttlJobID := strings.Fields(rTTL[ttlIdx+4:])[0]
	_ = call(`{"jsonrpc":"2.0","id":5,"method":"hypergravity/wait","params":{"job":"` + ttlJobID + `","timeout_s":3}}`)
	time.Sleep(800 * time.Millisecond)
	if _, statErr := os.Stat(ttlMarker); statErr == nil {
		t.Fatal("grandchild trapping SIGTERM survived --detached-ttl")
	}
}

func TestFullDuplexServeHostCallAndCancelIsolation(t *testing.T) {
	hyg := buildBinary(t)
	fenceDir := t.TempDir()

	srv := exec.Command(hyg, "daemon", "--default-timeout", "0.25")
	in, err := srv.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	outPipe, err := srv.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = in.Close()
		_ = srv.Wait()
	}()

	writeFrame := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = in.Write(append(b, '\n'))
	}
	sc := bufio.NewScanner(outPipe)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

	writeFrame(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2024-11-05"}})
	if !sc.Scan() {
		t.Fatal("missing initialize response")
	}

	// 1. Reverse host/call via unified $HYPERGRAVITY_SOCK.
	writeFrame(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "bash",
			"arguments": map[string]any{"command": hyg + ` host-call secret_op '{"k":"v"}'`, "timeout_s": 5, "allow_host_call": true},
		},
	})
	gotReverse := false
	gotResult := false
	for sc.Scan() {
		var msg map[string]any
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
			t.Fatalf("bad frame: %s", sc.Text())
		}
		if msg["method"] == "host/call" {
			gotReverse = true
			writeFrame(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg["id"],
				"result":  map[string]any{"authorized": true},
			})
			continue
		}
		if id, ok := msg["id"].(float64); ok && int(id) == 2 {
			gotResult = strings.Contains(sc.Text(), "authorized")
			break
		}
	}
	if !gotReverse || !gotResult {
		t.Fatalf("reverse host/call failed: gotReverse=%v gotResult=%v", gotReverse, gotResult)
	}

	// 2. Detached job cancelled by its job ID while a concurrent foreground call succeeds.
	strMarker := filepath.Join(fenceDir, "str-leak")
	numMarker := filepath.Join(fenceDir, "num-ok")
	writeFrame(map[string]any{"jsonrpc": "2.0", "id": "#1", "method": "tools/call", "params": map[string]any{"name": "bash", "arguments": map[string]any{"command": "sleep 1.2; touch " + strMarker}}})
	if !sc.Scan() || !strings.Contains(sc.Text(), "[detached job=") {
		t.Fatalf("expected detach for #1, got: %s", sc.Text())
	}
	detLine := sc.Text()
	detJobID := strings.Fields(detLine[strings.Index(detLine, "job=")+4:])[0]
	writeFrame(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "bash", "arguments": map[string]any{"command": "sleep 0.5; touch " + numMarker, "timeout_s": 3}}})
	time.Sleep(80 * time.Millisecond)
	writeFrame(map[string]any{"jsonrpc": "2.0", "id": "cn", "method": "hypergravity/cancel", "params": map[string]any{"id": detJobID}})
	gotCn := false
	gotNum := false
	for !(gotCn && gotNum) && sc.Scan() {
		txt := sc.Text()
		if strings.Contains(txt, `"id":"cn"`) {
			gotCn = true
		}
		if strings.Contains(txt, `"id":1,`) {
			gotNum = true
		}
	}
	time.Sleep(1300 * time.Millisecond)
	if _, err := os.Stat(strMarker); err == nil {
		t.Fatal("detached job leaked marker")
	}
	if _, err := os.Stat(numMarker); err != nil {
		t.Fatalf("numeric 1 was wrongly killed: %v", err)
	}

	_ = in.Close()
	if err := srv.Wait(); err != nil && err != io.EOF {
		t.Fatalf("daemon exit error: %v", err)
	}
}

func TestExternalModuleCustomShimAndTrueUnplugging(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	extDir := t.TempDir()
	goMod := "module extapp\n\ngo 1.23\n\nrequire github.com/catnaut/hypergravity v0.0.0\n\nreplace github.com/catnaut/hypergravity => " + repoRoot + "\n"
	if err := os.WriteFile(filepath.Join(extDir, "go.mod"), []byte(goMod), 0600); err != nil {
		t.Fatal(err)
	}
	mainSrc := `package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/catnaut/hypergravity"
	"github.com/catnaut/hypergravity/kernel"
)

func shoutPlugin() kernel.Plugin {
	return kernel.PluginFunc{
		PluginName: "shout",
		Fn: func(h *kernel.Hooks) {
			h.AddShim("shout", func(ctx context.Context, args []string, env kernel.ShimEnv) int {
				if _, err := env.CallRPC(ctx, "custom/shout", map[string]any{"msg": strings.ToUpper(strings.Join(args, " "))}); err != nil {
					fmt.Fprintln(env.Stderr, "shout:", err)
					return 1
				}
				return 0
			})
			h.OnRPC("custom/shout", func(c *kernel.RPCContext, payload map[string]any) (any, error) {
				if c.Call == nil {
					return nil, fmt.Errorf("shout: call not active")
				}
				c.Call.Emit(kernel.ControlSignal{Type: "shout", Data: payload})
				return map[string]any{"ok": true}, nil
			})
		},
	}
}

func main() {
	os.Exit(hypergravity.Run(os.Args, func(*flag.FlagSet) func(hypergravity.WaitFunc) []kernel.Plugin {
		return func(hypergravity.WaitFunc) []kernel.Plugin {
			return []kernel.Plugin{shoutPlugin()}
		}
	}))
}
`
	if err := os.WriteFile(filepath.Join(extDir, "main.go"), []byte(mainSrc), 0600); err != nil {
		t.Fatal(err)
	}
	extBin := filepath.Join(extDir, "ext-hypergravity")
	build := exec.Command("go", "build", "-mod=mod", "-o", extBin, ".")
	build.Dir = extDir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("external module build failed: %v\n%s", err, out)
	}

	// 0. Custom-plugin-only binary must NOT expose unrelated built-in plugin flags in --help.
	helpOut, _ := exec.Command(extBin, "daemon", "--help").CombinedOutput()
	if strings.Contains(string(helpOut), "no-imgcat") || strings.Contains(string(helpOut), "default-timeout") {
		t.Fatalf("custom binary --help leaked built-in plugin flags:\n%s", helpOut)
	}

	// 1. Custom shim `shout` executes inside bash and emits structured RPC signal!
	out, err := exec.Command(extBin, "exec", "--json", "shout hello world").CombinedOutput()
	if err != nil || !strings.Contains(string(out), `"type":"shout"`) || !strings.Contains(string(out), `"HELLO WORLD"`) {
		t.Fatalf("custom shim failed: err=%v out=%s", err, out)
	}

	// 2. Unplugged HostCall and Await truly return -32601 Method not found over stdio!
	cmd := exec.Command(extBin, "daemon")
	cmd.Stdin = strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"hypergravity/wait","params":{}}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"hypergravity/host_call","params":{"method":"x"}}` + "\n",
	)
	b, err := cmd.CombinedOutput()
	if err != nil || strings.Count(string(b), "-32601") != 2 {
		t.Fatalf("expected two -32601 responses for unplugged methods, err=%v out=%s", err, b)
	}
}
