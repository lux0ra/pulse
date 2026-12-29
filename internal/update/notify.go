package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lux0ra/pulse/internal/fsutil"
)

const (
	CheckCacheFile      = "update-check.json"
	DefaultCheckTTL     = 24 * time.Hour
	DefaultErrorBackoff = 1 * time.Hour
	maxCheckCacheBytes  = 4 * 1024
	maxCheckRespBytes   = 64 * 1024
	maxSemverLen        = 32
)

// Notice describes an available newer GitHub release to display read-only to interactive users.
type Notice struct {
	CurrentVersion string
	LatestVersion  string
	Command        string
}

// String renders a single-line CLI stderr notification.
func (n *Notice) String() string {
	if n == nil {
		return ""
	}
	cmd := n.Command
	if cmd == "" {
		cmd = "pulse update"
	}
	return fmt.Sprintf("↑ pulse v%s available (current v%s) · run: %s", n.LatestVersion, n.CurrentVersion, cmd)
}

// ShortString renders a compact TUI footer badge.
func (n *Notice) ShortString() string {
	if n == nil {
		return ""
	}
	cmd := n.Command
	if cmd == "" {
		cmd = "pulse update"
	}
	return fmt.Sprintf("↑ v%s · run: %s", n.LatestVersion, cmd)
}

type checkCacheState struct {
	CheckedAt     time.Time `json:"checked_at,omitempty"`
	FailedAt      time.Time `json:"failed_at,omitempty"`
	LatestVersion string    `json:"latest_version,omitempty"`
}

// NotifyDisabled reports whether passive update notifications must be disabled
// due to explicit opt-out (PULSE_NO_UPDATE_CHECK / DO_NOT_TRACK) or CI environments.
func NotifyDisabled() bool {
	if envTruthy("PULSE_NO_UPDATE_CHECK") || envTruthy("DO_NOT_TRACK") {
		return true
	}
	for _, k := range []string{"CI", "GITHUB_ACTIONS", "GITLAB_CI", "BUILDKITE", "JENKINS_URL", "TF_BUILD", "CIRCLECI"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" && !strings.EqualFold(v, "false") && v != "0" {
			return true
		}
	}
	return false
}

