// Package vm manages the lifecycle of Firecracker MicroVM processes.
//
// Each VM is backed by an independent firecracker process with its own Unix
// socket. The Manager spawns and tracks these processes, configures each VM
// via the firego client, and handles graceful shutdown.
//
// # Idle auto-pause
//
// When a Manager is created with [WithIdleTimeout], a background goroutine
// periodically pauses VMs that have had no activity for longer than the
// configured duration. Call [Manager.Touch] to signal activity and
// automatically resume an idle-paused VM.
package vm

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/geanbleu/firego"
)

// Config holds everything needed to start a MicroVM.
type Config struct {
	// ID uniquely identifies the VM. Used to derive the socket path if
	// SocketPath is empty.
	ID string
	// SocketPath is the Firecracker Unix socket path for this instance.
	// Defaults to /run/firestarter/<ID>.sock.
	SocketPath string
	// KernelPath is the host path to the uncompressed kernel image.
	KernelPath string
	// RootfsPath is the host path to the ext4 root filesystem image.
	RootfsPath string
	// TapDevice is the name of the host TAP interface for the guest network.
	// Leave empty to start the VM without a network interface.
	TapDevice string
	// VcpuCount is the number of virtual CPUs (default 1).
	VcpuCount int
	// MemSizeMib is the amount of guest memory in MiB (default 256).
	MemSizeMib int
	// BootArgs are appended to the default kernel command line.
	// Defaults to "console=ttyS0 reboot=k panic=1 pci=off".
	BootArgs string
}

// State enumerates the observed states of a managed VM.
type State string

const (
	StateStarting State = "starting"
	StateRunning  State = "running"
	StatePaused   State = "paused"
	StateStopped  State = "stopped"
)

// VM represents a running Firecracker MicroVM instance.
type VM struct {
	cfg    Config
	client *firego.Client
	cmd    *exec.Cmd
	// done is closed by the background watch goroutine when the process exits.
	done         chan struct{}
	mu           sync.Mutex
	state        State
	lastActivity time.Time
	// idlePaused is true when the VM was paused by the idle monitor rather
	// than by an explicit Pause call. Touch resets this flag and resumes the VM.
	idlePaused bool
}

// State returns the current observed state of the VM.
func (v *VM) State() State {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.state
}

// Pause suspends all vCPUs. Required before creating a snapshot.
func (v *VM) Pause(ctx context.Context) error {
	if err := v.client.PauseVM(ctx); err != nil {
		return err
	}
	v.mu.Lock()
	v.state = StatePaused
	v.mu.Unlock()
	return nil
}

// Resume resumes a paused VM.
func (v *VM) Resume(ctx context.Context) error {
	if err := v.client.ResumeVM(ctx); err != nil {
		return err
	}
	v.mu.Lock()
	v.state = StateRunning
	v.idlePaused = false
	v.mu.Unlock()
	return nil
}

// Client returns the underlying firego client for direct API access.
func (v *VM) Client() *firego.Client { return v.client }

// ─── Manager ─────────────────────────────────────────────────────────────────

// Option configures a Manager.
type Option func(*Manager)

// WithIdleTimeout enables the idle monitor. VMs that have been running without
// activity for longer than d are automatically paused. Calling [Manager.Touch]
// resets the timer and resumes any idle-paused VM.
func WithIdleTimeout(d time.Duration) Option {
	return func(m *Manager) { m.idleTimeout = d }
}

// Manager creates and tracks MicroVM instances.
// All methods are safe for concurrent use.
type Manager struct {
	mu          sync.Mutex
	vms         map[string]*VM
	idleTimeout time.Duration
	stopIdle    chan struct{}
}

// NewManager creates a Manager. Pass [WithIdleTimeout] to enable auto-pause.
func NewManager(opts ...Option) *Manager {
	m := &Manager{
		vms:      make(map[string]*VM),
		stopIdle: make(chan struct{}),
	}
	for _, o := range opts {
		o(m)
	}
	if m.idleTimeout > 0 {
		go m.idleMonitor()
	}
	return m
}

