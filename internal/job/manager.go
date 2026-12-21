package job

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	killGrace              = 250 * time.Millisecond
	DefaultMaxDiskLogBytes = 50 << 20 // 50 MiB default per-job spill cap
)

// Phase is the lifecycle state of a Job.
type Phase string

const (
	PhasePending   Phase = "pending"
	PhaseRunning   Phase = "running"
	PhaseDone      Phase = "done"
	PhaseTimedOut  Phase = "timed_out"
	PhaseCancelled Phase = "cancelled"
)

// IsTerminal reports whether p is a final, immutable job phase.
func IsTerminal(p Phase) bool {
	return p == PhaseDone || p == PhaseTimedOut || p == PhaseCancelled
}

// State is a point-in-time immutable snapshot of a Job.
type State struct {
	ID       string `json:"id"`
	Phase    Phase  `json:"phase"`
	PID      int    `json:"pid,omitempty"`
	Detached bool   `json:"detached,omitempty"`
	Exit     *int   `json:"exit,omitempty"`
	LogPath  string `json:"log_path,omitempty"`
}

// RunOptions configures a single bash command execution.
type RunOptions struct {
	JobID                     string
	Command, Cwd, BinDir      string
	Env                       map[string]string
	WaitS, DeadlineS          float64
	Detach                    bool
	MaxLogBytes, PreviewBytes int
}

// Snapshot is the bounded output returned to the caller.
type Snapshot struct {
	Bytes      int64
	Head, Tail []byte
	Truncated  bool
	LogPath    string
}

// RunResult is the outcome of Manager.Run.
type RunResult struct {
	State    State
	Output   Snapshot
	ElapsedS float64
}

// logBuffer keeps small outputs purely in memory (zero disk I/O on fast path)
// and lazily spills to disk only when output exceeds fullCap or when detached.
type logBuffer struct {
	mu          sync.Mutex
	logDir      string
	jobID       string
	fullCap     int
	headCap     int
	tailCap     int
	maxDiskSize int64

	total     int64
	diskBytes int64
	mem       []byte
	spilled   bool
	closed    bool
	released  bool
	truncated bool
	head      []byte
	tail      []byte
	file      *os.File
	logPath   string
}

func newLogBuffer(logDir, jobID string, fullCap, preview int, maxDiskSize int64) *logBuffer {
	if fullCap <= 0 {
		fullCap = 40_000
	}
	if preview <= 0 {
		preview = 8_000
	}
	headCap := min(preview, max(1, fullCap/3))
	tailCap := min(preview*2, max(1, fullCap-headCap))
	return &logBuffer{
		logDir:      logDir,
		jobID:       jobID,
		fullCap:     fullCap,
		headCap:     headCap,
		tailCap:     tailCap,
		maxDiskSize: maxDiskSize,
	}
}

func (b *logBuffer) writeFileLocked(p []byte) {
	if b.file == nil || len(p) == 0 {
		return
	}
	if b.maxDiskSize > 0 {
		if b.diskBytes >= b.maxDiskSize {
			return
		}
		rem := b.maxDiskSize - b.diskBytes
		if int64(len(p)) > rem {
			p = p[:rem]
		}
	}
	if n, _ := b.file.Write(p); n > 0 {
		b.diskBytes += int64(n)
	}
}

func (b *logBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.total += int64(len(p))
	if b.released {
		b.writeFileLocked(p)
		return len(p), nil
	}
	if !b.spilled && len(b.mem)+len(p) <= b.fullCap {
		b.mem = append(b.mem, p...)
		return len(p), nil
	}
	if !b.spilled {
		b.spillLocked(len(b.mem)+len(p) > b.fullCap)
	} else if !b.truncated && b.total > int64(b.fullCap) {
		b.truncated = true
		if len(b.mem) > 0 {
			b.recordPreviewLocked(b.mem)
			b.mem = nil
		}
	} else if !b.truncated {
		b.mem = append(b.mem, p...)
	}
	if b.truncated {
		b.recordPreviewLocked(p)
	}
	b.writeFileLocked(p)
	return len(p), nil
}

// Spill forces the log to disk (used when detaching a running job).
func (b *logBuffer) Spill() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.spilled {
		b.spillLocked(b.total > int64(b.fullCap))
	}
	return b.logPath
}

