// firestarter orchestrates Firecracker MicroVMs from Docker images.
package main

import (
	"context"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/geanbleu/firego"
	"github.com/geanbleu/firestarter/internal/image"
	"github.com/geanbleu/firestarter/internal/kernel"
	"github.com/geanbleu/firestarter/internal/network"
	"github.com/geanbleu/firestarter/internal/vm"
	"golang.org/x/sys/unix"
)

const defaultKernelDir = "/var/lib/firestarter/kernels"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	var err error
	switch os.Args[1] {
	case "run":
		err = cmdRun(os.Args[2:])
	case "ps":
		err = cmdPS()
	case "stop":
		err = cmdStop(os.Args[2:])
	case "pause":
		err = cmdPause(os.Args[2:])
	case "resume":
		err = cmdResume(os.Args[2:])
	case "attach":
		err = cmdAttach(os.Args[2:])
	case "kernel":
		err = cmdKernel(os.Args[2:])
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		log.Fatal(err)
	}
}

// ─── run ─────────────────────────────────────────────────────────────────────

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	imgRef := fs.String("image", "", "Docker image reference (e.g. ubuntu:22.04) [required]")
	id := fs.String("id", "", "VM identifier (derived from image name if empty)")
	kernelDir := fs.String("kernel-dir", envOr("FIRESTARTER_KERNEL_DIR", defaultKernelDir), "Kernel store directory")
	kernelVer := fs.String("kernel", "", "Kernel version to use (overrides image label and default)")
	vcpus := fs.Int("vcpus", 1, "Number of vCPUs")
	mem := fs.Int("mem", 256, "Guest memory in MiB")
	rootfsDir := fs.String("rootfs-dir", "/var/lib/firestarter/rootfs", "Directory for rootfs images")
	idleTimeout := fs.Duration("idle-timeout", 0, "Auto-pause VM after this idle duration (e.g. 5m). 0 disables.")
	detach := fs.Bool("detach", false, "Start VM in background and return immediately")
	hostIP := fs.String("host-ip", "", "Host TAP IP in CIDR notation (e.g. 172.16.0.1/30); auto-derived if empty")
	guestIP := fs.String("guest-ip", "", "Guest eth0 IP in CIDR notation (e.g. 172.16.0.2/30); auto-derived if empty")
	dnsFlag := fs.String("dns", "8.8.8.8,8.8.4.4", "Comma-separated DNS nameservers for the guest")
	fs.Parse(args)

	if *imgRef == "" {
		return fmt.Errorf("-image is required")
	}
	vmID := *id
	if vmID == "" {
		vmID = sanitizeID(*imgRef)
	}

	if *detach {
		return detachProcess([]string{
			"run",
			"-image", *imgRef,
			"-id", vmID,
			"-kernel-dir", *kernelDir,
			"-kernel", *kernelVer,
			"-vcpus", fmt.Sprint(*vcpus),
			"-mem", fmt.Sprint(*mem),
			"-rootfs-dir", *rootfsDir,
			"-idle-timeout", idleTimeout.String(),
		})
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	store := kernel.NewStore(*kernelDir)

	// 1. Pull image and extract rootfs.
	log.Printf("pulling %s...", *imgRef)
	puller := image.NewPuller(*rootfsDir)
	rootfs, err := puller.Pull(ctx, *imgRef)
	if err != nil {
		return fmt.Errorf("pull image: %w", err)
	}
	log.Printf("rootfs ready: %s (%.1f MiB)", rootfs.Path, float64(rootfs.Size)/(1<<20))

	// 2. Resolve kernel: flag > image label > default.
	version := *kernelVer
	if version == "" {
		version = rootfs.KernelVersion
	}
	if version != "" {
		log.Printf("kernel version: %s", version)
	}
	kernelPath, err := store.Resolve(version)
	if err != nil {
		return fmt.Errorf("resolve kernel: %w", err)
	}
	log.Printf("kernel: %s", kernelPath)

	// 3. Create TAP interface and assign host IP.
	tapName := tapDevName(vmID)
	log.Printf("creating TAP interface %s...", tapName)
	netMgr := network.NewManager()
	tap, err := netMgr.Create(tapName, "")
	if err != nil {
		return fmt.Errorf("create tap: %w", err)
	}
	defer func() {
		if err := netMgr.Delete(tap); err != nil {
			log.Printf("warning: delete tap %s: %v", tap.Name, err)
		}
	}()

	hIP, gIP := *hostIP, *guestIP
	if hIP == "" || gIP == "" {
		hIP, gIP = vmNetAddrs(vmID)
	}
	if err := netMgr.SetAddr(tap.Name, hIP); err != nil {
		return fmt.Errorf("assign host IP to TAP: %w", err)
	}
	gatewayIP := strings.SplitN(hIP, "/", 2)[0]
	dnsServers := strings.Split(*dnsFlag, ",")
	log.Printf("network: host=%s guest=%s gw=%s", hIP, gIP, gatewayIP)

	// 4. Start VM.
	var opts []vm.Option
	if *idleTimeout > 0 {
		opts = append(opts, vm.WithIdleTimeout(*idleTimeout))
	}
	mgr := vm.NewManager(opts...)
	defer mgr.Close()

	log.Printf("starting VM %s...", vmID)
	v, err := mgr.Start(ctx, vm.Config{
		ID:         vmID,
		KernelPath: kernelPath,
		RootfsPath: rootfs.Path,
		TapDevice:  tap.Name,
		VcpuCount:  *vcpus,
		MemSizeMib: *mem,
		Entrypoint: rootfs.Entrypoint,
		Env:        rootfs.Env,
		Workdir:    rootfs.Workdir,
		GuestIP:    gIP,
		GatewayIP:  gatewayIP,
		DNS:        dnsServers,
	})
	if err != nil {
		return fmt.Errorf("start VM: %w", err)
	}

	log.Printf("VM %s running (state=%s)", vmID, v.State())
	log.Printf("attach: firestarter attach %s", vmID)

	// Start the console relay: PTY master → .tty file + socket clients.
	// In foreground mode, also fan out to our own stdout.
	var extraOut io.Writer
	if isTerminal(int(os.Stdin.Fd())) {
		extraOut = os.Stdout
	}
	go serveConsole(ctx, v.Master(), vm.SerialPath(vmID), vm.ConsolePath(vmID), extraOut)

	// Forward our stdin to the PTY master so the foreground user can type.
	if isTerminal(int(os.Stdin.Fd())) {
		if saved, err := rawTerminal(int(os.Stdin.Fd())); err == nil {
			defer restoreTerminal(int(os.Stdin.Fd()), saved)
		}
		go io.Copy(v.Master(), os.Stdin)
	}

	select {
	case <-v.Done():
		log.Printf("VM %s exited", vmID)
	case <-ctx.Done():
		log.Printf("shutting down VM %s...", vmID)
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := mgr.Stop(shutCtx, vmID); err != nil {
			log.Printf("warning: stop VM: %v", err)
		}
	}
	return nil
}

