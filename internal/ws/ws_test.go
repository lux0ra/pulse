package ws

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lux0ra/pulse/internal/security"
)

func TestWebSocketEchoPingAndRedaction(t *testing.T) {
	// Minimal RFC 6455 echo server using stdlib Hijacker (0 external test deps).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Sec-WebSocket-Key")
		if key == "" {
			http.Error(w, "missing key", 400)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", 500)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\n" +
			"Connection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + computeAccept(key) + "\r\n\r\n")
		_ = rw.Flush()

		// Send a server Ping first to verify automatic Pong handling.
		_, _ = conn.Write([]byte{0x89, 0x02, 'h', 'i'})

		// Read one client frame and echo it back unmasked.
		_, _, payload, err := readServerFrame(bufio.NewReader(conn), 65536)
		if err != nil {
			return
		}
		reply := append([]byte("echo:"), payload...)
		hdr := []byte{0x81, byte(len(reply))}
		if len(reply) > 125 {
			hdr = []byte{0x81, 126, 0, 0}
			binary.BigEndian.PutUint16(hdr[2:4], uint16(len(reply)))
		}
		_, _ = conn.Write(append(hdr, reply...))
		// Drain client pong/close gracefully.
		_, _ = io.Copy(io.Discard, io.LimitReader(conn, 64))
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	red := security.NewRedactor()
	red.Register("WS_TOKEN", "super_secret_ws_999")

	res, err := Run(context.Background(), Options{
		URL:        wsURL,
		Send:       []string{`{"hello":"pulse","tok":"super_secret_ws_999"}`},
		MaxReceive: 1,
		Wait:       2 * time.Second,
	}, red)
	if err != nil {
		t.Fatalf("ws.Run failed: %v", err)
	}
	if res.Sent != 1 || res.Received != 1 {
		t.Fatalf("expected tx=1 rx=1, got %+v", res)
	}
	out := FormatCompact(res, 400)
	if strings.Contains(out, "super_secret_ws_999") {
		t.Fatalf("secret leaked in WS output:\n%s", out)
	}
	if !strings.Contains(out, "echo:") || !strings.Contains(out, "<untrusted-body:") {
		t.Fatalf("unexpected WS compact output:\n%s", out)
	}
}
