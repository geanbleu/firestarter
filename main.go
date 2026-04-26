// firestarter orchestrates Firecracker MicroVMs from Docker images.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"runtime"
	"text/tabwriter"
	"time"

	"github.com/geanbleu/firestarter/internal/image"
	"github.com/geanbleu/firestarter/internal/kernel"
	"github.com/geanbleu/firestarter/internal/network"
	"github.com/geanbleu/firestarter/internal/vm"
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
	fs.Parse(args)

	if *imgRef == "" {
		return fmt.Errorf("-image is required")
	}
	vmID := *id
	if vmID == "" {
		vmID = sanitizeID(*imgRef)
	}

	ctx := context.Background()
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

	// 3. Create TAP interface.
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
	})
	if err != nil {
		return fmt.Errorf("start VM: %w", err)
	}

	log.Printf("VM %s running (state=%s)", vmID, v.State())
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
  run     start a MicroVM from a Docker image
  kernel  manage Firecracker kernel binaries

run -help and kernel <subcommand> -help for details.`)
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

// Ensure time is used (imported for idleTimeout).
var _ = time.Second
