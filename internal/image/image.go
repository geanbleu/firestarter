// Package image handles pulling Docker images and extracting their layers
// into a flat rootfs suitable for use as a Firecracker drive.
package image

import "context"

// Rootfs represents a prepared root filesystem extracted from a Docker image.
type Rootfs struct {
	// Path is the host path to the ext4 image file ready to attach as a drive.
	Path string
	// Size is the size of the ext4 image in bytes.
	Size int64
}

// Puller pulls a Docker image and extracts it into a rootfs.
type Puller struct {
	// OutputDir is the directory where rootfs images are written.
	OutputDir string
}

// NewPuller creates a Puller that writes rootfs images to outputDir.
func NewPuller(outputDir string) *Puller {
	return &Puller{OutputDir: outputDir}
}

// Pull pulls the Docker image identified by ref (e.g. "ubuntu:22.04"),
// extracts its layers in order, and writes a flat ext4 image to OutputDir.
// It returns a Rootfs describing the resulting image file.
func (p *Puller) Pull(ctx context.Context, ref string) (*Rootfs, error) {
	panic("not implemented")
}
