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
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultAPIBase      = "https://api.github.com/repos/lux0ra/pulse"
	DefaultDownloadBase = "https://github.com/lux0ra/pulse/releases/download"
	maxArchiveBytes     = 64 * 1024 * 1024
)

var (
	semverReOnce sync.Once
	semverRe     *regexp.Regexp
)

func getSemverRe() *regexp.Regexp {
	semverReOnce.Do(func() {
		semverRe = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)(?:-[0-9A-Za-z.-]+)?$`)
	})
	return semverRe
}

// Options controls self-update behavior.
type Options struct {
	CurrentVersion string
	CheckOnly      bool
	Force          bool
	TargetPath     string // defaults to os.Executable()
	CacheDir       string // optional cache dir to keep update-check.json in sync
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

	allowHTTP := strings.HasPrefix(opts.APIBase, "http://127.0.0.1") ||
		strings.HasPrefix(opts.APIBase, "http://localhost") ||
		strings.HasPrefix(opts.DownloadBase, "http://127.0.0.1") ||
		strings.HasPrefix(opts.DownloadBase, "http://localhost")

	hc := &http.Client{
		Timeout: 60 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if !allowHTTP && req.URL.Scheme != "https" {
				return fmt.Errorf("refusing insecure redirect to %s", req.URL.Scheme)
			}
			return nil
		},
	}

	latestTag, err := fetchLatestTag(ctx, hc, opts.APIBase, opts.CurrentVersion)
	if err != nil {
		return nil, err
	}

	cur := strings.TrimPrefix(strings.TrimSpace(opts.CurrentVersion), "v")
	latest := strings.TrimPrefix(strings.TrimSpace(latestTag), "v")
	if !getSemverRe().MatchString(latest) {
		return nil, fmt.Errorf("invalid release version tag %q", latestTag)
	}
	recordCheckSuccess(opts.CacheDir, latest)
	upToDate := compareSemver(cur, latest) >= 0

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
	archiveBytes, err := httpGetBytes(ctx, hc, baseURL+"/"+archiveName, maxArchiveBytes)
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

// compareSemver returns -1 if a < b, 0 if a == b, +1 if a > b.
func compareSemver(a, b string) int {
	re := getSemverRe()
	ma := re.FindStringSubmatch(a)
	mb := re.FindStringSubmatch(b)
	if ma == nil || mb == nil {
		if a == b {
			return 0
		}
		return -1
	}
	for i := 1; i <= 3; i++ {
		na, _ := strconv.Atoi(ma[i])
		nb, _ := strconv.Atoi(mb[i])
		if na < nb {
			return -1
		}
		if na > nb {
			return 1
		}
	}
	// Release > prerelease (e.g. 1.0.0 > 1.0.0-rc1).
	aPre := strings.Contains(a, "-")
	bPre := strings.Contains(b, "-")
	if aPre && !bPre {
		return -1
	}
	if !aPre && bPre {
		return 1
	}
	return strings.Compare(a, b)
}

func fetchLatestTag(ctx context.Context, hc *http.Client, apiBase, curVer string) (string, error) {
	return fetchLatestTagBounded(ctx, hc, apiBase, curVer, 1024*1024)
}

func fetchLatestTagBounded(ctx context.Context, hc *http.Client, apiBase, curVer string, maxBytes int64) (string, error) {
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
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBytes)).Decode(&payload); err != nil {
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
	data, err := readBounded(resp.Body, maxBytes)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func readBounded(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("payload exceeds maximum allowed size (%d bytes)", maxBytes)
	}
	return data, nil
}

func verifyChecksum(data []byte, checksums, archiveName string) error {
	var expected string
	for _, line := range strings.Split(checksums, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) != 2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name == archiveName {
			h := strings.ToLower(fields[0])
			if len(h) == 64 && isHex(h) {
				expected = h
			}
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

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isSafeArchiveMemberName(rawName, wantName string) bool {
	cleaned := path.Clean(strings.ReplaceAll(rawName, "\\", "/"))
	cleaned = strings.TrimPrefix(cleaned, "./")
	if strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return false
	}
	// Accept either root binary (`pulse`) or single top-level directory (`pulse_1.0.0/pulse`).
	if cleaned == wantName {
		return true
	}
	dir, base := path.Split(cleaned)
	dir = strings.TrimSuffix(dir, "/")
	return base == wantName && dir != "" && !strings.Contains(dir, "/") && dir != ".."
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
		if (hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA) && isSafeArchiveMemberName(hdr.Name, wantName) {
			return readBounded(tr, maxArchiveBytes)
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
		mode := f.Mode()
		if mode.IsDir() || mode&os.ModeSymlink != 0 {
			continue
		}
		if !isSafeArchiveMemberName(f.Name, wantName) {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		data, rErr := readBounded(rc, maxArchiveBytes)
		_ = rc.Close()
		return data, rErr
	}
	return nil, fmt.Errorf("%s not found in zip archive", wantName)
}

func replaceBinary(targetPath string, newBin []byte, goos string) error {
	dir := filepath.Dir(targetPath)
	tmpFile, err := os.CreateTemp(dir, ".pulse-update-*")
	if err != nil {
		if os.IsPermission(err) {
			return permErr(dir, goos)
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
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}

	if goos == "windows" {
		oldPath := fmt.Sprintf("%s.old.%d", targetPath, os.Getpid())
		movedOld := false
		if _, statErr := os.Stat(targetPath); statErr == nil {
			if err := os.Rename(targetPath, oldPath); err != nil {
				if os.IsPermission(err) {
					return permErr(targetPath, goos)
				}
				return fmt.Errorf("move old binary aside: %w", err)
			}
			movedOld = true
		}
		if err := os.Rename(tmpPath, targetPath); err != nil {
			if movedOld {
				_ = os.Rename(oldPath, targetPath) // rollback so pulse.exe is never bricked
			}
			if os.IsPermission(err) {
				return permErr(targetPath, goos)
			}
			return err
		}
		cleanup = false
		_ = os.Remove(oldPath)
		return nil
	}

	if err := os.Rename(tmpPath, targetPath); err != nil {
		if os.IsPermission(err) {
			return permErr(targetPath, goos)
		}
		return err
	}
	cleanup = false
	return nil
}

func permErr(path, goos string) error {
	if goos == "windows" {
		return fmt.Errorf("permission denied writing to %s (run terminal as Administrator)", path)
	}
	return fmt.Errorf("permission denied writing to %s (try: sudo pulse update)", path)
}
