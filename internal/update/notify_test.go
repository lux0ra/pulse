package update

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNotifyCacheTTLBackoffAndOptOut(t *testing.T) {
	// Ensure CI env vars in the host environment don't interfere with this unit test.
	for _, k := range []string{"PULSE_NO_UPDATE_CHECK", "DO_NOT_TRACK", "CI", "GITHUB_ACTIONS", "GITLAB_CI", "BUILDKITE", "JENKINS_URL", "TF_BUILD", "CIRCLECI"} {
		t.Setenv(k, "")
	}

	var hits atomic.Int32
	var returnErr atomic.Bool
	tag := "v1.6.0"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if returnErr.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"` + tag + `"}`))
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	t0 := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	// 1. Cold cache: no notice yet, needsRefresh=true
	n, refresh := ReadCachedNotice("1.5.0", cacheDir, t0)
	if n != nil || !refresh {
		t.Fatalf("expected (nil, true) on cold cache, got (%+v, %v)", n, refresh)
	}

	// 2. Refresh populates cache and returns Notice for 1.5.0 -> 1.6.0
	n, err := RefreshCache(context.Background(), Options{CurrentVersion: "1.5.0", APIBase: srv.URL}, cacheDir, t0)
	if err != nil || n == nil || n.LatestVersion != "1.6.0" || !strings.Contains(n.String(), "run: pulse update") {
		t.Fatalf("expected 1.6.0 notice, got n=%+v err=%v", n, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 HTTP hit, got %d", hits.Load())
	}

	// Verify 0600 file permissions on Unix
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(cacheDir, CheckCacheFile))
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("expected 0600 perms on %s, got %o", CheckCacheFile, perm)
		}
	}

	// 3. Within 24h TTL: returns cached notice offline with needsRefresh=false
	n, refresh = ReadCachedNotice("1.5.0", cacheDir, t0.Add(6*time.Hour))
	if n == nil || n.LatestVersion != "1.6.0" || refresh {
		t.Fatalf("expected cached notice with needsRefresh=false inside TTL, got (%+v, %v)", n, refresh)
	}

	// 4. After upgrading to 1.6.0: cached 1.6.0 produces NO notice
	n, refresh = ReadCachedNotice("1.6.0", cacheDir, t0.Add(6*time.Hour))
	if n != nil || refresh {
		t.Fatalf("expected no notice once already on 1.6.0, got (%+v, %v)", n, refresh)
	}

	// 5. After 24h TTL: needsRefresh=true; on HTTP error, records 1h backoff without erasing known latest
	tLater := t0.Add(25 * time.Hour)
	n, refresh = ReadCachedNotice("1.5.0", cacheDir, tLater)
	if n == nil || !refresh {
		t.Fatalf("expected stale cache to still show notice and request refresh, got (%+v, %v)", n, refresh)
	}
	returnErr.Store(true)
	if _, err := RefreshCache(context.Background(), Options{CurrentVersion: "1.5.0", APIBase: srv.URL}, cacheDir, tLater); err == nil {
		t.Fatalf("expected error on HTTP 403")
	}
	// 10 minutes later: backoff suppresses refresh while keeping last known notice
	n, refresh = ReadCachedNotice("1.5.0", cacheDir, tLater.Add(10*time.Minute))
	if n == nil || refresh {
		t.Fatalf("expected error backoff to suppress refresh, got (%+v, %v)", n, refresh)
	}
	// 65 minutes later: backoff expired, refresh resumes
	_, refresh = ReadCachedNotice("1.5.0", cacheDir, tLater.Add(65*time.Minute))
	if !refresh {
		t.Fatalf("expected refresh after 1h error backoff")
	}

	// 6. Dev/non-semver builds never trigger update checks
	if n, refresh := ReadCachedNotice("dev", cacheDir, t0); n != nil || refresh {
		t.Fatalf("expected dev build to skip update check, got (%+v, %v)", n, refresh)
	}

	// 7. Opt-out env vars & CI disable update checks completely
	t.Setenv("PULSE_NO_UPDATE_CHECK", "1")
	if !NotifyDisabled() {
		t.Fatalf("expected PULSE_NO_UPDATE_CHECK=1 to disable checks")
	}
	if n, refresh := ReadCachedNotice("1.5.0", cacheDir, t0); n != nil || refresh {
		t.Fatalf("expected disabled notice under PULSE_NO_UPDATE_CHECK=1")
	}
	t.Setenv("PULSE_NO_UPDATE_CHECK", "")
	t.Setenv("DO_NOT_TRACK", "1")
	if !NotifyDisabled() {
		t.Fatalf("expected DO_NOT_TRACK=1 to disable checks")
	}
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("CI", "true")
	if !NotifyDisabled() {
		t.Fatalf("expected CI=true to disable checks")
	}
}

func TestNotifySecurityRejectsTerminalInjectionAndSymlinks(t *testing.T) {
	for _, k := range []string{"PULSE_NO_UPDATE_CHECK", "DO_NOT_TRACK", "CI", "GITHUB_ACTIONS", "GITLAB_CI", "BUILDKITE", "JENKINS_URL", "TF_BUILD", "CIRCLECI"} {
		t.Setenv(k, "")
	}

	// 1. Remote server returning ANSI escape injection in tag_name MUST be rejected!
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9\u001b]52;c;ZXZpbA==\u0007"}`))
	}))
	defer evilSrv.Close()

	cacheDir := t.TempDir()
	now := time.Now().UTC()
	if n, err := RefreshCache(context.Background(), Options{CurrentVersion: "1.5.0", APIBase: evilSrv.URL}, cacheDir, now); err == nil || n != nil {
		t.Fatalf("expected ANSI-injected tag_name to be rejected, got n=%+v err=%v", n, err)
	}

	// 2. Tampered cache file with ANSI escape sequence MUST be sanitized/rejected on read!
	tampered := `{"checked_at":"2026-12-29T12:00:00Z","latest_version":"9.9.9\u001b[2J;rm -rf /"}`
	if err := os.WriteFile(filepath.Join(cacheDir, CheckCacheFile), []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, _ := ReadCachedNotice("1.5.0", cacheDir, time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)); n != nil {
		t.Fatalf("expected tampered cache latest_version to be rejected, got %+v", n)
	}

	// 3. Symlink update-check.json MUST be refused on read & write!
	if runtime.GOOS != "windows" {
		symDir := t.TempDir()
		victim := filepath.Join(t.TempDir(), "victim.txt")
		_ = os.WriteFile(victim, []byte("untouched"), 0o600)
		if err := os.Symlink(victim, filepath.Join(symDir, CheckCacheFile)); err != nil {
			t.Fatal(err)
		}
		if err := writeCheckCache(symDir, checkCacheState{CheckedAt: now, LatestVersion: "2.0.0"}); err == nil {
			t.Fatalf("expected writeCheckCache to refuse symlink target")
		}
		got, _ := os.ReadFile(victim)
		if string(got) != "untouched" {
			t.Fatalf("symlink victim was modified: %q", string(got))
		}
	}

	// 4. SuggestedCommand only returns hard-coded safe commands based on install path.
	if got := SuggestedCommand("/usr/local/bin/pulse"); got != "pulse update" {
		t.Fatalf("expected pulse update, got %q", got)
	}
	if got := SuggestedCommand("/opt/homebrew/Cellar/pulse/1.5.0/bin/pulse"); got != "brew upgrade lux0ra/tap/pulse" {
		t.Fatalf("expected brew upgrade command, got %q", got)
	}
	if got := SuggestedCommand(`C:\Users\dev\scoop\apps\pulse\current\pulse.exe`); got != "scoop update pulse" {
		t.Fatalf("expected scoop update command, got %q", got)
	}
}
