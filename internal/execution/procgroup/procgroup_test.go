package procgroup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestRunKillsTheGroupOnEveryExitPath: whatever way the leader ends, a zero
// exit, a non-zero exit, a timeout or a cancel, the child it backgrounded in
// its group is gone when Run returns, and a child holding the leader's stdout
// pipe does not hold Run until WaitDelay (#3303).
func TestRunKillsTheGroupOnEveryExitPath(t *testing.T) {
	cases := []struct {
		name string
		// tail runs after the backgrounded child's pid is recorded.
		tail string
		// holdStdout leaves the child on the leader's stdout pipe.
		holdStdout bool
		// ctx builds the context Run is killed by. It arms only once ready
		// closes (the leader recorded the child's pid, or pidWait elapsed), so load cannot fire it
		// before the setup it is meant to interrupt (#3703); fired records when.
		ctx      func(ready <-chan struct{}, fired *atomic.Int64) (context.Context, context.CancelFunc)
		wantExit int // -1: killed by ctx, so no exit code is asserted
	}{
		{name: "exit 0", tail: "exit 0", wantExit: 0},
		{name: "exit 3", tail: "exit 3", wantExit: 3},
		{name: "survivor holds stdout", tail: "exit 0", holdStdout: true, wantExit: 0},
		{
			name: "timeout", tail: "exec sleep 30", wantExit: -1,
			ctx: func(ready <-chan struct{}, fired *atomic.Int64) (context.Context, context.CancelFunc) {
				// The deadline is simulated so it can arm after ready: ctx.Err()
				// is Canceled and only context.Cause carries DeadlineExceeded.
				ctx, cancel := context.WithCancelCause(context.Background())
				armAfter(ready, fired, func() { cancel(context.DeadlineExceeded) })
				return ctx, func() { cancel(context.Canceled) }
			},
		},
		{
			name: "cancel", tail: "exec sleep 30", wantExit: -1,
			ctx: func(ready <-chan struct{}, fired *atomic.Int64) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				armAfter(ready, fired, cancel)
				return ctx, cancel
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "child.pid")
			redirect := " >/dev/null 2>&1"
			if tc.holdStdout {
				redirect = ""
			}
			script := fmt.Sprintf("sleep 30%s &\necho $! > %q\n%s\n", redirect, pidFile, tc.tail)
			ctx, cancel := context.Background(), context.CancelFunc(func() {})
			var fired atomic.Int64
			if tc.ctx != nil {
				ready := make(chan struct{})
				go func() {
					defer close(ready)
					pollPid(pidFile, pidWait)
				}()
				ctx, cancel = tc.ctx(ready, &fired)
			}
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
			Prepare(cmd)
			cmd.WaitDelay = 10 * time.Second
			var stdout bytes.Buffer
			cmd.Stdout = &stdout

			start := time.Now()
			err := Run(cmd)
			if f := fired.Load(); f != 0 {
				// Measure from the kill, not from start: setup under load is
				// not time a survivor held Run.
				start = time.Unix(0, f)
			}
			elapsed := time.Since(start)

			if errors.Is(err, exec.ErrWaitDelay) || elapsed > 5*time.Second {
				t.Errorf("Run = %v after %s; a survivor held it", err, elapsed)
			}
			if tc.wantExit >= 0 {
				var exitErr *exec.ExitError
				switch {
				case tc.wantExit == 0 && err != nil:
					t.Errorf("Run = %v, want nil", err)
				case tc.wantExit != 0 && !errors.As(err, &exitErr):
					t.Errorf("Run = %v, want an *exec.ExitError", err)
				}
				if got := cmd.ProcessState.ExitCode(); got != tc.wantExit {
					t.Errorf("exit code = %d, want %d", got, tc.wantExit)
				}
			} else {
				if err == nil {
					t.Errorf("Run = nil, want the error ctx caused")
				}
				if fired.Load() == 0 {
					t.Errorf("Run = %v before ctx fired; the leader ended on its own", err)
				}
				if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || ws.Signal() != syscall.SIGKILL {
					t.Errorf("leader state = %v, want killed by SIGKILL", cmd.ProcessState)
				}
				if tc.name == "timeout" && !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
					t.Errorf("context.Cause = %v, want DeadlineExceeded", context.Cause(ctx))
				}
			}
			child := waitForPid(t, pidFile, pidWait)
			if !gone(child, 3*time.Second) {
				t.Errorf("the backgrounded child %d outlived Run", child)
			}
		})
	}
}

