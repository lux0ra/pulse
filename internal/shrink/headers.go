package shrink

import (
	"net/http"
	"sort"
	"strings"
)

// HeaderMode controls how response headers are emitted.
type HeaderMode string

const (
	HeadersSignal HeaderMode = "signal"
	HeadersAll    HeaderMode = "all"
	HeadersNone   HeaderMode = "none"
)

// HeaderKV is a deterministic single header key/value entry.
type HeaderKV struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

const (
	maxSignalHeaderValLen     = 80
	maxSignalHeaderLongValLen = 160
)

var signalHeaderExact = map[string]bool{
	"location":                    true,
	"retry-after":                 true,
	"www-authenticate":            true,
	"allow":                       true,
	"link":                        true,
	"content-disposition":         true,
	"content-range":               true,
	"etag":                        true,
	"deprecation":                 true,
	"sunset":                      true,
	"x-ratelimit-remaining":       true,
	"x-ratelimit-reset":           true,
	"ratelimit-remaining":         true,
	"x-request-id":                true,
	"traceparent":                 true,
	"x-cache":                     true,
	"cf-cache-status":             true,
	"access-control-allow-origin": true,
	"x-total-count":               true,
	"x-next-page":                 true,
	"x-next-cursor":               true,
	"x-error-code":                true,
	"set-cookie":                  true, // already redacted to [REDACTED], signals cookie presence
}

// FilterHeaders returns sorted headers according to mode and the count of omitted headers.
func FilterHeaders(h http.Header, mode HeaderMode) ([]HeaderKV, int) {
	if len(h) == 0 || mode == HeadersNone {
		return nil, len(h)
	}
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var kept []HeaderKV
	omitted := 0
	for _, k := range keys {
		lk := strings.ToLower(k)
		val := strings.Join(h[k], ", ")
		if mode == HeadersAll {
			kept = append(kept, HeaderKV{Key: lk, Value: val})
			continue
		}
		if isSignalHeader(lk, val) {
			limit := maxSignalHeaderValLen
			if lk == "link" || lk == "location" || lk == "www-authenticate" {
				limit = maxSignalHeaderLongValLen
			}
			if len(val) > limit {
				val = safeUTF8Slice(val, limit-3) + "..."
			}
			kept = append(kept, HeaderKV{Key: lk, Value: val})
		} else {
			omitted++
		}
	}
	return kept, omitted
}

func isSignalHeader(lowerKey, val string) bool {
	if signalHeaderExact[lowerKey] {
		return true
	}
	if lowerKey == "cache-control" && strings.Contains(strings.ToLower(val), "no-store") {
		return true
	}
	return false
}
