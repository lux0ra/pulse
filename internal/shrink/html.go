package shrink

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"golang.org/x/net/html"
)

var skipHTMLTags = map[string]bool{
	"script":   true,
	"style":    true,
	"svg":      true,
	"noscript": true,
	"template": true,
	"nav":      true,
	"footer":   true,
	"iframe":   true,
	"canvas":   true,
	"audio":    true,
	"video":    true,
}

// HTMLToMarkdown streams an HTML document via x/net/html tokenizer (no DOM tree in RAM)
// and emits compact signal-only Markdown. For 4xx/5xx error pages, it focuses tightly
// on title, headings, and error messages.
func HTMLToMarkdown(r io.Reader, statusCode int, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 4096
	}
	if statusCode >= 400 && maxChars > 1200 {
		maxChars = 1200
	}

	z := html.NewTokenizer(r)
	z.SetMaxBuf(256 * 1024)
	var (
		b          strings.Builder
		titleBuf   strings.Builder
		inTitle    bool
		inPre      bool
		inLink     bool
		linkHref   string
		linkText   strings.Builder
		skipStack  []string
		lastWasNL  = true
		blankLines = 0
		tokensSeen = 0
	)
	const maxTokensScan = 200000

	writeNL := func(double bool) {
		if b.Len() == 0 {
			return
		}
		if double {
			if blankLines < 2 {
				if !lastWasNL {
					b.WriteByte('\n')
				}
				b.WriteByte('\n')
				lastWasNL = true
				blankLines = 2
			}
			return
		}
		if !lastWasNL {
			b.WriteByte('\n')
			lastWasNL = true
			blankLines = 1
		}
	}

	writeText := func(s string) {
		if s == "" {
			return
		}
		b.WriteString(s)
		lastWasNL = strings.HasSuffix(s, "\n")
		if !lastWasNL {
			blankLines = 0
		}
	}

	flushLink := func() {
		if !inLink {
			return
		}
		txt := collapseSpaces(linkText.String())
		if txt != "" {
			if len(linkHref) <= 80 {
				writeText("[" + txt + "](" + linkHref + ")")
			} else {
				writeText(txt)
			}
		}
		inLink = false
		linkHref = ""
		linkText.Reset()
	}

	for b.Len() < maxChars && tokensSeen < maxTokensScan {
		tokensSeen++
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			goto done
		case html.StartTagToken, html.SelfClosingTagToken:
			nameBytes, hasAttr := z.TagName()
			tag := strings.ToLower(string(nameBytes))
			// Implicitly close unclosed <title> if body/head-ending tag appears.
			if inTitle && (tag == "body" || tag == "h1" || tag == "div" || tag == "main" || tag == "p") {
				inTitle = false
			}
			if skipHTMLTags[tag] {
				if tt == html.StartTagToken {
					skipStack = append(skipStack, tag)
				}
				continue
			}
			if len(skipStack) > 0 {
				continue
			}
			switch tag {
			case "title":
				inTitle = true
			case "h1":
				writeNL(true)
				writeText("# ")
			case "h2":
				writeNL(true)
				writeText("## ")
			case "h3", "h4", "h5", "h6":
				writeNL(true)
				writeText("### ")
			case "p", "div", "section", "article", "main", "tr":
				writeNL(false)
			case "td", "th":
				if !lastWasNL && b.Len() > 0 {
					writeText(" | ")
				}
			case "br":
				writeNL(false)
			case "li":
				writeNL(false)
				writeText("- ")
			case "pre":
				writeNL(true)
				writeText("```\n")
				inPre = true
			case "code":
				if !inPre {
					writeText("`")
				}
			case "a":
				if inLink {
					flushLink()
				}
				if statusCode < 400 && hasAttr {
					for {
						k, v, more := z.TagAttr()
						if string(k) == "href" {
							href := strings.TrimSpace(string(v))
							if href != "" && !strings.HasPrefix(href, "#") && !strings.HasPrefix(href, "javascript:") {
								inLink = true
								linkHref = href
								linkText.Reset()
							}
						}
						if !more {
							break
						}
					}
				}
			}

		case html.EndTagToken:
			nameBytes, _ := z.TagName()
			tag := strings.ToLower(string(nameBytes))
			if skipHTMLTags[tag] {
				for i := len(skipStack) - 1; i >= 0; i-- {
					if skipStack[i] == tag {
						skipStack = skipStack[:i]
						break
					}
				}
				continue
			}
			if len(skipStack) > 0 {
				continue
			}
			switch tag {
			case "title":
				inTitle = false
			case "h1", "h2", "h3", "h4", "h5", "h6", "p", "li", "tr":
				writeNL(false)
			case "pre":
				writeNL(false)
				writeText("```\n")
				inPre = false
			case "code":
				if !inPre {
					writeText("`")
				}
			case "a":
				flushLink()
			}

		case html.TextToken:
			if len(skipStack) > 0 {
				continue
			}
			raw := string(z.Text())
			if inTitle {
				if titleBuf.Len() < 256 {
					if titleBuf.Len() > 0 {
						titleBuf.WriteByte(' ')
					}
					titleBuf.WriteString(SafeUTF8Slice(raw, 256-titleBuf.Len()))
				}
				continue
			}
			if inPre {
				writeText(raw)
				continue
			}
			txt := collapseSpaces(raw)
			if txt == "" {
				continue
			}
			if inLink {
				if linkText.Len() < 512 {
					if linkText.Len() > 0 {
						linkText.WriteByte(' ')
					}
					linkText.WriteString(SafeUTF8Slice(txt, 512-linkText.Len()))
				}
				continue
			}
			if !lastWasNL && b.Len() > 0 {
				lastCh := b.String()[b.Len()-1]
				if lastCh != ' ' && lastCh != '#' && lastCh != '-' && lastCh != '`' && lastCh != '(' {
					b.WriteByte(' ')
				}
			}
			writeText(txt)
		}
	}

