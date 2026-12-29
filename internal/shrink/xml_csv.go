package shrink

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
)

// SummarizeCSV streams a CSV/TSV response and returns row/column counts plus a compact
// pipe-delimited table of the header and first 4 sample rows (O(1) memory).
func SummarizeCSV(r io.Reader) string {
	br := bufio.NewReaderSize(r, 32*1024)
	peek, _ := br.Peek(2048)

	cr := csv.NewReader(br)
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	// Auto-detect tab-separated values when tabs outnumber commas in the first line.
	firstLine := string(peek)
	if nl := strings.IndexByte(firstLine, '\n'); nl >= 0 {
		firstLine = firstLine[:nl]
	}
	if strings.Count(firstLine, "\t") > strings.Count(firstLine, ",") && strings.Count(firstLine, "\t") >= 2 {
		cr.Comma = '\t'
	}

	var (
		header    []string
		samples   [][]string
		totalRows int
		maxCols   int
	)
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			// Skip malformed trailing rows gracefully.
			if len(rec) == 0 {
				break
			}
		}
		if len(rec) > maxCols {
			maxCols = len(rec)
		}
		if header == nil {
			header = make([]string, len(rec))
			for i, c := range rec {
				header[i] = strings.TrimPrefix(strings.TrimSpace(c), "\uFEFF")
			}
			continue
		}
		totalRows++
		if len(samples) < 4 {
			cp := make([]string, len(rec))
			for i, c := range rec {
				cp[i] = compactCell(strings.TrimSpace(c), 36)
			}
			samples = append(samples, cp)
		}
	}

	if header == nil {
		return "csv: empty"
	}

	showCols := len(header)
	extraCols := 0
	if showCols > 10 {
		extraCols = showCols - 10
		showCols = 10
	}

	var b strings.Builder
	fmt.Fprintf(&b, "csv: %d rows × %d cols", totalRows, maxCols)
	if extraCols > 0 {
		fmt.Fprintf(&b, " (showing first %d cols)", showCols)
	}
	b.WriteByte('\n')

	// Compute column widths for clean aligned table.
	widths := make([]int, showCols)
	for c := 0; c < showCols; c++ {
		widths[c] = len(compactCell(header[c], 24))
	}
	for _, row := range samples {
		for c := 0; c < showCols && c < len(row); c++ {
			if len(row[c]) > widths[c] {
				widths[c] = len(row[c])
			}
		}
	}

	writeRow := func(cols []string) {
		for c := 0; c < showCols; c++ {
			if c > 0 {
				b.WriteString(" | ")
			}
			val := ""
			if c < len(cols) {
				val = compactCell(cols[c], 36)
			}
			b.WriteString(val)
			if c < showCols-1 && len(val) < widths[c] {
				b.WriteString(strings.Repeat(" ", widths[c]-len(val)))
			}
		}
	}

	writeRow(header)
	for _, row := range samples {
		b.WriteByte('\n')
		writeRow(row)
	}
	if totalRows > len(samples) {
		fmt.Fprintf(&b, "\n...(+%d more rows)", totalRows-len(samples))
	}
	return b.String()
}

type xmlNode struct {
	name     string
	attrs    string
	text     string
	count    int
	children []*xmlNode
	childMap map[string]*xmlNode
}

var xmlInterestingAttrs = map[string]bool{
	"id": true, "name": true, "type": true, "href": true, "rel": true,
	"url": true, "src": true, "version": true, "code": true, "status": true,
}

// SummarizeXML streams an XML / RSS / Atom / Sitemap / SOAP / SVG document via encoding/xml
// and collapses repeated sibling elements (e.g. item[x48], url[x250]) while keeping key
// attributes and sample leaf text.
func SummarizeXML(r io.Reader, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 2400
	}
	dec := xml.NewDecoder(io.LimitReader(r, 8*1024*1024))
	dec.Strict = false

	root := &xmlNode{childMap: make(map[string]*xmlNode)}
	stack := []*xmlNode{root}
	skipDepth := 0

	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if skipDepth > 0 {
				skipDepth++
				continue
			}
			if len(stack) > 5 {
				skipDepth = 1
				continue
			}
			parent := stack[len(stack)-1]
			name := t.Name.Local
			if existing, ok := parent.childMap[name]; ok {
				existing.count++
				// Already captured first representative sibling — skip subtree of duplicates.
				skipDepth = 1
				continue
			}
			node := &xmlNode{
				name:     name,
				attrs:    formatXMLAttrs(t.Attr),
				count:    1,
				childMap: make(map[string]*xmlNode),
			}
			if len(parent.children) < 20 {
				parent.children = append(parent.children, node)
				parent.childMap[name] = node
			}
			stack = append(stack, node)

		case xml.CharData:
			if skipDepth > 0 || len(stack) <= 1 {
				continue
			}
			cur := stack[len(stack)-1]
			if cur.text == "" {
				txt := strings.Join(strings.Fields(string(t)), " ")
				if txt != "" {
					cur.text = compactCell(txt, 72)
				}
			}

		case xml.EndElement:
			if skipDepth > 0 {
				skipDepth--
				continue
			}
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		}
	}

	if len(root.children) == 0 {
		return "xml: empty"
	}
	var b strings.Builder
	b.WriteString("xml:")
	for _, ch := range root.children {
		renderXMLNode(&b, ch, 1, maxChars)
	}
	return b.String()
}

func formatXMLAttrs(attrs []xml.Attr) string {
	var parts []string
	for _, a := range attrs {
		lk := strings.ToLower(a.Name.Local)
		if xmlInterestingAttrs[lk] && a.Value != "" {
			parts = append(parts, fmt.Sprintf("%s=%q", a.Name.Local, compactCell(a.Value, 40)))
			if len(parts) >= 3 {
				break
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " [" + strings.Join(parts, " ") + "]"
}

func renderXMLNode(b *strings.Builder, n *xmlNode, depth, maxChars int) {
	if b.Len() >= maxChars {
		return
	}
	b.WriteByte('\n')
	b.WriteString(strings.Repeat("  ", depth))
	b.WriteString(n.name)
	if n.count > 1 {
		fmt.Fprintf(b, "[x%d]", n.count)
	}
	if n.attrs != "" {
		b.WriteString(n.attrs)
	}
	if n.text != "" && len(n.children) == 0 {
		fmt.Fprintf(b, " %q", n.text)
	}
	for _, ch := range n.children {
		renderXMLNode(b, ch, depth+1, maxChars)
	}
}

func compactCell(s string, maxLen int) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= maxLen {
		return s
	}
	return SafeUTF8Slice(s, maxLen-1) + "…"
}

func isLikelyCSV(peek []byte) bool {
	lines := bytes.Split(peek, []byte("\n"))
	if len(lines) < 2 {
		return false
	}
	l0 := strings.TrimSpace(string(lines[0]))
	l1 := strings.TrimSpace(string(lines[1]))
	if l0 == "" || l1 == "" || strings.HasPrefix(l0, "<") || strings.HasPrefix(l0, "{") || strings.HasPrefix(l0, "[") {
		return false
	}
	c0 := strings.Count(l0, ",")
	c1 := strings.Count(l1, ",")
	return c0 >= 2 && c0 == c1
}