// TestRunKillsAGroupThatIsStillForking: a child whose fork is in flight when
// the group kill lands joins the group unsignalled on darwin, so a single
// SIGKILL leaves it running (#4529). The leader exits while a subshell in its
// group is still forking long sleeps; none may outlive Run.
func TestRunKillsAGroupThatIsStillForking(t *testing.T) {
	const workers, trials = 4, 10
	// The loop is bounded so a missed subshell cannot fork without limit.
	const script = `( i=0; while [ $i -lt 200 ]; do sleep 30 & i=$((i+1)); done ) & sleep 0.02`
	for w := range workers {
		t.Run(fmt.Sprintf("worker %d", w), func(t *testing.T) {
			t.Parallel()
			for trial := range trials {
				// No stdio is set, so no child holds a pipe Run waits on.
				cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
				Prepare(cmd)
				if err := Run(cmd); err != nil {
					t.Fatalf("trial %d: Run = %v", trial, err)
				}
				if left := groupSurvivors(t, cmd.Process.Pid, 3*time.Second); len(left) > 0 {
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
					t.Fatalf("trial %d: pids %v of group %d outlived Run", trial, left, cmd.Process.Pid)
				}
			}
		})
	}
}

// groupSurvivors polls until no member of group pgid runs, or within elapses,
// and returns the pids still running. A zombie runs nothing and is ignored.
func groupSurvivors(t *testing.T, pgid int, within time.Duration) []string {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		if errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
			return nil
		}
		out, err := exec.Command("ps", "-axo", "pgid=,pid=,stat=").Output()
		if err != nil {
			t.Fatalf("ps: %v", err)
		}
		var left []string
		for line := range strings.Lines(string(out)) {
			f := strings.Fields(line)
			if len(f) == 3 && f[0] == strconv.Itoa(pgid) && !strings.HasPrefix(f[2], "Z") {
				left = append(left, f[1])
			}
		}
		if len(left) == 0 || !time.Now().Before(deadline) {
			return left
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestStartRefusesACommandOutsideItsOwnGroup: without Setpgid the group kill
// would reach the caller's own group, so Start refuses and starts nothing.
func TestStartRefusesACommandOutsideItsOwnGroup(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if _, err := Start(cmd); !errors.Is(err, errNoProcessGroup) {
		t.Fatalf("Start = %v, want errNoProcessGroup", err)
	}
	if cmd.Process != nil {
		t.Errorf("Start started a command it refused")
	}
}

// pidWait bounds how long the leader may take to record its child's pid.
const pidWait = 10 * time.Second

// killDelay is how long after ready the ctx cases fire; pidPoll is the
// pid-file polling interval.
const (
	killDelay = 200 * time.Millisecond
	pidPoll   = 10 * time.Millisecond
)

// armAfter fires killDelay after ready closes, recording when in fired.
func armAfter(ready <-chan struct{}, fired *atomic.Int64, fire func()) {
	go func() {
		<-ready
		time.AfterFunc(killDelay, func() {
			fired.Store(time.Now().UnixNano())
			fire()
		})
	}()
}

// pollPid polls path until it holds a pid or within elapses. A partial write
// reads as empty or unparseable, so it retries until the content parses.
func pollPid(path string, within time.Duration) (int, bool) {
	deadline := time.Now().Add(within)
	for {
		if raw, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				return pid, true
			}
		}
		if !time.Now().Before(deadline) {
			return 0, false
		}
		time.Sleep(pidPoll)
	}
}

// waitForPid is pollPid that fails the test, naming the file, on timeout.
func waitForPid(t *testing.T, path string, within time.Duration) int {
	t.Helper()
	pid, ok := pollPid(path, within)
	if !ok {
		t.Fatalf("leader never wrote %s within %s", path, within)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// gone polls until pid no longer runs (gone, or a zombie waiting to be
// reaped), or within gives up.
func gone(pid int, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return true
		}
		out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		if err != nil || strings.HasPrefix(strings.TrimSpace(string(out)), "Z") {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}
