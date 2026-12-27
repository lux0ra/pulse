package shrink

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/lux0ra/pulse/internal/store"
)

// Options controls how Analyze shrinks an HTTP response body.
type Options struct {
	MaxTokens  int
	HeaderMode HeaderMode
	SchemaOnly bool
	DOM        bool
	Pick       string
	Raw        bool
}

// Analysis holds the token-optimized representation of a response.
type Analysis struct {
	Kind       string     `json:"kind"` // json, html, sse, ndjson, text, binary, empty
	Headers    []HeaderKV `json:"headers,omitempty"`
	OmittedHdr int        `json:"omitted_headers"`
	Schema     string     `json:"schema,omitempty"`
	Sample     string     `json:"sample,omitempty"`
	ErrorHint  string     `json:"error_hint,omitempty"`
	Picked     string     `json:"picked,omitempty"`
	Text       string     `json:"text,omitempty"`
	Truncated  bool       `json:"truncated,omitempty"`
}

// Analyze consumes body in a streaming fashion and returns a compact Analysis.
func Analyze(meta store.EntryMeta, body io.Reader, opts Options) (*Analysis, error) {
	if opts.HeaderMode == "" {
		opts.HeaderMode = HeadersSignal
	}
	kept, omitted := FilterHeaders(meta.Headers, opts.HeaderMode)
	res := &Analysis{
		Headers:    kept,
		OmittedHdr: omitted,
	}

	if body == nil {
		res.Kind = "empty"
		return res, nil
	}

	// Peek first 512 bytes to detect empty/binary/JSON/HTML even when Content-Type is missing or wrong.
	br := bufio.NewReaderSize(body, 32*1024)
	peek, _ := br.Peek(512)
	if len(peek) == 0 {
		res.Kind = "empty"
		return res, nil
	}

	ct := strings.ToLower(meta.ContentType)
	kind := detectKind(ct, peek)
	res.Kind = kind

	if opts.Raw {
		maxBytes := 256 * 1024
		if opts.MaxTokens > 0 && opts.MaxTokens*6 < maxBytes {
			maxBytes = opts.MaxTokens * 6
		}
		raw, _ := io.ReadAll(io.LimitReader(br, int64(maxBytes)+1))
		if len(raw) > maxBytes {
			raw = raw[:maxBytes]
			res.Truncated = true
		}
		res.Text = string(raw)
		return res, nil
	}

	switch kind {
	case "json":
		if opts.Pick != "" {
			val, err := Pick(br, opts.Pick)
			if err != nil {
				res.ErrorHint = "pick error: " + err.Error()
				return res, nil
			}
			res.Picked = FormatPickedCompact(val)
			return res, nil
		}
		sum, err := SummarizeJSONStream(br)
		if err != nil {
			// Fallback to text snippet if JSON was malformed.
			res.Kind = "text"
			res.Text = readTextPreview(bytes.NewReader(peek), 1200)
			res.ErrorHint = "malformed JSON: " + err.Error()
			return res, nil
		}
		res.Schema = sum.Schema
		res.ErrorHint = sum.ErrorHint
		if !opts.SchemaOnly {
			res.Sample = sum.Sample
		}
		return res, nil

	case "html":
		maxChars := 3000
		if opts.MaxTokens > 0 {
			maxChars = opts.MaxTokens * 6
		}
		if opts.DOM {
			res.Text = HTMLToDOM(br, maxChars)
		} else {
			res.Text = HTMLToMarkdown(br, meta.StatusCode, maxChars)
		}
		return res, nil

	case "sse":
		res.Text = SummarizeSSE(br)
		return res, nil

	case "ndjson":
		res.Text = SummarizeNDJSON(br)
		return res, nil

	case "binary":
		mime := ct
		if idx := strings.IndexByte(mime, ';'); idx > 0 {
			mime = strings.TrimSpace(mime[:idx])
		}
		if mime == "" {
			mime = "application/octet-stream"
		}
		res.Text = fmt.Sprintf("<binary: %s, size=%s>", mime, humanBytes(meta.BodySize))
		return res, nil

	default: // text, xml, plain
		maxChars := 2400
		if opts.MaxTokens > 0 {
			maxChars = opts.MaxTokens * 5
		}
		res.Text = readTextPreview(br, maxChars)
		return res, nil
	}
}

