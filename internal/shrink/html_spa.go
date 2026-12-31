package shrink

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

const maxSPAHTMLBytes = 8 * 1024 * 1024

// SPAExtraction holds extracted embedded JSON payload and SPA discovery diagnostics.
type SPAExtraction struct {
	Source     string // e.g. "__NEXT_DATA__", "next-rsc", "__NUXT_DATA__", "ld+json", "window.__INITIAL_STATE__"
	JSONBytes  []byte // valid JSON ready for SummarizeJSONStream / Pick
	Framework  string // detected SPA framework hint
	Bundles    []string
	PreloadAPI []string
}

// ExtractSPA scans an HTML document for embedded SPA hydration JSON payloads:
//   - Next.js Pages Router: <script id="__NEXT_DATA__">
//   - Next.js App Router (RSC): self.__next_f.push([1, "..."])
//   - Nuxt 2/3: <script id="__NUXT_DATA__"> and window.__NUXT__={...}
//   - Remix / SvelteKit / Apollo / Redux: data-sveltekit-fetched, window.__remixContext,
//     window.__INITIAL_STATE__, window.__PRELOADED_STATE__, window.__APOLLO_STATE__
//   - Structured data: <script type="application/ld+json"> and generic <script type="application/json">
//
// mode: "auto" (default), "next", "nuxt", "ld+json", "state", "json".
func ExtractSPA(r io.Reader, mode string) (*SPAExtraction, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" || mode == "spa" {
		mode = "auto"
	}

	z := html.NewTokenizer(io.LimitReader(r, maxSPAHTMLBytes))
	z.SetMaxBuf(512 * 1024)

	var (
		inScript      bool
		scriptID      string
		scriptType    string
		scriptSvelte  bool
		scriptBuf     strings.Builder
		nextData      []byte
		nuxtData      []byte
		ldJSONItems   []json.RawMessage
		svelteItems   []json.RawMessage
		genericJSON   []json.RawMessage
		genericSource string
		stateJSON     []byte
		stateSource   string
		rscChunks     []string
		bundles       []string
		preloadAPIs   []string
		framework     string
		seenBundles   = make(map[string]bool)
		seenAPIs      = make(map[string]bool)
	)

	addBundle := func(src string) {
		if src == "" || seenBundles[src] || len(bundles) >= 12 {
			return
		}
		seenBundles[src] = true
		bundles = append(bundles, src)
	}
	addAPI := func(u string) {
		if u == "" || seenAPIs[u] || len(preloadAPIs) >= 12 {
			return
		}
		seenAPIs[u] = true
		preloadAPIs = append(preloadAPIs, u)
	}

	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			goto done
		case html.StartTagToken, html.SelfClosingTagToken:
			nameB, hasAttr := z.TagName()
			tag := strings.ToLower(string(nameB))
			switch tag {
			case "div":
				if hasAttr && framework == "" {
					for {
						kB, vB, more := z.TagAttr()
						if strings.EqualFold(string(kB), "id") {
							switch string(vB) {
							case "__next":
								framework = "next"
							case "__nuxt":
								framework = "nuxt"
							case "root":
								framework = "react-csr"
							case "app":
								framework = "vue/spa"
							}
						}
						if !more {
							break
						}
					}
				}
			case "link":
				if hasAttr {
					var rel, asVal, href string
					for {
						kB, vB, more := z.TagAttr()
						k := strings.ToLower(string(kB))
						v := strings.TrimSpace(string(vB))
						switch k {
						case "rel":
							rel = strings.ToLower(v)
						case "as":
							asVal = strings.ToLower(v)
						case "href":
							href = v
						}
						if !more {
							break
						}
					}
					if href != "" && (asVal == "fetch" || strings.Contains(href, "/api/") || strings.Contains(href, "/graphql")) && (hasRelToken(rel, "preload") || hasRelToken(rel, "prefetch")) {
						addAPI(href)
					}
				}
			case "script":
				scriptID, scriptType, scriptSvelte = "", "", false
				var src string
				if hasAttr {
					for {
						kB, vB, more := z.TagAttr()
						k := strings.ToLower(string(kB))
						v := strings.TrimSpace(string(vB))
						switch k {
						case "id":
							scriptID = v
						case "type":
							if semi := strings.IndexByte(v, ';'); semi >= 0 {
								v = strings.TrimSpace(v[:semi])
							}
							scriptType = strings.ToLower(v)
						case "src":
							src = v
						case "data-sveltekit-fetched":
							scriptSvelte = true
						}
						if !more {
							break
						}
					}
				}
				if src != "" {
					if strings.Contains(src, "/_next/") && framework == "" {
						framework = "next"
					} else if strings.Contains(src, "/_nuxt/") && framework == "" {
						framework = "nuxt"
					}
					addBundle(src)
				}
				if tt == html.StartTagToken && src == "" {
					inScript = true
					scriptBuf.Reset()
				}
			}

		case html.TextToken:
			if inScript && scriptBuf.Len() < 4*1024*1024 {
				scriptBuf.Write(z.Text())
			}

		case html.EndTagToken:
			nameB, _ := z.TagName()
			if strings.EqualFold(string(nameB), "script") && inScript {
				inScript = false
				body := strings.TrimSpace(scriptBuf.String())
				scriptBuf.Reset()
				if body == "" {
					continue
				}
				switch {
				case scriptID == "__NEXT_DATA__":
					if json.Valid([]byte(body)) {
						nextData = []byte(body)
						framework = "next-pages"
					}
				case scriptID == "__NUXT_DATA__":
					if json.Valid([]byte(body)) {
						nuxtData = []byte(body)
						framework = "nuxt"
					}
				case scriptType == "application/ld+json":
					if json.Valid([]byte(body)) {
						ldJSONItems = append(ldJSONItems, json.RawMessage(body))
					}
				case scriptSvelte && scriptType == "application/json":
					if json.Valid([]byte(body)) {
						svelteItems = append(svelteItems, json.RawMessage(body))
						framework = "sveltekit"
					}
				case scriptType == "application/json":
					if json.Valid([]byte(body)) {
						genericJSON = append(genericJSON, json.RawMessage(body))
						if genericSource == "" {
							if scriptID != "" {
								genericSource = "script#" + scriptID
							} else {
								genericSource = `script[type="application/json"]`
							}
						}
					}
				default:
					// Scan inline JS for Next.js App Router RSC pushes, window.__* hydration state, or API URLs.
					if strings.Contains(body, "__next_f.push(") {
						framework = "next-rsc"
						rscChunks = append(rscChunks, extractNextRSCPushes(body)...)
					}
					if stateJSON == nil {
						if srcName, rawObj, ok := extractWindowStateJSON(body); ok {
							stateJSON = rawObj
							stateSource = srcName
							if strings.Contains(srcName, "NUXT") {
								nuxtData = rawObj
								framework = "nuxt"
							} else if strings.Contains(srcName, "remix") {
								framework = "remix"
							}
						}
					}
				}
			}
		}
	}

