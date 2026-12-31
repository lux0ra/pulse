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
	return SummarizeSSELimit(r, 0)
}

// SummarizeSSELimit coalesces up to maxEvents SSE events (0 = unlimited) so infinite live streams
// stop cleanly once the requested event budget is reached.
func SummarizeSSELimit(r io.Reader, maxEvents int) string {
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = bufio.NewReaderSize(r, 32*1024)
	}

	var (
		events     int
		assembled  strings.Builder
		eventTypes = make(map[string]int)
		curEvent   string
		curData    []string
		firstData  string
		lastData   string
		errMsgs    []string
		reachedCap bool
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
		if maxEvents > 0 && events >= maxEvents {
			reachedCap = true
		}
	}

	for !reachedCap {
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
		if err != nil || reachedCap {
			break
		}
	}
	if !reachedCap {
		dispatch()
	}

	var out strings.Builder
	if reachedCap {
		fmt.Fprintf(&out, "sse: %d events (stopped at --max-events)", events)
	} else {
		fmt.Fprintf(&out, "sse: %d events", events)
	}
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

// SummarizeNDJSONLimit folds up to maxEvents NDJSON lines (0 = unlimited).
func SummarizeNDJSONLimit(r io.Reader, maxEvents int) string {
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = bufio.NewReaderSize(r, 32*1024)
	}

	rootSchema := newSchemaNode()
	var (
		lines      int
		first      string
		lastBuf    []byte
		errMsg     string
		truncated  int
		reachedCap bool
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
					lastBuf = append(lastBuf[:0], line...)
				}
			}
			if maxEvents > 0 && lines >= maxEvents {
				reachedCap = true
				break
			}
		}
		if err != nil {
			break
		}
	}
	var out strings.Builder
	if reachedCap {
		fmt.Fprintf(&out, "ndjson[%d, capped]: %s", lines, rootSchema.format(0))
	} else {
		fmt.Fprintf(&out, "ndjson[%d]: %s", lines, rootSchema.format(0))
	}
	if truncated > 0 {
		fmt.Fprintf(&out, " (%d oversized lines skipped)", truncated)
	}
	if errMsg != "" {
		out.WriteString("\nerror: " + errMsg)
	}
	if first != "" {
		out.WriteString("\nfirst: " + first)
	}
	if lines > 1 && len(lastBuf) > 0 {
		if sum, err := SummarizeJSONStream(bytes.NewReader(lastBuf)); err == nil && sum.Sample != "" {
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
	// OpenAI Responses API style: {"type":"response.output_text.delta","delta":"..."}
	if ds, ok := obj["delta"].(string); ok && ds != "" {
		return ds, ""
	}
	// OpenAI Chat Completions style: {"choices":[{"delta":{"content":"..."|"reasoning_content":"..."|"tool_calls":[...]}}]}
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok {
			if d, ok := c0["delta"].(map[string]any); ok {
				if content, ok := d["content"].(string); ok && content != "" {
					return content, ""
				}
				if rc, ok := d["reasoning_content"].(string); ok && rc != "" {
					return rc, ""
				}
				if tc, ok := d["tool_calls"].([]any); ok && len(tc) > 0 {
					if b, err := json.Marshal(tc); err == nil {
						return string(b), ""
					}
				}
			}
		}
	}
	// Anthropic style: {"delta":{"text":"..."|"thinking":"..."|"partial_json":"..."}}
	if d, ok := obj["delta"].(map[string]any); ok {
		for _, k := range []string{"text", "thinking", "partial_json"} {
			if txt, ok := d[k].(string); ok && txt != "" {
				return txt, ""
			}
		}
	}
	// Gemini style: {"candidates":[{"content":{"parts":[{"text":"..."}]}}]}
	if cands, ok := obj["candidates"].([]any); ok && len(cands) > 0 {
		if c0, ok := cands[0].(map[string]any); ok {
			if content, ok := c0["content"].(map[string]any); ok {
				if parts, ok := content["parts"].([]any); ok && len(parts) > 0 {
					var sb strings.Builder
					for _, p := range parts {
						if pm, ok := p.(map[string]any); ok {
							if txt, ok := pm["text"].(string); ok {
								sb.WriteString(txt)
							}
						}
					}
					if sb.Len() > 0 {
						return sb.String(), ""
					}
				}
			}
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
