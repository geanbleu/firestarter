package kernel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// makeStore creates a temp-dir backed Store and installs the given versions.
// Each version gets a vmlinux file so Resolve can find it.
func makeStore(t *testing.T, versions ...string) *Store {
	t.Helper()
	dir := t.TempDir()
	s := NewStore(dir)
	for _, v := range versions {
		vd := filepath.Join(dir, v)
		if err := os.MkdirAll(vd, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", vd, err)
		}
		if err := os.WriteFile(filepath.Join(vd, "vmlinux"), []byte("fake"), 0o755); err != nil {
			t.Fatalf("write vmlinux: %v", err)
		}
	}
	return s
}

// ─── Resolve ─────────────────────────────────────────────────────────────────

func TestResolve_explicit(t *testing.T) {
	s := makeStore(t, "6.1.102")
	path, err := s.Resolve("6.1.102")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if path != filepath.Join(s.Dir, "6.1.102", "vmlinux") {
		t.Errorf("unexpected path %q", path)
	}
}

func TestResolve_notFound(t *testing.T) {
	s := makeStore(t)
	if _, err := s.Resolve("9.9.9"); err == nil {
		t.Fatal("expected error for missing version")
	}
}

func TestResolve_default(t *testing.T) {
	s := makeStore(t, "6.1.102")
	if err := s.SetDefault("6.1.102"); err != nil {
		t.Fatalf("SetDefault: %v", err)
	}
	path, err := s.Resolve("")
	if err != nil {
		t.Fatalf("Resolve default: %v", err)
	}
	// Resolve returns the logical path (through the "default" symlink);
	// evaluate both sides so the comparison is path-equivalent.
	got, _ := filepath.EvalSymlinks(path)
	want, _ := filepath.EvalSymlinks(filepath.Join(s.Dir, "6.1.102", "vmlinux"))
	if got != want {
		t.Errorf("resolved path = %q, want %q", got, want)
	}
}

func TestResolve_noDefault(t *testing.T) {
	s := makeStore(t, "6.1.102")
	if _, err := s.Resolve(""); err == nil {
		t.Fatal("expected error when no default is set")
	}
}

// ─── List ─────────────────────────────────────────────────────────────────────

func TestList_empty(t *testing.T) {
	s := makeStore(t)
	infos, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(infos) != 0 {
		t.Fatalf("expected empty list, got %d entries", len(infos))
	}
}

func TestList_noStore(t *testing.T) {
	s := NewStore("/nonexistent/kernel/store")
	infos, err := s.List()
	if err != nil {
		t.Fatalf("List on missing dir: %v", err)
	}
	if len(infos) != 0 {
		t.Fatalf("expected empty, got %v", infos)
	}
}

func TestList_sorted(t *testing.T) {
	s := makeStore(t, "6.1.102", "5.10.225", "6.2.0")
	infos, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(infos) != 3 {
		t.Fatalf("expected 3 kernels, got %d", len(infos))
	}
	want := []string{"5.10.225", "6.1.102", "6.2.0"}
	for i, w := range want {
		if infos[i].Version != w {
			t.Errorf("infos[%d].Version = %q, want %q", i, infos[i].Version, w)
		}
	}
}

func TestList_marksDefault(t *testing.T) {
	s := makeStore(t, "5.10.225", "6.1.102")
	if err := s.SetDefault("6.1.102"); err != nil {
		t.Fatalf("SetDefault: %v", err)
	}
	infos, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, k := range infos {
		wantDefault := k.Version == "6.1.102"
		if k.IsDefault != wantDefault {
			t.Errorf("Version %q: IsDefault=%v, want %v", k.Version, k.IsDefault, wantDefault)
		}
	}
}

func TestList_skipsIncomplete(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	// Directory without vmlinux file — should be skipped.
	os.MkdirAll(filepath.Join(dir, "incomplete"), 0o755)
	// A complete one.
	vd := filepath.Join(dir, "6.1.102")
	os.MkdirAll(vd, 0o755)
	os.WriteFile(filepath.Join(vd, "vmlinux"), []byte("ok"), 0o755)

	infos, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(infos) != 1 || infos[0].Version != "6.1.102" {
		t.Fatalf("got %v", infos)
	}
}

// ─── SetDefault ──────────────────────────────────────────────────────────────

func TestSetDefault_createsSymlink(t *testing.T) {
	s := makeStore(t, "6.1.102")
	if err := s.SetDefault("6.1.102"); err != nil {
		t.Fatalf("SetDefault: %v", err)
	}
	target, err := os.Readlink(filepath.Join(s.Dir, "default"))
	if err != nil {
		t.Fatalf("Readlink: %v", err)
	}
	if target != "6.1.102" {
		t.Errorf("symlink target = %q, want %q", target, "6.1.102")
	}
}

