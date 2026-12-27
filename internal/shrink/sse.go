package shrink

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

const maxStreamLineBytes = 4 * 1024 * 1024

// readLineBounded reads one newline-delimited line up to maxBytes, draining any excess
// instead of aborting the whole stream with bufio.ErrTooLong.
func readLineBounded(br *bufio.Reader, maxBytes int) ([]byte, bool, error) {
	var line []byte
	truncated := false
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 && !truncated {
			rem := maxBytes - len(line)
			if len(frag) > rem {
				line = append(line, frag[:rem]...)
				truncated = true
			} else {
				line = append(line, frag...)
			}
		}
		if err == nil {
			break
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(line) == 0 {
				return nil, false, io.EOF
			}
			break
		}
		return line, truncated, err
	}
	line = bytes.TrimRight(line, "\r\n")
	return line, truncated, nil
}

// SummarizeSSE coalesces Server-Sent Events (text/event-stream) in streaming fashion.
// It detects common LLM streaming deltas (OpenAI/Anthropic/generic) and assembles the text,
// saving 80-95% tokens vs raw chunk dumps.
func SummarizeSSE(r io.Reader) string {
	br := bufio.NewReaderSize(r, 32*1024)

	var (
		events     int
		assembled  strings.Builder
		eventTypes = make(map[string]int)
		curEvent   string
		curData    []string
		firstData  string
		lastData   string
		errMsgs    []string
	)

	dispatch := func() {
		if len(curData) == 0 {
			curEvent = ""
			return
		}
		data := strings.Join(curData, "\n")
		curData = curData[:0]
		evName := curEvent
		curEvent = ""
		if data == "[DONE]" {
			return
		}
		events++
		if evName == "" {
			evName = "message"
		}
		eventTypes[evName]++
		if firstData == "" {
			firstData = data
		}
		lastData = data

		if delta, errMsg := extractStreamDelta(data); errMsg != "" {
			if len(errMsgs) < 3 {
				errMsgs = append(errMsgs, errMsg)
			}
		} else if delta != "" && assembled.Len() < 8192 {
			assembled.WriteString(delta)
		}
	}

	for {
		rawLine, _, err := readLineBounded(br, maxStreamLineBytes)
		if err != nil && errors.Is(err, io.EOF) {
			break
		}
		line := string(rawLine)
		if line == "" {
			dispatch()
		} else if strings.HasPrefix(line, ":") {
			// SSE comment line; ignore.
		} else if strings.HasPrefix(line, "event:") {
			curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			d := strings.TrimPrefix(line, "data:")
			d = strings.TrimPrefix(d, " ")
			curData = append(curData, d)
		}
		if err != nil {
			break
		}
	}
	dispatch()

	var out strings.Builder
	fmt.Fprintf(&out, "sse: %d events", events)
	if len(eventTypes) > 1 || (len(eventTypes) == 1 && eventTypes["message"] == 0) {
		keys := make([]string, 0, len(eventTypes))
		for k := range eventTypes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%d", k, eventTypes[k]))
		}
		out.WriteString(" (" + strings.Join(parts, ", ") + ")")
	}
	if len(errMsgs) > 0 {
		out.WriteString("\nerrors: " + strings.Join(errMsgs, "; "))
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
	br := bufio.NewReaderSize(r, 32*1024)

	rootSchema := newSchemaNode()
	var (
		lines     int
		first     string
		last      string
		errMsg    string
		truncated int
	)
	for {
		rawLine, trunc, err := readLineBounded(br, maxStreamLineBytes)
		if err != nil && errors.Is(err, io.EOF) {
			break
		}
		line := bytes.TrimSpace(rawLine)
		if len(line) > 0 {
			lines++
			if trunc {
				truncated++
			} else {
				dec := json.NewDecoder(bytes.NewReader(line))
				dec.UseNumber()
				var hints []string
				capture := first == ""
				val, _, _, decErr := parseStreamValue(dec, rootSchema, 0, capture, &hints, "")
				if decErr == nil {
					if first == "" {
						first = formatCompactValue(val, 0)
					}
					if len(hints) > 0 && errMsg == "" {
						errMsg = strings.Join(hints, "; ")
					}
					last = string(line)
				}
			}
		}
		if err != nil {
			break
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "ndjson[%d]: %s", lines, rootSchema.format(0))
	if truncated > 0 {
		fmt.Fprintf(&out, " (%d oversized lines skipped)", truncated)
	}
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
