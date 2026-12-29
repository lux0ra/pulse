package httpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/store"
)

// PaginateResult aggregates multiple API pages into a single compact summary.
type PaginateResult struct {
	Pages       int             `json:"pages"`
	TotalBytes  int64           `json:"total_bytes"`
	TotalMs     int64           `json:"total_ms"`
	LastMeta    store.EntryMeta `json:"last_meta"`
	Refs        []string        `json:"refs"`
	ItemCount   int             `json:"item_count"`
	MergedItems []any           `json:"merged_items,omitempty"`
	StopReason  string          `json:"stop_reason,omitempty"`
	LastSummary *shrink.Analysis
}

// DoPaginated follows pagination links (RFC 5988 Link rel="next" or JSON next/next_cursor)
// up to maxPages, merging array items or returning the last page's summary in a single CLI turn.
// Enforces same-origin security so server-supplied pagination links cannot exfiltrate credentials.
func (c *Client) DoPaginated(
	ctx context.Context,
	req Request,
	maxPages int,
	st *store.Store,
	redactor *security.Redactor,
) (*PaginateResult, error) {
	if maxPages <= 0 {
		maxPages = 5
	}
	if maxPages > 50 {
		maxPages = 50
	}

	// Normalize initial URL (scheme + req.Query) once so page 2+ preserves -q params and resolves relative URLs cleanly.
	curURL := strings.TrimSpace(req.URL)
	if curURL != "" && !strings.Contains(curURL, "://") {
		if req.UnixSocket != "" {
			curURL = "http://localhost/" + strings.TrimLeft(curURL, "/")
		} else {
			curURL = "https://" + curURL
		}
	}
	origParsed, err := url.Parse(curURL)
	if err != nil {
		return nil, &RequestError{Code: ErrInvalidURL, Err: err}
	}
	if len(req.Query) > 0 {
		q := origParsed.Query()
		for k, vals := range req.Query {
			for _, v := range vals {
				q.Add(k, v)
			}
		}
		origParsed.RawQuery = q.Encode()
		curURL = origParsed.String()
	}

	// Buffer POST/PUT body once so page 2+ can replay it if needed.
	if req.Body != nil && len(req.BodyBytes) == 0 {
		if buf, rErr := io.ReadAll(io.LimitReader(req.Body, maxRetryBodyBytes)); rErr == nil {
			req.BodyBytes = buf
			req.Body = nil
		}
	}

	out := &PaginateResult{}
	seen := make(map[string]bool)
	originRef := origParsed

	for page := 1; page <= maxPages; page++ {
		if seen[curURL] {
			break
		}
		seen[curURL] = true

		pageReq := req
		pageReq.URL = curURL
		pageReq.Query = nil // already merged into curURL

		var rawLinkHeaders []string
		prevOnRaw := pageReq.OnRawHeaders
		pageReq.OnRawHeaders = func(h http.Header) {
			rawLinkHeaders = append([]string(nil), h.Values("Link")...)
			if prevOnRaw != nil {
				prevOnRaw(h)
			}
		}

		var bodyBuf bytes.Buffer
		capW := &capLimitWriter{w: &bodyBuf, max: 4 * 1024 * 1024}
		var analysis *shrink.Analysis
		res, err := c.Do(ctx, pageReq, st, redactor, func(meta store.EntryMeta, body io.Reader) error {
			tee := io.TeeReader(body, capW)
			a, aErr := shrink.Analyze(meta, tee, shrink.Options{MaxTokens: 300})
			analysis = a
			return aErr
		})
		if err != nil {
			if page == 1 {
				return nil, err
			}
			out.StopReason = fmt.Sprintf("page %d error: %s", page, redactor.RedactString(err.Error()))
			break
		}

		out.Pages++
		out.TotalBytes += res.Meta.BodySize
		out.TotalMs += res.Meta.Timings.TotalMs
		out.LastMeta = res.Meta
		out.LastSummary = analysis
		if res.Meta.ID != "" {
			out.Refs = append(out.Refs, res.Meta.ID)
		}

		baseForNext := curURL
		if res.FinalURL != "" {
			baseForNext = res.FinalURL
			if page == 1 {
				if fp, pErr := url.Parse(res.FinalURL); pErr == nil {
					originRef = fp
				}
			}
		}

		// Extract items and next page URL/cursor from JSON or unredacted raw Link headers
		// so signed/tokenized pagination links (?page_token=..., ?sig=...) aren't mangled into REDACTED.
		linkVals := rawLinkHeaders
		if len(linkVals) == 0 {
			linkVals = res.Meta.Headers.Values("Link")
		}
		nextURL := extractLinkNext(linkVals, baseForNext)
		fromLink := nextURL != ""
		if capW.truncated {
			out.StopReason = fmt.Sprintf("stopped: page %d exceeded 4MB pagination parse buffer", page)
			break
		}
		items, jsonNext := extractJSONPage(bodyBuf.Bytes(), baseForNext, req.CursorParam)
		if len(items) > 0 {
			out.ItemCount += len(items)
			if len(out.MergedItems) < 500 {
				rem := 500 - len(out.MergedItems)
				if len(items) > rem {
					out.MergedItems = append(out.MergedItems, items[:rem]...)
				} else {
					out.MergedItems = append(out.MergedItems, items...)
				}
			}
		}
		if nextURL == "" {
			nextURL = jsonNext
		}
		if nextURL == "" {
			break
		}

		// Security: never carry credentials to a different origin or HTTPS->HTTP downgrade!
		nextParsed, pErr := url.Parse(nextURL)
		if pErr != nil || !sameOrigin(originRef, nextParsed) {
			out.StopReason = "stopped: cross-origin pagination link blocked"
			break
		}
		// RFC 5988 Link rel="next" following a POST should fetch subsequent pages with GET and no body.
		if fromLink && strings.EqualFold(req.Method, http.MethodPost) {
			req.Method = http.MethodGet
			req.Body = nil
			req.BodyBytes = nil
		}
		curURL = nextURL
	}
	return out, nil
}

