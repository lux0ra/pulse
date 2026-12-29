package shrink

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

const (
	maxSampleArrayItems = 2
	maxSampleDepth      = 5
	maxSchemaDepth      = 6
	maxSchemaUniqueKeys = 64
	maxStringPreview    = 100
	maxObjectSampleKeys = 16
)

// JSONSummary is the compact structural summary computed in a single streaming pass.
type JSONSummary struct {
	Schema    string
	Sample    string
	ErrorHint string
	RootKind  string
	RootCount int
}

// schemaNode represents an inferred JSON type across arbitrarily many array elements,
// including low-cardinality string enums/constants so agents see allowed values immediately.
type schemaNode struct {
	kinds      map[string]bool
	fields     map[string]*schemaNode
	fieldOrd   []string
	extraKeys  int
	overflow   *schemaNode
	elem       *schemaNode
	arrCount   int
	maxArr     int
	minArr     int
	hasArr     bool
	strSeen    int
	strVals    map[string]struct{}
	strTooMany bool
}

func (n *schemaNode) recordString(s string) {
	n.strSeen++
	if n.strTooMany {
		return
	}
	if len(s) == 0 || len(s) > 28 || strings.ContainsAny(s, "\n\r\t\"") {
		n.strTooMany = true
		n.strVals = nil
		return
	}
	if n.strVals == nil {
		n.strVals = make(map[string]struct{}, 4)
	}
	n.strVals[s] = struct{}{}
	if len(n.strVals) > 4 {
		n.strTooMany = true
		n.strVals = nil
	}
}

func newSchemaNode() *schemaNode {
	return &schemaNode{kinds: make(map[string]bool)}
}

func (n *schemaNode) addKind(k string) {
	n.kinds[k] = true
}

func (n *schemaNode) getField(k string) *schemaNode {
	if n.fields == nil {
		n.fields = make(map[string]*schemaNode)
	}
	c, ok := n.fields[k]
	if !ok {
		if len(n.fieldOrd) >= maxSchemaUniqueKeys {
			n.extraKeys++
			if n.overflow == nil {
				n.overflow = newSchemaNode()
			}
			return n.overflow
		}
		c = newSchemaNode()
		n.fields[k] = c
		n.fieldOrd = append(n.fieldOrd, k)
	}
	return c
}

func (n *schemaNode) getElem() *schemaNode {
	if n.elem == nil {
		n.elem = newSchemaNode()
	}
	return n.elem
}

func (n *schemaNode) format(depth int) string {
	if n == nil || len(n.kinds) == 0 {
		return "any"
	}
	if depth > maxSchemaDepth {
		return "..."
	}
	var parts []string
	// Deterministic kind order: object, array, primitives, null.
	if n.kinds["object"] {
		var fs []string
		limit := len(n.fieldOrd)
		truncatedFields := n.extraKeys
		if limit > 24 {
			truncatedFields += limit - 24
			limit = 24
		}
		for i := 0; i < limit; i++ {
			k := n.fieldOrd[i]
			fs = append(fs, k+":"+n.fields[k].format(depth+1))
		}
		if truncatedFields > 0 {
			fs = append(fs, fmt.Sprintf("+%d_keys", truncatedFields))
		}
		parts = append(parts, "{"+strings.Join(fs, ", ")+"}")
	}
	if n.kinds["array"] {
		countStr := ""
		if n.hasArr {
			if n.minArr == n.maxArr {
				countStr = strconv.Itoa(n.maxArr)
			} else {
				countStr = fmt.Sprintf("%d..%d", n.minArr, n.maxArr)
			}
		}
		elemStr := "any"
		if n.elem != nil && len(n.elem.kinds) > 0 {
			elemStr = n.elem.format(depth + 1)
		}
		parts = append(parts, "["+countStr+"]"+elemStr)
	}
	for _, k := range []string{"str", "int", "float", "bool", "null"} {
		if !n.kinds[k] {
			continue
		}
		if k == "str" && !n.strTooMany && n.strSeen >= 3 && len(n.strVals) >= 1 && len(n.strVals) <= 4 {
			vals := make([]string, 0, len(n.strVals))
			for v := range n.strVals {
				vals = append(vals, strconv.Quote(v))
			}
			sort.Strings(vals)
			parts = append(parts, strings.Join(vals, "|"))
			continue
		}
		parts = append(parts, k)
	}
	return strings.Join(parts, "|")
}