func envTruthy(key string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func isValidSemver(v string) bool {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if v == "" || len(v) > maxSemverLen {
		return false
	}
	return getSemverRe().MatchString(v)
}

// SuggestedCommand returns the safe, hard-coded local upgrade command matching how pulse was installed.
// Never uses untrusted remote strings.
func SuggestedCommand(exePath string) string {
	if exePath == "" {
		if exe, err := os.Executable(); err == nil {
			exePath = exe
			if real, err := filepath.EvalSymlinks(exe); err == nil && real != "" {
				exePath = real
			}
		}
	}
	norm := strings.ToLower(strings.ReplaceAll(exePath, "\\", "/"))
	if strings.Contains(norm, "/cellar/pulse/") || (strings.Contains(norm, "/homebrew/") && strings.Contains(norm, "/pulse/")) {
		return "brew upgrade lux0ra/tap/pulse"
	}
	if strings.Contains(norm, "/scoop/apps/pulse/") {
		return "scoop update pulse"
	}
	return "pulse update"
}

// ReadCachedNotice performs an offline (<0.1ms) cache lookup.
// It returns any known newer version notice and whether the cache should be refreshed in the background.
func ReadCachedNotice(currentVersion, cacheDir string, now time.Time) (*Notice, bool) {
	if NotifyDisabled() {
		return nil, false
	}
	cur := strings.TrimPrefix(strings.TrimSpace(currentVersion), "v")
	if !isValidSemver(cur) {
		return nil, false
	}
	if now.IsZero() {
		now = time.Now()
	}

	st, ok := readCheckCache(cacheDir)
	var notice *Notice
	if ok && isValidSemver(st.LatestVersion) && compareSemver(cur, st.LatestVersion) < 0 {
		notice = &Notice{
			CurrentVersion: cur,
			LatestVersion:  st.LatestVersion,
			Command:        SuggestedCommand(""),
		}
	}

	if !ok {
		return notice, true
	}
	if !st.CheckedAt.IsZero() && now.Sub(st.CheckedAt) < DefaultCheckTTL {
		return notice, false
	}
	if !st.FailedAt.IsZero() && now.Sub(st.FailedAt) < DefaultErrorBackoff {
		return notice, false
	}
	return notice, true
}

// RefreshCache queries the latest GitHub release tag (read-only, HTTPS-only, zero telemetry),
// strictly validates semver, atomically updates update-check.json, and returns a Notice if newer.
func RefreshCache(ctx context.Context, opts Options, cacheDir string, now time.Time) (*Notice, error) {
	cur := strings.TrimPrefix(strings.TrimSpace(opts.CurrentVersion), "v")
	if !isValidSemver(cur) {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	apiBase := opts.APIBase
	if apiBase == "" {
		apiBase = DefaultAPIBase
	}

	allowHTTP := strings.HasPrefix(apiBase, "http://127.0.0.1") || strings.HasPrefix(apiBase, "http://localhost")
	hc := &http.Client{
		Timeout: 2500 * time.Millisecond,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("stopped after 5 redirects")
			}
			if !allowHTTP && req.URL.Scheme != "https" {
				return fmt.Errorf("refusing insecure redirect to %s", req.URL.Scheme)
			}
			return nil
		},
	}

	tag, err := fetchLatestTagBounded(ctx, hc, apiBase, cur, maxCheckRespBytes)
	if err != nil {
		// Record failure backoff without erasing a previously known latest_version.
		prev, _ := readCheckCache(cacheDir)
		prev.FailedAt = now.UTC()
		_ = writeCheckCache(cacheDir, prev)
		return nil, err
	}

	latest := strings.TrimPrefix(strings.TrimSpace(tag), "v")
	if !isValidSemver(latest) {
		prev, _ := readCheckCache(cacheDir)
		prev.FailedAt = now.UTC()
		_ = writeCheckCache(cacheDir, prev)
		return nil, fmt.Errorf("invalid release version tag %q", tag)
	}

	_ = writeCheckCache(cacheDir, checkCacheState{
		CheckedAt:     now.UTC(),
		LatestVersion: latest,
	})

	if compareSemver(cur, latest) < 0 {
		return &Notice{
			CurrentVersion: cur,
			LatestVersion:  latest,
			Command:        SuggestedCommand(opts.TargetPath),
		}, nil
	}
	return nil, nil
}

func recordCheckSuccess(cacheDir, latest string) {
	if cacheDir == "" || !isValidSemver(latest) {
		return
	}
	latest = strings.TrimPrefix(strings.TrimSpace(latest), "v")
	_ = writeCheckCache(cacheDir, checkCacheState{
		CheckedAt:     time.Now().UTC(),
		LatestVersion: latest,
	})
}

func readCheckCache(cacheDir string) (checkCacheState, bool) {
	var st checkCacheState
	if cacheDir == "" {
		return st, false
	}
	if dirInfo, err := os.Lstat(cacheDir); err != nil || dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return st, false
	}
	p := filepath.Join(cacheDir, CheckCacheFile)
	info, err := os.Lstat(p)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return st, false
	}
	f, err := os.Open(p)
	if err != nil {
		return st, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxCheckCacheBytes+1))
	if err != nil || len(data) > maxCheckCacheBytes {
		return st, false
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return checkCacheState{}, false
	}
	if st.LatestVersion != "" && !isValidSemver(st.LatestVersion) {
		// Reject tampered/malformed cache entries (defense against ANSI/terminal injection).
		st.LatestVersion = ""
	}
	return st, true
}

func writeCheckCache(cacheDir string, st checkCacheState) error {
	if cacheDir == "" {
		return nil
	}
	if dirInfo, err := os.Lstat(cacheDir); err == nil {
		if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
			return fmt.Errorf("refusing symlink or non-directory cache path %q", cacheDir)
		}
	} else if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return err
	}
	p := filepath.Join(cacheDir, CheckCacheFile)
	if info, err := os.Lstat(p); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing symlink cache file %q", p)
	}
	if st.LatestVersion != "" && !isValidSemver(st.LatestVersion) {
		st.LatestVersion = ""
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return fsutil.AtomicWriteFile(p, b, 0o600)
}
