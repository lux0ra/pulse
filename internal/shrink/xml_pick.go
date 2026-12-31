package shrink

import (
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	maxXMLPickBytes = 16 * 1024 * 1024
	maxXMLPickRows  = 200
)

type xmlPickQuery struct {
	pathSegs []string // e.g. ["url", "loc"] or ["loc"]
	fields   []string // optional projection fields e.g. ["loc", "lastmod"] or ["link@href"]
	attr     string   // optional trailing @attr on single target
	sliceSet bool
	sliceLo  int
	sliceHi  int // -1 means open end
}

// PickXML streams an XML / Sitemap / RSS / Atom document via encoding/xml (O(depth) RAM)
// and extracts matching tag texts, attributes, or multi-field tables.
// Supported forms:
//   - `loc`, `//loc`, `url.loc`, `.url[*].loc`, `/urlset/url/loc`
//   - `url.{loc,lastmod}`, `.item[0:10].{title,link}`
//   - `link@href`, `entry.link@href`, `loc[0:20]`
func PickXML(r io.Reader, expr string) (string, error) {
	out, _, err := pickXMLCount(r, expr)
	return out, err
}

func pickXMLCount(r io.Reader, expr string) (string, int, error) {
	q, err := parseXMLPickQuery(expr)
	if err != nil {
		return "", 0, err
	}

	dec := xml.NewDecoder(io.LimitReader(r, maxXMLPickBytes))
	dec.Strict = false

	// Multi-field table projection (e.g. `url.{loc,lastmod}` or `item.{title,link}`)
	if len(q.fields) > 0 {
		return pickXMLTable(dec, q, expr)
	}
	return pickXMLValues(dec, q, expr)
}

func parseXMLPickQuery(raw string) (xmlPickQuery, error) {
	expr := strings.TrimSpace(raw)
	if expr == "" {
		return xmlPickQuery{}, fmt.Errorf("empty XML pick expression")
	}
	q := xmlPickQuery{sliceHi: -1}

	// Handle trailing `.{a,b,c}` projection (e.g. `url.{loc,lastmod}` or `.url[*].{loc,lastmod}`)
	if braceIdx := strings.LastIndexByte(expr, '{'); braceIdx >= 0 && strings.HasSuffix(expr, "}") {
		inside := strings.TrimSpace(expr[braceIdx+1 : len(expr)-1])
		for _, f := range strings.Split(inside, ",") {
			f = strings.TrimSpace(f)
			if f != "" {
				q.fields = append(q.fields, f)
			}
		}
		if len(q.fields) == 0 {
			return q, fmt.Errorf("empty XML field projection {}")
		}
		expr = strings.TrimRight(strings.TrimSpace(expr[:braceIdx]), "./")
	} else if strings.Contains(expr, ",") && !strings.ContainsAny(expr, "[]") {
		// Shorthand `loc,lastmod` -> collect matching tags sequentially
		for _, f := range strings.Split(expr, ",") {
			f = strings.TrimSpace(f)
			if f != "" {
				q.fields = append(q.fields, f)
			}
		}
		return q, nil
	}

	// Normalize leading `.` or `/` or `//`
	expr = strings.TrimLeft(expr, "./")
	if expr == "" && len(q.fields) == 0 {
		return q, fmt.Errorf("empty XML path in %q", raw)
	}

	// Optional trailing @attr (e.g. `link@href` or `link/@href`)
	if atIdx := strings.LastIndexByte(expr, '@'); atIdx >= 0 {
		q.attr = strings.ToLower(strings.TrimSpace(expr[atIdx+1:]))
		expr = strings.TrimRight(expr[:atIdx], "./")
	}

	// Split path by `.` or `/`
	rawSegs := strings.FieldsFunc(expr, func(r rune) bool { return r == '.' || r == '/' })
	for _, seg := range rawSegs {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "*" {
			continue
		}
		// Extract optional `[0:10]`, `[0]`, or `[*]` suffix on any segment
		if lb := strings.IndexByte(seg, '['); lb >= 0 && strings.HasSuffix(seg, "]") {
			bracket := strings.TrimSpace(seg[lb+1 : len(seg)-1])
			seg = strings.TrimSpace(seg[:lb])
			if bracket != "" && bracket != "*" {
				lo, hi, err := parseXMLSlice(bracket)
				if err != nil {
					return q, err
				}
				q.sliceSet = true
				q.sliceLo = lo
				q.sliceHi = hi
			}
		}
		if seg != "" && seg != "*" {
			q.pathSegs = append(q.pathSegs, strings.ToLower(seg))
		}
	}
	return q, nil
}

