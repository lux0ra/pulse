package shrink

import (
	"fmt"
	"io"
	"strings"

	"golang.org/x/net/html"
)

const (
	maxHTMLPickBytes   = 8 * 1024 * 1024
	maxHTMLPickMatches = 200
)

type cssAttrCond struct {
	name string
	op   string // "", "=", "^=", "$=", "*=", "~="
	val  string
}

type cssSimple struct {
	tag     string // "" or "*" for wildcard
	id      string
	classes []string
	attrs   []cssAttrCond
}

type cssStep struct {
	combinator byte // 0 (first), ' ' (descendant), '>' (child), '+' (adj sibling), '~' (general sibling)
	sel        cssSimple
}

type cssSelector struct {
	steps    []cssStep
	wantAttr string // optional @attr or ::attr(name)
	wantText bool   // optional ::text
}

// PickHTML evaluates a lightweight, zero-dependency CSS selector list against an HTML document.
// Supports comma-separated selectors, descendant/child/sibling combinators (` `, `>`, `+`, `~`),
// tag, #id, .class, attribute filters (`[k]`, `[k=v]`, `[k^=v]`, `[k$=v]`, `[k*=v]`, `[k~=v]`),
// and optional value extractors (`@href`, `::attr(content)`, `::text`).
func PickHTML(r io.Reader, expr string) (string, error) {
	out, _, err := pickHTMLCount(r, expr)
	return out, err
}

func pickHTMLCount(r io.Reader, expr string) (string, int, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return "", 0, fmt.Errorf("empty HTML selector")
	}
	sels, err := parseCSSSelectorList(expr)
	if err != nil {
		return "", 0, err
	}
	doc, err := html.Parse(io.LimitReader(r, maxHTMLPickBytes))
	if err != nil {
		return "", 0, fmt.Errorf("parse HTML: %w", err)
	}

	var (
		lines []string
		total int
		seen  = make(map[*html.Node]bool)
	)
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			for _, sel := range sels {
				if matchCSSSelector(n, sel) {
					if seen[n] {
						break
					}
					seen[n] = true
					line := formatHTMLPickNode(n, sel)
					if line == "" {
						break
					}
					total++
					if len(lines) < maxHTMLPickMatches {
						lines = append(lines, line)
					}
					break
				}
			}
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch)
		}
	}
	walk(doc)

	if total == 0 {
		return fmt.Sprintf("(0 matches for %q)", expr), 0, nil
	}
	out := strings.Join(lines, "\n")
	if total > len(lines) {
		out += fmt.Sprintf("\n...(+%d more matches)", total-len(lines))
	}
	return out, total, nil
}

func parseCSSSelectorList(expr string) ([]cssSelector, error) {
	rawParts := splitOutsideBracketsAndQuotes(expr, ',')
	if len(rawParts) == 0 {
		return nil, fmt.Errorf("empty CSS selector")
	}
	out := make([]cssSelector, 0, len(rawParts))
	for _, raw := range rawParts {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		sel, err := parseOneCSSSelector(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, sel)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("empty CSS selector")
	}
	return out, nil
}

func parseOneCSSSelector(raw string) (cssSelector, error) {
	var sel cssSelector

	// Optional trailing ::text, ::attr(name), or @attr extractor
	if idx := strings.LastIndex(raw, "::"); idx >= 0 && !insideBrackets(raw, idx) {
		pseudo := strings.TrimSpace(raw[idx+2:])
		raw = strings.TrimSpace(raw[:idx])
		lp := strings.ToLower(pseudo)
		switch {
		case lp == "text":
			sel.wantText = true
		case strings.HasPrefix(lp, "attr(") && strings.HasSuffix(lp, ")"):
			sel.wantAttr = strings.ToLower(strings.TrimSpace(pseudo[5 : len(pseudo)-1]))
		default:
			return sel, fmt.Errorf("unsupported CSS pseudo-selector ::%s (use ::text or ::attr(name))", pseudo)
		}
	} else if idx := strings.LastIndexByte(raw, '@'); idx >= 0 && !insideBrackets(raw, idx) {
		attrName := strings.TrimSpace(raw[idx+1:])
		if isSimpleIdent(attrName) {
			sel.wantAttr = strings.ToLower(attrName)
			raw = strings.TrimSpace(raw[:idx])
		}
	}
	if raw == "" {
		return sel, fmt.Errorf("missing CSS selector before extractor")
	}

	// Tokenize into compound simple selectors separated by combinators (' ', '>', '+', '~')
	i := 0
	n := len(raw)
	var nextComb byte
	for i < n {
		// Skip whitespace and capture combinator
		sawSpace := false
		for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
			sawSpace = true
			i++
		}
		if i >= n {
			break
		}
		if raw[i] == '>' || raw[i] == '+' || raw[i] == '~' {
			if len(sel.steps) == 0 {
				return sel, fmt.Errorf("unexpected combinator %q at start of selector", raw[i])
			}
			nextComb = raw[i]
			i++
			for i < n && (raw[i] == ' ' || raw[i] == '\t') {
				i++
			}
			if i >= n {
				return sel, fmt.Errorf("trailing combinator %q in selector", nextComb)
			}
		} else if sawSpace && len(sel.steps) > 0 && nextComb == 0 {
			nextComb = ' '
		}

		// Read one compound simple selector until whitespace or combinator outside [...]
		start := i
		inBracket := false
		var quote byte
		for i < n {
			c := raw[i]
			if quote != 0 {
				if c == '\\' && i+1 < n {
					i += 2
					continue
				}
				if c == quote {
					quote = 0
				}
				i++
				continue
			}
			if inBracket {
				if c == '"' || c == '\'' {
					quote = c
				} else if c == ']' {
					inBracket = false
				}
				i++
				continue
			}
			if c == '[' {
				inBracket = true
				i++
				continue
			}
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '+' || c == '~' {
				break
			}
			i++
		}
		if inBracket || quote != 0 {
			return sel, fmt.Errorf("unclosed bracket or quote in CSS selector %q", raw)
		}
		token := raw[start:i]
		simple, err := parseCSSSimple(token)
		if err != nil {
			return sel, err
		}
		sel.steps = append(sel.steps, cssStep{combinator: nextComb, sel: simple})
		nextComb = 0
	}
	if len(sel.steps) == 0 {
		return sel, fmt.Errorf("empty CSS selector")
	}
	return sel, nil
}

