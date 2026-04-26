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
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
	"unsafe"

	"github.com/geanbleu/firego"
	"golang.org/x/sys/unix"
)

// Linux PTY ioctls — stable kernel ABI, safe to hardcode.
const (
	ioctlTIOCGPTN   = 0x80045430 // get PTY slave number (uint32 out)
	ioctlTIOCSPTLCK = 0x40045431 // set PTY lock (int32 in, 0 = unlock)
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
	// PIDPath is where the Firecracker process PID is written for external control.
	// Defaults to /run/firestarter/<ID>.pid.
	PIDPath string
	// Entrypoint is the command the guest-agent will exec after boot.
	// Sourced from the Docker image ENTRYPOINT+CMD. Passed via MMDS.
	Entrypoint []string
	// Env is the guest environment. Sourced from the Docker image ENV.
	Env []string
	// Workdir is the working directory for the guest entrypoint.
	Workdir string
	// Hostname is set as the VM hostname. Defaults to the VM ID.
	Hostname string
	// GuestIP is the guest eth0 address in CIDR notation, e.g. "172.16.0.2/30".
	GuestIP string
	// GatewayIP is the default route gateway for the guest, e.g. "172.16.0.1".
	GatewayIP string
	// DNS are the nameservers written to /etc/resolv.conf in the guest.
	// Defaults to ["8.8.8.8", "8.8.4.4"] if empty.
	DNS []string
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
	// masterFd is the PTY master. Reading it yields guest serial output;
	// writing to it sends keystrokes to the guest.
	masterFd *os.File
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

// Done returns a channel that is closed when the VM process exits.
func (v *VM) Done() <-chan struct{} { return v.done }

// Master returns the PTY master file for this VM. The caller may read from it
// to receive guest serial output and write to it to send input.
func (v *VM) Master() *os.File { return v.masterFd }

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

	// Open a PTY pair. Firecracker uses the slave as stdin/stdout so that
	// isatty(stdin) returns true and serial input is enabled. We keep the
	// master to relay I/O to attach clients.
	master, slave, err := openPTY()
	if err != nil {
		return nil, fmt.Errorf("open pty: %w", err)
	}

	cmd := spawnCmd(ctx, cfg)
	cmd.Stdin = slave
	cmd.Stdout = slave

	if err := cmd.Start(); err != nil {
		master.Close()
		slave.Close()
		return nil, fmt.Errorf("spawn firecracker: %w", err)
	}
	// The slave is now inherited by the child; close our copy so that when
	// Firecracker exits the master will see EOF.
	slave.Close()

	// Record PID for external stop/kill commands.
	_ = os.WriteFile(cfg.PIDPath, fmt.Appendf(nil, "%d\n", cmd.Process.Pid), 0o644)

	if err := waitSocket(ctx, cfg.SocketPath); err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		master.Close()
		return nil, fmt.Errorf("socket not ready: %w", err)
	}

	v := newVM(cfg, cmd, master)
	go v.watch()

	if err := v.configure(ctx); err != nil {
		v.kill()
		return nil, fmt.Errorf("configure: %w", err)
	}
	if err := v.client.StartInstance(ctx); err != nil {
		v.kill()
		return nil, fmt.Errorf("start instance: %w", err)
	}

	if err := v.putMMDS(ctx); err != nil {
		v.kill()
		return nil, fmt.Errorf("mmds data: %w", err)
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
	if cfg.PIDPath == "" {
		cfg.PIDPath = defaultPIDPath(cfg.ID)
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

func defaultSerialPath(id string) string {
	return filepath.Join("/run/firestarter", id+".tty")
}

func defaultConsolePath(id string) string {
	return filepath.Join("/run/firestarter", id+".console")
}

func defaultPIDPath(id string) string {
	return filepath.Join("/run/firestarter", id+".pid")
}

// SocketPath returns the Firecracker API socket path for the given VM ID.
func SocketPath(id string) string { return defaultSocketPath(id) }

// SerialPath returns the serial console output path for the given VM ID.
func SerialPath(id string) string { return defaultSerialPath(id) }

// ConsolePath returns the Unix socket used by attach clients for the given VM ID.
func ConsolePath(id string) string { return defaultConsolePath(id) }

// PIDPath returns the PID file path for the given VM ID.
func PIDPath(id string) string { return defaultPIDPath(id) }

// openPTY opens a new PTY pair and returns (master, slave).
// Firecracker should use the slave as stdin/stdout so that isatty(stdin)
// returns true and serial keyboard input is enabled.
func openPTY() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open ptmx: %w", err)
	}

	// TIOCGPTN: kernel writes the slave PTY number into n.
	var n uint32
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, master.Fd(),
		ioctlTIOCGPTN, uintptr(unsafe.Pointer(&n))); errno != 0 {
		master.Close()
		return nil, nil, fmt.Errorf("TIOCGPTN: %w", errno)
	}
	slavePath := fmt.Sprintf("/dev/pts/%d", n)

	// TIOCSPTLCK: unlock the slave (0 = unlocked).
	lock := int32(0)
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, master.Fd(),
		ioctlTIOCSPTLCK, uintptr(unsafe.Pointer(&lock))); errno != 0 {
		master.Close()
		return nil, nil, fmt.Errorf("TIOCSPTLCK: %w", errno)
	}

	slave, err := os.OpenFile(slavePath, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		return nil, nil, fmt.Errorf("open slave %s: %w", slavePath, err)
	}
	return master, slave, nil
}

