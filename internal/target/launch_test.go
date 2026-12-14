package target

import (
	"context"
	"errors"
	"net"
	"os/exec"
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