// SummarizeJSONStream parses JSON token-by-token in O(depth + unique keys) RAM,
// handling arbitrarily large payloads without loading them into memory.
func SummarizeJSONStream(r io.Reader) (*JSONSummary, error) {
	dec := json.NewDecoder(r)
	dec.UseNumber()

	rootSchema := newSchemaNode()
	var errHints []string
	sample, rootKind, rootCount, err := parseStreamValue(dec, rootSchema, 0, true, &errHints, "")
	if err != nil {
		if err == io.EOF {
			return &JSONSummary{RootKind: "empty"}, nil
		}
		return nil, err
	}

	return &JSONSummary{
		Schema:    rootSchema.format(0),
		Sample:    formatCompactValue(sample, 0),
		ErrorHint: strings.Join(errHints, "; "),
		RootKind:  rootKind,
		RootCount: rootCount,
	}, nil
}

type sampleObj struct {
	keys  []string
	vals  map[string]any
	total int
}

type sampleArr struct {
	items []any
	total int
}

func parseStreamValue(dec *json.Decoder, schema *schemaNode, depth int, capture bool, errHints *[]string, fieldName string) (any, string, int, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, "", 0, err
	}
	return parseStreamToken(dec, tok, schema, depth, capture, errHints, fieldName)
}

func parseStreamToken(dec *json.Decoder, tok json.Token, schema *schemaNode, depth int, capture bool, errHints *[]string, fieldName string) (any, string, int, error) {
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			schema.addKind("object")
			var obj *sampleObj
			if capture && depth <= maxSampleDepth {
				obj = &sampleObj{vals: make(map[string]any)}
			}
			keyCount := 0
			for dec.More() {
				ktok, err := dec.Token()
				if err != nil {
					return nil, "object", keyCount, err
				}
				key, ok := ktok.(string)
				if !ok {
					return nil, "object", keyCount, fmt.Errorf("expected object key, got %T", ktok)
				}
				keyCount++
				childSchema := schema.getField(key)
				// Always capture error-like fields at top two levels even if object has many keys.
				isErrKey := depth <= 1 && isErrorFieldName(key)
				wantCapture := (obj != nil && len(obj.keys) < maxObjectSampleKeys) || isErrKey
				val, _, _, err := parseStreamValue(dec, childSchema, depth+1, wantCapture, errHints, key)
				if err != nil {
					return nil, "object", keyCount, err
				}
				if isErrKey && isNonEmptyErrorVal(val) && len(*errHints) < 4 {
					*errHints = append(*errHints, key+"="+formatCompactValue(val, depth+1))
				}
				if obj != nil && len(obj.keys) < maxObjectSampleKeys {
					obj.keys = append(obj.keys, key)
					obj.vals[key] = val
				}
			}
			if _, err := dec.Token(); err != nil { // consume '}'
				return nil, "object", keyCount, err
			}
			if obj != nil {
				obj.total = keyCount
				return obj, "object", keyCount, nil
			}
			return nil, "object", keyCount, nil

		case '[':
			schema.addKind("array")
			elemSchema := schema.getElem()
			var arr *sampleArr
			if capture && depth <= maxSampleDepth {
				arr = &sampleArr{}
			}
			count := 0
			for dec.More() {
				wantCapture := arr != nil && len(arr.items) < maxSampleArrayItems
				val, _, _, err := parseStreamValue(dec, elemSchema, depth+1, wantCapture, errHints, "")
				if err != nil {
					return nil, "array", count, err
				}
				if wantCapture {
					arr.items = append(arr.items, val)
				}
				count++
			}
			if _, err := dec.Token(); err != nil { // consume ']'
				return nil, "array", count, err
			}
			if !schema.hasArr {
				schema.hasArr = true
				schema.minArr = count
				schema.maxArr = count
			} else {
				if count < schema.minArr {
					schema.minArr = count
				}
				if count > schema.maxArr {
					schema.maxArr = count
				}
			}
			if arr != nil {
				arr.total = count
				return arr, "array", count, nil
			}
			return nil, "array", count, nil
		}
	case string:
		schema.addKind("str")
		schema.recordString(v)
		if capture {
			if isStackFieldName(fieldName) {
				return foldStackTrace(v), "str", len(v), nil
			}
			return collapseString(v), "str", len(v), nil
		}
		return nil, "str", len(v), nil
	case json.Number:
		s := v.String()
		if strings.ContainsAny(s, ".eE") {
			schema.addKind("float")
		} else {
			schema.addKind("int")
		}
		if capture {
			return v, "number", 1, nil
		}
		return nil, "number", 1, nil
	case bool:
		schema.addKind("bool")
		if capture {
			return v, "bool", 1, nil
		}
		return nil, "bool", 1, nil
	case nil:
		schema.addKind("null")
		return nil, "null", 0, nil
	}
	return nil, "any", 0, nil
}