done:
	res := &SPAExtraction{
		Framework:  framework,
		Bundles:    bundles,
		PreloadAPI: preloadAPIs,
	}

	pickLD := func() bool {
		if len(ldJSONItems) == 0 {
			return false
		}
		res.Source = "ld+json"
		if len(ldJSONItems) == 1 {
			res.JSONBytes = ldJSONItems[0]
		} else {
			res.JSONBytes, _ = json.Marshal(ldJSONItems)
		}
		return true
	}
	pickNext := func() bool {
		if len(nextData) > 0 {
			res.Source = "__NEXT_DATA__"
			res.JSONBytes = nextData
			return true
		}
		if len(rscChunks) > 0 {
			if payload := buildRSCJSON(rscChunks); len(payload) > 0 {
				res.Source = "next-rsc (__next_f)"
				res.JSONBytes = payload
				return true
			}
		}
		return false
	}
	pickNuxt := func() bool {
		if len(nuxtData) > 0 {
			res.Source = "__NUXT_DATA__"
			res.JSONBytes = nuxtData
			return true
		}
		return false
	}
	pickState := func() bool {
		if len(stateJSON) > 0 {
			res.Source = stateSource
			res.JSONBytes = stateJSON
			return true
		}
		if len(svelteItems) > 0 {
			res.Source = "sveltekit-fetched"
			if len(svelteItems) == 1 {
				res.JSONBytes = svelteItems[0]
			} else {
				res.JSONBytes, _ = json.Marshal(svelteItems)
			}
			return true
		}
		return false
	}
	pickGeneric := func() bool {
		if len(genericJSON) == 0 {
			return false
		}
		res.Source = genericSource
		if len(genericJSON) == 1 {
			res.JSONBytes = genericJSON[0]
		} else {
			res.JSONBytes, _ = json.Marshal(genericJSON)
		}
		return true
	}

	switch mode {
	case "next":
		pickNext()
	case "nuxt":
		pickNuxt()
	case "ld+json", "ldjson", "schema":
		pickLD()
	case "state":
		pickState()
	case "json":
		if !pickGeneric() && !pickNext() && !pickNuxt() && !pickState() {
			pickLD()
		}
	case "auto":
		if !pickNext() && !pickNuxt() && !pickState() && !pickGeneric() {
			pickLD()
		}
	default:
		return nil, fmt.Errorf("unknown --extract mode %q (use: auto, next, nuxt, ld+json, state, json)", mode)
	}
	return res, nil
}