func (b *logBuffer) spillLocked(truncated bool) {
	b.spilled = true
	if truncated {
		b.truncated = true
	}
	if b.logDir != "" {
		if err := os.MkdirAll(b.logDir, 0700); err == nil {
			path := filepath.Join(b.logDir, b.jobID+".log")
			if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600); err == nil {
				b.logPath = path
				b.file = f
				if len(b.mem) > 0 {
					b.writeFileLocked(b.mem)
				}
				if b.closed {
					_ = f.Close()
					b.file = nil
				}
			}
		}
	}
	if b.truncated && len(b.mem) > 0 {
		b.recordPreviewLocked(b.mem)
		b.mem = nil
	}
}

func (b *logBuffer) recordPreviewLocked(p []byte) {
	if len(b.head) < b.headCap {
		need := min(len(p), b.headCap-len(b.head))
		b.head = append(b.head, p[:need]...)
	}
	if len(p) >= b.tailCap {
		b.tail = append(b.tail[:0], p[len(p)-b.tailCap:]...)
	} else {
		combined := len(b.tail) + len(p)
		if combined > b.tailCap {
			drop := combined - b.tailCap
			copy(b.tail, b.tail[drop:])
			b.tail = b.tail[:len(b.tail)-drop]
		}
		b.tail = append(b.tail, p...)
	}
}

func (b *logBuffer) Snapshot() Snapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.truncated {
		return Snapshot{
			Bytes:   b.total,
			Head:    slices.Clone(b.mem),
			LogPath: b.logPath,
		}
	}
	return Snapshot{
		Bytes:     b.total,
		Head:      slices.Clone(b.head),
		Tail:      slices.Clone(b.tail),
		Truncated: true,
		LogPath:   b.logPath,
	}
}

func (b *logBuffer) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	if b.file != nil {
		_ = b.file.Close()
		b.file = nil
	}
}

// Release frees in-memory output slices once the caller has captured Snapshot.
func (b *logBuffer) Release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.released = true
	b.mem = nil
	b.head = nil
	b.tail = nil
}

type managedJob struct {
	mu               sync.Mutex
	id               string
	phase            Phase
	pid              int
	detached         bool
	exitCode         *int
	buf              *logBuffer
	done             chan struct{}
	killDone         chan struct{}
	cancelRequested  bool
	timeoutRequested bool
	reaped           bool
	deadlineTimer    *time.Timer
}

func (j *managedJob) stateLocked() State {
	var exitCopy *int
	if j.exitCode != nil {
		v := *j.exitCode
		exitCopy = &v
	}
	j.buf.mu.Lock()
	logPath := j.buf.logPath
	j.buf.mu.Unlock()
	return State{
		ID:       j.id,
		Phase:    j.phase,
		PID:      j.pid,
		Detached: j.detached,
		Exit:     exitCopy,
		LogPath:  logPath,
	}
}

func (j *managedJob) state() State {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.stateLocked()
}

func waitProcessGroupGone(pid int, timeout, interval time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(-pid, 0); err == syscall.ESRCH {
			return true
		}
		time.Sleep(interval)
	}
	return false
}