done:
	flushLink()
	title := collapseSpaces(titleBuf.String())
	body := strings.TrimSpace(b.String())
	if title != "" && !strings.Contains(body, title) {
		if body == "" {
			return "title: " + title
		}
		return "title: " + title + "\n" + body
	}
	return body
}

func collapseSpaces(s string) string {
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}

type domNode struct {
	tag      string
	id       string
	classes  []string
	attrs    []string
	text     string
	children []*domNode
	count    int
}

func (n *domNode) signature() string {
	var b strings.Builder
	b.WriteString(n.tag)
	if n.id != "" {
		b.WriteByte('#')
		b.WriteString(n.id)
	}
	for _, c := range n.classes {
		b.WriteByte('.')
		b.WriteString(c)
	}
	return b.String()
}

func (n *domNode) foldKey() string {
	// Form controls (input/select/textarea/button) with distinct name/type/id should not be collapsed together.
	switch n.tag {
	case "input", "select", "textarea", "button":
		return n.signature() + "|" + strings.Join(n.attrs, ",")
	case "td", "th":
		// Never fold sibling table cells inside a single row (each cell is a distinct column!).
		return ""
	}
	var b strings.Builder
	b.WriteString(n.tag)
	for _, c := range n.classes {
		b.WriteByte('.')
		b.WriteString(c)
	}
	// Include first-level child tags for table rows / containers so <tr><th> doesn't fold with <tr><td>.
	if len(n.children) > 0 {
		b.WriteByte('>')
		limit := len(n.children)
		if limit > 3 {
			limit = 3
		}
		for i := 0; i < limit; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(n.children[i].tag)
		}
	}
	return b.String()
}

var domDropSubtree = map[string]bool{
	"script":   true,
	"style":    true,
	"svg":      true,
	"noscript": true,
	"template": true,
	"iframe":   true,
}

var domVoidTags = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true,
	"hr": true, "img": true, "input": true, "link": true, "meta": true,
	"param": true, "source": true, "track": true, "wbr": true,
}

