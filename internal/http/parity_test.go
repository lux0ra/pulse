package httpclient

import (
	"bytes"
	"compress/flate"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/store"
)

func TestOutputDevNullAndInlineCookiesAndStreamingMultipart(t *testing.T) {
	var gotCookie, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/devnull":
			w.WriteHeader(200)
			_, _ = w.Write([]byte("hello world"))
		case "/cookie":
			http.SetCookie(w, &http.Cookie{Name: "srv_sid", Value: "secretval999", Path: "/"})
			gotCookie = r.Header.Get("Cookie")
			gotUA = r.Header.Get("User-Agent")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/upload":
			mr, err := r.MultipartReader()
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			part, err := mr.NextPart()
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			data, _ := io.ReadAll(part)
			w.Header().Set("X-File-Name", part.FileName())
			w.Header().Set("X-Part-CT", part.Header.Get("Content-Type"))
			_, _ = w.Write(data)
		case "/deflate":
			w.Header().Set("Content-Encoding", "deflate")
			fw, _ := flate.NewWriter(w, flate.DefaultCompression)
			_, _ = fw.Write([]byte(`{"raw_deflate":true}`))
			_ = fw.Close()
		case "/page":
			if r.URL.Query().Get("page_token") == "" {
				w.Header().Set("Link", `</page?page_token=secret_cursor_abc>; rel="next"`)
				_, _ = w.Write([]byte(`{"items":[{"id":1}]}`))
			} else if r.URL.Query().Get("page_token") == "secret_cursor_abc" {
				_, _ = w.Write([]byte(`{"items":[{"id":2}]}`))
			} else {
				http.Error(w, "bad token: "+r.URL.Query().Get("page_token"), 400)
			}
		}
	}))
	defer srv.Close()

	c := NewClient()
	red := security.NewRedactor()

	// 1. -o /dev/null (os.DevNull) must succeed and not try to fsync/remove it.
	if runtime.GOOS != "windows" {
		res, err := c.Do(context.Background(), Request{
			Method:     "GET",
			URL:        srv.URL + "/devnull",
			OutputFile: os.DevNull,
		}, nil, red, nil)
		if err != nil {
			t.Fatalf("-o /dev/null failed: %v", err)
		}
		if res.Meta.BodySize != 11 {
			t.Fatalf("expected 11 bytes, got %d", res.Meta.BodySize)
		}
	}

	// 2. -b "sid=abc" inline cookie + -c cookies.txt Netscape output + RemoveHeaders User-Agent
	dir := t.TempDir()
	cookieTxt := filepath.Join(dir, "cookies.txt")
	res, err := c.Do(context.Background(), Request{
		Method:        "GET",
		URL:           srv.URL + "/cookie",
		CookieIn:      "sid=abc123456",
		CookieOut:     cookieTxt,
		RemoveHeaders: []string{"User-Agent"},
	}, nil, red, nil)
	if err != nil {
		t.Fatalf("cookie req failed: %v", err)
	}
	if !strings.Contains(gotCookie, "sid=abc123456") {
		t.Fatalf("inline cookie not sent, got %q", gotCookie)
	}
	if _, statErr := os.Stat("sid=abc123456"); statErr == nil {
		t.Fatalf("inline cookie spec created a file in CWD!")
	}
	if gotUA != "" {
		t.Fatalf("expected User-Agent suppressed, got %q", gotUA)
	}
	rawCookies, err := os.ReadFile(cookieTxt)
	if err != nil || !strings.Contains(string(rawCookies), "srv_sid\tsecretval999") {
		t.Fatalf("expected Netscape cookies.txt written, got %q (err=%v)", string(rawCookies), err)
	}

	// 3. Streaming multipart -F with ;type= and ;filename=
	sampleFile := filepath.Join(dir, "photo.bin")
	_ = os.WriteFile(sampleFile, []byte("PNGDATA"), 0o600)
	var upBuf bytes.Buffer
	res, err = c.Do(context.Background(), Request{
		Method: "POST",
		URL:    srv.URL + "/upload",
		FormFields: []FormField{
			{Key: "avatar", Value: "@" + sampleFile + ";type=image/png;filename=custom.png"},
		},
	}, nil, red, func(_ store.EntryMeta, body io.Reader) error {
		_, err := io.Copy(&upBuf, body)
		return err
	})
	if err != nil {
		t.Fatalf("multipart upload failed: %v", err)
	}
	if res.Meta.Headers.Get("X-File-Name") != "custom.png" || res.Meta.Headers.Get("X-Part-CT") != "image/png" || upBuf.String() != "PNGDATA" {
		t.Fatalf("unexpected multipart result: name=%q ct=%q body=%q", res.Meta.Headers.Get("X-File-Name"), res.Meta.Headers.Get("X-Part-CT"), upBuf.String())
	}

	// 4. Raw RFC 1951 deflate decoding
	var defBuf bytes.Buffer
	_, err = c.Do(context.Background(), Request{
		Method: "GET",
		URL:    srv.URL + "/deflate",
	}, nil, red, func(_ store.EntryMeta, body io.Reader) error {
		_, err := io.Copy(&defBuf, body)
		return err
	})
	if err != nil || defBuf.String() != `{"raw_deflate":true}` {
		t.Fatalf("raw deflate failed: body=%q err=%v", defBuf.String(), err)
	}

	// 5. Pagination with tokenized Link rel="next" (?page_token=...) must NOT be corrupted by Redactor!
	pr, err := c.DoPaginated(context.Background(), Request{
		Method: "GET",
		URL:    srv.URL + "/page",
	}, 5, nil, red)
	if err != nil {
		t.Fatalf("DoPaginated failed: %v", err)
	}
	if pr.Pages != 2 || pr.ItemCount != 2 {
		t.Fatalf("expected 2 pages / 2 items, got pages=%d items=%d stop=%q", pr.Pages, pr.ItemCount, pr.StopReason)
	}

	// 6. Netrc lookup & ConnectTo/Resolve parsing
	netrcPath := filepath.Join(dir, ".netrc")
	_ = os.WriteFile(netrcPath, []byte("machine api.test login alice password supersecret\n"), 0o600)
	if u, p, ok := LookupNetrc(netrcPath, "api.test"); !ok || u != "alice" || p != "supersecret" {
		t.Fatalf("LookupNetrc failed: %q %q %v", u, p, ok)
	}
	src, dst, err := ParseConnectToSpec("prod.api:443:127.0.0.1:8443")
	if err != nil {
		t.Fatalf("ParseConnectToSpec: %v", err)
	}
	if mapped, ok := LookupConnectTo(map[string]string{src: dst}, "prod.api:443"); !ok || mapped != "127.0.0.1:8443" {
		t.Fatalf("LookupConnectTo failed: %q %v", mapped, ok)
	}
	rk, rv, err := ParseResolveSpec("*.example.com:443:127.0.0.1,10.0.0.1")
	if err != nil {
		t.Fatalf("ParseResolveSpec: %v", err)
	}
	if resolved, ok := LookupResolve(map[string]string{rk: rv}, "api.example.com:443"); !ok || resolved != "127.0.0.1:443" {
		t.Fatalf("wildcard LookupResolve failed: %q %v", resolved, ok)
	}
}
