package ws

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/shrink"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// Options configures a lightweight, zero-dependency RFC 6455 WebSocket session.
type Options struct {
	URL        string
	Headers    http.Header
	Send       []string      // messages to send upon connect
	MaxReceive int           // stop after receiving N messages (0 = wait until Timeout)
	Wait       time.Duration // how long to listen for incoming messages (default 3s)
	Timeout    time.Duration // dial/handshake timeout (default 10s)
	Insecure   bool
}

// Frame records a single sent or received WebSocket message.
type Frame struct {
	Dir    string `json:"dir"` // "tx" or "rx"
	Opcode string `json:"opcode"`
	Size   int    `json:"size"`
	Data   string `json:"data"`
	AtMs   int64  `json:"at_ms"`
}

// Result holds the outcome of a WebSocket exchange.
type Result struct {
	URL        string  `json:"url"`
	Status     string  `json:"status"`
	DurationMs int64   `json:"duration_ms"`
	Sent       int     `json:"sent"`
	Received   int     `json:"received"`
	CloseCode  int     `json:"close_code,omitempty"`
	Frames     []Frame `json:"frames"`
}

// Run dials a ws:// or wss:// endpoint, sends Options.Send messages, and captures incoming
// frames until MaxReceive is reached, server closes, or Options.Wait elapses.
func Run(ctx context.Context, opts Options, redactor *security.Redactor) (*Result, error) {
	rawURL := strings.TrimSpace(opts.URL)
	if rawURL == "" {
		return nil, errors.New("WebSocket URL is required")
	}
	if !strings.Contains(rawURL, "://") {
		rawURL = "wss://" + rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid WebSocket URL: %w", err)
	}
	isTLS := false
	switch strings.ToLower(u.Scheme) {
	case "wss", "https":
		isTLS = true
	case "ws", "http":
		isTLS = false
	default:
		return nil, fmt.Errorf("unsupported WebSocket scheme %q (want ws:// or wss://)", u.Scheme)
	}

	if redactor != nil {
		redactor.RegisterURLSecrets(rawURL)
		for k, vals := range opts.Headers {
			if security.IsSensitiveHeader(k) {
				for _, v := range vals {
					redactor.RegisterHeaderSecrets(k, v)
				}
			}
		}
	}

	hostPort := u.Host
	if u.Port() == "" {
		if isTLS {
			hostPort = net.JoinHostPort(u.Hostname(), "443")
		} else {
			hostPort = net.JoinHostPort(u.Hostname(), "80")
		}
	}

	dialTimeout := opts.Timeout
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	waitDur := opts.Wait
	if waitDur <= 0 {
		waitDur = 3 * time.Second
	}

	start := time.Now()
	dialer := &net.Dialer{Timeout: dialTimeout}
	var conn net.Conn
	if isTLS {
		tlsCfg := &tls.Config{
			ServerName:         u.Hostname(),
			InsecureSkipVerify: opts.Insecure, //nolint:gosec // explicit -k/--insecure flag
		}
		conn, err = tls.DialWithDialer(dialer, "tcp", hostPort, tlsCfg)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", hostPort)
	}
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", redactor.RedactURL(rawURL), err)
	}
	defer conn.Close()

	// RFC 6455 HTTP/1.1 Upgrade handshake.
	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		return nil, err
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", path)
	hostHdr := u.Host
	if h := opts.Headers.Get("Host"); h != "" {
		hostHdr = h
	}
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", hostHdr)
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuf, "Sec-WebSocket-Key: %s\r\n", wsKey)
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	if opts.Headers.Get("User-Agent") == "" {
		reqBuf.WriteString("User-Agent: pulse/1.2\r\n")
	}
	for k, vals := range opts.Headers {
		if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Upgrade") ||
			strings.EqualFold(k, "Connection") || strings.EqualFold(k, "Sec-WebSocket-Key") ||
			strings.EqualFold(k, "Sec-WebSocket-Version") {
			continue
		}
		for _, v := range vals {
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
		}
	}
	reqBuf.WriteString("\r\n")

	_ = conn.SetDeadline(time.Now().Add(dialTimeout))
	if _, err := conn.Write(reqBuf.Bytes()); err != nil {
		return nil, fmt.Errorf("write handshake: %w", err)
	}

	br := bufio.NewReaderSize(conn, 32*1024)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		return nil, fmt.Errorf("read handshake response: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, fmt.Errorf("handshake rejected: HTTP %s", security.StripANSI(resp.Status))
	}
	wantAccept := computeAccept(wsKey)
	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")), wantAccept) {
		return nil, errors.New("invalid Sec-WebSocket-Accept header")
	}

	res := &Result{
		URL:    redactor.RedactURL(rawURL),
		Status: resp.Status,
	}

	// Send queued messages (masked per RFC 6455 client requirement).
	for _, msg := range opts.Send {
		if err := writeClientFrame(conn, 0x1, []byte(msg)); err != nil {
			return nil, fmt.Errorf("send frame: %w", err)
		}
		res.Sent++
		res.Frames = append(res.Frames, Frame{
			Dir:    "tx",
			Opcode: "text",
			Size:   len(msg),
			Data:   security.StripANSI(redactor.RedactString(msg)),
			AtMs:   time.Since(start).Milliseconds(),
		})
	}

	// Read frames until MaxReceive reached, server closes, ctx cancels, or Wait expires.
	deadline := time.Now().Add(waitDur)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetReadDeadline(deadline)

	var fragBuf bytes.Buffer
	var fragOp byte
	for {
		if ctx.Err() != nil {
			break
		}
		if opts.MaxReceive > 0 && res.Received >= opts.MaxReceive {
			break
		}
		fin, op, payload, err := readServerFrame(br, 4*1024*1024)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break
			}
			if errors.Is(err, io.EOF) {
				break
			}
			// Return partial frames if we already exchanged messages, else error.
			if res.Received == 0 && res.Sent == 0 {
				return nil, fmt.Errorf("read frame: %w", err)
			}
			break
		}

		switch op {
		case 0x8: // Close
			if len(payload) >= 2 {
				res.CloseCode = int(binary.BigEndian.Uint16(payload[:2]))
			}
			_ = writeClientFrame(conn, 0x8, nil)
			goto done
		case 0x9: // Ping -> reply Pong
			_ = writeClientFrame(conn, 0xA, payload)
			continue
		case 0xA: // Pong
			continue
		case 0x0: // Continuation
			fragBuf.Write(payload)
			if !fin {
				continue
			}
			op = fragOp
			payload = append([]byte(nil), fragBuf.Bytes()...)
			fragBuf.Reset()
			fragOp = 0
		case 0x1, 0x2:
			if !fin {
				fragOp = op
				fragBuf.Reset()
				fragBuf.Write(payload)
				continue
			}
		}

		res.Received++
		opName := "text"
		dataStr := ""
		if op == 0x2 {
			opName = "binary"
			dataStr = fmt.Sprintf("<binary:%dB>", len(payload))
		} else {
			dataStr = security.StripANSI(redactor.RedactString(string(payload)))
		}
		res.Frames = append(res.Frames, Frame{
			Dir:    "rx",
			Opcode: opName,
			Size:   len(payload),
			Data:   dataStr,
			AtMs:   time.Since(start).Milliseconds(),
		})
	}