// extractNextRSCPushes decodes string payloads from Next.js App Router `self.__next_f.push([1,"..."])` calls.
func extractNextRSCPushes(js string) []string {
	var out []string
	const marker = "__next_f.push("
	pos := 0
	for len(out) < 200 {
		idx := strings.Index(js[pos:], marker)
		if idx < 0 {
			break
		}
		start := pos + idx + len(marker)
		// Parse the JSON array argument `[1, "..."]` using json.NewDecoder (handles all JS/JSON string escapes!).
		dec := json.NewDecoder(strings.NewReader(js[start:]))
		var arr []any
		if err := dec.Decode(&arr); err == nil && len(arr) >= 2 {
			if s, ok := arr[1].(string); ok && s != "" {
				out = append(out, s)
			}
		}
		if off := int(dec.InputOffset()); off > 0 {
			pos = start + off
		} else {
			pos = start
		}
	}
	return out
}

// buildRSCJSON extracts valid JSON objects/arrays embedded inside Next.js RSC flight lines (`id:json`).
func buildRSCJSON(chunks []string) []byte {
	joined := strings.Join(chunks, "")
	var records []any
	for _, line := range strings.Split(joined, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		_, rest, ok := strings.Cut(line, ":")
		if !ok || rest == "" {
			continue
		}
		rest = strings.TrimSpace(rest)
		if len(rest) < 2 || (rest[0] != '{' && rest[0] != '[') {
			continue
		}
		var v any
		if json.Unmarshal([]byte(rest), &v) == nil {
			records = append(records, v)
			if len(records) >= 64 {
				break
			}
		}
	}
	if len(records) == 0 {
		return nil
	}
	b, err := json.Marshal(map[string]any{
		"rsc_chunks": len(chunks),
		"records":    records,
	})
	if err != nil {
		return nil
	}
	return b
}

