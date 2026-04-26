package network

import (
	"net"
	"os"
	"testing"
)

// requireRoot skips the test unless running as root (UID 0).
// TAP and bridge operations require CAP_NET_ADMIN.
func requireRoot(t *testing.T) {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("requires root / CAP_NET_ADMIN")
	}
}

func TestNewManager(t *testing.T) {
	m := NewManager()
	if m == nil {
		t.Fatal("NewManager returned nil")
	}
}

func TestCreateDelete(t *testing.T) {
	requireRoot(t)

	const name = "firego-test0"
	m := NewManager()

	tap, err := m.Create(name, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if tap.Name != name {
		t.Errorf("Name = %q, want %q", tap.Name, name)
	}
	if tap.Bridge != "" {
		t.Errorf("Bridge = %q, want empty", tap.Bridge)
	}

	// Interface must exist and be UP after Create.
	iface, err := net.InterfaceByName(name)
	if err != nil {
		t.Fatalf("interface not found after create: %v", err)
	}
	if iface.Flags&net.FlagUp == 0 {
		t.Error("interface is not UP after create")
	}

	if err := m.Delete(tap); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// Interface must be gone after Delete.
	if _, err := net.InterfaceByName(name); err == nil {
		t.Error("interface still exists after delete")
	}
}

func TestCreate_duplicateName(t *testing.T) {
	requireRoot(t)

	const name = "firego-dup0"
	m := NewManager()

	tap, err := m.Create(name, "")
	if err != nil {
		t.Fatalf("first Create: %v", err)
	}
	defer m.Delete(tap)

	// Creating a second interface with the same name must fail.
	if _, err := m.Create(name, ""); err == nil {
		t.Fatal("expected error on duplicate name, got nil")
	}
}

func TestDelete_noInterface(t *testing.T) {
	requireRoot(t)

	m := NewManager()
	err := m.Delete(&TapDevice{Name: "firego-ghost0"})
	if err == nil {
		t.Fatal("expected error deleting non-existent interface, got nil")
	}
}
