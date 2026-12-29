package assert

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/store"
)

// Spec defines declarative assertions for an API response.
type Spec struct {
	Status      any               `yaml:"status,omitempty" json:"status,omitempty"` // int (200), string ("2xx", "200..299"), or list ([200, 201])
	MaxMs       int64             `yaml:"max_ms,omitempty" json:"max_ms,omitempty"`
	Headers     map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	Contains    []string          `yaml:"contains,omitempty" json:"contains,omitempty"`
	NotContains []string          `yaml:"not_contains,omitempty" json:"not_contains,omitempty"`
	JSON        []JSONCheck       `yaml:"json,omitempty" json:"json,omitempty"`
}

// JSONCheck asserts a property on a JSON path within the response body.
type JSONCheck struct {
	Path        string   `yaml:"path" json:"path"`
	Equals      any      `yaml:"equals,omitempty" json:"equals,omitempty"`
	NotEquals   any      `yaml:"not_equals,omitempty" json:"not_equals,omitempty"`
	Contains    string   `yaml:"contains,omitempty" json:"contains,omitempty"`
	NotContains string   `yaml:"not_contains,omitempty" json:"not_contains,omitempty"`
	Matches     string   `yaml:"matches,omitempty" json:"matches,omitempty"`
	Exists      *bool    `yaml:"exists,omitempty" json:"exists,omitempty"`
	Length      *int     `yaml:"length,omitempty" json:"length,omitempty"`
	MinLength   *int     `yaml:"min_length,omitempty" json:"min_length,omitempty"`
	MaxLength   *int     `yaml:"max_length,omitempty" json:"max_length,omitempty"`
	GT          *float64 `yaml:"gt,omitempty" json:"gt,omitempty"`
	GTE         *float64 `yaml:"gte,omitempty" json:"gte,omitempty"`
	LT          *float64 `yaml:"lt,omitempty" json:"lt,omitempty"`
	LTE         *float64 `yaml:"lte,omitempty" json:"lte,omitempty"`
	Type        string   `yaml:"type,omitempty" json:"type,omitempty"`
}

// Failure describes a single failed assertion in compact machine/agent-friendly form.
type Failure struct {
	Check    string `json:"check"`
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
}

func (f Failure) String() string {
	return fmt.Sprintf("%s: expect %s, got %s", f.Check, f.Expected, f.Actual)
}

// Evaluate checks meta and body against spec and returns all failures (empty = PASS).
func Evaluate(spec Spec, meta store.EntryMeta, body []byte) []Failure {
	var fails []Failure

	if spec.Status != nil {
		if !matchStatus(spec.Status, meta.StatusCode) {
			fails = append(fails, Failure{
				Check:    "status",
				Expected: fmt.Sprint(spec.Status),
				Actual:   strconv.Itoa(meta.StatusCode),
			})
		}
	}

	if spec.MaxMs > 0 && meta.Timings.TotalMs > spec.MaxMs {
		fails = append(fails, Failure{
			Check:    "max_ms",
			Expected: fmt.Sprintf("<=%dms", spec.MaxMs),
			Actual:   fmt.Sprintf("%dms", meta.Timings.TotalMs),
		})
	}

	if len(spec.Headers) > 0 {
		hKeys := make([]string, 0, len(spec.Headers))
		for k := range spec.Headers {
			hKeys = append(hKeys, k)
		}
		sort.Strings(hKeys)
		for _, k := range hKeys {
			want := spec.Headers[k]
			vals := meta.Headers.Values(k)
			if len(vals) == 0 {
				fails = append(fails, Failure{
					Check:    "header." + strings.ToLower(k),
					Expected: strconv.Quote(want),
					Actual:   "<missing>",
				})
				continue
			}
			if want == "" {
				continue
			}
			got := strings.Join(vals, ", ")
			if !strings.Contains(strings.ToLower(got), strings.ToLower(want)) {
				fails = append(fails, Failure{
					Check:    "header." + strings.ToLower(k),
					Expected: strconv.Quote(want),
					Actual:   strconv.Quote(got),
				})
			}
		}
	}

	if len(spec.Contains) > 0 || len(spec.NotContains) > 0 {
		bodyStr := string(body)
		for _, sub := range spec.Contains {
			if !strings.Contains(bodyStr, sub) {
				fails = append(fails, Failure{
					Check:    "contains",
					Expected: strconv.Quote(sub),
					Actual:   "not found",
				})
			}
		}
		for _, sub := range spec.NotContains {
			if strings.Contains(bodyStr, sub) {
				fails = append(fails, Failure{
					Check:    "not_contains",
					Expected: "absent " + strconv.Quote(sub),
					Actual:   "found",
				})
			}
		}
	}

	if len(spec.JSON) > 0 {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		var root any
		if err := dec.Decode(&root); err != nil {
			fails = append(fails, Failure{
				Check:    "json",
				Expected: "valid JSON",
				Actual:   err.Error(),
			})
			return fails
		}
		for _, jc := range spec.JSON {
			fails = append(fails, evalJSONCheck(root, jc)...)
		}
	}

	return fails
}