// extractWindowStateJSON extracts JSON assigned to common SPA hydration globals
// (window.__INITIAL_STATE__, window.__PRELOADED_STATE__, window.__APOLLO_STATE__,
// window.__remixContext, window.__NUXT__).
func extractWindowStateJSON(js string) (string, []byte, bool) {
	globals := []string{
		"window.__INITIAL_STATE__",
		"window.__PRELOADED_STATE__",
		"window.__APOLLO_STATE__",
		"window.__remixContext",
		"window.__NUXT__",
		"window.__staticRouterHydrationData",
	}
	for _, g := range globals {
		idx := strings.Index(js, g)
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(js[idx+len(g):])
		if !strings.HasPrefix(rest, "=") {
			continue
		}
		rest = strings.TrimSpace(rest[1:])
		// Handle `JSON.parse("...")` wrapper (common in Remix / React Router v7).
		if strings.HasPrefix(rest, "JSON.parse(") {
			dec := json.NewDecoder(strings.NewReader(rest[len("JSON.parse("):]))
			var inner string
			if err := dec.Decode(&inner); err == nil && json.Valid([]byte(inner)) {
				return g, []byte(inner), true
			}
			continue
		}
		if len(rest) > 0 && (rest[0] == '{' || rest[0] == '[') {
			dec := json.NewDecoder(strings.NewReader(rest))
			var raw json.RawMessage
			if err := dec.Decode(&raw); err == nil && len(raw) > 2 {
				return g, bytes.TrimSpace(raw), true
			}
		}
	}
	return "", nil, false
}

// FormatSPADiagnostics renders a compact hint when no embedded hydration JSON was found
// (e.g. pure client-side React/Vite SPA) so the agent knows which bundle or API to inspect.
func FormatSPADiagnostics(ex *SPAExtraction, mode string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "extract(%s): no embedded JSON payload found", mode)
	if ex.Framework != "" {
		fmt.Fprintf(&b, "\nframework: %s (client-rendered; no inline hydration JSON)", ex.Framework)
	}
	if len(ex.PreloadAPI) > 0 {
		fmt.Fprintf(&b, "\napi_hints: %s", strings.Join(ex.PreloadAPI, ", "))
	}
	if len(ex.Bundles) > 0 {
		shown := ex.Bundles
		if len(shown) > 6 {
			shown = shown[:6]
		}
		fmt.Fprintf(&b, "\nscripts: %s", strings.Join(shown, ", "))
	}
	return b.String()
}

// ExtractHTMLLinks extracts deduplicated links from an HTML document as a compact `text | href` table,
// resolving relative links against baseURL. filter: "" (all), "internal", or "external".
func ExtractHTMLLinks(r io.Reader, baseURL, filter string, maxItems int) string {
	out, _ := extractHTMLLinksCount(r, baseURL, filter, maxItems)
	return out
}

func extractHTMLLinksCount(r io.Reader, baseURL, filter string, maxItems int) (string, int) {
	if maxItems <= 0 {
		maxItems = 80
	}
	filter = strings.ToLower(strings.TrimSpace(filter))
	base, _ := url.Parse(baseURL)

	doc, err := html.Parse(io.LimitReader(r, maxSPAHTMLBytes))
	if err != nil {
		return "links: parse error: " + err.Error(), 0
	}

	type linkRow struct {
		text string
		href string
	}
	var (
		rows  []linkRow
		total int
		seen  = make(map[string]bool)
	)
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && strings.EqualFold(n.Data, "a") {
			if rawHref, ok := htmlAttr(n, "href"); ok {
				href := strings.TrimSpace(rawHref)
				if href != "" && !strings.HasPrefix(href, "#") && !strings.HasPrefix(strings.ToLower(href), "javascript:") {
					resolved := href
					if base != nil {
						if ref, pErr := url.Parse(href); pErr == nil {
							resolved = base.ResolveReference(ref).String()
						}
					}
					keep := true
					if base != nil && base.Host != "" && (filter == "internal" || filter == "external") {
						if ru, pErr := url.Parse(resolved); pErr == nil {
							sameHost := strings.EqualFold(ru.Hostname(), base.Hostname())
							if filter == "internal" && !sameHost {
								keep = false
							} else if filter == "external" && sameHost {
								keep = false
							}
						}
					}
					if keep && !seen[resolved] {
						seen[resolved] = true
						total++
						if len(rows) < maxItems {
							txt := htmlTextContent(n)
							if len(txt) > 56 {
								txt = SafeUTF8Slice(txt, 53) + "..."
							}
							if txt == "" {
								if al, ok := htmlAttr(n, "aria-label"); ok {
									txt = collapseSpaces(al)
								}
							}
							if txt == "" {
								txt = "-"
							}
							if len(resolved) > 120 {
								resolved = SafeUTF8Slice(resolved, 117) + "..."
							}
							rows = append(rows, linkRow{text: txt, href: resolved})
						}
					}
				}
			}
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch)
		}
	}
	walk(doc)

	if total == 0 {
		return "links: (0 matches)", 0
	}
	var b strings.Builder
	fmt.Fprintf(&b, "links (%d): text | href", total)
	for _, row := range rows {
		b.WriteByte('\n')
		b.WriteString(row.text)
		b.WriteString(" | ")
		b.WriteString(row.href)
	}
	if total > len(rows) {
		fmt.Fprintf(&b, "\n...(+%d more links)", total-len(rows))
	}
	return b.String(), total
}

