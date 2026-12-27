package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	DefaultAPIBase      = "https://api.github.com/repos/lux0ra/pulse"
	DefaultDownloadBase = "https://github.com/lux0ra/pulse/releases/download"
)

// Options controls self-update behavior.
type Options struct {
	CurrentVersion string
	CheckOnly      bool
	Force          bool
	TargetPath     string // defaults to os.Executable()
	APIBase        string // overridable in tests
	DownloadBase   string // overridable in tests
	GOOS           string // defaults to runtime.GOOS
	GOARCH         string // defaults to runtime.GOARCH
}

// Result describes the outcome of Check / Run.
type Result struct {
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	UpToDate       bool   `json:"up_to_date"`
	Updated        bool   `json:"updated"`
	BinaryPath     string `json:"binary_path,omitempty"`
}

// Run checks the latest GitHub Release and (unless CheckOnly) verifies SHA-256 and atomically replaces pulse.
func Run(ctx context.Context, opts Options) (*Result, error) {
	if opts.APIBase == "" {
		opts.APIBase = DefaultAPIBase
	}
	if opts.DownloadBase == "" {
		opts.DownloadBase = DefaultDownloadBase
	}
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.GOARCH == "" {
		opts.GOARCH = runtime.GOARCH
	}

	hc := &http.Client{Timeout: 60 * time.Second}
	latestTag, err := fetchLatestTag(ctx, hc, opts.APIBase, opts.CurrentVersion)
	if err != nil {
		return nil, err
	}

	cur := strings.TrimPrefix(strings.TrimSpace(opts.CurrentVersion), "v")
	latest := strings.TrimPrefix(strings.TrimSpace(latestTag), "v")
	upToDate := cur == latest

	res := &Result{
		CurrentVersion: cur,
		LatestVersion:  latest,
		UpToDate:       upToDate,
	}
	if opts.CheckOnly || (upToDate && !opts.Force) {
		return res, nil
	}

	targetPath := opts.TargetPath
	if targetPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("locate current binary: %w", err)
		}
		if real, err := filepath.EvalSymlinks(exe); err == nil && real != "" {
			targetPath = real
		} else {
			targetPath = exe
		}
	}
	res.BinaryPath = targetPath

	ext := "tar.gz"
	binName := "pulse"
	if opts.GOOS == "windows" {
		ext = "zip"
		binName = "pulse.exe"
	}
	archiveName := fmt.Sprintf("pulse_%s_%s_%s.%s", latest, opts.GOOS, opts.GOARCH, ext)
	baseURL := strings.TrimRight(opts.DownloadBase, "/") + "/v" + latest

	// 1. Download archive & checksums.txt
	archiveBytes, err := httpGetBytes(ctx, hc, baseURL+"/"+archiveName, 64*1024*1024)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", archiveName, err)
	}
	checksumBytes, err := httpGetBytes(ctx, hc, baseURL+"/checksums.txt", 1024*1024)
	if err != nil {
		return nil, fmt.Errorf("download checksums.txt: %w", err)
	}

	// 2. Verify SHA-256
	if err := verifyChecksum(archiveBytes, string(checksumBytes), archiveName); err != nil {
		return nil, err
	}

	// 3. Extract binary
	var newBin []byte
	if ext == "zip" {
		newBin, err = extractZipBinary(archiveBytes, binName)
	} else {
		newBin, err = extractTarGzBinary(archiveBytes, binName)
	}
	if err != nil {
		return nil, fmt.Errorf("extract %s: %w", binName, err)
	}

	// 4. Atomically replace target binary
	if err := replaceBinary(targetPath, newBin, opts.GOOS); err != nil {
		return nil, err
	}
	res.Updated = true
	return res, nil
}

func fetchLatestTag(ctx context.Context, hc *http.Client, apiBase, curVer string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(apiBase, "/")+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "pulse/"+curVer)

	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("check latest release: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github api returned HTTP %d", resp.StatusCode)
	}
	var payload struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(&payload); err != nil {
		return "", fmt.Errorf("parse release metadata: %w", err)
	}
	if payload.TagName == "" {
		return "", errors.New("latest release has empty tag_name")
	}
	return payload.TagName, nil
}

func httpGetBytes(ctx context.Context, hc *http.Client, url string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "pulse-updater")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBytes))
}

func verifyChecksum(data []byte, checksums, archiveName string) error {
	var expected string
	for _, line := range strings.Split(checksums, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[len(fields)-1] == archiveName {
			expected = strings.ToLower(fields[0])
			break
		}
	}
	if expected == "" {
		return fmt.Errorf("checksum for %s not found in checksums.txt", archiveName)
	}
	sum := sha256.Sum256(data)
	actual := hex.EncodeToString(sum[:])
	if actual != expected {
		return fmt.Errorf("SHA-256 mismatch for %s (got %s, want %s)", archiveName, actual, expected)
	}
	return nil
}

func extractTarGzBinary(archive []byte, wantName string) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if filepath.Base(hdr.Name) == wantName && hdr.Typeflag == tar.TypeReg {
			return io.ReadAll(io.LimitReader(tr, 64*1024*1024))
		}
	}
	return nil, fmt.Errorf("%s not found in tar.gz archive", wantName)
}

func extractZipBinary(archive []byte, wantName string) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, err
	}
	for _, f := range zr.File {
		if filepath.Base(f.Name) == wantName {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(io.LimitReader(rc, 64*1024*1024))
		}
	}
	return nil, fmt.Errorf("%s not found in zip archive", wantName)
}

func replaceBinary(targetPath string, newBin []byte, goos string) error {
	dir := filepath.Dir(targetPath)
	tmpFile, err := os.CreateTemp(dir, ".pulse-update-*")
	if err != nil {
		if os.IsPermission(err) {
			return fmt.Errorf("permission denied writing to %s (try: sudo pulse update)", dir)
		}
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(newBin); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Chmod(0o755); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}

	if goos == "windows" {
		oldPath := targetPath + ".old"
		_ = os.Remove(oldPath)
		_ = os.Rename(targetPath, oldPath)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		if os.IsPermission(err) {
			return fmt.Errorf("permission denied replacing %s (try: sudo pulse update)", targetPath)
		}
		return err
	}
	cleanup = false
	return nil
}