func parseXMLSlice(spec string) (int, int, error) {
	if loStr, hiStr, ok := strings.Cut(spec, ":"); ok {
		lo := 0
		hi := -1
		if strings.TrimSpace(loStr) != "" {
			v, err := strconv.Atoi(strings.TrimSpace(loStr))
			if err != nil || v < 0 {
				return 0, 0, fmt.Errorf("invalid XML slice %q", spec)
			}
			lo = v
		}
		if strings.TrimSpace(hiStr) != "" {
			v, err := strconv.Atoi(strings.TrimSpace(hiStr))
			if err != nil || v < lo {
				return 0, 0, fmt.Errorf("invalid XML slice %q", spec)
			}
			hi = v
		}
		return lo, hi, nil
	}
	idx, err := strconv.Atoi(spec)
	if err != nil || idx < 0 {
		return 0, 0, fmt.Errorf("invalid XML index %q", spec)
	}
	return idx, idx + 1, nil
}

func matchXMLPathSuffix(stack []string, want []string) bool {
	if len(want) == 0 || len(stack) < len(want) {
		return false
	}
	offset := len(stack) - len(want)
	for i := range want {
		if stack[offset+i] != want[i] {
			return false
		}
	}
	return true
}

func pickXMLValues(dec *xml.Decoder, q xmlPickQuery, expr string) (string, int, error) {
	var (
		stack      []string
		capturing  bool
		capDepth   int
		textBuf    strings.Builder
		values     []string
		totalMatch int
	)

	record := func(val string) {
		val = strings.TrimSpace(val)
		if val == "" {
			return
		}
		idx := totalMatch
		totalMatch++
		if q.sliceSet {
			if idx < q.sliceLo {
				return
			}
			if q.sliceHi >= 0 && idx >= q.sliceHi {
				return
			}
		}
		if len(values) < maxXMLPickRows {
			values = append(values, val)
		}
	}

	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := strings.ToLower(t.Name.Local)
			stack = append(stack, name)
			if matchXMLPathSuffix(stack, q.pathSegs) {
				if q.attr != "" {
					for _, a := range t.Attr {
						if strings.EqualFold(a.Name.Local, q.attr) {
							record(a.Value)
							break
						}
					}
				} else if !capturing {
					capturing = true
					capDepth = len(stack)
					textBuf.Reset()
				}
			}
		case xml.CharData:
			if capturing && textBuf.Len() < 4096 {
				textBuf.Write(t)
			}
		case xml.EndElement:
			if capturing && len(stack) == capDepth {
				record(collapseSpaces(textBuf.String()))
				capturing = false
				textBuf.Reset()
			}
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}

	if totalMatch == 0 {
		return fmt.Sprintf("(0 matches for %q)", expr), 0, nil
	}
	out := strings.Join(values, "\n")
	shownTotal := totalMatch
	if q.sliceSet {
		hi := totalMatch
		if q.sliceHi >= 0 && q.sliceHi < hi {
			hi = q.sliceHi
		}
		shownTotal = hi - q.sliceLo
		if shownTotal < 0 {
			shownTotal = 0
		}
	}
	if shownTotal > len(values) {
		out += fmt.Sprintf("\n...(+%d more)", shownTotal-len(values))
	}
	return out, shownTotal, nil
}

