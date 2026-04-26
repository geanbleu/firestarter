// Package image pulls Docker images from a registry and converts them into
// flat ext4 filesystem images suitable for use as Firecracker drives.
//
// Pulling flattens all OCI layers into a single merged filesystem, then writes
// an ext4 image via mkfs.ext4 and a loop mount. Root privileges are required.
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

// Rootfs is an ext4 image file extracted from a Docker image.
type Rootfs struct {
	// Path is the host path to the ext4 image file.
	Path string
	// Size is the total size of the image file in bytes.
	Size int64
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
// merges its layers into a single filesystem, and writes a flat ext4 image
// to OutputDir. It returns a Rootfs describing the resulting file.
//
// Pull requires root privileges to mount the loop device during image creation.
func (p *Puller) Pull(ctx context.Context, ref string) (*Rootfs, error) {
	if err := os.MkdirAll(p.OutputDir, 0o755); err != nil {
		return nil, fmt.Errorf("create output dir: %w", err)
	}

	img, err := crane.Pull(ref, crane.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("pull %s: %w", ref, err)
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

	return &Rootfs{Path: outPath, Size: imgSize}, nil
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
// the contents of srcDir. It uses truncate, mkfs.ext4, mount, cp, and umount.
func makeExt4(srcDir, outPath string, size int64) error {
	if err := run("truncate", "-s", fmt.Sprintf("%d", size), outPath); err != nil {
		return fmt.Errorf("truncate: %w", err)
	}

	if err := run("mkfs.ext4", "-F", "-L", "rootfs", outPath); err != nil {
		return fmt.Errorf("mkfs.ext4: %w", err)
	}

	mnt, err := os.MkdirTemp("", "firestarter-mnt-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(mnt)

	if err := run("mount", "-o", "loop", outPath, mnt); err != nil {
		return fmt.Errorf("mount: %w", err)
	}
	defer run("umount", mnt) //nolint:errcheck

	if err := run("cp", "-a", srcDir+"/.", mnt+"/"); err != nil {
		return fmt.Errorf("populate image: %w", err)
	}

	return nil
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

// run executes a command and returns a descriptive error that includes stderr.
func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// refToFilename converts an image reference to a safe filename.
// "ubuntu:22.04" → "ubuntu_22.04.ext4"
func refToFilename(ref string) string {
	return strings.NewReplacer("/", "_", ":", "_").Replace(ref) + ".ext4"
}