// ExtractHTMLForms extracts compact form actions, methods, and input/select/textarea fields
// (including hidden/CSRF token names) for scraping and auth debugging.
func ExtractHTMLForms(r io.Reader, baseURL string) string {
	out, _ := extractHTMLFormsCount(r, baseURL)
	return out
}

func extractHTMLFormsCount(r io.Reader, baseURL string) (string, int) {
	base, _ := url.Parse(baseURL)
	doc, err := html.Parse(io.LimitReader(r, maxSPAHTMLBytes))
	if err != nil {
		return "forms: parse error: " + err.Error(), 0
	}

	var forms []string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && strings.EqualFold(n.Data, "form") {
			method := "GET"
			if m, ok := htmlAttr(n, "method"); ok && strings.TrimSpace(m) != "" {
				method = strings.ToUpper(strings.TrimSpace(m))
			}
			action := ""
			if a, ok := htmlAttr(n, "action"); ok {
				action = strings.TrimSpace(a)
				if action != "" && base != nil {
					if ref, pErr := url.Parse(action); pErr == nil {
						action = base.ResolveReference(ref).String()
					}
				}
			}
			if action == "" {
				action = "(self)"
			}
			var fields []string
			var scanFields func(*html.Node)
			scanFields = func(cur *html.Node) {
				if cur.Type == html.ElementNode {
					tag := strings.ToLower(cur.Data)
					if tag == "input" || tag == "select" || tag == "textarea" {
						name, _ := htmlAttr(cur, "name")
						typ, _ := htmlAttr(cur, "type")
						if typ == "" {
							typ = tag
						}
						val, _ := htmlAttr(cur, "value")
						if name == "" {
							name, _ = htmlAttr(cur, "id")
						}
						if name != "" {
							desc := fmt.Sprintf("%s(%s", name, strings.ToLower(typ))
							if strings.EqualFold(typ, "hidden") && val != "" {
								if len(val) > 24 {
									val = SafeUTF8Slice(val, 21) + "..."
								}
								desc += fmt.Sprintf("=%q", val)
							}
							desc += ")"
							if len(fields) < 20 {
								fields = append(fields, desc)
							}
						}
					}
				}
				for ch := cur.FirstChild; ch != nil; ch = ch.NextSibling {
					scanFields(ch)
				}
			}
			scanFields(n)
			line := fmt.Sprintf("  %s %s", method, action)
			if len(fields) > 0 {
				line += " | " + strings.Join(fields, ", ")
			}
			forms = append(forms, line)
			return
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch)
		}
	}
	walk(doc)

	if len(forms) == 0 {
		return "forms: (none)", 0
	}
	return fmt.Sprintf("forms (%d):\n%s", len(forms), strings.Join(forms, "\n")), len(forms)
}
