// Package vm manages the lifecycle of Firecracker MicroVM processes.
//
// Each VM is backed by an independent firecracker process with its own Unix
// socket. The Manager spawns and tracks these processes, configures each VM
// via the firego client, and handles graceful shutdown.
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
	done chan struct{}
	mu   sync.Mutex
	state State
}

// State returns the current state of the VM.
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
	v.mu.Unlock()
	return nil
}

// Client returns the underlying firego client for direct API access.
func (v *VM) Client() *firego.Client { return v.client }

// Manager creates and tracks MicroVM instances.
// All methods are safe for concurrent use.
type Manager struct {
	mu  sync.Mutex
	vms map[string]*VM
}

// NewManager creates a Manager.
func NewManager() *Manager {
	return &Manager{vms: make(map[string]*VM)}
}

// Start spawns a Firecracker process, configures the VM from cfg, and boots it.
// It blocks until the VM is running or an error occurs.
//
// The firecracker binary must be in PATH. Root privileges are required.
func (m *Manager) Start(ctx context.Context, cfg Config) (*VM, error) {
	if cfg.ID == "" {
		return nil, fmt.Errorf("VM ID is required")
	}
	if cfg.SocketPath == "" {
		cfg.SocketPath = filepath.Join("/run/firestarter", cfg.ID+".sock")
	}
	if cfg.VcpuCount == 0 {
		cfg.VcpuCount = 1
	}
	if cfg.MemSizeMib == 0 {
		cfg.MemSizeMib = 256
	}

	if err := os.MkdirAll(filepath.Dir(cfg.SocketPath), 0o700); err != nil {
		return nil, fmt.Errorf("create socket dir: %w", err)
	}
	os.Remove(cfg.SocketPath)

	cmd := exec.CommandContext(ctx, "firecracker",
		"--api-sock", cfg.SocketPath,
		"--id", cfg.ID,
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("spawn firecracker: %w", err)
	}

	if err := waitSocket(ctx, cfg.SocketPath); err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return nil, fmt.Errorf("socket not ready: %w", err)
	}

	vm := &VM{
		cfg:    cfg,
		client: firego.New(cfg.SocketPath),
		cmd:    cmd,
		done:   make(chan struct{}),
		state:  StateStarting,
	}
	go vm.watch()

	if err := vm.configure(ctx); err != nil {
		vm.kill()
		return nil, fmt.Errorf("configure: %w", err)
	}

	if err := vm.client.StartInstance(ctx); err != nil {
		vm.kill()
		return nil, fmt.Errorf("start instance: %w", err)
	}

	vm.mu.Lock()
	vm.state = StateRunning
	vm.mu.Unlock()

	m.mu.Lock()
	m.vms[cfg.ID] = vm
	m.mu.Unlock()

	return vm, nil
}

// Stop shuts down a VM. It first sends Ctrl+Alt+Del for a graceful shutdown,
// then force-kills the process after a 5-second timeout.
func (m *Manager) Stop(ctx context.Context, id string) error {
	m.mu.Lock()
	vm, ok := m.vms[id]
	if ok {
		delete(m.vms, id)
	}
	m.mu.Unlock()

	if !ok {
		return fmt.Errorf("VM %s not found", id)
	}

	// Request a graceful guest shutdown.
	_ = vm.client.SendCtrlAltDel(ctx)

	select {
	case <-vm.done:
	case <-time.After(5 * time.Second):
		vm.cmd.Process.Kill()
		<-vm.done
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

// configure applies the full pre-boot configuration to the VM via the firego client.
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
