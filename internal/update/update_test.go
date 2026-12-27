package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func buildTestTarGz(t *testing.T, binName string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name:     binName,
		Mode:     0o755,
		Size:     int64(len(content)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func TestSelfUpdateVerifyChecksumAndReplace(t *testing.T) {
	newPayload := []byte("#!/bin/sh\necho pulse 1.0.3\n")
	archive := buildTestTarGz(t, "pulse", newPayload)
	sum := sha256.Sum256(archive)
	archiveName := "pulse_1.0.3_darwin_arm64.tar.gz"
	checksumTxt := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), archiveName)

	corruptChecksum := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tag_name":"v1.0.3"}`))
		case "/v1.0.3/" + archiveName:
			_, _ = w.Write(archive)
		case "/v1.0.3/checksums.txt":
			if corruptChecksum {
				_, _ = w.Write([]byte("0000000000000000000000000000000000000000000000000000000000000000  " + archiveName + "\n"))
				return
			}
			_, _ = w.Write([]byte(checksumTxt))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	target := filepath.Join(t.TempDir(), "pulse")
	if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. CheckOnly should report available update without modifying binary.
	resCheck, err := Run(context.Background(), Options{
		CurrentVersion: "1.0.2",
		CheckOnly:      true,
		TargetPath:     target,
		APIBase:        srv.URL,
		DownloadBase:   srv.URL,
		GOOS:           "darwin",
		GOARCH:         "arm64",
	})
	if err != nil || resCheck.UpToDate || resCheck.Updated || resCheck.LatestVersion != "1.0.3" {
		t.Fatalf("unexpected CheckOnly result: %+v (err=%v)", resCheck, err)
	}

	// 2. Corrupt checksum must abort without touching binary.
	corruptChecksum = true
	_, err = Run(context.Background(), Options{
		CurrentVersion: "1.0.2",
		TargetPath:     target,
		APIBase:        srv.URL,
		DownloadBase:   srv.URL,
		GOOS:           "darwin",
		GOARCH:         "arm64",
	})
	if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got %v", err)
	}
	corruptChecksum = false

	// 3. Full update verifies checksum and atomically replaces binary.
	res, err := Run(context.Background(), Options{
		CurrentVersion: "1.0.2",
		TargetPath:     target,
		APIBase:        srv.URL,
		DownloadBase:   srv.URL,
		GOOS:           "darwin",
		GOARCH:         "arm64",
	})
	if err != nil || !res.Updated {
		t.Fatalf("expected successful update, got %+v (err=%v)", res, err)
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, newPayload) {
		t.Fatalf("binary not replaced cleanly: got %q", got)
	}

	// 4. Already up-to-date skips download.
	resSame, err := Run(context.Background(), Options{
		CurrentVersion: "1.0.3",
		TargetPath:     target,
		APIBase:        srv.URL,
		DownloadBase:   srv.URL,
		GOOS:           "darwin",
		GOARCH:         "arm64",
	})
	if err != nil || !resSame.UpToDate || resSame.Updated {
		t.Fatalf("expected UpToDate=true Updated=false, got %+v (err=%v)", resSame, err)
	}
}
