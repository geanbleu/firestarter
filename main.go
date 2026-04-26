// firestarter orchestrates Firecracker MicroVMs from Docker images.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/geanbleu/firestarter/internal/image"
	"github.com/geanbleu/firestarter/internal/network"
	"github.com/geanbleu/firestarter/internal/vm"
)

func main() {
	run := flag.NewFlagSet("run", flag.ExitOnError)
	runImage := run.String("image", "", "Docker image reference (e.g. ubuntu:22.04)")
	runID := run.String("id", "", "VM identifier (derived from image name if empty)")
	runKernel := run.String("kernel", "/var/lib/firestarter/vmlinux", "Path to the kernel image")
	runVcpus := run.Int("vcpus", 1, "Number of vCPUs")
	runMem := run.Int("mem", 256, "Guest memory in MiB")
	runRootfsDir := run.String("rootfs-dir", "/var/lib/firestarter/rootfs", "Directory for rootfs images")
	runIdle := run.Duration("idle-timeout", 0, "Pause VM after this idle duration (e.g. 5m). 0 disables auto-pause.")

	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: firestarter <command> [flags]")
		fmt.Fprintln(os.Stderr, "commands: run")
		os.Exit(1)
	}

	switch os.Args[1] {
	case "run":
		run.Parse(os.Args[2:])
		if *runImage == "" {
			fmt.Fprintln(os.Stderr, "error: -image is required")
			run.Usage()
			os.Exit(1)
		}
		id := *runID
		if id == "" {
			id = sanitizeID(*runImage)
		}
		if err := cmdRun(context.Background(), id, *runImage, *runKernel, *runRootfsDir, *runVcpus, *runMem, *runIdle); err != nil {
			log.Fatal(err)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", os.Args[1])
		os.Exit(1)
	}
}

func cmdRun(ctx context.Context, id, imageRef, kernelPath, rootfsDir string, vcpus, memMib int, idleTimeout time.Duration) error {
	puller := image.NewPuller(rootfsDir)
	netManager := network.NewManager()

	var opts []vm.Option
	if idleTimeout > 0 {
		opts = append(opts, vm.WithIdleTimeout(idleTimeout))
	}
	vmManager := vm.NewManager(opts...)
	defer vmManager.Close()

	log.Printf("pulling %s...", imageRef)
	rootfs, err := puller.Pull(ctx, imageRef)
	if err != nil {
		return fmt.Errorf("pull image: %w", err)
	}
	log.Printf("rootfs ready: %s (%.1f MiB)", rootfs.Path, float64(rootfs.Size)/(1<<20))

	tapName := "tap-" + id
	log.Printf("creating TAP interface %s...", tapName)
	tap, err := netManager.Create(tapName, "")
	if err != nil {
		return fmt.Errorf("create tap: %w", err)
	}
	defer func() {
		if err := netManager.Delete(tap); err != nil {
			log.Printf("warning: delete tap %s: %v", tap.Name, err)
		}
	}()

	log.Printf("starting VM %s...", id)
	v, err := vmManager.Start(ctx, vm.Config{
		ID:         id,
		KernelPath: kernelPath,
		RootfsPath: rootfs.Path,
		TapDevice:  tap.Name,
		VcpuCount:  vcpus,
		MemSizeMib: memMib,
	})
	if err != nil {
		return fmt.Errorf("start VM: %w", err)
	}

	log.Printf("VM %s running (state=%s)", id, v.State())
	return nil
}

// sanitizeID converts an image reference into a valid VM identifier.
// "ubuntu:22.04" → "ubuntu-22.04"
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