var domKeepAttrs = map[string]bool{
	"href": true, "src": true, "name": true, "type": true, "value": true,
	"action": true, "method": true, "role": true, "placeholder": true,
	"aria-label": true, "itemprop": true, "alt": true, "for": true,
}

// isTailwindUtility heuristically identifies common Tailwind/utility CSS classes so semantic
// classes like `.product-card` are preferred over `flex`, `items-center`, `px-4`, `md:grid`.
func isTailwindUtility(c string) bool {
	if strings.Contains(c, ":") || strings.Contains(c, "[") {
		return true
	}
	switch c {
	case "flex", "inline-flex", "grid", "block", "inline", "inline-block", "hidden",
		"relative", "absolute", "fixed", "sticky", "static", "container", "mx-auto",
		"w-full", "h-full", "min-h-screen", "truncate", "sr-only", "antialiased",
		"cursor-pointer", "select-none", "transition", "duration-150", "duration-200":
		return true
	}
	for _, pre := range []string{
		"flex-", "grid-", "cols-", "col-", "row-", "items-", "justify-", "content-", "self-", "place-",
		"gap-", "space-", "p-", "px-", "py-", "pt-", "pb-", "pl-", "pr-",
		"m-", "mx-", "my-", "mt-", "mb-", "ml-", "mr-", "-m",
		"w-", "h-", "min-w-", "max-w-", "min-h-", "max-h-", "size-",
		"text-", "font-", "leading-", "tracking-", "bg-", "from-", "via-", "to-",
		"border", "rounded", "shadow", "ring", "opacity-", "z-", "overflow-", "inset-", "top-", "bottom-", "left-", "right-",
	} {
		if strings.HasPrefix(c, pre) {
			return true
		}
	}
	return false
}

func selectTopClasses(raw string) []string {
	fields := strings.Fields(raw)
	if len(fields) <= 3 {
		return fields
	}
	var semantic, utility []string
	for _, f := range fields {
		if isTailwindUtility(f) {
			utility = append(utility, f)
		} else {
			semantic = append(semantic, f)
		}
	}
	out := make([]string, 0, 3)
	for _, c := range semantic {
		if len(out) >= 3 {
			break
		}
		out = append(out, c)
	}
	for _, c := range utility {
		if len(out) >= 3 {
			break
		}
		out = append(out, c)
	}
	return out
}

