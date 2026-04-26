// Package vm manages the lifecycle of Firecracker MicroVMs.
package vm

import (
	"context"

	"github.com/geanbleu/firego"
)

// Config holds everything needed to start a MicroVM.
type Config struct {
	// ID is the unique identifier for this VM.
	ID string
	// SocketPath is the Firecracker Unix socket path for this instance.
	SocketPath string
	// KernelPath is the host path to the uncompressed kernel image.
	KernelPath string
	// RootfsPath is the host path to the ext4 root filesystem image.
	RootfsPath string
	// TapDevice is the name of the host TAP interface for networking.
	TapDevice string
	// VcpuCount is the number of virtual CPUs.
	VcpuCount int
	// MemSizeMib is the amount of guest memory in MiB.
	MemSizeMib int
	// BootArgs are extra kernel command-line parameters.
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

// VM represents a running or stopped MicroVM instance.
type VM struct {
	cfg    Config
	client *firego.Client
	state  State
}

// Manager creates and tracks MicroVM instances.
type Manager struct {
	vms map[string]*VM
}

// NewManager creates a Manager.
func NewManager() *Manager {
	return &Manager{vms: make(map[string]*VM)}
}

// Start creates and boots a new MicroVM from cfg.
func (m *Manager) Start(ctx context.Context, cfg Config) (*VM, error) {
	panic("not implemented")
}

// Stop shuts down a running VM and releases its resources.
func (m *Manager) Stop(ctx context.Context, id string) error {
	panic("not implemented")
}

// Get returns the VM with the given ID, or nil if not found.
func (m *Manager) Get(id string) *VM {
	return m.vms[id]
}

// State returns the current state of the VM.
func (v *VM) State() State { return v.state }

// Pause suspends the VM.
func (v *VM) Pause(ctx context.Context) error {
	panic("not implemented")
}

// Resume resumes a paused VM.
func (v *VM) Resume(ctx context.Context) error {
	panic("not implemented")
}
