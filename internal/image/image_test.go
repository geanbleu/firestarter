package image

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestRefToFilename(t *testing.T) {
	cases := []struct {
		ref  string
		want string
	}{
		{"ubuntu:22.04", "ubuntu_22.04.ext4"},
		{"library/alpine:3.19", "library_alpine_3.19.ext4"},
		{"gcr.io/distroless/base:latest", "gcr.io_distroless_base_latest.ext4"},
	}
	for _, c := range cases {
		if got := refToFilename(c.ref); got != c.want {
			t.Errorf("refToFilename(%q) = %q, want %q", c.ref, got, c.want)
		}
	}
}

func TestExtractTar(t *testing.T) {
	dest := t.TempDir()

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)

	entries := []struct {
		hdr     tar.Header
		content []byte
	}{
		{tar.Header{Name: "dir/", Typeflag: tar.TypeDir, Mode: 0o755}, nil},
		{tar.Header{Name: "dir/file.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 5}, []byte("hello")},
		{tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "dir/file.txt"}, nil},
	}

	for _, e := range entries {
		tw.WriteHeader(&e.hdr)
		if e.content != nil {
			tw.Write(e.content)
		}
	}
	tw.Close()

	if err := extractTar(&buf, dest); err != nil {
		t.Fatalf("extractTar: %v", err)
	}

	// regular file
	data, err := os.ReadFile(filepath.Join(dest, "dir/file.txt"))
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(data) != "hello" {
		t.Errorf("file content = %q, want %q", data, "hello")
	}

	// symlink
	target, err := os.Readlink(filepath.Join(dest, "link"))
	if err != nil {
		t.Fatalf("readlink: %v", err)
	}
	if target != "dir/file.txt" {
		t.Errorf("symlink target = %q, want %q", target, "dir/file.txt")
	}
}

func TestExtractTar_PathTraversal(t *testing.T) {
	dest := t.TempDir()

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{
		Name:     "../escape.txt",
		Typeflag: tar.TypeReg,
		Mode:     0o644,
		Size:     3,
	})
	tw.Write([]byte("bad"))
	tw.Close()

	if err := extractTar(&buf, dest); err == nil {
		t.Fatal("expected path traversal error, got nil")
	}
}

func TestDirSize(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a"), []byte("hello"), 0o644)
	os.WriteFile(filepath.Join(dir, "b"), []byte("world!"), 0o644)

	size, err := dirSize(dir)
	if err != nil {
		t.Fatalf("dirSize: %v", err)
	}
	if size != 11 {
		t.Errorf("dirSize = %d, want 11", size)
	}
}
