package shrink

import (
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
	}
	var b strings.Builder
	b.WriteString(n.tag)
	for _, c := range n.classes {
		b.WriteByte('.')
		b.WriteString(c)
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
	"head":     true,
}

var domVoidTags = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true,
	"hr": true, "img": true, "input": true, "link": true, "meta": true,
	"param": true, "source": true, "track": true, "wbr": true,
}

var domKeepAttrs = map[string]bool{
	"href": true, "src": true, "name": true, "type": true,
	"action": true, "method": true, "role": true, "placeholder": true,
	"aria-label": true, "itemprop": true,
}

// HTMLToDOM builds a compact, parser-ready DOM skeleton preserving tags, #id, .classes,
// key attributes (href, src, name, data-*), and short sample text while stripping
// script/style/svg noise and folding repeated sibling blocks (e.g. li.card[x48]).
func HTMLToDOM(r io.Reader, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 4096
	}
	z := html.NewTokenizer(r)
	z.SetMaxBuf(256 * 1024)
	root := &domNode{tag: "document", count: 1}
	stack := []*domNode{root}
	var skipStack []string
	totalNodes := 0
	const maxNodes = 8000

	for totalNodes < maxNodes {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			goto render
		case html.StartTagToken, html.SelfClosingTagToken:
			nameBytes, hasAttr := z.TagName()
			tag := strings.ToLower(string(nameBytes))
			// HTML5 allows omitting </head>: seeing <body> implicitly closes <head>.
			if tag == "body" && len(skipStack) > 0 && skipStack[len(skipStack)-1] == "head" {
				skipStack = skipStack[:len(skipStack)-1]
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
			if tag == "html" || tag == "body" {
				continue
			}
			node := &domNode{tag: tag, count: 1}
			if hasAttr {
				dataAttrs := 0
				for {
					kBytes, vBytes, more := z.TagAttr()
					k := strings.ToLower(string(kBytes))
					v := strings.TrimSpace(string(vBytes))
					switch {
					case k == "id" && v != "":
						node.id = v
					case k == "class" && v != "":
						fields := strings.Fields(v)
						if len(fields) > 3 {
							fields = fields[:3]
						}
						node.classes = fields
					case domKeepAttrs[k] && v != "":
						if len(v) > 48 {
							v = SafeUTF8Slice(v, 45) + "..."
						}
						node.attrs = append(node.attrs, fmt.Sprintf("%s=%q", k, v))
					case strings.HasPrefix(k, "data-") && v != "" && dataAttrs < 2:
						if len(v) > 32 {
							v = SafeUTF8Slice(v, 29) + "..."
						}
						node.attrs = append(node.attrs, fmt.Sprintf("%s=%q", k, v))
						dataAttrs++
					}
					if !more {
						break
					}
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
			if domDropSubtree[tag] {
				for i := len(skipStack) - 1; i >= 0; i-- {
					if skipStack[i] == tag {
						skipStack = skipStack[:i]
						break
					}
				}
				continue
			}
			if len(skipStack) > 0 || tag == "html" || tag == "body" {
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
			if len(skipStack) > 0 || len(stack) == 0 {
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

render:
	foldDOMSiblings(root)
	var b strings.Builder
	b.WriteString("dom:")
	for _, ch := range root.children {
		writeDOMNode(&b, ch, 1, maxChars)
		if b.Len() >= maxChars {
			break
		}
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
			if prev.foldKey() == ch.foldKey() && (len(prev.children) > 0 || len(prev.classes) > 0 || prev.tag == "li" || prev.tag == "tr" || prev.tag == "option" || prev.tag == "td") {
				prev.count += ch.count
				continue
			}
		}
		folded = append(folded, ch)
	}
	n.children = folded
}

func writeDOMNode(b *strings.Builder, n *domNode, depth int, maxChars int) {
	if b.Len() >= maxChars || depth > 14 {
		return
	}
	// Skip completely empty structural wrapper divs/spans that have no id, no class, no attrs, no text, and 1 child — hoist child to save tokens!
	if (n.tag == "div" || n.tag == "span") && n.id == "" && len(n.classes) == 0 && len(n.attrs) == 0 && n.text == "" && n.count == 1 {
		for _, ch := range n.children {
			writeDOMNode(b, ch, depth, maxChars)
		}
		return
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
	for _, ch := range n.children {
		if b.Len() >= maxChars {
			return
		}
		writeDOMNode(b, ch, depth+1, maxChars)
	}
}
