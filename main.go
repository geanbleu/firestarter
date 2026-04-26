// firestarter orchestrates Firecracker MicroVMs from Docker images.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/geanbleu/firestarter/internal/image"
	"github.com/geanbleu/firestarter/internal/network"
	"github.com/geanbleu/firestarter/internal/vm"
)

func main() {
	run := flag.NewFlagSet("run", flag.ExitOnError)
	runImage := run.String("image", "", "Docker image reference (e.g. ubuntu:22.04)")
	runKernel := run.String("kernel", "/var/lib/firestarter/vmlinux", "Path to the kernel image")
	runSocket := run.String("socket", "/run/firecracker.sock", "Firecracker Unix socket path")
	runVcpus := run.Int("vcpus", 1, "Number of vCPUs")
	runMem := run.Int("mem", 256, "Guest memory in MiB")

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
		if err := cmdRun(context.Background(), *runSocket, *runImage, *runKernel, *runVcpus, *runMem); err != nil {
			log.Fatal(err)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", os.Args[1])
		os.Exit(1)
	}
}

func cmdRun(ctx context.Context, socket, imageRef, kernelPath string, vcpus, memMib int) error {
	puller := image.NewPuller("/var/lib/firestarter/rootfs")
	netManager := network.NewManager()
	vmManager := vm.NewManager()

	log.Printf("pulling image %s...", imageRef)
	rootfs, err := puller.Pull(ctx, imageRef)
	if err != nil {
		return fmt.Errorf("pull image: %w", err)
	}

	log.Println("creating TAP interface...")
	tap, err := netManager.Create("tap0", "")
	if err != nil {
		return fmt.Errorf("create tap: %w", err)
	}
	defer netManager.Delete(tap)

	log.Println("starting VM...")
	v, err := vmManager.Start(ctx, vm.Config{
		SocketPath: socket,
		KernelPath: kernelPath,
		RootfsPath: rootfs.Path,
		TapDevice:  tap.Name,
		VcpuCount:  vcpus,
		MemSizeMib: memMib,
	})
	if err != nil {
		return fmt.Errorf("start VM: %w", err)
	}

	log.Printf("VM started (state=%s)", v.State())
	return nil
}