// HTMLToDOM builds a compact, parser-ready DOM skeleton preserving <head> metadata (title, csrf),
// SPA embedded JSON script hints (__NEXT_DATA__, ld+json), tags, #id, semantic .classes,
// key attributes (href, src, name, value, data-testid/data-*), and short sample text while
// stripping noise and folding homogeneous repeated sibling blocks (e.g. li.card[x48]).
func HTMLToDOM(r io.Reader, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 4096
	}
	z := html.NewTokenizer(r)
	z.SetMaxBuf(256 * 1024)
	root := &domNode{tag: "document", count: 1}
	stack := []*domNode{root}
	var skipStack []string
	var (
		inHead       bool
		inTitle      bool
		titleBuf     strings.Builder
		canonicalURL string
		robotsVal    string
		alternates   []string
		headMeta     []string
		ogPairs      []string
		twitterPairs []string
		spaScriptTag string
		spaScriptLen int
		spaHints     []string
		seenRSCHint  bool
		seenStateHnt bool
	)
	totalNodes := 0
	const maxNodes = 8000
	nodesTruncated := false

	for totalNodes < maxNodes {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			goto render
		case html.StartTagToken, html.SelfClosingTagToken:
			nameBytes, hasAttr := z.TagName()
			tag := strings.ToLower(string(nameBytes))
			if tag == "head" {
				inHead = true
				continue
			}
			if tag == "body" {
				inHead = false
				inTitle = false
				continue
			}
			if tag == "script" {
				// Detect high-value embedded SPA JSON scripts (__NEXT_DATA__, application/ld+json) before skipping.
				if hasAttr {
					var sid, stype string
					for {
						kB, vB, more := z.TagAttr()
						k := strings.ToLower(string(kB))
						v := strings.TrimSpace(string(vB))
						if k == "id" {
							sid = v
						} else if k == "type" {
							stype = strings.ToLower(v)
						}
						if !more {
							break
						}
					}
					if sid == "__NEXT_DATA__" || sid == "__NUXT_DATA__" || stype == "application/ld+json" {
						if sid != "" {
							spaScriptTag = "script#" + sid
						} else {
							spaScriptTag = `script[type="application/ld+json"]`
						}
						spaScriptLen = 0
					}
				}
				if tt == html.StartTagToken {
					skipStack = append(skipStack, tag)
				}
				continue
			}
			if inHead && len(skipStack) == 0 {
				switch tag {
				case "title":
					inTitle = true
				case "link":
					if hasAttr {
						var rel, href, hreflang string
						for {
							kB, vB, more := z.TagAttr()
							k := strings.ToLower(string(kB))
							v := strings.TrimSpace(string(vB))
							switch k {
							case "rel":
								rel = strings.ToLower(v)
							case "href":
								href = v
							case "hreflang":
								hreflang = v
							}
							if !more {
								break
							}
						}
						if href != "" {
							if len(href) > 120 {
								href = SafeUTF8Slice(href, 117) + "..."
							}
							if hasRelToken(rel, "canonical") && canonicalURL == "" {
								canonicalURL = href
							} else if hasRelToken(rel, "alternate") && hreflang != "" {
								alternates = append(alternates, fmt.Sprintf("%s=%q", hreflang, href))
							}
						}
					}
				case "meta":
					if hasAttr {
						var mName, mContent string
						for {
							kB, vB, more := z.TagAttr()
							k := strings.ToLower(string(kB))
							v := strings.TrimSpace(string(vB))
							if k == "name" || k == "property" {
								mName = strings.ToLower(v)
							} else if k == "content" {
								mContent = v
							}
							if !more {
								break
							}
						}
						if mContent != "" {
							val := mContent
							if len(val) > 80 {
								val = SafeUTF8Slice(val, 77) + "..."
							}
							switch {
							case mName == "robots" && robotsVal == "":
								robotsVal = val
							case strings.HasPrefix(mName, "og:"):
								shortKey := strings.TrimPrefix(mName, "og:")
								switch shortKey {
								case "title", "description", "url", "image", "type":
									if len(ogPairs) < 5 {
										ogPairs = append(ogPairs, fmt.Sprintf("%s=%q", shortKey, val))
									}
								}
							case strings.HasPrefix(mName, "twitter:"):
								shortKey := strings.TrimPrefix(mName, "twitter:")
								switch shortKey {
								case "card", "title", "image":
									if len(twitterPairs) < 3 {
										twitterPairs = append(twitterPairs, fmt.Sprintf("%s=%q", shortKey, val))
									}
								}
							case (strings.Contains(mName, "csrf") || mName == "description") && len(headMeta) < 4:
								if len(val) > 64 {
									val = SafeUTF8Slice(val, 61) + "..."
								}
								headMeta = append(headMeta, fmt.Sprintf("meta[%s=%q]", mName, val))
							}
						}
					}
				}
				continue
			}
			if domDropSubtree[tag] {
				if tt == html.StartTagToken && !domVoidTags[tag] {
					skipStack = append(skipStack, tag)
				}
				continue
			}
			if len(skipStack) > 0 {
				continue
			}
			if tag == "html" {
				continue
			}
			node := &domNode{tag: tag, count: 1}
			if hasAttr {
				var priorityData []string
				var otherData []string
				for {
					kBytes, vBytes, more := z.TagAttr()
					k := strings.ToLower(string(kBytes))
					v := strings.TrimSpace(string(vBytes))
					switch {
					case k == "id" && v != "":
						node.id = v
					case k == "class" && v != "":
						node.classes = selectTopClasses(v)
					case domKeepAttrs[k] && v != "":
						if len(v) > 48 {
							v = SafeUTF8Slice(v, 45) + "..."
						}
						node.attrs = append(node.attrs, fmt.Sprintf("%s=%q", k, v))
					case strings.HasPrefix(k, "data-") && v != "":
						if len(v) > 32 {
							v = SafeUTF8Slice(v, 29) + "..."
						}
						attrStr := fmt.Sprintf("%s=%q", k, v)
						if k == "data-testid" || k == "data-test" || k == "data-cy" || k == "data-id" {
							priorityData = append(priorityData, attrStr)
						} else if len(otherData) < 2 {
							otherData = append(otherData, attrStr)
						}
					}
					if !more {
						break
					}
				}
				added := 0
				for _, da := range priorityData {
					if added >= 2 {
						break
					}
					node.attrs = append(node.attrs, da)
					added++
				}
				for _, da := range otherData {
					if added >= 2 {
						break
					}
					node.attrs = append(node.attrs, da)
					added++
				}
			}

			parent := stack[len(stack)-1]
			parent.children = append(parent.children, node)
			totalNodes++

			if tt == html.StartTagToken && !domVoidTags[tag] && len(stack) < 32 {
				stack = append(stack, node)
			}

		case html.EndTagToken:
			nameBytes, _ := z.TagName()
			tag := strings.ToLower(string(nameBytes))
			if tag == "head" {
				inHead = false
				inTitle = false
				continue
			}
			if tag == "title" && inHead {
				inTitle = false
				continue
			}
			if tag == "script" && spaScriptTag != "" {
				if len(spaHints) < 4 {
					spaHints = append(spaHints, fmt.Sprintf("%s (%s, inspect/grep cached body)", spaScriptTag, humanBytes(int64(spaScriptLen))))
				}
				spaScriptTag = ""
				spaScriptLen = 0
			}
			if domDropSubtree[tag] {
				for i := len(skipStack) - 1; i >= 0; i-- {
					if skipStack[i] == tag {
						skipStack = skipStack[:i]
						break
					}
				}
				continue
			}
			if len(skipStack) > 0 || inHead || tag == "html" || tag == "body" {
				continue
			}
			// Pop matching tag if on stack.
			for i := len(stack) - 1; i >= 1; i-- {
				if stack[i].tag == tag {
					stack = stack[:i]
					break
				}
			}

		case html.TextToken:
			if spaScriptTag != "" {
				spaScriptLen += len(z.Text())
				continue
			}
			if len(skipStack) > 0 {
				// Detect inline SPA hydration hints inside skipped <script> tags without storing body.
				if skipStack[len(skipStack)-1] == "script" && len(spaHints) < 4 {
					rawTxt := string(z.Text())
					if !seenRSCHint && strings.Contains(rawTxt, "__next_f.push(") {
						seenRSCHint = true
						spaHints = append(spaHints, "next-rsc (__next_f.push detected; use --extract next)")
					} else if !seenStateHnt && (strings.Contains(rawTxt, "window.__INITIAL_STATE__") || strings.Contains(rawTxt, "window.__remixContext") || strings.Contains(rawTxt, "window.__APOLLO_STATE__")) {
						seenStateHnt = true
						spaHints = append(spaHints, "spa-state (window.__* hydration detected; use --extract state)")
					}
				}
				continue
			}
			if inHead {
				if inTitle && titleBuf.Len() < 160 {
					t := collapseSpaces(string(z.Text()))
					if t != "" {
						if titleBuf.Len() > 0 {
							titleBuf.WriteByte(' ')
						}
						titleBuf.WriteString(SafeUTF8Slice(t, 160-titleBuf.Len()))
					}
				}
				continue
			}
			if len(stack) == 0 {
				continue
			}
			txt := collapseSpaces(string(z.Text()))
			if txt == "" {
				continue
			}
			cur := stack[len(stack)-1]
			if cur.text == "" {
				if len(txt) > 36 {
					txt = SafeUTF8Slice(txt, 33) + "..."
				}
				cur.text = txt
			}
		}
	}
	if totalNodes >= maxNodes {
		nodesTruncated = true
	}