// ─── kernel ──────────────────────────────────────────────────────────────────

func cmdKernel(args []string) error {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: firestarter kernel <list|list-remote|download|set-default|delete>")
		return nil
	}

	kernelDir := envOr("FIRESTARTER_KERNEL_DIR", defaultKernelDir)
	store := kernel.NewStore(kernelDir)

	switch args[0] {
	case "list":
		return cmdKernelList(store)
	case "list-remote":
		return cmdKernelListRemote(args[1:])
	case "download":
		return cmdKernelDownload(store, args[1:])
	case "set-default":
		return cmdKernelSetDefault(store, args[1:])
	case "delete":
		return cmdKernelDelete(store, args[1:])
	default:
		return fmt.Errorf("unknown kernel subcommand: %s", args[0])
	}
}

func cmdKernelList(store *kernel.Store) error {
	kernels, err := store.List()
	if err != nil {
		return err
	}
	if len(kernels) == 0 {
		fmt.Println("no kernels installed")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "VERSION\tDEFAULT\tPATH")
	for _, k := range kernels {
		def := ""
		if k.IsDefault {
			def = "*"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", k.Version, def, k.Path)
	}
	return w.Flush()
}

func cmdKernelListRemote(args []string) error {
	fs := flag.NewFlagSet("kernel list-remote", flag.ExitOnError)
	arch := fs.String("arch", runtime.GOARCH, "Architecture (amd64 or arm64)")
	fs.Parse(args)

	versions, err := kernel.ListRemote(context.Background(), *arch)
	if err != nil {
		return err
	}
	if len(versions) == 0 {
		fmt.Println("no remote kernels found")
		return nil
	}

	store := kernel.NewStore(envOr("FIRESTARTER_KERNEL_DIR", defaultKernelDir))
	installed := map[string]bool{}
	if infos, err := store.List(); err == nil {
		for _, k := range infos {
			installed[k.Version] = true
		}
	}
	defaultVer := ""
	if infos, err := store.List(); err == nil {
		for _, k := range infos {
			if k.IsDefault {
				defaultVer = k.Version
				break
			}
		}
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "VERSION\tINSTALLED\tDEFAULT")
	for _, v := range versions {
		inst := ""
		if installed[v] {
			inst = "*"
		}
		def := ""
		if v == defaultVer {
			def = "*"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", v, inst, def)
	}
	return w.Flush()
}

func cmdKernelDownload(store *kernel.Store, args []string) error {
	fs := flag.NewFlagSet("kernel download", flag.ExitOnError)
	url := fs.String("url", "", "Explicit download URL (uses Firecracker CI S3 if empty)")
	setDefault := fs.Bool("set-default", false, "Set this version as the default after downloading")
	fs.Parse(args)

	if fs.NArg() == 0 {
		return fmt.Errorf("usage: firestarter kernel download <version> [-url <url>] [-set-default]")
	}
	version := fs.Arg(0)

	log.Printf("downloading kernel %s...", version)
	path, err := store.Download(context.Background(), version, *url)
	if err != nil {
		return err
	}
	log.Printf("installed: %s", path)

	if *setDefault {
		if err := store.SetDefault(version); err != nil {
			return fmt.Errorf("set-default: %w", err)
		}
		log.Printf("default kernel set to %s", version)
	}
	return nil
}

func cmdKernelSetDefault(store *kernel.Store, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: firestarter kernel set-default <version>")
	}
	if err := store.SetDefault(args[0]); err != nil {
		return err
	}
	log.Printf("default kernel set to %s", args[0])
	return nil
}

func cmdKernelDelete(store *kernel.Store, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: firestarter kernel delete <version>")
	}
	if err := store.Delete(args[0]); err != nil {
		return err
	}
	log.Printf("deleted kernel %s", args[0])
	return nil
}

