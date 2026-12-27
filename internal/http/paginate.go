package httpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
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
	LastSummary *shrink.Analysis
}

var linkNextRe = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="?next"?`)

// DoPaginated follows pagination links (RFC 5988 Link rel="next" or JSON next/next_cursor)
// up to maxPages, merging array items or returning the last page's summary in a single CLI turn.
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

	out := &PaginateResult{}
	curURL := req.URL
	seen := make(map[string]bool)

	for page := 1; page <= maxPages; page++ {
		if seen[curURL] {
			break
		}
		seen[curURL] = true

		pageReq := req
		pageReq.URL = curURL
		if page > 1 {
			pageReq.Query = nil // next URL already includes query params
		}

		var bodyBuf bytes.Buffer
		var analysis *shrink.Analysis
		res, err := c.Do(ctx, pageReq, st, redactor, func(meta store.EntryMeta, body io.Reader) error {
			tee := io.TeeReader(body, &capLimitWriter{w: &bodyBuf, max: 4 * 1024 * 1024})
			a, aErr := shrink.Analyze(meta, tee, shrink.Options{MaxTokens: 300})
			analysis = a
			return aErr
		})
		if err != nil {
			if page == 1 {
				return nil, err
			}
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

		// Extract items and next page URL/cursor from JSON or Link header.
		nextURL := extractLinkNext(res.Meta.Headers.Get("Link"), curURL)
		items, jsonNext := extractJSONPage(bodyBuf.Bytes(), curURL)
		if len(items) > 0 {
			out.ItemCount += len(items)
			// Keep up to 500 items in memory for --pick or summary; beyond that only count.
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
		curURL = nextURL
	}
	return out, nil
}

func extractLinkNext(linkHeader, baseURL string) string {
	if linkHeader == "" {
		return ""
	}
	m := linkNextRe.FindStringSubmatch(linkHeader)
	if len(m) < 2 {
		return ""
	}
	return resolveRelative(baseURL, m[1])
}

func extractJSONPage(raw []byte, curURL string) (items []any, nextURL string) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, ""
	}
	switch v := root.(type) {
	case []any:
		return v, ""
	case map[string]any:
		// Find primary array field.
		for _, k := range []string{"items", "data", "results", "records", "entries", "nodes", "users", "list"} {
			if arr, ok := v[k].([]any); ok {
				items = arr
				break
			}
		}
		// Direct next URL fields.
		for _, k := range []string{"next", "next_url", "nextPage", "next_page_url"} {
			if s, ok := v[k].(string); ok && s != "" {
				return items, resolveRelative(curURL, s)
			}
		}
		// Cursor fields: append/replace ?cursor= on current URL.
		for _, k := range []string{"next_cursor", "nextCursor", "cursor", "end_cursor"} {
			if s, ok := v[k].(string); ok && s != "" {
				return items, setQueryParam(curURL, "cursor", s)
			}
		}
		// Nested pagination object.
		for _, pk := range []string{"pagination", "paging", "meta", "page_info", "pageInfo"} {
			if pm, ok := v[pk].(map[string]any); ok {
				for _, k := range []string{"next", "next_url"} {
					if s, ok := pm[k].(string); ok && s != "" {
						return items, resolveRelative(curURL, s)
					}
				}
				for _, k := range []string{"next_cursor", "nextCursor", "endCursor"} {
					if s, ok := pm[k].(string); ok && s != "" {
						return items, setQueryParam(curURL, "cursor", s)
					}
				}
			}
		}
	}
	return items, ""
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
	w   *bytes.Buffer
	max int
}

func (c *capLimitWriter) Write(p []byte) (int, error) {
	rem := c.max - c.w.Len()
	if rem > 0 {
		if len(p) > rem {
			c.w.Write(p[:rem])
		} else {
			c.w.Write(p)
		}
	}
	return len(p), nil
}

// FormatPaginated renders a compact agent summary of a multi-page fetch.
func FormatPaginated(r *PaginateResult, pickExpr string, maxTokens int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "paginated: %d pages · %d items · %dms · refs:[%s]",
		r.Pages, r.ItemCount, r.TotalMs, strings.Join(r.Refs, ","))

	if pickExpr != "" && len(r.MergedItems) > 0 {
		val, err := shrink.EvalPath(map[string]any{"items": r.MergedItems}, pickExpr)
		if err != nil {
			val, err = shrink.EvalPath(r.MergedItems, pickExpr)
		}
		if err == nil {
			jb, _ := json.Marshal(val)
			b.WriteString("\npick: " + string(jb))
		} else {
			b.WriteString("\npick_error: " + err.Error())
		}
	} else if len(r.MergedItems) > 0 {
		jb, _ := json.Marshal(map[string]any{"items": r.MergedItems})
		if sum, err := shrink.SummarizeJSONStream(bytes.NewReader(jb)); err == nil {
			b.WriteString("\nschema: " + sum.Schema)
			b.WriteString("\nsample: " + sum.Sample)
		}
	} else if r.LastSummary != nil {
		if r.LastSummary.Schema != "" {
			b.WriteString("\nschema: " + r.LastSummary.Schema)
		}
		if r.LastSummary.Sample != "" {
			b.WriteString("\nsample: " + r.LastSummary.Sample)
		}
	}

	out := b.String()
	if maxTokens > 0 {
		out, _ = shrink.TruncateToTokens(out, maxTokens, "\n...[truncated]")
	}
	return out
}
