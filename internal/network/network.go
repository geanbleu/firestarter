// Package network manages host-side TAP interfaces used by Firecracker VMs.
package network

// TapDevice represents a host TAP interface attached to a VM.
type TapDevice struct {
	// Name is the host interface name (e.g. "tap0").
	Name string
	// Bridge is the optional bridge the TAP interface is attached to.
	Bridge string
}

// Manager creates and removes TAP interfaces.
type Manager struct{}

// NewManager creates a Manager.
func NewManager() *Manager {
	return &Manager{}
}

// Create creates a new TAP interface with the given name and attaches it to
// bridge if non-empty. The caller is responsible for calling Delete when the
// VM is stopped.
func (m *Manager) Create(name, bridge string) (*TapDevice, error) {
	panic("not implemented")
}

// Delete removes the TAP interface.
func (m *Manager) Delete(tap *TapDevice) error {
	panic("not implemented")
}