render:
	foldDOMSiblings(root)
	var b strings.Builder
	b.WriteString("dom:")
	if title := strings.TrimSpace(titleBuf.String()); title != "" {
		fmt.Fprintf(&b, "\n  title %q", title)
	}
	if canonicalURL != "" {
		fmt.Fprintf(&b, "\n  canonical %q", canonicalURL)
	}
	if robotsVal != "" {
		fmt.Fprintf(&b, "\n  robots %q", robotsVal)
	}
	if len(alternates) > 0 {
		shown := alternates
		extra := 0
		if len(shown) > 6 {
			extra = len(shown) - 6
			shown = shown[:6]
		}
		if extra > 0 {
			fmt.Fprintf(&b, "\n  alternates [%s ...+%d]", strings.Join(shown, " "), extra)
		} else {
			fmt.Fprintf(&b, "\n  alternates [%s]", strings.Join(shown, " "))
		}
	}
	for _, hm := range headMeta {
		b.WriteString("\n  " + hm)
	}
	if len(ogPairs) > 0 {
		fmt.Fprintf(&b, "\n  og: %s", strings.Join(ogPairs, " "))
	}
	if len(twitterPairs) > 0 {
		fmt.Fprintf(&b, "\n  twitter: %s", strings.Join(twitterPairs, " "))
	}
	for _, sh := range spaHints {
		b.WriteString("\n  " + sh)
	}
	truncated := nodesTruncated
	for _, ch := range root.children {
		if writeDOMNode(&b, ch, 1, maxChars) {
			truncated = true
		}
		if b.Len() >= maxChars {
			truncated = true
			break
		}
	}
	if truncated {
		b.WriteString("\n  ...[dom truncated]")
	}
	return b.String()
}

