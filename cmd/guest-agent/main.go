//go:build linux

// guest-agent runs as PID 1 inside the Firecracker microVM.
//
// Boot sequence:
//  1. Mount essential filesystems (proc, sys, dev, devpts, tmpfs, shm, mqueue, cgroup2).
//  2. Bring up lo + eth0; add a host route to the MMDS IP.
//  3. Fetch the JSON config from MMDS at /firestarter.
//  4. Configure eth0 IP, default gateway, /etc/resolv.conf, hostname, /etc/hosts.
//  5. Mount additional drives at the declared paths.
//  6. exec() the original Docker entrypoint, replacing this process as PID 1.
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
	mmdsIP       = "169.254.169.254"
	mmdsURL      = "http://" + mmdsIP + "/firestarter"
	mmdsTimeout  = 5 * time.Second
	fallbackInit = "/bin/sh"
)

// Config is the structure written to MMDS by firestarter run.
type Config struct {
	Volumes    []VolumeMount  `json:"volumes"`
	Entrypoint []string       `json:"entrypoint"`
	Env        []string       `json:"env"`
	Workdir    string         `json:"workdir"`
	Hostname   string         `json:"hostname"`
	Network    *NetworkConfig `json:"network,omitempty"`
}

// NetworkConfig carries IP/gateway/DNS for the guest interface.
type NetworkConfig struct {
	IP      string   `json:"ip"`
	Gateway string   `json:"gateway"`
	DNS     []string `json:"dns"`
}

// VolumeMount describes one additional drive to attach inside the guest.
type VolumeMount struct {
	Dev  string `json:"dev"`
	Path string `json:"path"`
	Ro   bool   `json:"ro"`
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

	// Minimal network bootstrap: lo + eth0 up, MMDS host route.
	// Full IP/gateway config comes after we fetch it from MMDS.
	if err := bootstrapNetwork(); err != nil {
		fmt.Fprintf(os.Stderr, "firestarter-agent: bootstrap network: %v\n", err)
	}

	cfg, err := fetchConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "firestarter-agent: MMDS unavailable (%v), falling back to %s\n", err, fallbackInit)
		return execFallback()
	}

	if err := configureNetwork(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "firestarter-agent: configure network: %v\n", err)
	}

	if err := setupHostname(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "firestarter-agent: set hostname: %v\n", err)
	}

	if err := writeHosts(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "firestarter-agent: write hosts: %v\n", err)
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
		data         string
	}
	mounts := []mnt{
		{"proc", "/proc", "proc", unix.MS_NODEV | unix.MS_NOEXEC | unix.MS_NOSUID, ""},
		{"sys", "/sys", "sysfs", unix.MS_NODEV | unix.MS_NOEXEC | unix.MS_NOSUID, ""},
		{"dev", "/dev", "devtmpfs", unix.MS_NOSUID, ""},
		{"devpts", "/dev/pts", "devpts", unix.MS_NOSUID | unix.MS_NOEXEC, ""},
		{"tmpfs", "/run", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, ""},
		// Shared memory — needed by shm_open, sem_open, and many runtimes.
		{"tmpfs", "/dev/shm", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, "mode=1777"},
		// POSIX message queues.
		{"mqueue", "/dev/mqueue", "mqueue", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, ""},
		// cgroup v2 — needed by systemd images and resource-aware apps.
		{"cgroup2", "/sys/fs/cgroup", "cgroup2", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC | unix.MS_RELATIME, ""},
	}
	for _, m := range mounts {
		os.MkdirAll(m.dst, 0o755)
		if err := unix.Mount(m.src, m.dst, m.fs, m.flags, m.data); err != nil && err != unix.EBUSY {
			// cgroup2 may not be available on older kernels; non-fatal.
			if m.fs == "cgroup2" {
				fmt.Fprintf(os.Stderr, "firestarter-agent: mount %s (cgroup2): %v — skipping\n", m.dst, err)
				continue
			}
			return fmt.Errorf("mount %s: %w", m.dst, err)
		}
	}
	os.MkdirAll("/tmp", 0o1777)
	return nil
}