// Close stops the idle monitor goroutine. Call it when the Manager is no
// longer needed.
func (m *Manager) Close() {
	select {
	case <-m.stopIdle:
	default:
		close(m.stopIdle)
	}
}

// Start spawns a Firecracker process, configures the VM from cfg, and boots
// it. It blocks until the VM is running or an error occurs.
//
// The firecracker binary must be in PATH. Root privileges are required.
func (m *Manager) Start(ctx context.Context, cfg Config) (*VM, error) {
	cfg = applyDefaults(cfg)

	if err := os.MkdirAll(filepath.Dir(cfg.SocketPath), 0o700); err != nil {
		return nil, fmt.Errorf("create socket dir: %w", err)
	}
	os.Remove(cfg.SocketPath)

	cmd := spawnCmd(ctx, cfg)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("spawn firecracker: %w", err)
	}

	if err := waitSocket(ctx, cfg.SocketPath); err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return nil, fmt.Errorf("socket not ready: %w", err)
	}

	v := newVM(cfg, cmd)
	go v.watch()

	if err := v.configure(ctx); err != nil {
		v.kill()
		return nil, fmt.Errorf("configure: %w", err)
	}
	if err := v.client.StartInstance(ctx); err != nil {
		v.kill()
		return nil, fmt.Errorf("start instance: %w", err)
	}

	v.mu.Lock()
	v.state = StateRunning
	v.mu.Unlock()

	m.register(v)
	return v, nil
}

// Stop shuts down a VM. It first sends Ctrl+Alt+Del for a graceful shutdown,
// then force-kills the process after a 5-second timeout.
func (m *Manager) Stop(ctx context.Context, id string) error {
	m.mu.Lock()
	v, ok := m.vms[id]
	if ok {
		delete(m.vms, id)
	}
	m.mu.Unlock()

	if !ok {
		return fmt.Errorf("VM %s not found", id)
	}

	_ = v.client.SendCtrlAltDel(ctx)

	select {
	case <-v.done:
	case <-time.After(5 * time.Second):
		v.cmd.Process.Kill()
		<-v.done
	}

	return nil
}

// Get returns the VM with the given ID, or nil if it does not exist.
func (m *Manager) Get(id string) *VM {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.vms[id]
}

// List returns the IDs of all tracked VMs.
func (m *Manager) List() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]string, 0, len(m.vms))
	for id := range m.vms {
		ids = append(ids, id)
	}
	return ids
}

// Touch signals activity for a VM, resetting its idle timer. If the VM was
// paused by the idle monitor, it is automatically resumed.
func (m *Manager) Touch(id string) {
	m.mu.Lock()
	v := m.vms[id]
	m.mu.Unlock()
	if v == nil {
		return
	}

	v.mu.Lock()
	wasIdlePaused := v.idlePaused
	v.lastActivity = time.Now()
	v.idlePaused = false
	v.mu.Unlock()

	if wasIdlePaused {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := v.client.ResumeVM(ctx); err == nil {
			v.mu.Lock()
			v.state = StateRunning
			v.mu.Unlock()
		}
	}
}

// ─── Idle monitor ─────────────────────────────────────────────────────────────

func (m *Manager) idleMonitor() {
	tick := time.NewTicker(m.idleTimeout / 2)
	defer tick.Stop()

	for {
		select {
		case <-m.stopIdle:
			return
		case now := <-tick.C:
			m.pauseIdleVMs(now)
		}
	}
}

func (m *Manager) pauseIdleVMs(now time.Time) {
	m.mu.Lock()
	vms := make([]*VM, 0, len(m.vms))
	for _, v := range m.vms {
		vms = append(vms, v)
	}
	m.mu.Unlock()

	for _, v := range vms {
		if !isIdle(v, now, m.idleTimeout) {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := v.client.PauseVM(ctx); err == nil {
			v.mu.Lock()
			v.state = StatePaused
			v.idlePaused = true
			v.mu.Unlock()
		}
		cancel()
	}
}

// isIdle reports whether v should be paused for inactivity.
// Extracted for unit testing without a live Firecracker process.
func isIdle(v *VM, now time.Time, timeout time.Duration) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.state == StateRunning && now.Sub(v.lastActivity) > timeout
}