func spawnCmd(ctx context.Context, cfg Config) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "firecracker",
		"--api-sock", cfg.SocketPath,
		"--id", cfg.ID,
	)
	// stdin/stdout are set to the PTY slave by Start(); stderr keeps going to
	// the host so Firecracker's own log messages remain visible.
	cmd.Stderr = os.Stderr
	return cmd
}

func newVM(cfg Config, cmd *exec.Cmd, master *os.File) *VM {
	return &VM{
		cfg:          cfg,
		client:       firego.New(cfg.SocketPath),
		cmd:          cmd,
		masterFd:     master,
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
		if err := v.client.PutMMDSConfig(ctx, &firego.MmdsConfig{
			NetworkInterfaces: []string{"eth0"},
		}); err != nil {
			return fmt.Errorf("mmds config: %w", err)
		}
	}

	return nil
}

// putMMDS writes the guest config into the MMDS data store so the guest-agent
// can fetch it after boot.
//
// MMDS v1 returns nested objects as a newline-separated key listing, not as
// JSON. Storing the entire config as a single JSON string (leaf value) means
// the guest receives the raw JSON text and can unmarshal it directly.
func (v *VM) putMMDS(ctx context.Context) error {
	if v.cfg.TapDevice == "" {
		return nil
	}
	dns := v.cfg.DNS
	if len(dns) == 0 {
		dns = []string{"8.8.8.8", "8.8.4.4"}
	}
	hostname := v.cfg.Hostname
	if hostname == "" {
		hostname = v.cfg.ID
	}
	cfgJSON, err := json.Marshal(map[string]any{
		"entrypoint": v.cfg.Entrypoint,
		"env":        v.cfg.Env,
		"workdir":    v.cfg.Workdir,
		"volumes":    []any{},
		"hostname":   hostname,
		"network": map[string]any{
			"ip":      v.cfg.GuestIP,
			"gateway": v.cfg.GatewayIP,
			"dns":     dns,
		},
	})
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	return v.client.PutMMDS(ctx, firego.MmdsContentsObject{
		"firestarter": string(cfgJSON),
	})
}

// watch waits for the Firecracker process to exit, then cleans up.
// It is the only caller of cmd.Wait().
func (v *VM) watch() {
	v.cmd.Wait()
	v.masterFd.Close()
	os.Remove(v.cfg.SocketPath)
	os.Remove(v.cfg.PIDPath)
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