func isNonEmptyErrorVal(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return strings.TrimSpace(x) != ""
	case *sampleArr:
		return x != nil && x.total > 0
	case *sampleObj:
		return x != nil && x.total > 0
	}
	return true
}

func isErrorFieldName(k string) bool {
	lk := strings.ToLower(k)
	switch lk {
	case "error", "errors", "err", "message", "detail", "details", "error_description", "fault", "stack", "traceback":
		return true
	}
	return false
}

func isStackFieldName(k string) bool {
	lk := strings.ToLower(k)
	return lk == "stack" || lk == "traceback" || lk == "stacktrace" || lk == "stack_trace" || lk == "trace"
}

// foldStackTrace keeps the error headline and project frames while dropping noisy framework/stdlib frames.
func foldStackTrace(s string) string {
	if len(s) <= 180 || !strings.Contains(s, "\n") {
		return collapseString(s)
	}
	lines := strings.Split(strings.TrimSpace(s), "\n")
	var kept []string
	skipped := 0
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}
		if i == 0 {
			kept = append(kept, trim)
			continue
		}
		lower := strings.ToLower(trim)
		isNoise := strings.Contains(lower, "node_modules/") ||
			strings.Contains(lower, "site-packages/") ||
			strings.Contains(lower, "/usr/local/go/src/") ||
			strings.Contains(lower, "internal/modules/") ||
			strings.Contains(lower, "runtime/proc.go") ||
			strings.Contains(lower, "net/http/server.go")
		if isNoise {
			skipped++
			continue
		}
		if len(kept) < 6 {
			if len(trim) > 120 {
				trim = safeUTF8Slice(trim, 117) + "..."
			}
			kept = append(kept, trim)
		} else {
			skipped++
		}
	}
	if skipped > 0 {
		kept = append(kept, fmt.Sprintf("...(%d framework frames omitted)", skipped))
	}
	return strings.Join(kept, " | ")
}

// collapseString shrinks base64 blobs, data URIs, JWTs, and very long strings to save massive tokens.
func collapseString(s string) string {
	if strings.HasPrefix(s, "data:") && strings.Contains(s, ";base64,") && len(s) > 120 {
		mime := s[5:strings.Index(s, ";base64,")]
		return fmt.Sprintf("<data-uri:%s,%s>", mime, humanBytes(int64(len(s))))
	}
	if looksLikeJWT(s) {
		return fmt.Sprintf("<jwt:%dB>", len(s))
	}
	if len(s) > 160 && looksLikeBase64(s) {
		return fmt.Sprintf("<base64:%s>", humanBytes(int64(len(s))))
	}
	if len(s) > maxStringPreview {
		// Preserve valid UTF-8 prefix.
		preview := safeUTF8Slice(s, 72)
		preview = strings.ReplaceAll(preview, "\n", "\\n")
		return fmt.Sprintf("<str:%s %q...>", humanBytes(int64(len(s))), preview)
	}
	return s
}

func looksLikeJWT(s string) bool {
	if len(s) < 60 || len(s) > 8192 || strings.ContainsAny(s, " \t\n\r") {
		return false
	}
	if strings.Count(s, ".") != 2 {
		return false
	}
	return strings.HasPrefix(s, "eyJ")
}

