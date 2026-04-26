// Package kernel manages versioned Firecracker kernel binaries on the host.
//
// Kernels are stored under a configurable directory in per-version
// subdirectories. A "default" symlink points to the active version:
//
//	/var/lib/firestarter/kernels/
//	├── 5.10.225/
//	│   └── vmlinux
//	├── 6.1.102/
//	│   └── vmlinux
//	└── default -> 6.1.102        (symlink, set by SetDefault)
//
// Kernels can be downloaded from the Firecracker CI S3 bucket or from any
// explicit URL using [Store.Download].
//
// # Docker label
//
// Images can declare the kernel they require via the [Label] Docker label:
//
//	LABEL dev.firestarter.kernel=6.1.102
//
// The image puller in package image returns this label in [image.Rootfs].
// The orchestrator resolves it through the store, falling back to the default.
package kernel

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// Label is the Docker image label used to declare a required kernel version.
const Label = "dev.firestarter.kernel"

// KernelInfo describes a kernel available in the store.
type KernelInfo struct {
	// Version is the kernel version string (e.g. "6.1.102").
	Version string
	// Path is the host path to the vmlinux binary.
	Path string
	// IsDefault indicates this version is the current default.
	IsDefault bool
}

// Store manages versioned kernel binaries under Dir.
type Store struct {
	// Dir is the root directory of the kernel store.
	// Defaults to /var/lib/firestarter/kernels when empty.
	Dir string
}

// NewStore creates a Store rooted at dir.
func NewStore(dir string) *Store {
	if dir == "" {
		dir = "/var/lib/firestarter/kernels"
	}
	return &Store{Dir: dir}
}

// Resolve returns the host path to the vmlinux binary for the given version.
// If version is empty, the default kernel is used. Returns an error if the
// requested version is not present in the store.
func (s *Store) Resolve(version string) (string, error) {
	if version == "" {
		version = "default"
	}
	path := filepath.Join(s.Dir, version, "vmlinux")
	if _, err := os.Stat(path); err != nil {
		if version == "default" {
			return "", fmt.Errorf("no default kernel set (run: firestarter kernel set-default <version>)")
		}
		return "", fmt.Errorf("kernel %q not found (run: firestarter kernel download %s)", version, version)
	}
	return path, nil
}

// List returns all kernel versions available in the store, sorted by version
// string. The "default" symlink is reflected in KernelInfo.IsDefault.
func (s *Store) List() ([]KernelInfo, error) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	defaultVersion := s.defaultVersion()

	var infos []KernelInfo
	for _, e := range entries {
		if !e.IsDir() || e.Name() == "default" {
			continue
		}
		path := filepath.Join(s.Dir, e.Name(), "vmlinux")
		if _, err := os.Stat(path); err != nil {
			continue // skip incomplete entries
		}
		infos = append(infos, KernelInfo{
			Version:   e.Name(),
			Path:      path,
			IsDefault: e.Name() == defaultVersion,
		})
	}

	sort.Slice(infos, func(i, j int) bool {
		return infos[i].Version < infos[j].Version
	})
	return infos, nil
}

// SetDefault makes version the default kernel. It creates or updates the
// "default" symlink in the store directory.
func (s *Store) SetDefault(version string) error {
	if _, err := s.Resolve(version); err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return err
	}
	link := filepath.Join(s.Dir, "default")
	os.Remove(link)
	// Symlink is relative so the store can be relocated.
	return os.Symlink(version, link)
}

// Delete removes a kernel version from the store. It refuses to delete the
// current default; call SetDefault first to change it.
func (s *Store) Delete(version string) error {
	if s.defaultVersion() == version {
		return fmt.Errorf("kernel %q is the current default — set a different default before deleting", version)
	}
	return os.RemoveAll(filepath.Join(s.Dir, version))
}

// defaultVersion resolves the "default" symlink and returns its target, or
// empty string if no default is set.
func (s *Store) defaultVersion() string {
	target, err := os.Readlink(filepath.Join(s.Dir, "default"))
	if err != nil {
		return ""
	}
	return target
}
