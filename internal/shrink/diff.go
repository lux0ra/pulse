package shrink

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"

	"github.com/lux0ra/pulse/internal/store"
)

const (
	maxDiffBodyBytes = 4 * 1024 * 1024
	maxDiffChanges   = 40
)

// DiffResult holds a compact semantic diff between two cached responses.
type DiffResult struct {
	FromID     string   `json:"from_id"`
	ToID       string   `json:"to_id"`
	Same       bool     `json:"same"`
	TimingNote string   `json:"timing_note,omitempty"`
	MetaDiffs  []string `json:"meta_diffs,omitempty"`
	BodyDiffs  []string `json:"body_diffs,omitempty"`
	Omitted    int      `json:"omitted,omitempty"`
}

// Diff compares two responses semantically (status, size, signal headers, JSON paths).
// Latency differences are recorded in TimingNote without breaking Same=true on identical bodies.
func Diff(metaA store.EntryMeta, bodyA io.Reader, metaB store.EntryMeta, bodyB io.Reader) (*DiffResult, error) {
	res := &DiffResult{
		FromID: metaA.ID,
		ToID:   metaB.ID,
	}

	if metaA.StatusCode != metaB.StatusCode {
		res.MetaDiffs = append(res.MetaDiffs, fmt.Sprintf("status: %d -> %d", metaA.StatusCode, metaB.StatusCode))
	}
	if metaA.BodySize != metaB.BodySize {
		res.MetaDiffs = append(res.MetaDiffs, fmt.Sprintf("size: %s -> %s", humanBytes(metaA.BodySize), humanBytes(metaB.BodySize)))
	}
	if metaA.Timings.TotalMs != metaB.Timings.TotalMs {
		res.TimingNote = fmt.Sprintf("time: %dms -> %dms", metaA.Timings.TotalMs, metaB.Timings.TotalMs)
	}

	// Compare signal headers.
	ha, _ := FilterHeaders(metaA.Headers, HeadersSignal)
	hb, _ := FilterHeaders(metaB.Headers, HeadersSignal)
	mapA := make(map[string]string, len(ha))
	mapB := make(map[string]string, len(hb))
	for _, h := range ha {
		mapA[h.Key] = h.Value
	}
	for _, h := range hb {
		mapB[h.Key] = h.Value
	}
	allH := make(map[string]bool)
	for k := range mapA {
		allH[k] = true
	}
	for k := range mapB {
		allH[k] = true
	}
	hKeys := make([]string, 0, len(allH))
	for k := range allH {
		hKeys = append(hKeys, k)
	}
	sort.Strings(hKeys)
	for _, k := range hKeys {
		va, oka := mapA[k]
		vb, okb := mapB[k]
		switch {
		case oka && !okb:
			res.MetaDiffs = append(res.MetaDiffs, fmt.Sprintf("- header.%s: %s", k, va))
		case !oka && okb:
			res.MetaDiffs = append(res.MetaDiffs, fmt.Sprintf("+ header.%s: %s", k, vb))
		case va != vb:
			res.MetaDiffs = append(res.MetaDiffs, fmt.Sprintf("~ header.%s: %s -> %s", k, va, vb))
		}
	}

	// Fast path: identical SHA-256 hash means zero body diff.
	if metaA.SHA256 != "" && metaA.SHA256 == metaB.SHA256 {
		res.Same = len(res.MetaDiffs) == 0
		return res, nil
	}

	// Bounded read for body diff.
	if metaA.BodySize > maxDiffBodyBytes || metaB.BodySize > maxDiffBodyBytes {
		res.BodyDiffs = append(res.BodyDiffs, fmt.Sprintf("~ body changed (too large for deep diff: %s vs %s, sha256 %s.. -> %s..)",
			humanBytes(metaA.BodySize), humanBytes(metaB.BodySize), shortHash(metaA.SHA256), shortHash(metaB.SHA256)))
		return res, nil
	}

	rawA, err := io.ReadAll(io.LimitReader(bodyA, maxDiffBodyBytes+1))
	if err != nil {
		return nil, err
	}
	rawB, err := io.ReadAll(io.LimitReader(bodyB, maxDiffBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if bytes.Equal(rawA, rawB) {
		res.Same = len(res.MetaDiffs) == 0
		return res, nil
	}

	// Try semantic JSON diff first.
	var valA, valB any
	decA := json.NewDecoder(bytes.NewReader(rawA))
	decA.UseNumber()
	decB := json.NewDecoder(bytes.NewReader(rawB))
	decB.UseNumber()
	if decA.Decode(&valA) == nil && decB.Decode(&valB) == nil {
		var diffs []string
		var omitted int
		diffJSON("$", valA, valB, &diffs, &omitted)
		res.BodyDiffs = diffs
		res.Omitted = omitted
		res.Same = len(res.MetaDiffs) == 0 && len(res.BodyDiffs) == 0 && res.Omitted == 0
		return res, nil
	}

	// Line-based compact diff fallback for text/HTML.
	linesA := strings.Split(strings.TrimSpace(string(rawA)), "\n")
	linesB := strings.Split(strings.TrimSpace(string(rawB)), "\n")
	maxL := len(linesA)
	if len(linesB) > maxL {
		maxL = len(linesB)
	}
	for i := 0; i < maxL; i++ {
		var la, lb string
		if i < len(linesA) {
			la = linesA[i]
		}
		if i < len(linesB) {
			lb = linesB[i]
		}
		if la == lb {
			continue
		}
		if len(res.BodyDiffs) >= maxDiffChanges {
			res.Omitted++
			continue
		}
		if i >= len(linesA) {
			res.BodyDiffs = append(res.BodyDiffs, fmt.Sprintf("+ L%d: %s", i+1, collapseString(lb)))
		} else if i >= len(linesB) {
			res.BodyDiffs = append(res.BodyDiffs, fmt.Sprintf("- L%d: %s", i+1, collapseString(la)))
		} else {
			res.BodyDiffs = append(res.BodyDiffs, fmt.Sprintf("~ L%d: %s -> %s", i+1, collapseString(la), collapseString(lb)))
		}
	}
	res.Same = len(res.MetaDiffs) == 0 && len(res.BodyDiffs) == 0 && res.Omitted == 0
	return res, nil
}

func diffJSON(path string, a, b any, diffs *[]string, omitted *int) {
	record := func(msg string) {
		if len(*diffs) >= maxDiffChanges {
			*omitted++
			return
		}
		*diffs = append(*diffs, msg)
	}

	switch va := a.(type) {
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok {
			record(fmt.Sprintf("~ %s: %s -> %s", path, compactAny(a), compactAny(b)))
			return
		}
		keysMap := make(map[string]bool, len(va)+len(vb))
		for k := range va {
			keysMap[k] = true
		}
		for k := range vb {
			keysMap[k] = true
		}
		keys := make([]string, 0, len(keysMap))
		for k := range keysMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			sub := path + "." + k
			ea, oka := va[k]
			eb, okb := vb[k]
			switch {
			case oka && !okb:
				record(fmt.Sprintf("- %s: %s", sub, compactAny(ea)))
			case !oka && okb:
				record(fmt.Sprintf("+ %s: %s", sub, compactAny(eb)))
			default:
				diffJSON(sub, ea, eb, diffs, omitted)
			}
		}

	case []any:
		vb, ok := b.([]any)
		if !ok {
			record(fmt.Sprintf("~ %s: %s -> %s", path, compactAny(a), compactAny(b)))
			return
		}
		if len(va) != len(vb) {
			record(fmt.Sprintf("~ %s.length: %d -> %d", path, len(va), len(vb)))
		}
		// ID-keyed object array diff: prevents prepend/insert index shifts from exploding into 40 noisy diffs!
		if idKey, mapA, ordA, mapB, ordB, ok := tryIndexObjectsByID(va, vb); ok {
			for _, id := range ordA {
				if _, exists := mapB[id]; !exists {
					record(fmt.Sprintf("- %s[%s=%s]: %s", path, idKey, id, compactAny(mapA[id])))
				}
			}
			for _, id := range ordB {
				eb := mapB[id]
				if ea, exists := mapA[id]; !exists {
					record(fmt.Sprintf("+ %s[%s=%s]: %s", path, idKey, id, compactAny(eb)))
				} else {
					diffJSON(fmt.Sprintf("%s[%s=%s]", path, idKey, id), ea, eb, diffs, omitted)
				}
			}
			return
		}
		minLen := len(va)
		if len(vb) < minLen {
			minLen = len(vb)
		}
		// Compare up to first 25 items element-wise; scan remaining items so late diffs are never missed.
		limit := minLen
		if limit > 25 {
			limit = 25
		}
		for i := 0; i < limit; i++ {
			diffJSON(fmt.Sprintf("%s[%d]", path, i), va[i], vb[i], diffs, omitted)
		}
		if minLen > limit {
			lateDiffs := 0
			firstDiffIdx := -1
			for i := limit; i < minLen; i++ {
				if !reflect.DeepEqual(va[i], vb[i]) {
					if firstDiffIdx < 0 {
						firstDiffIdx = i
					}
					lateDiffs++
				}
			}
			if lateDiffs > 0 {
				record(fmt.Sprintf("~ %s[%d..%d]: %d element(s) differ (first at [%d])", path, limit, minLen-1, lateDiffs, firstDiffIdx))
			}
		}
		if len(vb) > len(va) {
			added := len(vb) - len(va)
			sample := compactAny(vb[len(va)])
			record(fmt.Sprintf("+ %s[%d..%d] (+%d, first=%s)", path, len(va), len(vb)-1, added, sample))
		} else if len(va) > len(vb) {
			removed := len(va) - len(vb)
			record(fmt.Sprintf("- %s[%d..%d] (-%d)", path, len(vb), len(va)-1, removed))
		}

	default:
		if !scalarJSONEqual(a, b) {
			record(fmt.Sprintf("~ %s: %s -> %s", path, compactAny(a), compactAny(b)))
		}
	}
}

func scalarJSONEqual(a, b any) bool {
	if isJSONNumber(a) && isJSONNumber(b) {
		fa, oka := toFloat64(a)
		fb, okb := toFloat64(b)
		if oka && okb {
			return fa == fb
		}
	}
	return reflect.TypeOf(a) == reflect.TypeOf(b) && fmt.Sprint(a) == fmt.Sprint(b)
}

func tryIndexObjectsByID(va, vb []any) (idKey string, mapA map[string]any, ordA []string, mapB map[string]any, ordB []string, ok bool) {
	if len(va) == 0 || len(vb) == 0 || len(va) > 500 || len(vb) > 500 {
		return "", nil, nil, nil, nil, false
	}
	candidates := []string{"id", "_id", "uuid", "key", "slug"}
	for _, cand := range candidates {
		mA, oA, okA := indexByKey(va, cand)
		if !okA {
			continue
		}
		mB, oB, okB := indexByKey(vb, cand)
		if !okB {
			continue
		}
		return cand, mA, oA, mB, oB, true
	}
	return "", nil, nil, nil, nil, false
}

func indexByKey(arr []any, key string) (map[string]any, []string, bool) {
	m := make(map[string]any, len(arr))
	ord := make([]string, 0, len(arr))
	for _, elem := range arr {
		obj, ok := elem.(map[string]any)
		if !ok {
			return nil, nil, false
		}
		v, exists := obj[key]
		if !exists || v == nil {
			return nil, nil, false
		}
		switch v.(type) {
		case string, json.Number, float64, int, int64:
		default:
			return nil, nil, false
		}
		id := scalarString(v)
		if id == "" {
			return nil, nil, false
		}
		if _, dup := m[id]; dup {
			return nil, nil, false
		}
		m[id] = obj
		ord = append(ord, id)
	}
	return m, ord, true
}

func compactAny(v any) string {
	switch x := v.(type) {
	case string:
		return formatCompactValue(collapseString(x), 0)
	case map[string]any, []any:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		s := string(b)
		if len(s) > 100 {
			return SafeUTF8Slice(s, 96) + "..."
		}
		return s
	default:
		return formatCompactValue(v, 0)
	}
}

func shortHash(h string) string {
	if len(h) > 8 {
		return h[:8]
	}
	return h
}

// FormatDiff renders a DiffResult in ultra-compact agent text format.
func FormatDiff(d *DiffResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "diff %s -> %s", d.FromID, d.ToID)
	if d.Same {
		b.WriteString(": identical (no changes)")
		if d.TimingNote != "" {
			b.WriteString(" · " + d.TimingNote)
		}
		return b.String()
	}
	if d.TimingNote != "" {
		b.WriteString("\n" + d.TimingNote)
	}
	for _, m := range d.MetaDiffs {
		b.WriteString("\n" + m)
	}
	for _, bd := range d.BodyDiffs {
		b.WriteString("\n" + bd)
	}
	if d.Omitted > 0 {
		fmt.Fprintf(&b, "\n...(+%d more changes)", d.Omitted)
	}
	return b.String()
}