// killGroup sends SIGTERM then escalates to SIGKILL for the entire process group.
// Concurrent callers share one execution via killDone.
func (j *managedJob) killGroup() {
	j.mu.Lock()
	if j.pid <= 0 {
		j.mu.Unlock()
		return
	}
	if j.killDone != nil {
		done := j.killDone
		j.mu.Unlock()
		<-done
		return
	}
	pid := j.pid
	done := make(chan struct{})
	j.killDone = done
	j.mu.Unlock()
	defer close(done)

	_ = syscall.Kill(-pid, syscall.SIGTERM)
	if waitProcessGroupGone(pid, killGrace, 15*time.Millisecond) {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	waitProcessGroupGone(pid, 200*time.Millisecond, 10*time.Millisecond)
}

func (j *managedJob) cancel() {
	j.mu.Lock()
	if IsTerminal(j.phase) {
		j.mu.Unlock()
		return
	}
	if j.reaped {
		j.mu.Unlock()
		<-j.done
		return
	}
	j.cancelRequested = true
	if j.phase == PhasePending {
		j.phase = PhaseCancelled
		close(j.done)
		j.mu.Unlock()
		return
	}
	j.mu.Unlock()

	j.killGroup()
	<-j.done
}

// Manager owns all jobs in-memory inside the resident Hypergravity process.
type Manager struct {
	logDir          string
	maxDiskLogBytes int64
	seq             atomic.Uint64

	mu     sync.RWMutex
	closed bool
	jobs   map[string]*managedJob
}

func NewManager(logDir string, maxDiskLogBytes ...int64) *Manager {
	capBytes := int64(DefaultMaxDiskLogBytes)
	if len(maxDiskLogBytes) > 0 {
		capBytes = maxDiskLogBytes[0]
	}
	return &Manager{
		logDir:          logDir,
		maxDiskLogBytes: capBytes,
		jobs:            make(map[string]*managedJob),
	}
}

func validSeconds(s float64) bool {
	return !math.IsNaN(s) && !math.IsInf(s, 0) && s >= 0
}

func duration(s float64) time.Duration {
	if s <= 0 {
		return 0
	}
	if s >= float64(math.MaxInt64/int64(time.Second)) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(s * float64(time.Second))
}

// Run executes one bash command with process-group supervision and optional detach.
func (m *Manager) Run(ctx context.Context, o RunOptions) (RunResult, error) {
	start := time.Now()
	if !validSeconds(o.WaitS) || !validSeconds(o.DeadlineS) {
		return RunResult{}, errors.New("invalid job timeout")
	}
	if err := ctx.Err(); err != nil {
		return RunResult{}, err
	}
	id := o.JobID
	if id == "" {
		id = fmt.Sprintf("j%d", m.seq.Add(1))
	}

	buf := newLogBuffer(m.logDir, id, o.MaxLogBytes, o.PreviewBytes, m.maxDiskLogBytes)
	j := &managedJob{
		id:    id,
		phase: PhasePending,
		buf:   buf,
		done:  make(chan struct{}),
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return RunResult{}, errors.New("job manager closed")
	}
	m.jobs[id] = j
	m.mu.Unlock()

	// Run login `bash -lc` so the user's profile environment is preserved, then append
	// BinDir AFTER $PATH so `/etc/profile` PATH resets never hide shims while user-installed
	// binaries with the same name always take precedence.
	script := o.Command
	if o.BinDir != "" {
		quoted := "'" + strings.ReplaceAll(o.BinDir, "'", `'\''`) + "'"
		script = `export PATH="${PATH:+$PATH:}"` + quoted + "\n" + o.Command
	}
	cmd := exec.Command("bash", "-lc", script)
	cmd.Dir = o.Cwd
	cmd.Env = buildEnv(o.Env)
	cmd.Stdout = buf
	cmd.Stderr = buf
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	j.mu.Lock()
	if IsTerminal(j.phase) {
		st := j.stateLocked()
		j.mu.Unlock()
		return RunResult{State: st, ElapsedS: time.Since(start).Seconds()}, nil
	}
	if err := cmd.Start(); err != nil {
		j.phase = PhaseCancelled
		close(j.done)
		j.mu.Unlock()
		buf.Close()
		return RunResult{}, err
	}
	j.pid = cmd.Process.Pid
	j.phase = PhaseRunning
	j.mu.Unlock()

	// Sole owner goroutine: reaps via cmd.Wait() before publishing terminal phase.
	go func() {
		err := cmd.Wait()
		code := 0
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					code = 128 + int(ws.Signal())
				} else {
					code = exitErr.ExitCode()
				}
			} else {
				code = 1
			}
		}
		j.mu.Lock()
		if j.deadlineTimer != nil {
			j.deadlineTimer.Stop()
		}
		j.reaped = true
		killed := j.cancelRequested || j.timeoutRequested
		j.mu.Unlock()
		buf.Close()
		if killed {
			// Wait for the entire process group (including grandchildren trapping SIGTERM) to exit.
			j.killGroup()
		}

		j.mu.Lock()
		j.exitCode = &code
		if !IsTerminal(j.phase) {
			switch {
			case j.cancelRequested:
				j.phase = PhaseCancelled
			case j.timeoutRequested:
				j.phase = PhaseTimedOut
			default:
				j.phase = PhaseDone
			}
		}
		close(j.done)
		j.mu.Unlock()
	}()

	var waitCh <-chan time.Time
	if o.WaitS > 0 {
		waitTimer := time.NewTimer(duration(o.WaitS))
		defer waitTimer.Stop()
		waitCh = waitTimer.C
	}

	finish := func(runErr error) (RunResult, error) {
		snap := buf.Snapshot()
		buf.Release()
		return RunResult{
			State:    j.state(),
			Output:   snap,
			ElapsedS: time.Since(start).Seconds(),
		}, runErr
	}

	select {
	case <-j.done:
		return finish(nil)

	case <-ctx.Done():
		j.mu.Lock()
		needKill := !j.reaped && !IsTerminal(j.phase)
		if needKill {
			j.cancelRequested = true
		}
		j.mu.Unlock()
		if needKill {
			j.killGroup()
		}
		<-j.done
		return finish(ctx.Err())

	case <-waitCh:
		if o.Detach {
			j.mu.Lock()
			if j.reaped || IsTerminal(j.phase) {
				j.mu.Unlock()
				<-j.done
				return finish(nil)
			}
			buf.Spill()
			snap := buf.Snapshot()
			buf.Release()
			j.detached = true
			if o.DeadlineS > 0 {
				j.deadlineTimer = time.AfterFunc(duration(o.DeadlineS), func() {
					j.mu.Lock()
					if j.reaped || IsTerminal(j.phase) {
						j.mu.Unlock()
						return
					}
					j.timeoutRequested = true
					j.mu.Unlock()
					j.killGroup()
				})
			}
			st := j.stateLocked()
			j.mu.Unlock()
			return RunResult{
				State:    st,
				Output:   snap,
				ElapsedS: time.Since(start).Seconds(),
			}, nil
		}
		j.mu.Lock()
		needKill := !j.reaped && !IsTerminal(j.phase)
		if needKill {
			j.timeoutRequested = true
		}
		j.mu.Unlock()
		if needKill {
			j.killGroup()
		}
		<-j.done
		return finish(nil)
	}
}

