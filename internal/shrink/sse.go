package shrink

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// SummarizeSSE coalesces Server-Sent Events (text/event-stream) in streaming fashion.
// It detects common LLM streaming deltas (OpenAI/Anthropic/generic) and assembles the text,
// saving 80-95% tokens vs raw chunk dumps.
func SummarizeSSE(r io.Reader) string {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 16*1024), 1024*1024)

	var (
		events     int
		assembled  strings.Builder
		eventTypes = make(map[string]int)
		curEvent   string
		firstData  string
		lastData   string
		errors     []string
	)

	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			continue
		}
		events++
		evName := curEvent
		if evName == "" {
			evName = "message"
		}
		eventTypes[evName]++
		if firstData == "" {
			firstData = data
		}
		lastData = data

		if delta, errMsg := extractStreamDelta(data); errMsg != "" {
			if len(errors) < 3 {
				errors = append(errors, errMsg)
			}
		} else if delta != "" && assembled.Len() < 8192 {
			assembled.WriteString(delta)
		}
		curEvent = ""
	}

	var out strings.Builder
	fmt.Fprintf(&out, "sse: %d events", events)
	if len(eventTypes) > 1 || (len(eventTypes) == 1 && eventTypes["message"] == 0) {
		var parts []string
		for k, v := range eventTypes {
			parts = append(parts, fmt.Sprintf("%s=%d", k, v))
		}
		out.WriteString(" (" + strings.Join(parts, ", ") + ")")
	}
	if len(errors) > 0 {
		out.WriteString("\nerrors: " + strings.Join(errors, "; "))
	}
	if assembled.Len() > 0 {
		out.WriteString("\nassembled: " + strings.TrimSpace(assembled.String()))
	} else if firstData != "" {
		out.WriteString("\nfirst: " + collapseString(firstData))
		if lastData != "" && lastData != firstData {
			out.WriteString("\nlast: " + collapseString(lastData))
		}
	}
	return out.String()
}

// SummarizeNDJSON folds newline-delimited JSON streams into a schema + first/last samples.
func SummarizeNDJSON(r io.Reader) string {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 16*1024), 1024*1024)

	rootSchema := newSchemaNode()
	var (
		lines  int
		first  string
		last   string
		errMsg string
	)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		lines++
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		var hints []string
		capture := lines == 1
		val, _, _, err := parseStreamValue(dec, rootSchema, 0, capture, &hints, "")
		if err != nil {
			continue
		}
		if lines == 1 {
			first = formatCompactValue(val, 0)
		}
		if len(hints) > 0 && errMsg == "" {
			errMsg = strings.Join(hints, "; ")
		}
		last = string(line)
	}
	var out strings.Builder
	fmt.Fprintf(&out, "ndjson[%d]: %s", lines, rootSchema.format(0))
	if errMsg != "" {
		out.WriteString("\nerror: " + errMsg)
	}
	if first != "" {
		out.WriteString("\nfirst: " + first)
	}
	if lines > 1 && last != "" {
		if sum, err := SummarizeJSONStream(strings.NewReader(last)); err == nil && sum.Sample != "" {
			out.WriteString("\nlast: " + sum.Sample)
		}
	}
	return out.String()
}

func extractStreamDelta(raw string) (delta string, errMsg string) {
	if !strings.HasPrefix(raw, "{") {
		return "", ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return "", ""
	}
	if e, ok := obj["error"]; ok && e != nil {
		b, _ := json.Marshal(e)
		return "", string(b)
	}
	// OpenAI style: {"choices":[{"delta":{"content":"..."}}]}
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok {
			if d, ok := c0["delta"].(map[string]any); ok {
				if content, ok := d["content"].(string); ok {
					return content, ""
				}
			}
		}
	}
	// Anthropic style: {"delta":{"text":"..."}}
	if d, ok := obj["delta"].(map[string]any); ok {
		if txt, ok := d["text"].(string); ok {
			return txt, ""
		}
	}
	// Generic: {"text":"..."} or {"token":"..."}
	if txt, ok := obj["text"].(string); ok {
		return txt, ""
	}
	if tok, ok := obj["token"].(string); ok {
		return tok, ""
	}
	return "", ""
}