// ─── Helpers ──────────────────────────────────────────────────────────────────

func printUsage() {
	fmt.Fprintln(os.Stderr, `usage: firestarter <command> [flags]

commands:
  run     start a MicroVM from a Docker image (-detach to run in background)
  ps      list running VMs
  stop    gracefully stop a running VM
  pause   pause a running VM
  resume  resume a paused VM
  attach  stream serial console output of a running VM
  kernel  manage Firecracker kernel binaries

run -help and kernel <subcommand> -help for details.`)
}

// ─── ps ──────────────────────────────────────────────────────────────────────

func cmdPS() error {
	matches, _ := filepath.Glob("/run/firestarter/*.pid")
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tSTATE\tPID")
	for _, pidFile := range matches {
		id := strings.TrimSuffix(filepath.Base(pidFile), ".pid")
		pid, err := readPID(pidFile)
		if err != nil {
			continue
		}
		state := "dead"
		if isAlive(pid) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			info, err := firego.New(vm.SocketPath(id)).GetInstanceInfo(ctx)
			cancel()
			if err == nil {
				state = string(info.State)
			} else {
				state = "unreachable"
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%d\n", id, state, pid)
	}
	return w.Flush()
}

func isAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil
}

// detachProcess re-execs the current binary with args in a new session so it
// runs as a background daemon. The caller should return immediately after.
func detachProcess(args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find executable: %w", err)
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("detach: %w", err)
	}
	// Release the child from our lifetime; init will reap it when it exits.
	_ = cmd.Process.Release()
	log.Printf("VM starting in background (pid %d) — use 'firestarter ps' to list", cmd.Process.Pid)
	return nil
}

// ─── VM control ──────────────────────────────────────────────────────────────

func cmdStop(args []string) error {
	fs := flag.NewFlagSet("stop", flag.ExitOnError)
	timeout := fs.Duration("timeout", 5*time.Second, "Grace period before force-kill")
	fs.Parse(args)
	if fs.NArg() == 0 {
		return fmt.Errorf("usage: firestarter stop [-timeout d] <id>")
	}
	id := fs.Arg(0)

	ctx := context.Background()
	client := firego.New(vm.SocketPath(id))
	_ = client.SendCtrlAltDel(ctx)

	deadline := time.Now().Add(*timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(vm.SocketPath(id)); os.IsNotExist(err) {
			log.Printf("VM %s stopped", id)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Grace period expired — force-kill via PID file.
	if pid, err := readPID(vm.PIDPath(id)); err == nil {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Signal(syscall.SIGKILL)
			log.Printf("VM %s force-killed (pid %d)", id, pid)
		}
	} else {
		log.Printf("VM %s did not stop within timeout and PID file not found", id)
	}
	return nil
}

func cmdPause(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: firestarter pause <id>")
	}
	ctx := context.Background()
	if err := firego.New(vm.SocketPath(args[0])).PauseVM(ctx); err != nil {
		return fmt.Errorf("pause: %w", err)
	}
	log.Printf("VM %s paused", args[0])
	return nil
}