func looksLikeBase64(s string) bool {
	// Sample first 256 bytes for base64 alphabet without spaces.
	n := len(s)
	if n > 256 {
		n = 256
	}
	for i := 0; i < n; i++ {
		c := s[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '=' || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func formatCompactValue(v any, depth int) string {
	if depth > maxSampleDepth {
		return "..."
	}
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		if x {
			return "true"
		}
		return "false"
	case json.Number:
		return x.String()
	case string:
		if strings.HasPrefix(x, "<") && strings.HasSuffix(x, ">") && (strings.HasPrefix(x, "<base64:") || strings.HasPrefix(x, "<data-uri:") || strings.HasPrefix(x, "<jwt:") || strings.HasPrefix(x, "<str:")) {
			return x
		}
		return strconv.Quote(x)
	case *sampleObj:
		if x == nil {
			return "{}"
		}
		parts := make([]string, 0, len(x.keys)+1)
		for _, k := range x.keys {
			parts = append(parts, k+"="+formatCompactValue(x.vals[k], depth+1))
		}
		if x.total > len(x.keys) {
			parts = append(parts, fmt.Sprintf("+%d_keys", x.total-len(x.keys)))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case *sampleArr:
		if x == nil {
			return "[]"
		}
		if x.total == 0 {
			return "[]"
		}
		parts := make([]string, 0, len(x.items)+1)
		for _, it := range x.items {
			parts = append(parts, formatCompactValue(it, depth+1))
		}
		if x.total > len(x.items) {
			parts = append(parts, fmt.Sprintf("...+%d", x.total-len(x.items)))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, k+"="+formatCompactValue(x[k], depth+1))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case []any:
		parts := make([]string, 0, len(x))
		for _, it := range x {
			parts = append(parts, formatCompactValue(it, depth+1))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	default:
		return fmt.Sprint(x)
	}
}

// Pick evaluates a lightweight JSON path / projection expression against r.
// Supported syntax:
//   - $.data.users or .data.users
//   - .users[0].email
//   - .users[0:3]
//   - .users[*].id
//   - .users[0:3].{id,email}
//   - .{total,next_cursor}
func Pick(r io.Reader, expr string) (any, error) {
	// Cap in-memory decode at 16 MB for safety.
	lr := io.LimitReader(r, 16*1024*1024+1)
	raw, err := io.ReadAll(lr)
	if err != nil {
		return nil, err
	}
	if len(raw) > 16*1024*1024 {
		return nil, fmt.Errorf("body exceeds 16MB pick limit; use --grep for huge streams")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	return EvalPath(root, expr)
}

// EvalPath evaluates a path expression against an already-decoded Go JSON value.
func EvalPath(root any, expr string) (any, error) {
	expr = strings.TrimSpace(expr)
	expr = strings.TrimPrefix(expr, "$")
	if expr == "" || expr == "." {
		return root, nil
	}
	segs, err := parsePath(expr)
	if err != nil {
		return nil, err
	}
	return applySegments(root, segs)
}

type filterCond struct {
	path string
	op   string // "=", "==", "!=", ">", ">=", "<", "<=", "~="
	want string
}

type pathSeg struct {
	kind    string // "key", "index", "slice", "wildcard", "project", "filter"
	key     string
	index   int
	start   int
	end     int
	hasEnd  bool
	fields  []string
	filters []filterCond
}

func parsePath(expr string) ([]pathSeg, error) {
	var segs []pathSeg
	i := 0
	n := len(expr)
	for i < n {
		if expr[i] == '.' {
			i++
			if i >= n {
				break
			}
		}
		if expr[i] == '{' {
			closeIdx := strings.IndexByte(expr[i:], '}')
			if closeIdx < 0 {
				return nil, fmt.Errorf("unclosed projection '{' in %q", expr)
			}
			inner := expr[i+1 : i+closeIdx]
			rawFields := strings.Split(inner, ",")
			var fields []string
			for _, f := range rawFields {
				f = strings.TrimSpace(f)
				if f != "" {
					fields = append(fields, f)
				}
			}
			segs = append(segs, pathSeg{kind: "project", fields: fields})
			i += closeIdx + 1
			continue
		}
		if expr[i] == '[' {
			closeIdx := findMatchingBracket(expr, i)
			if closeIdx < 0 {
				return nil, fmt.Errorf("unclosed '[' in %q", expr)
			}
			inner := strings.TrimSpace(expr[i+1 : closeIdx])
			if len(inner) >= 2 && ((inner[0] == '"' && inner[len(inner)-1] == '"') || (inner[0] == '\'' && inner[len(inner)-1] == '\'')) {
				segs = append(segs, pathSeg{kind: "key", key: inner[1 : len(inner)-1]})
			} else if inner == "*" {
				segs = append(segs, pathSeg{kind: "wildcard"})
			} else if conds, ok, fErr := parseFilterBracket(inner); ok {
				if fErr != nil {
					return nil, fErr
				}
				segs = append(segs, pathSeg{kind: "filter", filters: conds})
			} else if strings.Contains(inner, ":") {
				left, right, _ := strings.Cut(inner, ":")
				start := 0
				if strings.TrimSpace(left) != "" {
					v, err := strconv.Atoi(strings.TrimSpace(left))
					if err != nil {
						return nil, fmt.Errorf("invalid slice start %q", left)
					}
					start = v
				}
				seg := pathSeg{kind: "slice", start: start}
				if strings.TrimSpace(right) != "" {
					v, err := strconv.Atoi(strings.TrimSpace(right))
					if err != nil {
						return nil, fmt.Errorf("invalid slice end %q", right)
					}
					seg.end = v
					seg.hasEnd = true
				}
				segs = append(segs, seg)
			} else {
				idx, err := strconv.Atoi(inner)
				if err != nil {
					return nil, fmt.Errorf("invalid array index %q", inner)
				}
				segs = append(segs, pathSeg{kind: "index", index: idx})
			}
			i = closeIdx + 1
			continue
		}
		// Read key until '.', '[', or '{'.
		start := i
		for i < n && expr[i] != '.' && expr[i] != '[' && expr[i] != '{' {
			i++
		}
		key := expr[start:i]
		if key != "" {
			segs = append(segs, pathSeg{kind: "key", key: key})
		}
	}
	return segs, nil
}

func applySegments(cur any, segs []pathSeg) (any, error) {
	if len(segs) == 0 {
		return cur, nil
	}
	seg := segs[0]
	rest := segs[1:]

	switch seg.kind {
	case "key":
		switch m := cur.(type) {
		case map[string]any:
			val, ok := m[seg.key]
			if !ok {
				return nil, fmt.Errorf("key %q not found", seg.key)
			}
			return applySegments(val, rest)
		case []any:
			// Implicit map across array elements (convenient after slice/wildcard).
			out := make([]any, 0, len(m))
			var firstErr error
			for _, elem := range m {
				v, err := applySegments(elem, segs)
				if err == nil {
					out = append(out, v)
				} else if firstErr == nil {
					firstErr = err
				}
			}
			if len(m) > 0 && len(out) == 0 && firstErr != nil {
				return nil, firstErr
			}
			return out, nil
		default:
			return nil, fmt.Errorf("cannot select key %q from %T", seg.key, cur)
		}

	case "index":
		arr, ok := cur.([]any)
		if !ok {
			return nil, fmt.Errorf("cannot index %T with [%d]", cur, seg.index)
		}
		idx := seg.index
		if idx < 0 {
			idx = len(arr) + idx
		}
		if idx < 0 || idx >= len(arr) {
			return nil, fmt.Errorf("index %d out of bounds (len %d)", seg.index, len(arr))
		}
		return applySegments(arr[idx], rest)

	case "slice":
		arr, ok := cur.([]any)
		if !ok {
			return nil, fmt.Errorf("cannot slice %T", cur)
		}
		start := seg.start
		if start < 0 {
			start = len(arr) + start
		}
		if start < 0 {
			start = 0
		}
		if start > len(arr) {
			start = len(arr)
		}
		end := len(arr)
		if seg.hasEnd {
			end = seg.end
			if end < 0 {
				end = len(arr) + end
			}
			if end < start {
				end = start
			}
			if end > len(arr) {
				end = len(arr)
			}
		}
		sliced := arr[start:end]
		if len(rest) == 0 {
			return sliced, nil
		}
		out := make([]any, 0, len(sliced))
		for _, elem := range sliced {
			v, err := applySegments(elem, rest)
			if err == nil {
				out = append(out, v)
			}
		}
		return out, nil

	case "wildcard":
		arr, ok := cur.([]any)
		if !ok {
			return nil, fmt.Errorf("cannot apply [*] to %T", cur)
		}
		if len(rest) == 0 {
			return arr, nil
		}
		out := make([]any, 0, len(arr))
		var firstErr error
		for _, elem := range arr {
			v, err := applySegments(elem, rest)
			if err == nil {
				out = append(out, v)
			} else if firstErr == nil {
				firstErr = err
			}
		}
		if len(arr) > 0 && len(out) == 0 && firstErr != nil {
			return nil, firstErr
		}
		return out, nil

	case "filter":
		arr, ok := cur.([]any)
		if !ok {
			return nil, fmt.Errorf("cannot filter non-array %T", cur)
		}
		matched := make([]any, 0, len(arr))
		for _, elem := range arr {
			if matchesAllFilters(elem, seg.filters) {
				matched = append(matched, elem)
			}
		}
		if len(rest) == 0 {
			return matched, nil
		}
		return applySegments(matched, rest)

	case "project":
		switch v := cur.(type) {
		case map[string]any:
			return applySegments(projectObject(v, seg.fields), rest)
		case []any:
			out := make([]any, 0, len(v))
			for _, elem := range v {
				if m, ok := elem.(map[string]any); ok {
					out = append(out, projectObject(m, seg.fields))
				}
			}
			return applySegments(out, rest)
		default:
			return nil, fmt.Errorf("cannot project fields from %T", cur)
		}
	}
	return cur, nil
}

func projectObject(m map[string]any, fields []string) map[string]any {
	proj := make(map[string]any, len(fields))
	for _, f := range fields {
		if val, ok := m[f]; ok {
			proj[f] = val
			continue
		}
		if strings.ContainsAny(f, ".[") {
			if val, err := EvalPath(m, f); err == nil {
				proj[f] = val
			}
		}
	}
	return proj
}

func findMatchingBracket(s string, open int) int {
	inS, inD, esc := false, false, false
	depth := 0
	for i := open; i < len(s); i++ {
		c := s[i]
		if esc {
			esc = false
			continue
		}
		if c == '\\' && (inS || inD) {
			esc = true
			continue
		}
		if c == '\'' && !inD {
			inS = !inS
			continue
		}
		if c == '"' && !inS {
			inD = !inD
			continue
		}
		if !inS && !inD {
			if c == '[' {
				depth++
			} else if c == ']' {
				depth--
				if depth == 0 {
					return i
				}
			}
		}
	}
	return -1
}

func parseFilterBracket(inner string) ([]filterCond, bool, error) {
	if !strings.ContainsAny(inner, "=<>~") {
		return nil, false, nil
	}
	parts := splitFilterParts(inner)
	conds := make([]filterCond, 0, len(parts))
	ops := []string{"!=", "==", ">=", "<=", "~=", "=", ">", "<"}
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		foundOp := ""
		opIdx := -1
		for _, op := range ops {
			if idx := findOpOutsideQuotes(p, op); idx >= 0 {
				foundOp = op
				opIdx = idx
				break
			}
		}
		if foundOp == "" || opIdx == 0 {
			return nil, true, fmt.Errorf("invalid filter expression %q (want key=value)", p)
		}
		path := strings.TrimSpace(p[:opIdx])
		want := strings.TrimSpace(p[opIdx+len(foundOp):])
		if len(want) >= 2 && ((want[0] == '"' && want[len(want)-1] == '"') || (want[0] == '\'' && want[len(want)-1] == '\'')) {
			want = want[1 : len(want)-1]
		}
		conds = append(conds, filterCond{path: path, op: foundOp, want: want})
	}
	if len(conds) == 0 {
		return nil, false, nil
	}
	return conds, true, nil
}

func splitFilterParts(s string) []string {
	var out []string
	var cur strings.Builder
	inS, inD, esc := false, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if esc {
			cur.WriteByte(c)
			esc = false
			continue
		}
		if c == '\\' && (inS || inD) {
			cur.WriteByte(c)
			esc = true
			continue
		}
		if c == '\'' && !inD {
			inS = !inS
		} else if c == '"' && !inS {
			inD = !inD
		}
		if !inS && !inD && c == ',' {
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func findOpOutsideQuotes(s, op string) int {
	inS, inD, esc := false, false, false
	for i := 0; i <= len(s)-len(op); i++ {
		c := s[i]
		if esc {
			esc = false
			continue
		}
		if c == '\\' && (inS || inD) {
			esc = true
			continue
		}
		if c == '\'' && !inD {
			inS = !inS
			continue
		}
		if c == '"' && !inS {
			inD = !inD
			continue
		}
		if !inS && !inD && s[i:i+len(op)] == op {
			return i
		}
	}
	return -1
}

func matchesAllFilters(elem any, conds []filterCond) bool {
	for _, c := range conds {
		val, err := EvalPath(elem, c.path)
		if err != nil {
			return false
		}
		if !matchFilterValue(val, c.op, c.want) {
			return false
		}
	}
	return true
}

func matchFilterValue(val any, op, want string) bool {
	gotStr := scalarString(val)
	switch op {
	case "=", "==":
		return gotStr == want
	case "!=":
		return gotStr != want
	case "~=":
		return strings.Contains(strings.ToLower(gotStr), strings.ToLower(want))
	case ">", ">=", "<", "<=":
		gf, gOk := toFloat64(val)
		wf, wErr := strconv.ParseFloat(want, 64)
		if !gOk || wErr != nil {
			return false
		}
		switch op {
		case ">":
			return gf > wf
		case ">=":
			return gf >= wf
		case "<":
			return gf < wf
		case "<=":
			return gf <= wf
		}
	}
	return false
}

func scalarString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return fmt.Sprint(x)
	}
}

func toFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(x, 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func humanBytes(n int64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024)
	default:
		return fmt.Sprintf("%dB", n)
	}
}