func evalJSONCheck(root any, jc JSONCheck) []Failure {
	val, err := shrink.EvalPath(root, jc.Path)
	exists := err == nil

	if jc.Exists != nil {
		if *jc.Exists && !exists {
			return []Failure{{Check: jc.Path, Expected: "exists", Actual: "missing"}}
		}
		if !*jc.Exists && exists {
			return []Failure{{Check: jc.Path, Expected: "absent", Actual: formatActual(val)}}
		}
		if !*jc.Exists {
			return nil
		}
	}

	if err != nil {
		return []Failure{{Check: jc.Path, Expected: "present", Actual: err.Error()}}
	}

	var fails []Failure
	if jc.Type != "" {
		gotType := jsonTypeName(val)
		wantType := strings.ToLower(strings.TrimSpace(jc.Type))
		if wantType == "boolean" {
			wantType = "bool"
		}
		if !strings.EqualFold(gotType, wantType) {
			fails = append(fails, Failure{
				Check:    jc.Path + ".type",
				Expected: jc.Type,
				Actual:   gotType,
			})
		}
	}

	if jc.Equals != nil {
		if !jsonEqual(val, jc.Equals) {
			fails = append(fails, Failure{
				Check:    jc.Path,
				Expected: formatActual(jc.Equals),
				Actual:   formatActual(val),
			})
		}
	}

	if jc.NotEquals != nil {
		if jsonEqual(val, jc.NotEquals) {
			fails = append(fails, Failure{
				Check:    jc.Path,
				Expected: "!= " + formatActual(jc.NotEquals),
				Actual:   formatActual(val),
			})
		}
	}

	if jc.Contains != "" {
		if val == nil {
			fails = append(fails, Failure{
				Check:    jc.Path,
				Expected: "contains " + strconv.Quote(jc.Contains),
				Actual:   "null",
			})
		} else {
			s := valueAsText(val)
			if !strings.Contains(s, jc.Contains) {
				fails = append(fails, Failure{
					Check:    jc.Path,
					Expected: "contains " + strconv.Quote(jc.Contains),
					Actual:   strconv.Quote(s),
				})
			}
		}
	}

	if jc.NotContains != "" && val != nil {
		s := valueAsText(val)
		if strings.Contains(s, jc.NotContains) {
			fails = append(fails, Failure{
				Check:    jc.Path,
				Expected: "not_contains " + strconv.Quote(jc.NotContains),
				Actual:   strconv.Quote(s),
			})
		}
	}

	if jc.Matches != "" {
		re, rErr := regexp.Compile(jc.Matches)
		if rErr != nil {
			fails = append(fails, Failure{
				Check:    jc.Path + ".matches",
				Expected: "valid regex",
				Actual:   rErr.Error(),
			})
		} else {
			s := valueAsText(val)
			if !re.MatchString(s) {
				fails = append(fails, Failure{
					Check:    jc.Path + ".matches",
					Expected: "/" + jc.Matches + "/",
					Actual:   strconv.Quote(s),
				})
			}
		}
	}

	if jc.GT != nil || jc.GTE != nil || jc.LT != nil || jc.LTE != nil {
		num, ok := toFloat(val)
		if !ok {
			fails = append(fails, Failure{
				Check:    jc.Path,
				Expected: "number",
				Actual:   jsonTypeName(val),
			})
		} else {
			if jc.GT != nil && !(num > *jc.GT) {
				fails = append(fails, Failure{Check: jc.Path, Expected: fmt.Sprintf(">%g", *jc.GT), Actual: formatActual(val)})
			}
			if jc.GTE != nil && !(num >= *jc.GTE) {
				fails = append(fails, Failure{Check: jc.Path, Expected: fmt.Sprintf(">=%g", *jc.GTE), Actual: formatActual(val)})
			}
			if jc.LT != nil && !(num < *jc.LT) {
				fails = append(fails, Failure{Check: jc.Path, Expected: fmt.Sprintf("<%g", *jc.LT), Actual: formatActual(val)})
			}
			if jc.LTE != nil && !(num <= *jc.LTE) {
				fails = append(fails, Failure{Check: jc.Path, Expected: fmt.Sprintf("<=%g", *jc.LTE), Actual: formatActual(val)})
			}
		}
	}

	if jc.Length != nil || jc.MinLength != nil || jc.MaxLength != nil {
		n, ok := valueLen(val)
		if !ok {
			fails = append(fails, Failure{
				Check:    jc.Path + ".length",
				Expected: "sized value",
				Actual:   jsonTypeName(val),
			})
		} else {
			if jc.Length != nil && n != *jc.Length {
				fails = append(fails, Failure{
					Check:    jc.Path + ".length",
					Expected: strconv.Itoa(*jc.Length),
					Actual:   strconv.Itoa(n),
				})
			}
			if jc.MinLength != nil && n < *jc.MinLength {
				fails = append(fails, Failure{
					Check:    jc.Path + ".length",
					Expected: fmt.Sprintf(">=%d", *jc.MinLength),
					Actual:   strconv.Itoa(n),
				})
			}
			if jc.MaxLength != nil && n > *jc.MaxLength {
				fails = append(fails, Failure{
					Check:    jc.Path + ".length",
					Expected: fmt.Sprintf("<=%d", *jc.MaxLength),
					Actual:   strconv.Itoa(n),
				})
			}
		}
	}
	return fails
}