func parseCSSSimple(tok string) (cssSimple, error) {
	var s cssSimple
	i := 0
	n := len(tok)

	// Optional leading tag or '*'
	if i < n && tok[i] != '#' && tok[i] != '.' && tok[i] != '[' {
		start := i
		for i < n && tok[i] != '#' && tok[i] != '.' && tok[i] != '[' {
			i++
		}
		tag := strings.ToLower(tok[start:i])
		if tag != "*" {
			s.tag = tag
		}
	}

	for i < n {
		switch tok[i] {
		case '#':
			i++
			start := i
			for i < n && tok[i] != '#' && tok[i] != '.' && tok[i] != '[' {
				i++
			}
			if i == start {
				return s, fmt.Errorf("empty #id in CSS selector %q", tok)
			}
			s.id = tok[start:i]
		case '.':
			i++
			start := i
			for i < n && tok[i] != '#' && tok[i] != '.' && tok[i] != '[' {
				i++
			}
			if i == start {
				return s, fmt.Errorf("empty .class in CSS selector %q", tok)
			}
			s.classes = append(s.classes, tok[start:i])
		case '[':
			i++
			start := i
			var quote byte
			for i < n {
				c := tok[i]
				if quote != 0 {
					if c == '\\' && i+1 < n {
						i += 2
						continue
					}
					if c == quote {
						quote = 0
					}
					i++
					continue
				}
				if c == '"' || c == '\'' {
					quote = c
				} else if c == ']' {
					break
				}
				i++
			}
			if i >= n || tok[i] != ']' {
				return s, fmt.Errorf("unclosed '[' in CSS selector %q", tok)
			}
			cond, err := parseCSSAttrCond(tok[start:i])
			if err != nil {
				return s, err
			}
			s.attrs = append(s.attrs, cond)
			i++ // consume ']'
		default:
			return s, fmt.Errorf("unexpected character %q in CSS selector %q", tok[i], tok)
		}
	}
	return s, nil
}

func parseCSSAttrCond(body string) (cssAttrCond, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return cssAttrCond{}, fmt.Errorf("empty attribute selector []")
	}
	for _, op := range []string{"^=", "$=", "*=", "~=", "="} {
		if idx := strings.Index(body, op); idx >= 0 {
			name := strings.ToLower(strings.TrimSpace(body[:idx]))
			val := strings.TrimSpace(body[idx+len(op):])
			if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
				val = val[1 : len(val)-1]
			}
			if name == "" {
				return cssAttrCond{}, fmt.Errorf("missing attribute name in [%s]", body)
			}
			return cssAttrCond{name: name, op: op, val: val}, nil
		}
	}
	return cssAttrCond{name: strings.ToLower(body)}, nil
}

func matchCSSSelector(n *html.Node, sel cssSelector) bool {
	if len(sel.steps) == 0 {
		return false
	}
	return matchCSSSteps(n, sel.steps, len(sel.steps)-1)
}

