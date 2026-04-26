//go:build linux

// guest-agent runs as PID 1 inside the Firecracker microVM.
//
// Boot sequence:
//  1. Mount essential filesystems (proc, sys, dev, devpts, tmpfs).
//  2. Bring up lo + eth0; add a host route to the MMDS IP.
//  3. Fetch the JSON config from MMDS at /firestarter.
//  4. Mount additional drives at the declared paths.
//  5. exec() the original Docker entrypoint, replacing this process as PID 1.
//
// If MMDS is unreachable or returns no config the agent falls back to
// exec-ing /sbin/init so plain VMs continue to work.
package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	mmdsIP      = "169.254.169.254"
	mmdsURL     = "http://" + mmdsIP + "/firestarter"
	mmdsTimeout = 5 * time.Second
	fallbackInit = "/sbin/init"
)

// Config is the structure written to MMDS by firestarter run.
type Config struct {
	Volumes    []VolumeMount `json:"volumes"`
	Entrypoint []string      `json:"entrypoint"`
	Env        []string      `json:"env"`
	Workdir    string        `json:"workdir"`
}

// VolumeMount describes one additional drive to attach inside the guest.
type VolumeMount struct {
	// Dev is the block device path, e.g. "/dev/vdb".
	Dev string `json:"dev"`
	// Path is the guest mountpoint, e.g. "/data".
	Path string `json:"path"`
	// Ro mounts the device read-only when true.
	Ro bool `json:"ro"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "firestarter-agent: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	if err := mountEssential(); err != nil {
		return fmt.Errorf("mount essential: %w", err)
	}

	if err := setupNetwork(); err != nil {
		// Non-fatal: MMDS may be unreachable but the VM might still be usable.
		fmt.Fprintf(os.Stderr, "firestarter-agent: network setup: %v\n", err)
	}

	cfg, err := fetchConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "firestarter-agent: MMDS unavailable (%v), falling back to %s\n", err, fallbackInit)
		return execFallback()
	}

	for i, v := range cfg.Volumes {
		if err := mountVolume(v); err != nil {
			return fmt.Errorf("volume[%d] %s→%s: %w", i, v.Dev, v.Path, err)
		}
	}

	return execEntrypoint(cfg)
}

// ─── filesystems ─────────────────────────────────────────────────────────────

func mountEssential() error {
	type mnt struct {
		src, dst, fs string
		flags        uintptr
	}
	mounts := []mnt{
		{"proc", "/proc", "proc", unix.MS_NODEV | unix.MS_NOEXEC | unix.MS_NOSUID},
		{"sys", "/sys", "sysfs", unix.MS_NODEV | unix.MS_NOEXEC | unix.MS_NOSUID},
		{"dev", "/dev", "devtmpfs", unix.MS_NOSUID},
		{"devpts", "/dev/pts", "devpts", unix.MS_NOSUID | unix.MS_NOEXEC},
		{"tmpfs", "/run", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV},
	}
	for _, m := range mounts {
		os.MkdirAll(m.dst, 0o755)
		if err := unix.Mount(m.src, m.dst, m.fs, m.flags, ""); err != nil && err != unix.EBUSY {
			return fmt.Errorf("mount %s: %w", m.dst, err)
		}
	}
	return nil
}

// ─── network ─────────────────────────────────────────────────────────────────

func setupNetwork() error {
	for _, iface := range []string{"lo", "eth0"} {
		if err := bringIfaceUp(iface); err != nil {
			return fmt.Errorf("bring up %s: %w", iface, err)
		}
	}
	idx, err := ifaceIndex("eth0")
	if err != nil {
		return fmt.Errorf("ifindex eth0: %w", err)
	}
	if err := addHostRoute(net.ParseIP(mmdsIP).To4(), idx); err != nil {
		return fmt.Errorf("add MMDS route: %w", err)
	}
	return nil
}

func bringIfaceUp(name string) error {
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
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(sock, unix.SIOCSIFFLAGS, ifr)
}

func ifaceIndex(name string) (int, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return 0, err
	}
	return iface.Index, nil
}

// addHostRoute adds a /32 host route for dst via ifindex using RTM_NEWROUTE.
func addHostRoute(dst net.IP, ifindex int) error {
	sock, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer unix.Close(sock)

	msg := buildRouteMsg(dst, ifindex)
	_, err = unix.Write(sock, msg)
	return err
}

func buildRouteMsg(dst net.IP, ifindex int) []byte {
	rtm := unix.RtMsg{
		Family:   unix.AF_INET,
		Dst_len:  32,
		Table:    unix.RT_TABLE_MAIN,
		Protocol: unix.RTPROT_STATIC,
		Scope:    unix.RT_SCOPE_LINK,
		Type:     unix.RTN_UNICAST,
	}

	attrs := append(
		nlAttr(unix.RTA_DST, dst.To4()),
		nlAttr(unix.RTA_OIF, uint32LE(uint32(ifindex)))...,
	)

	rtmBytes := (*[unix.SizeofRtMsg]byte)(unsafe.Pointer(&rtm))[:]
	payload := append(rtmBytes, attrs...)

	hdr := unix.NlMsghdr{
		Len:   uint32(unix.SizeofNlMsghdr + len(payload)),
		Type:  unix.RTM_NEWROUTE,
		Flags: unix.NLM_F_REQUEST | unix.NLM_F_CREATE,
		Seq:   1,
	}
	hdrBytes := (*[unix.SizeofNlMsghdr]byte)(unsafe.Pointer(&hdr))[:]
	return append(hdrBytes, payload...)
}

func nlAttr(typ uint16, data []byte) []byte {
	l := unix.SizeofRtAttr + len(data)
	b := make([]byte, l)
	binary.LittleEndian.PutUint16(b[0:], uint16(l))
	binary.LittleEndian.PutUint16(b[2:], typ)
	copy(b[unix.SizeofRtAttr:], data)
	return b
}

func uint32LE(v uint32) []byte {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, v)
	return b
}

// ─── MMDS ────────────────────────────────────────────────────────────────────

func fetchConfig() (*Config, error) {
	client := &http.Client{Timeout: mmdsTimeout}

	// Retry briefly; the MMDS may take a moment to be reachable after boot.
	var (
		resp *http.Response
		err  error
	)
	for attempt := 0; attempt < 5; attempt++ {
		resp, err = client.Get(mmdsURL)
		if err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("no firestarter config in MMDS")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("MMDS HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(body, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	return &cfg, nil
}

// ─── volumes ─────────────────────────────────────────────────────────────────

func mountVolume(v VolumeMount) error {
	if err := os.MkdirAll(v.Path, 0o755); err != nil {
		return err
	}
	flags := uintptr(unix.MS_NOATIME)
	if v.Ro {
		flags |= unix.MS_RDONLY
	}
	return unix.Mount(v.Dev, v.Path, "ext4", flags, "")
}

// ─── exec ────────────────────────────────────────────────────────────────────

func execEntrypoint(cfg *Config) error {
	if len(cfg.Entrypoint) == 0 {
		return execFallback()
	}

	env := cfg.Env
	if len(env) == 0 {
		env = os.Environ()
	}

	if cfg.Workdir != "" {
		if err := os.Chdir(cfg.Workdir); err != nil {
			fmt.Fprintf(os.Stderr, "firestarter-agent: chdir %s: %v\n", cfg.Workdir, err)
		}
	}

	argv0, err := lookPath(cfg.Entrypoint[0])
	if err != nil {
		argv0 = cfg.Entrypoint[0]
	}
	return syscall.Exec(argv0, cfg.Entrypoint, env)
}

func execFallback() error {
	return syscall.Exec(fallbackInit, []string{fallbackInit}, os.Environ())
}

// lookPath is a minimal PATH search (avoids importing os/exec which pulls in more deps).
func lookPath(file string) (string, error) {
	if len(file) > 0 && file[0] == '/' {
		return file, nil
	}
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	for _, dir := range filepath.SplitList(path) {
		full := dir + "/" + file
		if fi, err := os.Stat(full); err == nil && fi.Mode()&0o111 != 0 {
			return full, nil
		}
	}
	return "", fmt.Errorf("%s: not found in PATH", file)
}