func valueAsText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case map[string]any, []any:
		if b, err := json.Marshal(x); err == nil {
			return string(b)
		}
	}
	return fmt.Sprint(v)
}

func formatActual(v any) string {
	if v == nil {
		return "null"
	}
	return fmt.Sprint(v)
}

func matchStatus(want any, got int) bool {
	switch v := want.(type) {
	case int:
		return got == v
	case int64:
		return int64(got) == v
	case float64:
		return got == int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int64(got) == n
		}
	case []any:
		for _, el := range v {
			if matchStatus(el, got) {
				return true
			}
		}
		return false
	case []int:
		for _, el := range v {
			if got == el {
				return true
			}
		}
		return false
	case string:
		s := strings.TrimSpace(strings.ToLower(v))
		if len(s) == 3 && strings.HasSuffix(s, "xx") && s[0] >= '1' && s[0] <= '5' {
			base := int(s[0]-'0') * 100
			return got >= base && got < base+100
		}
		if loStr, hiStr, ok := strings.Cut(s, ".."); ok {
			lo, err1 := strconv.Atoi(strings.TrimSpace(loStr))
			hi, err2 := strconv.Atoi(strings.TrimSpace(hiStr))
			if err1 == nil && err2 == nil {
				return got >= lo && got <= hi
			}
		}
		if n, err := strconv.Atoi(s); err == nil {
			return got == n
		}
	}
	return false
}

func jsonTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "bool"
	case string:
		return "string"
	case json.Number, float64, int, int64, uint64:
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return fmt.Sprintf("%T", v)
	}
}

func jsonEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	// Exact int64 comparison first to avoid float64 precision loss above 2^53 (Snowflake IDs, etc.).
	if ia, ok := toInt64(a); ok {
		if ib, ok := toInt64(b); ok {
			return ia == ib
		}
	}
	if na, ok := toFloat(a); ok {
		if nb, ok := toFloat(b); ok {
			return na == nb
		}
		return false
	}
	if _, ok := toFloat(b); ok {
		return false
	}
	switch va := a.(type) {
	case string:
		vb, ok := b.(string)
		return ok && va == vb
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	default:
		return reflect.DeepEqual(a, b)
	}
}

func toInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case json.Number:
		i, err := x.Int64()
		return i, err == nil
	}
	return 0, false
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}

func valueLen(v any) (int, bool) {
	switch x := v.(type) {
	case []any:
		return len(x), true
	case map[string]any:
		return len(x), true
	case string:
		return utf8.RuneCountInString(x), true
	default:
		return 0, false
	}
}
