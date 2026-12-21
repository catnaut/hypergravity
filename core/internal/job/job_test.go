package job

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFastPathZeroDiskAndSpillOnTruncate(t *testing.T) {
	logDir := filepath.Join(t.TempDir(), "logs")
	m := NewManager(logDir)
	defer m.Close()

	// Fast path: small output creates zero files and zero directories.
	res, err := m.Run(context.Background(), RunOptions{
		Command:     "echo fast-memory",
		WaitS:       5,
		MaxLogBytes: 1024,
	})
	if err != nil || res.State.Phase != PhaseDone || res.State.LogPath != "" {
		t.Fatalf("unexpected fast path result: err=%v state=%+v", err, res.State)
	}
	if !strings.Contains(string(res.Output.Head), "fast-memory") {
		t.Fatalf("unexpected output: %q", res.Output.Head)
	}
	if _, err := os.Stat(logDir); !os.IsNotExist(err) {
		t.Fatalf("fast path must not create logDir, stat err=%v", err)
	}

	// Oversized output lazily spills to disk with head/tail preview.
	res2, err := m.Run(context.Background(), RunOptions{
		Command:      `python3 -c 'print("A"*2000)'`,
		WaitS:        5,
		MaxLogBytes:  200,
		PreviewBytes: 40,
	})
	if err != nil || !res2.Output.Truncated || res2.Output.LogPath == "" {
		t.Fatalf("expected truncated spill, err=%v out=%+v", err, res2.Output)
	}
	data, err := os.ReadFile(res2.Output.LogPath)
	if err != nil || len(data) < 2000 {
		t.Fatalf("full spilled log missing: err=%v len=%d", err, len(data))
	}
}

func TestCancelAndDetach(t *testing.T) {
	logDir := filepath.Join(t.TempDir(), "logs")
	m := NewManager(logDir)
	defer m.Close()

	// 1. Cancelling an unknown job ID is a clean no-op.
	if err := m.Cancel("unknown-id"); err != nil {
		t.Fatal(err)
	}

	// 2. Detach spills log, returns immediately, and Wait wakes instantly on completion.
	resDet, err := m.Run(context.Background(), RunOptions{
		Command: "sleep 0.4; echo detached-done",
		WaitS:   0.15,
		Detach:  true,
	})
	if err != nil || !resDet.State.Detached || resDet.State.Phase != PhaseRunning || resDet.State.LogPath == "" {
		t.Fatalf("expected detached running job, err=%v state=%+v", err, resDet.State)
	}
	reason, _, err := m.Wait(context.Background(), resDet.State.ID, 0, 5)
	if err != nil || reason != "job_done" {
		t.Fatalf("wait failed: reason=%q err=%v", reason, err)
	}
	st, err := m.Status(resDet.State.ID)
	if err != nil || st.Phase != PhaseDone {
		t.Fatalf("expected done after wait, st=%+v err=%v", st, err)
	}

	// 3. Timeout kill (no detach) reaps process group and publishes PhaseTimedOut.
	resTO, err := m.Run(context.Background(), RunOptions{
		Command: "sleep 5",
		WaitS:   0.15,
		Detach:  false,
	})
	if err != nil || resTO.State.Phase != PhaseTimedOut {
		t.Fatalf("expected timed_out, err=%v state=%+v", err, resTO.State)
	}

	// 4. Context cancel kills process group before side effects.
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	marker2 := filepath.Join(t.TempDir(), "cancelled-marker")
	resC, err := m.Run(ctx, RunOptions{
		Command: "sleep 1; touch " + marker2,
		WaitS:   5,
	})
	if err == nil || resC.State.Phase != PhaseCancelled {
		t.Fatalf("expected cancelled, err=%v state=%+v", err, resC.State)
	}
	time.Sleep(200 * time.Millisecond)
	if _, statErr := os.Stat(marker2); statErr == nil {
		t.Fatalf("cancelled job wrote marker")
	}

	// 5. Grandchild ignoring SIGTERM must be escalated to SIGKILL on cancel (zero orphans).
	marker3 := filepath.Join(t.TempDir(), "orphan-marker")
	resOrphan, err := m.Run(context.Background(), RunOptions{
		Command: `(trap "" TERM; sleep 0.8; touch ` + marker3 + `) >/dev/null 2>&1 & wait`,
		WaitS:   0.15,
		Detach:  true,
	})
	if err != nil || !resOrphan.State.Detached {
		t.Fatalf("expected detach, err=%v state=%+v", err, resOrphan.State)
	}
	if err := m.Cancel(resOrphan.State.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(900 * time.Millisecond)
	if _, statErr := os.Stat(marker3); statErr == nil {
		t.Fatalf("grandchild ignoring SIGTERM survived cancel and wrote marker")
	}
}

func TestLoginShellAppendsBinDirAfterPath(t *testing.T) {
	m := NewManager(filepath.Join(t.TempDir(), "logs"))
	defer m.Close()

	// Create a shim in binDir.
	binDir := filepath.Join(t.TempDir(), "hyg bin's")
	if err := os.MkdirAll(binDir, 0700); err != nil {
		t.Fatal(err)
	}
	shimPath := filepath.Join(binDir, "my-shim")
	if err := os.WriteFile(shimPath, []byte("#!/bin/sh\necho FROM_SHIM\n"), 0700); err != nil {
		t.Fatal(err)
	}

	// 1. Login profile resets PATH (simulating Linux /etc/profile); shim must still be found.
	fakeHome := t.TempDir()
	profile := filepath.Join(fakeHome, ".bash_profile")
	if err := os.WriteFile(profile, []byte("export PATH=\"/usr/bin:/bin\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := m.Run(context.Background(), RunOptions{
		Command: "shopt -q login_shell && my-shim",
		BinDir:  binDir,
		Env:     map[string]string{"HOME": fakeHome},
		WaitS:   5,
	})
	if err != nil || res.State.Phase != PhaseDone || res.State.Exit == nil || *res.State.Exit != 0 {
		t.Fatalf("login shell shim fallback failed: err=%v state=%+v out=%q", err, res.State, res.Output.Head)
	}
	if strings.TrimSpace(string(res.Output.Head)) != "FROM_SHIM" {
		t.Fatalf("expected FROM_SHIM, got %q", res.Output.Head)
	}

	// 2. User-installed binary in PATH with the same name must take precedence over BinDir shim.
	userBin := t.TempDir()
	userCmd := filepath.Join(userBin, "my-shim")
	if err := os.WriteFile(userCmd, []byte("#!/bin/sh\necho FROM_USER\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profile, []byte("export PATH=\""+userBin+":/usr/bin:/bin\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	res2, err := m.Run(context.Background(), RunOptions{
		Command: "my-shim",
		BinDir:  binDir,
		Env:     map[string]string{"HOME": fakeHome},
		WaitS:   5,
	})
	if err != nil || res2.State.Phase != PhaseDone || res2.State.Exit == nil || *res2.State.Exit != 0 {
		t.Fatalf("user binary precedence failed: err=%v state=%+v out=%q", err, res2.State, res2.Output.Head)
	}
	if strings.TrimSpace(string(res2.Output.Head)) != "FROM_USER" {
		t.Fatalf("expected FROM_USER (user binary wins over shim), got %q", res2.Output.Head)
	}
}
