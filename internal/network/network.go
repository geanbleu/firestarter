// Package network manages host-side TAP interfaces used by Firecracker VMs.
//
// All operations use Linux ioctls directly via golang.org/x/sys/unix — no
// external commands are needed, keeping the binary statically compilable.
//
// Root privileges (or CAP_NET_ADMIN) are required.
package network

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// TUN/TAP flags (linux/if_tun.h) — not exported by golang.org/x/sys/unix.
const (
	iffTap  = uint16(0x0002) // create a TAP device, not a TUN device
	iffNoPi = uint16(0x1000) // do not prepend a packet-info header
)

// Bridge ioctls (linux/sockios.h) — not exported by golang.org/x/sys/unix.
const (
	siocBrAddIf = 0x89a2 // add interface to bridge
	siocBrDelIf = 0x89a3 // remove interface from bridge
)

// TapDevice represents a host TAP interface created for a VM.
type TapDevice struct {
	// Name is the host interface name (e.g. "tap-my-vm").
	Name string
	// Bridge is the bridge this interface is attached to, or empty.
	Bridge string
}

// Manager creates and removes TAP interfaces.
// All methods are safe for concurrent use.
type Manager struct{}

// NewManager creates a Manager.
func NewManager() *Manager { return &Manager{} }

// Create creates a persistent TAP interface named name and brings it up.
// If bridge is non-empty, the interface is added to that bridge.
// The caller must call Delete when the associated VM is stopped.
func (m *Manager) Create(name, bridge string) (*TapDevice, error) {
	if err := createTap(name); err != nil {
		return nil, err
	}

	if err := setIfUp(name); err != nil {
		_ = deleteTap(name)
		return nil, fmt.Errorf("bring up %s: %w", name, err)
	}

	if bridge != "" {
		if err := addToBridge(name, bridge); err != nil {
			_ = deleteTap(name)
			return nil, fmt.Errorf("add %s to bridge %s: %w", name, bridge, err)
		}
	}

	return &TapDevice{Name: name, Bridge: bridge}, nil
}

// Delete removes a TAP interface from its bridge (if any) and destroys it.
func (m *Manager) Delete(tap *TapDevice) error {
	if tap.Bridge != "" {
		if err := removeFromBridge(tap.Name, tap.Bridge); err != nil {
			return err
		}
	}
	return deleteTap(tap.Name)
}

// createTap opens /dev/net/tun, creates a TAP interface named name, and marks
// it as persistent so it survives after the file descriptor is closed.
func createTap(name string) error {
	f, err := os.OpenFile("/dev/net/tun", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open /dev/net/tun: %w", err)
	}
	defer f.Close()

	ifr, err := unix.NewIfreq(name)
	if err != nil {
		return fmt.Errorf("ifreq %s: %w", name, err)
	}
	ifr.SetUint16(iffTap | iffNoPi)

	if err := unix.IoctlIfreq(int(f.Fd()), unix.TUNSETIFF, ifr); err != nil {
		return fmt.Errorf("TUNSETIFF %s: %w", name, err)
	}

	return unix.IoctlSetInt(int(f.Fd()), unix.TUNSETPERSIST, 1)
}

// deleteTap reopens /dev/net/tun, reattaches to the named interface, and
// clears the persistent flag so the kernel destroys it when the fd is closed.
func deleteTap(name string) error {
	f, err := os.OpenFile("/dev/net/tun", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open /dev/net/tun: %w", err)
	}
	defer f.Close()

	ifr, err := unix.NewIfreq(name)
	if err != nil {
		return err
	}
	ifr.SetUint16(iffTap | iffNoPi)

	if err := unix.IoctlIfreq(int(f.Fd()), unix.TUNSETIFF, ifr); err != nil {
		return fmt.Errorf("TUNSETIFF %s: %w", name, err)
	}

	return unix.IoctlSetInt(int(f.Fd()), unix.TUNSETPERSIST, 0)
}

// setIfUp sets the IFF_UP flag on the named interface, equivalent to
// "ip link set <name> up".
func setIfUp(name string) error {
	sock, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(sock)

	ifr, err := unix.NewIfreq(name)
	if err != nil {
		return err
	}

	if err := unix.IoctlIfreq(sock, unix.SIOCGIFFLAGS, ifr); err != nil {
		return fmt.Errorf("SIOCGIFFLAGS %s: %w", name, err)
	}

	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)

	if err := unix.IoctlIfreq(sock, unix.SIOCSIFFLAGS, ifr); err != nil {
		return fmt.Errorf("SIOCSIFFLAGS %s: %w", name, err)
	}

	return nil
}

// addToBridge attaches tap to bridge.
func addToBridge(tap, bridge string) error {
	return bridgeIf(tap, bridge, siocBrAddIf)
}

// removeFromBridge detaches tap from bridge.
func removeFromBridge(tap, bridge string) error {
	return bridgeIf(tap, bridge, siocBrDelIf)
}

// SetAddr assigns an IPv4 address in CIDR notation to the named interface.
// Equivalent to "ip addr add <cidr> dev <name>".
func (m *Manager) SetAddr(name, cidr string) error {
	ip, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return fmt.Errorf("parse cidr %s: %w", cidr, err)
	}
	ones, _ := ipnet.Mask.Size()
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return fmt.Errorf("interface %s: %w", name, err)
	}

	sock, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer unix.Close(sock)

	ifm := unix.IfAddrmsg{
		Family:    unix.AF_INET,
		Prefixlen: uint8(ones),
		Index:     uint32(iface.Index),
	}
	ip4 := ip.To4()
	attrs := append(netlinkAttr(unix.IFA_LOCAL, ip4), netlinkAttr(unix.IFA_ADDRESS, ip4)...)
	ifmBytes := (*[unix.SizeofIfAddrmsg]byte)(unsafe.Pointer(&ifm))[:]
	payload := append(ifmBytes, attrs...)

	hdr := unix.NlMsghdr{
		Len:   uint32(unix.SizeofNlMsghdr + len(payload)),
		Type:  unix.RTM_NEWADDR,
		Flags: unix.NLM_F_REQUEST | unix.NLM_F_CREATE | unix.NLM_F_REPLACE,
		Seq:   1,
	}
	hdrBytes := (*[unix.SizeofNlMsghdr]byte)(unsafe.Pointer(&hdr))[:]
	_, err = unix.Write(sock, append(hdrBytes, payload...))
	return err
}

func netlinkAttr(typ uint16, data []byte) []byte {
	l := unix.SizeofRtAttr + len(data)
	b := make([]byte, l)
	binary.LittleEndian.PutUint16(b[0:], uint16(l))
	binary.LittleEndian.PutUint16(b[2:], typ)
	copy(b[unix.SizeofRtAttr:], data)
	return b
}

// bridgeIf issues a SIOCBRADDIF or SIOCBRDELIF ioctl on bridge to attach or
// detach tap. The ioctl takes the ifindex of tap in the ifreq data field.
func bridgeIf(tap, bridge string, req uint) error {
	iface, err := net.InterfaceByName(tap)
	if err != nil {
		return fmt.Errorf("interface %s: %w", tap, err)
	}

	sock, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(sock)

	ifr, err := unix.NewIfreq(bridge)
	if err != nil {
		return err
	}
	ifr.SetUint32(uint32(iface.Index))

	if err := unix.IoctlIfreq(sock, req, ifr); err != nil {
		return fmt.Errorf("bridge ioctl 0x%x %s→%s: %w", req, tap, bridge, err)
	}

	return nil
}