func foldDOMSiblings(n *domNode) {
	if len(n.children) == 0 {
		return
	}
	for _, ch := range n.children {
		foldDOMSiblings(ch)
	}
	folded := make([]*domNode, 0, len(n.children))
	for _, ch := range n.children {
		if len(folded) > 0 {
			prev := folded[len(folded)-1]
			fk := prev.foldKey()
			if fk != "" && fk == ch.foldKey() && (len(prev.children) > 0 || len(prev.classes) > 0 || prev.tag == "li" || prev.tag == "tr" || prev.tag == "option") {
				prev.count += ch.count
				continue
			}
		}
		folded = append(folded, ch)
	}
	n.children = folded
}

func writeDOMNode(b *strings.Builder, n *domNode, depth int, maxChars int) bool {
	if b.Len() >= maxChars || depth > 14 {
		return true
	}
	// Skip completely empty structural wrapper divs/spans that have no id, no class, no attrs, no text, and 1 child — hoist child to save tokens!
	if (n.tag == "div" || n.tag == "span") && n.id == "" && len(n.classes) == 0 && len(n.attrs) == 0 && n.text == "" && n.count == 1 {
		trunc := false
		for _, ch := range n.children {
			if writeDOMNode(b, ch, depth, maxChars) {
				trunc = true
			}
		}
		return trunc
	}

	b.WriteByte('\n')
	b.WriteString(strings.Repeat("  ", depth))
	b.WriteString(n.signature())
	if n.count > 1 {
		fmt.Fprintf(b, "[x%d]", n.count)
	}
	if len(n.attrs) > 0 {
		b.WriteString(" [")
		b.WriteString(strings.Join(n.attrs, " "))
		b.WriteByte(']')
	}
	if n.text != "" {
		b.WriteString(" ")
		b.WriteString(fmt.Sprintf("%q", n.text))
	}
	trunc := false
	for _, ch := range n.children {
		if b.Len() >= maxChars {
			return true
		}
		if writeDOMNode(b, ch, depth+1, maxChars) {
			trunc = true
		}
	}
	return trunc
}

func hasRelToken(rel, target string) bool {
	for _, tok := range strings.Fields(rel) {
		if tok == target {
			return true
		}
	}
	return false
}