func pickXMLTable(dec *xml.Decoder, q xmlPickQuery, expr string) (string, int, error) {
	// Parse each projected field into tag + optional @attr
	type fieldSpec struct {
		label string
		tag   string
		attr  string
	}
	specs := make([]fieldSpec, len(q.fields))
	for i, f := range q.fields {
		if tag, attr, ok := strings.Cut(f, "@"); ok {
			specs[i] = fieldSpec{label: f, tag: strings.ToLower(strings.TrimSpace(tag)), attr: strings.ToLower(strings.TrimSpace(attr))}
		} else {
			specs[i] = fieldSpec{label: f, tag: strings.ToLower(strings.TrimSpace(f))}
		}
	}

	// If no container path was given (e.g. shorthand `loc,lastmod`), emit lines as tags arrive.
	if len(q.pathSegs) == 0 {
		var (
			stack     []string
			capLabel  string
			capDepth  int
			textBuf   strings.Builder
			lines     []string
			total     int
		)
		for {
			tok, err := dec.Token()
			if err != nil {
				break
			}
			switch t := tok.(type) {
			case xml.StartElement:
				name := strings.ToLower(t.Name.Local)
				stack = append(stack, name)
				for _, sp := range specs {
					if name == sp.tag {
						if sp.attr != "" {
							for _, a := range t.Attr {
								if strings.EqualFold(a.Name.Local, sp.attr) {
									total++
									if len(lines) < maxXMLPickRows {
										lines = append(lines, sp.label+": "+strings.TrimSpace(a.Value))
									}
									break
								}
							}
						} else if capLabel == "" {
							capLabel = sp.label
							capDepth = len(stack)
							textBuf.Reset()
						}
						break
					}
				}
			case xml.CharData:
				if capLabel != "" && textBuf.Len() < 2048 {
					textBuf.Write(t)
				}
			case xml.EndElement:
				if capLabel != "" && len(stack) == capDepth {
					if v := collapseSpaces(textBuf.String()); v != "" {
						total++
						if len(lines) < maxXMLPickRows {
							lines = append(lines, capLabel+": "+v)
						}
					}
					capLabel = ""
					textBuf.Reset()
				}
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
			}
		}
		if total == 0 {
			return fmt.Sprintf("(0 matches for %q)", expr), 0, nil
		}
		out := strings.Join(lines, "\n")
		if total > len(lines) {
			out += fmt.Sprintf("\n...(+%d more)", total-len(lines))
		}
		return out, total, nil
	}

	// Container projection (e.g. `url.{loc,lastmod}`) -> pipe-delimited table
	var (
		stack        []string
		inRow        bool
		rowDepth     int
		curRow       map[string]string
		capField     string
		capFieldDep  int
		fieldBuf     strings.Builder
		rows         [][]string
		totalRows    int
	)
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := strings.ToLower(t.Name.Local)
			stack = append(stack, name)
			if !inRow && matchXMLPathSuffix(stack, q.pathSegs) {
				inRow = true
				rowDepth = len(stack)
				curRow = make(map[string]string, len(specs))
			} else if inRow && len(stack) == rowDepth+1 {
				for _, sp := range specs {
					if name == sp.tag {
						if sp.attr != "" {
							for _, a := range t.Attr {
								if strings.EqualFold(a.Name.Local, sp.attr) {
									if curRow[sp.label] == "" {
										curRow[sp.label] = strings.TrimSpace(a.Value)
									}
									break
								}
							}
						} else {
							capField = sp.label
							capFieldDep = len(stack)
							fieldBuf.Reset()
						}
						break
					}
				}
			}
		case xml.CharData:
			if capField != "" && fieldBuf.Len() < 2048 {
				fieldBuf.Write(t)
			}
		case xml.EndElement:
			if capField != "" && len(stack) == capFieldDep {
				if v := collapseSpaces(fieldBuf.String()); v != "" && curRow[capField] == "" {
					curRow[capField] = v
				}
				capField = ""
				fieldBuf.Reset()
			}
			if inRow && len(stack) == rowDepth {
				idx := totalRows
				totalRows++
				include := true
				if q.sliceSet {
					if idx < q.sliceLo || (q.sliceHi >= 0 && idx >= q.sliceHi) {
						include = false
					}
				}
				if include && len(rows) < maxXMLPickRows {
					vals := make([]string, len(specs))
					for i, sp := range specs {
						v := curRow[sp.label]
						if v == "" {
							v = "-"
						}
						vals[i] = v
					}
					rows = append(rows, vals)
				}
				inRow = false
				curRow = nil
			}
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}

	if totalRows == 0 {
		return fmt.Sprintf("(0 matches for %q)", expr), 0, nil
	}
	var b strings.Builder
	headers := make([]string, len(specs))
	for i, sp := range specs {
		headers[i] = sp.label
	}
	b.WriteString(strings.Join(headers, " | "))
	for _, r := range rows {
		b.WriteByte('\n')
		b.WriteString(strings.Join(r, " | "))
	}
	shownTotal := totalRows
	if q.sliceSet {
		hi := totalRows
		if q.sliceHi >= 0 && q.sliceHi < hi {
			hi = q.sliceHi
		}
		shownTotal = hi - q.sliceLo
		if shownTotal < 0 {
			shownTotal = 0
		}
	}
	if shownTotal > len(rows) {
		fmt.Fprintf(&b, "\n...(+%d more rows)", shownTotal-len(rows))
	}
	return b.String(), shownTotal, nil
}