// extractLinkNext parses RFC 5988 Link header values looking for exact rel="next" (case-insensitive).
func extractLinkNext(linkHeaders []string, baseURL string) string {
	for _, hdr := range linkHeaders {
		for _, part := range splitLinkHeader(hdr) {
			part = strings.TrimSpace(part)
			if !strings.HasPrefix(part, "<") {
				continue
			}
			closeIdx := strings.IndexByte(part, '>')
			if closeIdx < 2 {
				continue
			}
			href := strings.TrimSpace(part[1:closeIdx])
			params := part[closeIdx+1:]
			for _, p := range strings.Split(params, ";") {
				k, v, ok := strings.Cut(p, "=")
				if !ok {
					continue
				}
				if !strings.EqualFold(strings.TrimSpace(k), "rel") {
					continue
				}
				v = strings.Trim(strings.TrimSpace(v), `"`)
				for _, relTok := range strings.Fields(strings.ToLower(v)) {
					if relTok == "next" {
						return resolveRelative(baseURL, href)
					}
				}
			}
		}
	}
	return ""
}

func splitLinkHeader(hdr string) []string {
	var parts []string
	inAngle := false
	inQuote := false
	start := 0
	for i := 0; i < len(hdr); i++ {
		switch hdr[i] {
		case '<':
			if !inQuote {
				inAngle = true
			}
		case '>':
			if !inQuote {
				inAngle = false
			}
		case '"':
			if !inAngle {
				inQuote = !inQuote
			}
		case ',':
			if !inAngle && !inQuote {
				parts = append(parts, hdr[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, hdr[start:])
	return parts
}

func extractJSONPage(raw []byte, curURL, cursorParam string) (items []any, nextURL string) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, ""
	}
	pickParam := func(field string) string {
		if cursorParam != "" {
			return cursorParam
		}
		switch field {
		case "endCursor", "end_cursor":
			return "after"
		case "nextPageToken":
			return "pageToken"
		case "next_page_token":
			return "page_token"
		case "starting_after":
			return "starting_after"
		default:
			return "cursor"
		}
	}
	switch v := root.(type) {
	case []any:
		return v, ""
	case map[string]any:
		for _, k := range []string{"items", "data", "results", "records", "entries", "nodes", "users", "list"} {
			if arr, ok := v[k].([]any); ok {
				items = arr
				break
			}
		}
		if hasExplicitNoMore(v) {
			return items, ""
		}
		for _, k := range []string{"next", "next_url", "nextPage", "next_page_url"} {
			if s, ok := v[k].(string); ok && s != "" {
				return items, resolveRelative(curURL, s)
			}
		}
		for _, k := range []string{"next_cursor", "nextCursor", "cursor", "end_cursor", "endCursor", "nextPageToken", "next_page_token", "starting_after"} {
			if s, ok := v[k].(string); ok && s != "" {
				return items, setQueryParam(curURL, pickParam(k), s)
			}
		}
		for _, pk := range []string{"pagination", "paging", "meta", "page_info", "pageInfo"} {
			if pm, ok := v[pk].(map[string]any); ok {
				if hasExplicitNoMore(pm) {
					return items, ""
				}
				for _, k := range []string{"next", "next_url"} {
					if s, ok := pm[k].(string); ok && s != "" {
						return items, resolveRelative(curURL, s)
					}
				}
				for _, k := range []string{"next_cursor", "nextCursor", "endCursor", "end_cursor", "nextPageToken", "next_page_token"} {
					if s, ok := pm[k].(string); ok && s != "" {
						return items, setQueryParam(curURL, pickParam(k), s)
					}
				}
			}
		}
	}
	return items, ""
}

func hasExplicitNoMore(m map[string]any) bool {
	for _, k := range []string{"has_more", "hasMore", "has_next_page", "hasNextPage"} {
		if b, ok := m[k].(bool); ok && !b {
			return true
		}
	}
	return false
}

func resolveRelative(base, ref string) string {
	bu, err := url.Parse(base)
	if err != nil {
		return ref
	}
	ru, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return bu.ResolveReference(ru).String()
}

func setQueryParam(rawURL, key, val string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	q := u.Query()
	q.Set(key, val)
	u.RawQuery = q.Encode()
	return u.String()
}

type capLimitWriter struct {
	w         *bytes.Buffer
	max       int
	truncated bool
}

func (c *capLimitWriter) Write(p []byte) (int, error) {
	rem := c.max - c.w.Len()
	if rem > 0 {
		if len(p) > rem {
			c.w.Write(p[:rem])
			c.truncated = true
		} else {
			c.w.Write(p)
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	return len(p), nil
}

// FormatPaginated renders a compact, ANSI-sanitized, prompt-injection-isolated summary of a multi-page fetch.
func FormatPaginated(r *PaginateResult, pickExpr string, maxTokens int) string {
	header := fmt.Sprintf("paginated: %d pages · %d items · %dms · refs:[%s]",
		r.Pages, r.ItemCount, r.TotalMs, strings.Join(r.Refs, ","))
	if r.StopReason != "" {
		header += "\nnote: " + security.StripANSI(r.StopReason)
	}

	var body strings.Builder
	if pickExpr != "" && len(r.MergedItems) > 0 {
		val, err := shrink.EvalPath(map[string]any{"items": r.MergedItems}, pickExpr)
		if err != nil {
			val, err = shrink.EvalPath(r.MergedItems, pickExpr)
		}
		if err == nil {
			body.WriteString("pick: " + shrink.FormatPickedCompact(val))
		} else {
			body.WriteString("pick_error: " + err.Error())
		}
	} else if len(r.MergedItems) > 0 {
		jb, _ := json.Marshal(map[string]any{"items": r.MergedItems})
		if sum, err := shrink.SummarizeJSONStream(bytes.NewReader(jb)); err == nil {
			body.WriteString("schema: " + sum.Schema)
			body.WriteString("\nsample: " + sum.Sample)
		}
	} else if r.LastSummary != nil {
		if r.LastSummary.Schema != "" {
			body.WriteString("schema: " + r.LastSummary.Schema)
		}
		if r.LastSummary.Sample != "" {
			if body.Len() > 0 {
				body.WriteByte('\n')
			}
			body.WriteString("sample: " + r.LastSummary.Sample)
		}
	}

	bodyStr := body.String()
	if bodyStr == "" {
		return header
	}
	if maxTokens > 0 {
		budget := maxTokens - shrink.EstimateTokens(header) - 16
		if budget < 24 {
			budget = 24
		}
		bodyStr, _ = shrink.TruncateToTokens(bodyStr, budget, "\n...[truncated]")
	}
	return header + "\n" + security.WrapUntrusted(bodyStr, security.NewNonce())
}
