package kernel

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// ciBaseURL is the base URL for Firecracker CI pre-built kernel binaries.
const ciBaseURL = "https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.9"

// CIKernelURL returns the download URL for a pre-built Firecracker CI kernel.
// version should be a kernel version string such as "5.10.225" or "6.1.102".
// arch follows Go's runtime.GOARCH convention (amd64, arm64).
func CIKernelURL(version, arch string) (string, error) {
	var fcArch string
	switch arch {
	case "amd64":
		fcArch = "x86_64"
	case "arm64":
		fcArch = "aarch64"
	default:
		return "", fmt.Errorf("unsupported architecture %q for pre-built kernels", arch)
	}
	return fmt.Sprintf("%s/%s/vmlinux-%s", ciBaseURL, fcArch, version), nil
}

// Download downloads a kernel binary from url, stores it as version in the
// store, and returns the path to the installed vmlinux. If url is empty,
// CIKernelURL is used to derive it from version and the current architecture.
//
// The download is atomic: the file is written to a temporary location and
// renamed into place only on success.
func (s *Store) Download(ctx context.Context, version, url string) (string, error) {
	if url == "" {
		var err error
		url, err = CIKernelURL(version, runtime.GOARCH)
		if err != nil {
			return "", err
		}
	}

	versionDir := filepath.Join(s.Dir, version)
	if err := os.MkdirAll(versionDir, 0o755); err != nil {
		return "", fmt.Errorf("create version dir: %w", err)
	}

	dest := filepath.Join(versionDir, "vmlinux")

	if err := downloadFile(ctx, url, dest); err != nil {
		os.RemoveAll(versionDir)
		return "", fmt.Errorf("download kernel %s: %w", version, err)
	}

	return dest, nil
}

// downloadFile fetches url and writes the body to dest atomically.
// It reports download progress to stderr.
func downloadFile(ctx context.Context, url, dest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, resp.Status)
	}

	tmp, err := os.CreateTemp(filepath.Dir(dest), ".vmlinux-download-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	src := io.Reader(resp.Body)
	if resp.ContentLength > 0 {
		src = &progressReader{r: resp.Body, total: resp.ContentLength}
	}

	if _, err := io.Copy(tmp, src); err != nil {
		tmp.Close()
		return fmt.Errorf("write: %w", err)
	}
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmpPath, dest)
}

// ListRemote returns the kernel versions available in the Firecracker CI S3
// bucket for arch ("amd64" or "arm64"), sorted in ascending order.
func ListRemote(ctx context.Context, arch string) ([]string, error) {
	var fcArch string
	switch arch {
	case "amd64":
		fcArch = "x86_64"
	case "arm64":
		fcArch = "aarch64"
	default:
		return nil, fmt.Errorf("unsupported architecture %q", arch)
	}

	prefix := fmt.Sprintf("firecracker-ci/v1.9/%s/vmlinux-", fcArch)
	listURL := "https://s3.amazonaws.com/spec.ccfc.min/?" + url.Values{
		"list-type": {"2"},
		"prefix":    {prefix},
	}.Encode()

	return listRemoteURL(ctx, listURL, prefix)
}

// listRemoteURL fetches an S3 ListObjectsV2 response from listURL and returns
// the version suffixes of keys that start with prefix.
func listRemoteURL(ctx context.Context, listURL, prefix string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list remote kernels: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("S3 listing: HTTP %d", resp.StatusCode)
	}

	var result struct {
		Contents []struct {
			Key string `xml:"Key"`
		} `xml:"Contents"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("parse S3 response: %w", err)
	}

	var versions []string
	for _, c := range result.Contents {
		if after, ok := strings.CutPrefix(c.Key, prefix); ok && after != "" {
			versions = append(versions, after)
		}
	}
	sort.Strings(versions)
	return versions, nil
}

// progressReader wraps an io.Reader and prints download progress to stderr.
type progressReader struct {
	r       io.Reader
	total   int64
	written int64
	last    int64 // last percentage printed
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.written += int64(n)

	pct := p.written * 100 / p.total
	if pct >= p.last+10 || (err == io.EOF && p.written == p.total) {
		fmt.Fprintf(os.Stderr, "\r  %d%%", pct)
		p.last = pct
		if err == io.EOF {
			fmt.Fprintln(os.Stderr)
		}
	}
	return n, err
}