func matchCSSSteps(n *html.Node, steps []cssStep, idx int) bool {
	if n == nil || n.Type != html.ElementNode {
		return false
	}
	if !matchCSSSimple(n, steps[idx].sel) {
		return false
	}
	if idx == 0 {
		return true
	}
	comb := steps[idx].combinator
	switch comb {
	case '>':
		return matchCSSSteps(n.Parent, steps, idx-1)
	case ' ':
		for p := n.Parent; p != nil; p = p.Parent {
			if p.Type == html.ElementNode && matchCSSSteps(p, steps, idx-1) {
				return true
			}
		}
		return false
	case '+':
		for prev := n.PrevSibling; prev != nil; prev = prev.PrevSibling {
			if prev.Type == html.ElementNode {
				return matchCSSSteps(prev, steps, idx-1)
			}
		}
		return false
	case '~':
		for prev := n.PrevSibling; prev != nil; prev = prev.PrevSibling {
			if prev.Type == html.ElementNode && matchCSSSteps(prev, steps, idx-1) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func matchCSSSimple(n *html.Node, s cssSimple) bool {
	if s.tag != "" && !strings.EqualFold(n.Data, s.tag) {
		return false
	}
	if s.id != "" {
		if val, ok := htmlAttr(n, "id"); !ok || val != s.id {
			return false
		}
	}
	if len(s.classes) > 0 {
		clsVal, ok := htmlAttr(n, "class")
		if !ok {
			return false
		}
		clsList := strings.Fields(clsVal)
		for _, want := range s.classes {
			found := false
			for _, got := range clsList {
				if got == want {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
	}
	for _, cond := range s.attrs {
		val, ok := htmlAttr(n, cond.name)
		if !ok {
			return false
		}
		if cond.op == "" {
			continue
		}
		// Match case-insensitively on standard HTML keyword attributes.
		ci := cond.name == "rel" || cond.name == "name" || cond.name == "property" || cond.name == "type" || cond.name == "method" || cond.name == "hreflang"
		got, want := val, cond.val
		if ci {
			got = strings.ToLower(got)
			want = strings.ToLower(want)
		}
		switch cond.op {
		case "=":
			if got != want {
				return false
			}
		case "^=":
			if !strings.HasPrefix(got, want) {
				return false
			}
		case "$=":
			if !strings.HasSuffix(got, want) {
				return false
			}
		case "*=":
			if !strings.Contains(got, want) {
				return false
			}
		case "~=":
			matched := false
			for _, tok := range strings.Fields(got) {
				if tok == want {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		}
	}
	return true
}

func htmlAttr(n *html.Node, name string) (string, bool) {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, name) {
			return a.Val, true
		}
	}
	return "", false
}

func htmlTextContent(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur.Type == html.TextNode {
			if b.Len() < 300 {
				b.WriteString(cur.Data)
			}
			return
		}
		if cur.Type == html.ElementNode && (strings.EqualFold(cur.Data, "script") || strings.EqualFold(cur.Data, "style")) {
			return
		}
		for ch := cur.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch)
		}
	}
	walk(n)
	return collapseSpaces(b.String())
}

func formatHTMLPickNode(n *html.Node, sel cssSelector) string {
	if sel.wantAttr != "" {
		if v, ok := htmlAttr(n, sel.wantAttr); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	if sel.wantText {
		return htmlTextContent(n)
	}
	var b strings.Builder
	b.WriteString(strings.ToLower(n.Data))
	if id, ok := htmlAttr(n, "id"); ok && strings.TrimSpace(id) != "" {
		b.WriteByte('#')
		b.WriteString(strings.TrimSpace(id))
	}
	if cls, ok := htmlAttr(n, "class"); ok && strings.TrimSpace(cls) != "" {
		for _, c := range selectTopClasses(cls) {
			b.WriteByte('.')
			b.WriteString(c)
		}
	}
	var attrs []string
	for _, a := range n.Attr {
		k := strings.ToLower(a.Key)
		if k == "id" || k == "class" || k == "style" {
			continue
		}
		v := collapseSpaces(a.Val)
		if len(v) > 160 {
			v = SafeUTF8Slice(v, 157) + "..."
		}
		attrs = append(attrs, fmt.Sprintf("%s=%q", k, v))
		if len(attrs) >= 8 {
			break
		}
	}
	if len(attrs) > 0 {
		b.WriteString(" [")
		b.WriteString(strings.Join(attrs, " "))
		b.WriteByte(']')
	}
	if txt := htmlTextContent(n); txt != "" {
		if len(txt) > 120 {
			txt = SafeUTF8Slice(txt, 117) + "..."
		}
		fmt.Fprintf(&b, " %q", txt)
	}
	return b.String()
}

func splitOutsideBracketsAndQuotes(s string, sep byte) []string {
	var parts []string
	start := 0
	depth := 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '[', '(':
			depth++
		case ']', ')':
			if depth > 0 {
				depth--
			}
		default:
			if c == sep && depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func insideBrackets(s string, pos int) bool {
	depth := 0
	var quote byte
	for i := 0; i < pos && i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		}
	}
	return depth > 0 || quote != 0
}

func isSimpleIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == ':') {
			return false
		}
	}
	return true
}
