package target

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// A server that never becomes healthy must not hold up a cancelled run for
// the full startup timeout.
func TestLaunchStopsOnCancel(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	start := time.Now()
	_, err = launch(ctx, "sleep", t.TempDir(), []int{port}, "/health", false, func(string) *exec.Cmd {
		return exec.Command("sleep", "60")
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("launch returned after %s", d)
	}
}

// A target that dies mid-run must be reported, or the remaining queries
// count as transport failures against its rate; one stopped by the harness
// must not.
func TestCrashedDistinguishesStop(t *testing.T) {
	start := func() *Process {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
		p, err := launch(context.Background(), "http", t.TempDir(), []int{port}, "/", false, func(dir string) *exec.Cmd {
			return exec.Command("python3", "-m", "http.server", "--bind", "127.0.0.1", "--directory", dir, fmt.Sprint(port))
		})
		if err != nil {
			t.Skipf("cannot start a fake server: %v", err)
		}
		return p
	}

	p := start()
	_ = syscall.Kill(-p.Cmd.Process.Pid, syscall.SIGKILL)
	select {
	case err, ok := <-p.Crashed():
		if !ok || err == nil {
			t.Fatalf("killed process: Crashed gave %v, %v; want an error", err, ok)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("killed process: Crashed did not fire")
	}

	p = start()
	p.Stop()
	if err, ok := <-p.Crashed(); ok {
		t.Fatalf("stopped process: Crashed gave %v", err)
	}
}
