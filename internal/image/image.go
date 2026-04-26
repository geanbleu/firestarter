// Package image pulls Docker images from a registry and converts them into
// flat ext4 filesystem images suitable for use as Firecracker drives.
//
// Pulling flattens all OCI layers into a single merged filesystem, then writes
// an ext4 image using "mkfs.ext4 -d <dir>" (e2fsprogs ≥ 1.43). That flag
// populates the image directly from a directory without requiring a loop device
// or mount syscall, so no CAP_SYS_ADMIN is needed beyond what mkfs.ext4 itself
// requires for file ownership.
//
// The guest-agent binary is embedded in the firestarter binary at compile time
// and injected into every extracted rootfs at /sbin/firestarter-agent.
//
// The Go binary compiles fully statically (CGO_ENABLED=0). The only runtime
// dependency is mkfs.ext4 from the e2fsprogs package.
package image

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
)

// kernelLabel is the Docker image label that declares the required kernel version.
const kernelLabel = "dev.firestarter.kernel"

// agentGuestPath is where the guest-agent binary is placed inside the rootfs.
const agentGuestPath = "/sbin/firestarter-agent"

// Rootfs is an ext4 image file extracted from a Docker image.
type Rootfs struct {
	// Path is the host path to the ext4 image file.
	Path string
	// Size is the total size of the image file in bytes.
	Size int64
	// KernelVersion is the value of the dev.firestarter.kernel Docker label,
	// or empty if the image does not declare a preferred kernel.
	KernelVersion string
	// Entrypoint is the Docker image ENTRYPOINT + CMD concatenated.
	Entrypoint []string
	// Env is the Docker image ENV list ("KEY=VALUE").
	Env []string
	// Workdir is the Docker image WORKDIR.
	Workdir string
}

// Puller pulls Docker images and writes ext4 rootfs images to a directory.
type Puller struct {
	// OutputDir is the directory where ext4 images are written.
	// It is created automatically if it does not exist.
	OutputDir string
}

// NewPuller creates a Puller that writes images to outputDir.
func NewPuller(outputDir string) *Puller {
	return &Puller{OutputDir: outputDir}
}

// Pull pulls the Docker image identified by ref (e.g. "ubuntu:22.04"),
// merges its layers into a single filesystem, injects the guest-agent, and
// writes a flat ext4 image to OutputDir. It returns a Rootfs describing the
// resulting file, including the image's original entrypoint, env, and workdir.
func (p *Puller) Pull(ctx context.Context, ref string) (*Rootfs, error) {
	if err := os.MkdirAll(p.OutputDir, 0o755); err != nil {
		return nil, fmt.Errorf("create output dir: %w", err)
	}

	img, err := crane.Pull(ref, crane.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("pull %s: %w", ref, err)
	}

	// Read metadata from the image config before extracting layers.
	rootfs := &Rootfs{}
	if cfg, err := img.ConfigFile(); err == nil {
		if cfg.Config.Labels != nil {
			rootfs.KernelVersion = cfg.Config.Labels[kernelLabel]
		}
		rootfs.Entrypoint = append(cfg.Config.Entrypoint, cfg.Config.Cmd...)
		rootfs.Env = cfg.Config.Env
		rootfs.Workdir = cfg.Config.WorkingDir
	}

	tmpDir, err := os.MkdirTemp("", "firestarter-extract-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	rc := mutate.Extract(img)
	defer rc.Close()

	if err := extractTar(rc, tmpDir); err != nil {
		return nil, fmt.Errorf("extract %s: %w", ref, err)
	}

	if err := injectAgent(tmpDir); err != nil {
		return nil, fmt.Errorf("inject agent: %w", err)
	}

	used, err := dirSize(tmpDir)
	if err != nil {
		return nil, fmt.Errorf("measure rootfs: %w", err)
	}

	// Add 25% overhead for ext4 metadata; minimum 32 MiB.
	imgSize := max(int64(float64(used)*1.25), 32<<20)

	outPath := filepath.Join(p.OutputDir, refToFilename(ref))
	if err := makeExt4(tmpDir, outPath, imgSize); err != nil {
		os.Remove(outPath)
		return nil, fmt.Errorf("create ext4 image: %w", err)
	}

	rootfs.Path = outPath
	rootfs.Size = imgSize
	return rootfs, nil
}

// injectAgent writes the embedded guest-agent binary into the rootfs at
// /sbin/firestarter-agent with executable permissions.
func injectAgent(rootfsDir string) error {
	dst := filepath.Join(rootfsDir, agentGuestPath)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, agentBinary, 0o755)
}

// extractTar extracts the tar stream r into dest, handling regular files,
// directories, symlinks, and hard links. Path traversal entries are rejected.
func extractTar(r io.Reader, dest string) error {
	dest = filepath.Clean(dest)
	tr := tar.NewReader(r)

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		if strings.HasPrefix(filepath.Clean(hdr.Name), "..") {
			return fmt.Errorf("path traversal in archive: %s", hdr.Name)
		}
		target := filepath.Join(dest, hdr.Name)
		mode := hdr.FileInfo().Mode()

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, mode); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := writeFile(target, tr, mode); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			linkSrc := filepath.Join(dest, filepath.Clean("/"+hdr.Linkname))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			os.Remove(target)
			if err := os.Link(linkSrc, target); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeFile(path string, r io.Reader, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	f.Close()
	return err
}

// makeExt4 creates an ext4 image at outPath of the given size, populated with
// the contents of srcDir.
//
// Uses "mkfs.ext4 -d srcDir" (e2fsprogs ≥ 1.43) which writes the filesystem
// image directly from a directory tree. No loop device or mount syscall needed.
func makeExt4(srcDir, outPath string, size int64) error {
	if err := createSparseFile(outPath, size); err != nil {
		return err
	}
	out, err := exec.Command("mkfs.ext4", "-F", "-L", "rootfs", "-d", srcDir, outPath).CombinedOutput()
	if err != nil {
		return fmt.Errorf("mkfs.ext4: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// createSparseFile creates a sparse file at path of exactly size bytes.
func createSparseFile(path string, size int64) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Truncate(size)
}

// dirSize returns the total size in bytes of all regular files under path.
func dirSize(path string) (int64, error) {
	var total int64
	err := filepath.Walk(path, func(_ string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		total += fi.Size()
		return nil
	})
	return total, err
}

// refToFilename converts an image reference to a safe filename.
// "ubuntu:22.04" → "ubuntu_22.04.ext4"
func refToFilename(ref string) string {
	return strings.NewReplacer("/", "_", ":", "_").Replace(ref) + ".ext4"
}