// HTMLToMeta streams only <html lang> and <head> (stopping immediately at <body>) to extract
// a compact SEO/OpenGraph/Twitter/canonical/hreflang/robots/JSON-LD summary for --meta.
func HTMLToMeta(r io.Reader, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 2400
	}
	z := html.NewTokenizer(r)
	z.SetMaxBuf(256 * 1024)

	var (
		htmlLang    string
		inHead      bool
		inTitle     bool
		inJSONLD    bool
		titleBuf    strings.Builder
		jsonLDBuf   strings.Builder
		canonical   string
		robots      string
		description string
		alternates  []string
		ogTags      [][2]string
		twitterTags [][2]string
		otherMeta   [][2]string
		ldTypes     []string
		ldBytes     int
		seenTokens  int
	)
	const maxHeadTokens = 40000

	for seenTokens < maxHeadTokens {
		seenTokens++
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			goto render
		case html.StartTagToken, html.SelfClosingTagToken:
			nameBytes, hasAttr := z.TagName()
			tag := strings.ToLower(string(nameBytes))
			switch tag {
			case "html":
				if hasAttr {
					for {
						kB, vB, more := z.TagAttr()
						if strings.EqualFold(string(kB), "lang") && htmlLang == "" {
							htmlLang = strings.TrimSpace(string(vB))
						}
						if !more {
							break
						}
					}
				}
			case "head":
				inHead = true
			case "body":
				// Stop scanning once body begins (O(head) cost even on multi-MB HTML).
				goto render
			case "title":
				inTitle = true
			case "link":
				if hasAttr {
					var rel, href, hreflang, ltype string
					for {
						kB, vB, more := z.TagAttr()
						k := strings.ToLower(string(kB))
						v := strings.TrimSpace(string(vB))
						switch k {
						case "rel":
							rel = strings.ToLower(v)
						case "href":
							href = v
						case "hreflang":
							hreflang = v
						case "type":
							ltype = strings.ToLower(v)
						}
						if !more {
							break
						}
					}
					if href != "" {
						if len(href) > 160 {
							href = SafeUTF8Slice(href, 157) + "..."
						}
						switch {
						case hasRelToken(rel, "canonical") && canonical == "":
							canonical = href
						case hasRelToken(rel, "alternate") && hreflang != "":
							if len(alternates) < 20 {
								alternates = append(alternates, fmt.Sprintf("%s=%q", hreflang, href))
							}
						case hasRelToken(rel, "alternate") && (strings.Contains(ltype, "rss") || strings.Contains(ltype, "atom")):
							if len(otherMeta) < 12 {
								otherMeta = append(otherMeta, [2]string{"feed", href})
							}
						}
					}
				}
			case "meta":
				if hasAttr {
					var mName, mContent string
					for {
						kB, vB, more := z.TagAttr()
						k := strings.ToLower(string(kB))
						v := strings.TrimSpace(string(vB))
						if k == "name" || k == "property" {
							mName = strings.ToLower(v)
						} else if k == "content" {
							mContent = v
						}
						if !more {
							break
						}
					}
					if mName != "" && mContent != "" {
						val := collapseSpaces(mContent)
						if len(val) > 160 {
							val = SafeUTF8Slice(val, 157) + "..."
						}
						switch {
						case mName == "description" && description == "":
							description = val
						case mName == "robots" && robots == "":
							robots = val
						case strings.HasPrefix(mName, "og:"):
							if len(ogTags) < 16 {
								ogTags = append(ogTags, [2]string{mName, val})
							}
						case strings.HasPrefix(mName, "twitter:"):
							if len(twitterTags) < 12 {
								twitterTags = append(twitterTags, [2]string{mName, val})
							}
						case mName == "googlebot" || mName == "author" || mName == "theme-color" || mName == "viewport" || strings.HasPrefix(mName, "article:") || strings.Contains(mName, "csrf"):
							if len(otherMeta) < 12 {
								otherMeta = append(otherMeta, [2]string{mName, val})
							}
						}
					}
				}
			case "script":
				if hasAttr && tt == html.StartTagToken {
					for {
						kB, vB, more := z.TagAttr()
						if strings.EqualFold(string(kB), "type") && strings.EqualFold(strings.TrimSpace(string(vB)), "application/ld+json") {
							inJSONLD = true
							jsonLDBuf.Reset()
						}
						if !more {
							break
						}
					}
				}
			}

		case html.EndTagToken:
			nameBytes, _ := z.TagName()
			tag := strings.ToLower(string(nameBytes))
			switch tag {
			case "title":
				inTitle = false
			case "head":
				if inHead {
					goto render
				}
			case "script":
				if inJSONLD {
					inJSONLD = false
					raw := strings.TrimSpace(jsonLDBuf.String())
					ldBytes += len(raw)
					extractJSONLDTypes(raw, &ldTypes)
					jsonLDBuf.Reset()
				}
			}

		case html.TextToken:
			if inTitle && titleBuf.Len() < 200 {
				t := collapseSpaces(string(z.Text()))
				if t != "" {
					if titleBuf.Len() > 0 {
						titleBuf.WriteByte(' ')
					}
					titleBuf.WriteString(SafeUTF8Slice(t, 200-titleBuf.Len()))
				}
			} else if inJSONLD && jsonLDBuf.Len() < 32*1024 {
				jsonLDBuf.Write(z.Text())
			}
		}
	}