// Cancel stops and reaps a running (or pending) job.
func (m *Manager) Cancel(jobID string) error {
	m.mu.RLock()
	j, exists := m.jobs[jobID]
	m.mu.RUnlock()
	if exists {
		j.cancel()
	}
	return nil
}

// Status returns the current state of one job.
func (m *Manager) Status(jobID string) (State, error) {
	m.mu.RLock()
	j, ok := m.jobs[jobID]
	m.mu.RUnlock()
	if !ok {
		return State{}, fmt.Errorf("job %q not found: %w", jobID, os.ErrNotExist)
	}
	return j.state(), nil
}

// Wait blocks until a job completes, an external PID exits, or timeoutS elapses.
func (m *Manager) Wait(ctx context.Context, jobID string, pid int, timeoutS float64) (reason string, waitedS float64, err error) {
	start := time.Now()
	defer func() { waitedS = time.Since(start).Seconds() }()
	if pid < 0 || pid > math.MaxInt32 || !validSeconds(timeoutS) {
		return "", 0, errors.New("invalid PID or timeout")
	}

	var jobDone <-chan struct{}
	if jobID != "" {
		m.mu.RLock()
		j, ok := m.jobs[jobID]
		m.mu.RUnlock()
		if !ok {
			return "", 0, fmt.Errorf("job %q not found: %w", jobID, os.ErrNotExist)
		}
		j.mu.Lock()
		done := IsTerminal(j.phase)
		j.mu.Unlock()
		if done {
			return "job_done", 0, nil
		}
		jobDone = j.done
	}

	if pid > 0 {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return "pid_exited", 0, nil
		}
	}

	if timeoutS == 0 {
		return "timer", 0, nil
	}
	timer := time.NewTimer(duration(timeoutS))
	defer timer.Stop()

	var tickCh <-chan time.Time
	if pid > 0 {
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		tickCh = tick.C
	}
	for {
		select {
		case <-ctx.Done():
			return "", 0, ctx.Err()
		case <-jobDone:
			return "job_done", 0, nil
		case <-timer.C:
			return "timer", 0, nil
		case <-tickCh:
			if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
				return "pid_exited", 0, nil
			}
		}
	}
}

// Close cancels and reaps all still-running jobs cleanly.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	var active []*managedJob
	for _, j := range m.jobs {
		j.mu.Lock()
		if !IsTerminal(j.phase) {
			active = append(active, j)
		}
		j.mu.Unlock()
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, j := range active {
		wg.Add(1)
		go func(job *managedJob) {
			defer wg.Done()
			job.cancel()
		}(j)
	}
	wg.Wait()
}

// InstallSymlinks creates BusyBox-style symlinks to selfBin inside an empty binDir.
func InstallSymlinks(binDir, selfBin string, names []string) error {
	if err := os.MkdirAll(binDir, 0700); err != nil {
		return err
	}
	for _, name := range names {
		if err := os.Symlink(selfBin, filepath.Join(binDir, name)); err != nil {
			return err
		}
	}
	return nil
}

// Probe verifies bash execution inside the current environment.
func Probe() error {
	cmd := exec.Command("bash", "-c", "printf hypergravity-ok; exit 7")
	b, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 7 && string(b) == "hypergravity-ok" {
		return nil
	}
	return fmt.Errorf("bash probe output %q, status %v", b, err)
}

func buildEnv(extra map[string]string) []string {
	env := os.Environ()
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}