// ─── Internal helpers ─────────────────────────────────────────────────────────

func applyDefaults(cfg Config) Config {
	if cfg.ID == "" {
		panic("VM ID is required")
	}
	if cfg.SocketPath == "" {
		cfg.SocketPath = defaultSocketPath(cfg.ID)
	}
	if cfg.VcpuCount == 0 {
		cfg.VcpuCount = 1
	}
	if cfg.MemSizeMib == 0 {
		cfg.MemSizeMib = 256
	}
	return cfg
}

func defaultSocketPath(id string) string {
	return filepath.Join("/run/firestarter", id+".sock")
}

func spawnCmd(ctx context.Context, cfg Config) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "firecracker",
		"--api-sock", cfg.SocketPath,
		"--id", cfg.ID,
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd
}

func newVM(cfg Config, cmd *exec.Cmd) *VM {
	return &VM{
		cfg:          cfg,
		client:       firego.New(cfg.SocketPath),
		cmd:          cmd,
		done:         make(chan struct{}),
		state:        StateStarting,
		lastActivity: time.Now(),
	}
}

func (m *Manager) register(v *VM) {
	m.mu.Lock()
	m.vms[v.cfg.ID] = v
	m.mu.Unlock()
}

func (v *VM) configure(ctx context.Context) error {
	bootArgs := v.cfg.BootArgs
	if bootArgs == "" {
		bootArgs = "console=ttyS0 reboot=k panic=1 pci=off"
	}

	if err := v.client.PutBootSource(ctx, &firego.BootSource{
		KernelImagePath: v.cfg.KernelPath,
		BootArgs:        firego.Ptr(bootArgs),
	}); err != nil {
		return fmt.Errorf("boot source: %w", err)
	}

	if err := v.client.PutMachineConfig(ctx, &firego.MachineConfiguration{
		VcpuCount:  v.cfg.VcpuCount,
		MemSizeMib: v.cfg.MemSizeMib,
	}); err != nil {
		return fmt.Errorf("machine config: %w", err)
	}

	if err := v.client.PutDrive(ctx, "rootfs", &firego.Drive{
		DriveID:      "rootfs",
		IsRootDevice: true,
		PathOnHost:   firego.Ptr(v.cfg.RootfsPath),
	}); err != nil {
		return fmt.Errorf("rootfs drive: %w", err)
	}

	if v.cfg.TapDevice != "" {
		if err := v.client.PutNetworkInterface(ctx, "eth0", &firego.NetworkInterface{
			IfaceID:     "eth0",
			HostDevName: v.cfg.TapDevice,
		}); err != nil {
			return fmt.Errorf("network interface: %w", err)
		}
	}

	return nil
}

// watch waits for the Firecracker process to exit, then cleans up.
// It is the only caller of cmd.Wait().
func (v *VM) watch() {
	v.cmd.Wait()
	os.Remove(v.cfg.SocketPath)
	v.mu.Lock()
	v.state = StateStopped
	v.mu.Unlock()
	close(v.done)
}

// kill force-kills the process and waits for watch() to finish.
func (v *VM) kill() {
	v.cmd.Process.Kill()
	<-v.done
}

// waitSocket polls until the Unix socket at path accepts connections,
// ctx is cancelled, or 5 seconds elapse.
func waitSocket(ctx context.Context, path string) error {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout.C:
			return fmt.Errorf("timeout waiting for socket %s", path)
		case <-tick.C:
			conn, err := net.DialTimeout("unix", path, 50*time.Millisecond)
			if err == nil {
				conn.Close()
				return nil
			}
		}
	}
}