func cmdResume(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: firestarter resume <id>")
	}
	ctx := context.Background()
	if err := firego.New(vm.SocketPath(args[0])).ResumeVM(ctx); err != nil {
		return fmt.Errorf("resume: %w", err)
	}
	log.Printf("VM %s resumed", args[0])
	return nil
}

func cmdAttach(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: firestarter attach <id>")
	}
	id := args[0]
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	conn, err := net.Dial("unix", vm.ConsolePath(id))
	if err != nil {
		return fmt.Errorf("connect to console (is the VM running?): %w", err)
	}
	defer conn.Close()

	if isTerminal(int(os.Stdin.Fd())) {
		if saved, err := rawTerminal(int(os.Stdin.Fd())); err == nil {
			defer restoreTerminal(int(os.Stdin.Fd()), saved)
		}
	}

	// stdin → socket (host keystrokes → guest serial input).
	go io.Copy(conn, os.Stdin)

	// socket → stdout (guest serial output → host display), or ctx cancelled.
	done := make(chan struct{})
	go func() {
		defer close(done)
		io.Copy(os.Stdout, conn)
	}()

	select {
	case <-ctx.Done():
	case <-done:
	}
	return nil
}

// serveConsole is the single reader of the PTY master. It fans output to:
//   - ttyPath: append-only file for historical output and forensics
//   - extraOut: optional direct writer (os.Stdout in foreground run mode)
//   - any attach client connected on consolePath Unix socket
//
// Input from attach clients is forwarded back to the master (→ guest).
func serveConsole(ctx context.Context, master *os.File, ttyPath, consolePath string, extraOut io.Writer) {
	tty, _ := os.OpenFile(ttyPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if tty != nil {
		defer tty.Close()
	}

	os.Remove(consolePath)
	ln, err := net.Listen("unix", consolePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "console listen: %v\n", err)
	} else {
		defer ln.Close()
		defer os.Remove(consolePath)
	}

	clientCh := make(chan net.Conn, 8)
	if ln != nil {
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				clientCh <- c
			}
		}()
	}

	var clients []net.Conn
	buf := make([]byte, 4096)

	for {
		select {
		case <-ctx.Done():
			for _, c := range clients {
				c.Close()
			}
			return
		case c := <-clientCh:
			clients = append(clients, c)
			go func(c net.Conn) { io.Copy(master, c) }(c)
		default:
		}

		master.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
		n, err := master.Read(buf)
		if n > 0 {
			if tty != nil {
				tty.Write(buf[:n])
			}
			if extraOut != nil {
				extraOut.Write(buf[:n])
			}
			alive := clients[:0]
			for _, c := range clients {
				if _, werr := c.Write(buf[:n]); werr == nil {
					alive = append(alive, c)
				} else {
					c.Close()
				}
			}
			clients = alive
		}
		if err != nil && !os.IsTimeout(err) {
			for _, c := range clients {
				c.Close()
			}
			return
		}
	}
}

// rawTerminal puts the terminal fd into raw mode (no echo, no line buffering).
// ISIG is kept so Ctrl+C still delivers SIGINT to our process.
func rawTerminal(fd int) (*unix.Termios, error) {
	t, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return nil, err
	}
	saved := *t
	t.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP |
		unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	t.Oflag &^= unix.OPOST
	t.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.IEXTEN
	// ISIG intentionally kept: Ctrl+C → SIGINT → graceful stop.
	t.Cflag &^= unix.CSIZE | unix.PARENB
	t.Cflag |= unix.CS8
	t.Cc[unix.VMIN] = 1
	t.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, t); err != nil {
		return nil, err
	}
	return &saved, nil
}

func restoreTerminal(fd int, t *unix.Termios) {
	unix.IoctlSetTermios(fd, unix.TCSETS, t)
}

func isTerminal(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	return err == nil
}

func readPID(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(data)))
}

// sanitizeID converts an image reference into a valid VM identifier.
// "ubuntu:22.04" → "ubuntu-22-04"
func sanitizeID(ref string) string {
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

// vmNetAddrs derives deterministic host and guest IPs from the VM ID using a
// /30 slot in 172.16.0.0/24 (64 possible VMs, each gets 4 addresses).
func vmNetAddrs(id string) (hostCIDR, guestCIDR string) {
	h := fnv.New32a()
	h.Write([]byte(id))
	base := int(h.Sum32()%64) * 4
	return fmt.Sprintf("172.16.0.%d/30", base+1), fmt.Sprintf("172.16.0.%d/30", base+2)
}

// tapDevName returns a TAP interface name for vmID, truncated to the Linux
// IFNAMSIZ-1 = 15 character limit.
func tapDevName(vmID string) string {
	const max = 15
	name := "tap-" + vmID
	if len(name) > max {
		return name[:max]
	}
	return name
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