done:
	_ = writeClientFrame(conn, 0x8, []byte{0x03, 0xe8}) // 1000 Normal Closure
	res.DurationMs = time.Since(start).Milliseconds()
	return res, nil
}

// FormatCompact renders a token-efficient, prompt-injection-isolated WebSocket summary.
func FormatCompact(r *Result, maxTokens int) string {
	if maxTokens <= 0 {
		maxTokens = 400
	}
	header := fmt.Sprintf("ws %s · %dms · tx=%d rx=%d", security.StripANSI(r.Status), r.DurationMs, r.Sent, r.Received)
	if r.CloseCode > 0 {
		header += fmt.Sprintf(" · close=%d", r.CloseCode)
	}
	if len(r.Frames) == 0 {
		return header + "\nframes: <none>"
	}

	var b strings.Builder
	const maxShown = 12
	for i, f := range r.Frames {
		if i >= maxShown {
			fmt.Fprintf(&b, "\n...(+%d more frames)", len(r.Frames)-maxShown)
			break
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		preview := f.Data
		if len(preview) > 200 {
			if sum, err := shrink.SummarizeJSONStream(strings.NewReader(preview)); err == nil && sum.Sample != "" {
				preview = sum.Sample
			} else {
				preview = shrink.SafeUTF8Slice(preview, 196) + "..."
			}
		}
		fmt.Fprintf(&b, "%s[%dms %s %dB]: %s", f.Dir, f.AtMs, f.Opcode, f.Size, preview)
	}

	body := b.String()
	budget := maxTokens - shrink.EstimateTokens(header) - 16
	if budget < 24 {
		budget = 24
	}
	body, _ = shrink.TruncateToTokens(body, budget, "\n...[truncated]")
	return header + "\n" + security.WrapUntrusted(body, security.NewNonce())
}

func computeAccept(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

func writeClientFrame(w io.Writer, opcode byte, payload []byte) error {
	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0f) // FIN=1
	n := len(payload)
	idx := 2
	switch {
	case n <= 125:
		hdr[1] = 0x80 | byte(n) // MASK=1
	case n <= 65535:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		idx = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		idx = 10
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	copy(hdr[idx:idx+4], mask[:])
	idx += 4

	buf := make([]byte, idx+n)
	copy(buf[:idx], hdr[:idx])
	for i := 0; i < n; i++ {
		buf[idx+i] = payload[i] ^ mask[i%4]
	}
	_, err := w.Write(buf)
	return err
}

func readServerFrame(r *bufio.Reader, maxLen int) (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = hdr[0]&0x80 != 0
	opcode = hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7f)

	switch length {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > uint64(maxLen) {
		return false, 0, nil, fmt.Errorf("frame size %d exceeds %d byte limit", length, maxLen)
	}

	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(r, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload = make([]byte, length)
	if _, err = io.ReadFull(r, payload); err != nil {
		return false, 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return fin, opcode, payload, nil
}