func detectKind(contentType string, peek []byte) string {
	trimmed := bytes.TrimSpace(peek)
	switch {
	case strings.Contains(contentType, "text/event-stream"):
		return "sse"
	case strings.Contains(contentType, "ndjson"), strings.Contains(contentType, "x-json-stream"):
		return "ndjson"
	case strings.Contains(contentType, "json"):
		return "json"
	case strings.Contains(contentType, "html"), strings.Contains(contentType, "xhtml"):
		return "html"
	case strings.HasPrefix(contentType, "image/"),
		strings.HasPrefix(contentType, "audio/"),
		strings.HasPrefix(contentType, "video/"),
		strings.Contains(contentType, "octet-stream"),
		strings.Contains(contentType, "application/pdf"),
		strings.Contains(contentType, "application/zip"),
		strings.Contains(contentType, "application/gzip"),
		strings.Contains(contentType, "application/wasm"):
		return "binary"
	}
	if isLikelyBinary(peek) {
		return "binary"
	}
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		return "json"
	}
	lower := bytes.ToLower(trimmed)
	if bytes.HasPrefix(lower, []byte("<!doctype html")) || bytes.HasPrefix(lower, []byte("<html")) {
		return "html"
	}
	if bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:")) {
		return "sse"
	}
	return "text"
}

func isLikelyBinary(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	nonText := 0
	for _, c := range b {
		if c == 0 {
			return true
		}
		if c < 0x09 || (c > 0x0d && c < 0x20) {
			nonText++
		}
	}
	return float64(nonText)/float64(len(b)) > 0.15
}

func readTextPreview(r io.Reader, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 2000
	}
	buf, _ := io.ReadAll(io.LimitReader(r, int64(maxChars)+1))
	s := strings.TrimSpace(string(buf))
	if len(buf) > maxChars {
		s = safeUTF8Slice(s, maxChars) + "..."
	}
	return s
}

// GrepStream searches a cached body line-by-line in O(1) memory, returning up to maxMatches hits.
func GrepStream(r io.Reader, pattern string, maxMatches int) ([]string, int) {
	if maxMatches <= 0 {
		maxMatches = 20
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 16*1024), 1024*1024)
	lowerPat := strings.ToLower(pattern)
	var matches []string
	total := 0
	lineNum := 0
	for sc.Scan() {
		lineNum++
		line := sc.Text()
		if strings.Contains(strings.ToLower(line), lowerPat) {
			total++
			if len(matches) < maxMatches {
				trimmed := strings.TrimSpace(line)
				if len(trimmed) > 200 {
					trimmed = safeUTF8Slice(trimmed, 196) + "..."
				}
				matches = append(matches, fmt.Sprintf("L%d: %s", lineNum, trimmed))
			}
		}
	}
	return matches, total
}

// FormatPickedCompact renders flat arrays of homogeneous objects as a token-efficient
// pipe-delimited table (saving 45-60% tokens over repeated JSON keys/quotes) while
// falling back to compact JSON for scalars, single objects, or deeply nested structures.
func FormatPickedCompact(val any) string {
	arr, ok := val.([]any)
	if ok && len(arr) >= 2 {
		if tbl, ok := tryFormatTable(arr); ok {
			return tbl
		}
	}
	b, err := json.Marshal(val)
	if err != nil {
		return fmt.Sprint(val)
	}
	return string(b)
}

func tryFormatTable(arr []any) (string, bool) {
	colSet := make(map[string]bool)
	for _, elem := range arr {
		m, ok := elem.(map[string]any)
		if !ok || len(m) == 0 || len(m) > 10 {
			return "", false
		}
		for k, v := range m {
			// Only use table mode for flat scalar cells so nothing loses structure.
			switch v.(type) {
			case map[string]any, []any:
				return "", false
			}
			colSet[k] = true
		}
	}
	if len(colSet) == 0 || len(colSet) > 10 {
		return "", false
	}
	cols := make([]string, 0, len(colSet))
	for k := range colSet {
		cols = append(cols, k)
	}
	// Sort columns deterministically (putting "id" first if present for readability).
	for i := 0; i < len(cols); i++ {
		for j := i + 1; j < len(cols); j++ {
			if (cols[j] == "id" && cols[i] != "id") || (cols[i] != "id" && cols[j] != "id" && cols[j] < cols[i]) {
				cols[i], cols[j] = cols[j], cols[i]
			}
		}
	}

	var b strings.Builder
	b.WriteString(strings.Join(cols, " | "))
	for _, elem := range arr {
		m := elem.(map[string]any)
		b.WriteByte('\n')
		for i, col := range cols {
			if i > 0 {
				b.WriteString(" | ")
			}
			v, exists := m[col]
			if !exists || v == nil {
				b.WriteString("-")
				continue
			}
			s := fmt.Sprint(v)
			s = strings.ReplaceAll(s, "\n", " ")
			s = strings.ReplaceAll(s, "|", "/")
			if len(s) > 64 {
				s = safeUTF8Slice(s, 61) + "..."
			}
			b.WriteString(s)
		}
	}
	return b.String(), true
}