// ─── network ─────────────────────────────────────────────────────────────────

// bootstrapNetwork brings up lo and eth0 and adds a host route to the MMDS IP
// so fetchConfig can reach 169.254.169.254 before we have a full IP assigned.
func bootstrapNetwork() error {
	for _, iface := range []string{"lo", "eth0"} {
		if err := bringIfaceUp(iface); err != nil {
			return fmt.Errorf("bring up %s: %w", iface, err)
		}
	}
	// A non-zero source IP is required for ARP to succeed. Assign a
	// link-local bootstrap address; it will coexist with the real IP once
	// we receive it from MMDS.
	if err := setIfAddr("eth0", "169.254.0.2/16"); err != nil {
		return fmt.Errorf("set bootstrap addr: %w", err)
	}
	idx, err := ifaceIndex("eth0")
	if err != nil {
		return fmt.Errorf("ifindex eth0: %w", err)
	}
	return addHostRoute(net.ParseIP(mmdsIP).To4(), idx)
}

// configureNetwork applies the full network config received from MMDS:
// static IP on eth0, default gateway, and /etc/resolv.conf.
func configureNetwork(cfg *Config) error {
	n := cfg.Network
	if n == nil {
		return nil
	}

	if n.IP != "" {
		if err := setIfAddr("eth0", n.IP); err != nil {
			return fmt.Errorf("set eth0 addr: %w", err)
		}
	}

	idx, err := ifaceIndex("eth0")
	if err != nil {
		return fmt.Errorf("ifindex eth0: %w", err)
	}

	if n.Gateway != "" {
		gw := net.ParseIP(n.Gateway)
		if gw == nil {
			return fmt.Errorf("invalid gateway IP: %s", n.Gateway)
		}
		if err := addDefaultRoute(gw.To4(), idx); err != nil {
			return fmt.Errorf("add default route: %w", err)
		}
	}

	if len(n.DNS) > 0 {
		if err := writeResolvConf(n.DNS); err != nil {
			return fmt.Errorf("write resolv.conf: %w", err)
		}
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

// setIfAddr assigns a CIDR address to the named interface via RTM_NEWADDR.
func setIfAddr(name, cidr string) error {
	ip, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return fmt.Errorf("parse cidr: %w", err)
	}
	ones, _ := ipnet.Mask.Size()
	ifidx, err := ifaceIndex(name)
	if err != nil {
		return err
	}

	sock, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer unix.Close(sock)

	_, err = unix.Write(sock, buildAddrMsg(ip.To4(), uint8(ones), uint32(ifidx)))
	return err
}

func buildAddrMsg(ip net.IP, prefixLen uint8, ifindex uint32) []byte {
	ifm := unix.IfAddrmsg{
		Family:    unix.AF_INET,
		Prefixlen: prefixLen,
		Index:     ifindex,
	}
	attrs := append(nlAttr(unix.IFA_LOCAL, ip), nlAttr(unix.IFA_ADDRESS, ip)...)
	ifmBytes := (*[unix.SizeofIfAddrmsg]byte)(unsafe.Pointer(&ifm))[:]
	payload := append(ifmBytes, attrs...)
	hdr := unix.NlMsghdr{
		Len:   uint32(unix.SizeofNlMsghdr + len(payload)),
		Type:  unix.RTM_NEWADDR,
		Flags: unix.NLM_F_REQUEST | unix.NLM_F_CREATE | unix.NLM_F_REPLACE,
		Seq:   2,
	}
	hdrBytes := (*[unix.SizeofNlMsghdr]byte)(unsafe.Pointer(&hdr))[:]
	return append(hdrBytes, payload...)
}

// addHostRoute adds a /32 host route for dst via ifindex (used for MMDS link-local).
func addHostRoute(dst net.IP, ifindex int) error {
	sock, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer unix.Close(sock)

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
	_, err = unix.Write(sock, append(hdrBytes, payload...))
	return err
}

// addDefaultRoute adds a 0.0.0.0/0 route via gateway on ifindex.
func addDefaultRoute(gateway net.IP, ifindex int) error {
	sock, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer unix.Close(sock)

	rtm := unix.RtMsg{
		Family:   unix.AF_INET,
		Dst_len:  0,
		Table:    unix.RT_TABLE_MAIN,
		Protocol: unix.RTPROT_STATIC,
		Scope:    unix.RT_SCOPE_UNIVERSE,
		Type:     unix.RTN_UNICAST,
	}
	attrs := append(
		nlAttr(unix.RTA_GATEWAY, gateway),
		nlAttr(unix.RTA_OIF, uint32LE(uint32(ifindex)))...,
	)
	rtmBytes := (*[unix.SizeofRtMsg]byte)(unsafe.Pointer(&rtm))[:]
	payload := append(rtmBytes, attrs...)
	hdr := unix.NlMsghdr{
		Len:   uint32(unix.SizeofNlMsghdr + len(payload)),
		Type:  unix.RTM_NEWROUTE,
		Flags: unix.NLM_F_REQUEST | unix.NLM_F_CREATE,
		Seq:   3,
	}
	hdrBytes := (*[unix.SizeofNlMsghdr]byte)(unsafe.Pointer(&hdr))[:]
	_, err = unix.Write(sock, append(hdrBytes, payload...))
	return err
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

// ─── hostname / hosts / resolv ────────────────────────────────────────────────

func setupHostname(cfg *Config) error {
	if cfg.Hostname == "" {
		return nil
	}
	return unix.Sethostname([]byte(cfg.Hostname))
}

func writeHosts(cfg *Config) error {
	hostname := cfg.Hostname
	if hostname == "" {
		hostname = "localhost"
	}
	content := fmt.Sprintf(
		"127.0.0.1\tlocalhost\n127.0.1.1\t%s\n::1\t\tlocalhost ip6-localhost ip6-loopback\n",
		hostname,
	)
	return os.WriteFile("/etc/hosts", []byte(content), 0o644)
}

func writeResolvConf(dns []string) error {
	b := make([]byte, 0, len(dns)*20)
	for _, s := range dns {
		b = fmt.Appendf(b, "nameserver %s\n", s)
	}
	return os.WriteFile("/etc/resolv.conf", b, 0o644)
}

// ─── MMDS ────────────────────────────────────────────────────────────────────

func fetchConfig() (*Config, error) {
	client := &http.Client{Timeout: mmdsTimeout}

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

	setupControllingTerminal()

	argv0, err := lookPath(cfg.Entrypoint[0])
	if err != nil {
		argv0 = cfg.Entrypoint[0]
	}
	return syscall.Exec(argv0, cfg.Entrypoint, env)
}

func execFallback() error {
	setupControllingTerminal()
	return syscall.Exec(fallbackInit, []string{fallbackInit}, os.Environ())
}

// setupControllingTerminal opens the serial console and claims it as the
// controlling terminal for this session so exec'd programs get proper TTY and
// job-control support. PID 1 is already a session leader, so TIOCSCTTY works
// directly without a setsid() call.
func setupControllingTerminal() {
	for _, path := range []string{"/dev/console", "/dev/ttyS0"} {
		// Open without O_NOCTTY: the kernel sets the ctty automatically for a
		// session leader that has none. TIOCSCTTY below is belt-and-suspenders.
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			continue
		}
		fd := int(f.Fd())
		// Force-claim as controlling terminal (1 = steal from other sessions).
		unix.IoctlSetInt(fd, unix.TIOCSCTTY, 1)
		// Ensure stdin/stdout/stderr are the terminal (they should be already,
		// but dup2 is cheap insurance).
		unix.Dup2(fd, 0)
		unix.Dup2(fd, 1)
		unix.Dup2(fd, 2)
		if fd > 2 {
			f.Close()
		}
		return
	}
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