render:
	var lines []string
	if htmlLang != "" {
		lines = append(lines, fmt.Sprintf("  lang: %q", htmlLang))
	}
	if title := strings.TrimSpace(titleBuf.String()); title != "" {
		lines = append(lines, fmt.Sprintf("  title: %q", title))
	}
	if description != "" {
		lines = append(lines, fmt.Sprintf("  description: %q", description))
	}
	if canonical != "" {
		lines = append(lines, fmt.Sprintf("  canonical: %q", canonical))
	}
	if robots != "" {
		lines = append(lines, fmt.Sprintf("  robots: %q", robots))
	}
	if len(alternates) > 0 {
		lines = append(lines, "  alternates: "+strings.Join(alternates, " · "))
	}
	for _, kv := range ogTags {
		lines = append(lines, fmt.Sprintf("  %s: %q", kv[0], kv[1]))
	}
	for _, kv := range twitterTags {
		lines = append(lines, fmt.Sprintf("  %s: %q", kv[0], kv[1]))
	}
	for _, kv := range otherMeta {
		lines = append(lines, fmt.Sprintf("  %s: %q", kv[0], kv[1]))
	}
	if ldBytes > 0 {
		if len(ldTypes) > 0 {
			lines = append(lines, fmt.Sprintf("  ld+json: [%s] (%s)", strings.Join(ldTypes, ", "), humanBytes(int64(ldBytes))))
		} else {
			lines = append(lines, fmt.Sprintf("  ld+json: (%s)", humanBytes(int64(ldBytes))))
		}
	}
	if len(lines) == 0 {
		return "meta: <none>"
	}
	var b strings.Builder
	b.WriteString("meta:")
	for _, l := range lines {
		if b.Len()+len(l)+1 > maxChars {
			b.WriteString("\n  ...[meta truncated]")
			break
		}
		b.WriteByte('\n')
		b.WriteString(l)
	}
	return b.String()
}

func extractJSONLDTypes(raw string, out *[]string) {
	if raw == "" || len(*out) >= 8 {
		return
	}
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return
	}
	seen := make(map[string]bool, len(*out))
	for _, s := range *out {
		seen[s] = true
	}
	var walk func(node any)
	walk = func(node any) {
		if len(*out) >= 8 {
			return
		}
		switch x := node.(type) {
		case map[string]any:
			if t, ok := x["@type"]; ok {
				switch tv := t.(type) {
				case string:
					if tv != "" && !seen[tv] {
						seen[tv] = true
						*out = append(*out, tv)
					}
				case []any:
					for _, item := range tv {
						if s, ok := item.(string); ok && s != "" && !seen[s] {
							seen[s] = true
							*out = append(*out, s)
						}
					}
				}
			}
			if g, ok := x["@graph"]; ok {
				walk(g)
			}
		case []any:
			for _, elem := range x {
				walk(elem)
			}
		}
	}
	walk(v)
}
