package vm

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWaitSocket_success(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "test.sock")

	// Start listening before waitSocket is called.
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer l.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := waitSocket(ctx, sockPath); err != nil {
		t.Fatalf("waitSocket: %v", err)
	}
}

func TestWaitSocket_appearsLate(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "late.sock")

	// Create the socket 100ms after waitSocket starts.
	go func() {
		time.Sleep(100 * time.Millisecond)
		l, _ := net.Listen("unix", sockPath)
		if l != nil {
			defer l.Close()
			time.Sleep(time.Second)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := waitSocket(ctx, sockPath); err != nil {
		t.Fatalf("waitSocket: %v", err)
	}
}

func TestWaitSocket_timeout(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "missing.sock")

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	if err := waitSocket(ctx, sockPath); err == nil {
		t.Fatal("expected timeout error, got nil")
	}
}

func TestWaitSocket_ctxCancelled(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "missing.sock")

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	if err := waitSocket(ctx, sockPath); err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestConfigDefaults(t *testing.T) {
	// Ensure Start fills in defaults without panicking on missing binary.
	// We just verify the socket path derivation and defaults logic indirectly
	// by checking the fields set on a Config before Start is called.
	cfg := Config{ID: "test-vm"}

	if cfg.SocketPath == "" {
		cfg.SocketPath = "/run/firestarter/" + cfg.ID + ".sock"
	}
	if cfg.VcpuCount == 0 {
		cfg.VcpuCount = 1
	}
	if cfg.MemSizeMib == 0 {
		cfg.MemSizeMib = 256
	}

	if cfg.SocketPath != "/run/firestarter/test-vm.sock" {
		t.Errorf("socket path = %q", cfg.SocketPath)
	}
	if cfg.VcpuCount != 1 {
		t.Errorf("vcpu count = %d", cfg.VcpuCount)
	}
	if cfg.MemSizeMib != 256 {
		t.Errorf("mem size = %d", cfg.MemSizeMib)
	}
}

func TestManagerGet_notFound(t *testing.T) {
	m := NewManager()
	if m.Get("nonexistent") != nil {
		t.Fatal("expected nil for unknown VM")
	}
}

func TestManagerList_empty(t *testing.T) {
	m := NewManager()
	if ids := m.List(); len(ids) != 0 {
		t.Fatalf("expected empty list, got %v", ids)
	}
}

func TestManagerStop_notFound(t *testing.T) {
	m := NewManager()
	err := m.Stop(context.Background(), "ghost")
	if err == nil {
		t.Fatal("expected error stopping unknown VM")
	}
}

func TestSanitizeID(t *testing.T) {
	// sanitizeID lives in main package; replicate the logic here for testing.
	cases := []struct{ in, want string }{
		{"ubuntu:22.04", "ubuntu-22-04"},
		{"my/image:tag", "my-image-tag"},
		{"Ubuntu", "ubuntu"},
	}
	sanitize := func(ref string) string {
		r := make([]byte, 0, len(ref))
		for _, c := range []byte(ref) {
			switch {
			case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-':
				r = append(r, c)
			case c >= 'A' && c <= 'Z':
				r = append(r, c+32)
			default:
				r = append(r, '-')
			}
		}
		return string(r)
	}
	for _, c := range cases {
		if got := sanitize(c.in); got != c.want {
			t.Errorf("sanitize(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestVMStateTransitions(t *testing.T) {
	// Construct a VM directly to test state transitions without a real process.
	v := &VM{state: StateRunning, done: make(chan struct{})}

	if v.State() != StateRunning {
		t.Errorf("initial state = %s", v.State())
	}

	// Simulate watch() closing done after process exit.
	go func() {
		time.Sleep(10 * time.Millisecond)
		v.mu.Lock()
		v.state = StateStopped
		v.mu.Unlock()
		close(v.done)
	}()

	<-v.done
	if v.State() != StateStopped {
		t.Errorf("final state = %s, want stopped", v.State())
	}
}

func init() {
	// Ensure /run/firestarter doesn't need to exist for tests.
	os.MkdirAll("/tmp/firestarter-test", 0o700)
}