func TestSetDefault_updatesSymlink(t *testing.T) {
	s := makeStore(t, "5.10.225", "6.1.102")
	s.SetDefault("5.10.225")
	if err := s.SetDefault("6.1.102"); err != nil {
		t.Fatalf("SetDefault: %v", err)
	}
	if got := s.defaultVersion(); got != "6.1.102" {
		t.Errorf("defaultVersion = %q, want 6.1.102", got)
	}
}

func TestSetDefault_unknownVersion(t *testing.T) {
	s := makeStore(t)
	if err := s.SetDefault("9.9.9"); err == nil {
		t.Fatal("expected error for unknown version")
	}
}

// ─── Delete ───────────────────────────────────────────────────────────────────

func TestDelete_removesVersion(t *testing.T) {
	s := makeStore(t, "5.10.225", "6.1.102")
	if err := s.Delete("5.10.225"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "5.10.225")); !os.IsNotExist(err) {
		t.Error("expected version dir to be gone")
	}
}

func TestDelete_refusesDefault(t *testing.T) {
	s := makeStore(t, "6.1.102")
	s.SetDefault("6.1.102")
	if err := s.Delete("6.1.102"); err == nil {
		t.Fatal("expected error when deleting current default")
	}
}

// ─── CIKernelURL ─────────────────────────────────────────────────────────────

func TestCIKernelURL_amd64(t *testing.T) {
	url, err := CIKernelURL("6.1.102", "amd64")
	if err != nil {
		t.Fatalf("CIKernelURL: %v", err)
	}
	want := ciBaseURL + "/x86_64/vmlinux-6.1.102"
	if url != want {
		t.Errorf("url = %q, want %q", url, want)
	}
}

func TestCIKernelURL_arm64(t *testing.T) {
	url, err := CIKernelURL("6.1.102", "arm64")
	if err != nil {
		t.Fatalf("CIKernelURL: %v", err)
	}
	want := ciBaseURL + "/aarch64/vmlinux-6.1.102"
	if url != want {
		t.Errorf("url = %q, want %q", url, want)
	}
}

func TestCIKernelURL_unsupportedArch(t *testing.T) {
	if _, err := CIKernelURL("6.1.102", "mips"); err == nil {
		t.Fatal("expected error for unsupported arch")
	}
}

// ─── ListRemote ───────────────────────────────────────────────────────────────

// s3ListXML returns a minimal S3 ListObjectsV2 XML response with the given keys.
func s3ListXML(keys []string) string {
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	sb.WriteString(`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	sb.WriteString("<IsTruncated>false</IsTruncated>")
	for _, k := range keys {
		sb.WriteString("<Contents><Key>" + k + "</Key></Contents>")
	}
	sb.WriteString("</ListBucketResult>")
	return sb.String()
}

func TestListRemote_parsesVersions(t *testing.T) {
	const prefix = "firecracker-ci/v1.9/x86_64/vmlinux-"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		keys := []string{
			prefix + "5.10.225",
			prefix + "6.1.102",
			prefix + "6.2.0",
		}
		w.Write([]byte(s3ListXML(keys)))
	}))
	defer srv.Close()

	// Point the real S3 hostname to our test server by temporarily overriding
	// the HTTP client used inside downloadFile — but ListRemote uses
	// http.DefaultClient directly, so we swap it.
	orig := http.DefaultClient
	http.DefaultClient = srv.Client()
	defer func() { http.DefaultClient = orig }()

	// ListRemote builds the real S3 URL; we can't intercept that without DNS
	// tricks. Instead, call the underlying helper directly with a fake URL.
	// Test the parsing logic through a small wrapper that hits our stub server.
	versions, err := listRemoteURL(context.Background(), srv.URL+"/?list-type=2&prefix="+prefix, prefix)
	if err != nil {
		t.Fatalf("listRemoteURL: %v", err)
	}
	want := []string{"5.10.225", "6.1.102", "6.2.0"}
	if len(versions) != len(want) {
		t.Fatalf("got %v, want %v", versions, want)
	}
	for i, w := range want {
		if versions[i] != w {
			t.Errorf("[%d] = %q, want %q", i, versions[i], w)
		}
	}
}

func TestListRemote_unsupportedArch(t *testing.T) {
	if _, err := ListRemote(context.Background(), "mips"); err == nil {
		t.Fatal("expected error")
	}
}

func TestListRemote_emptyResponse(t *testing.T) {
	const prefix = "firecracker-ci/v1.9/x86_64/vmlinux-"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(s3ListXML(nil)))
	}))
	defer srv.Close()

	versions, err := listRemoteURL(context.Background(), srv.URL+"/?list-type=2&prefix="+prefix, prefix)
	if err != nil {
		t.Fatalf("listRemoteURL: %v", err)
	}
	if len(versions) != 0 {
		t.Fatalf("expected empty, got %v", versions)
	}
}
