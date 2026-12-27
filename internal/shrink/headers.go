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

var signalHeaderPrefixes = []string{
	"x-ratelimit-",
	"ratelimit-",
	"x-request-id",
	"x-correlation-id",
	"x-trace-id",
	"access-control-",
}

var signalHeaderExact = map[string]bool{
	"location":            true,
	"retry-after":         true,
	"www-authenticate":    true,
	"allow":               true,
	"link":                true,
	"etag":                true,
	"content-disposition": true,
	"deprecation":         true,
	"sunset":              true,
	"x-total-count":       true,
	"x-next-page":         true,
	"x-next-cursor":       true,
	"x-error-code":        true,
	"set-cookie":          true, // already redacted to [REDACTED], signals cookie presence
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
		if mode == HeadersAll || isSignalHeader(lk, val) {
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
	for _, p := range signalHeaderPrefixes {
		if strings.HasPrefix(lowerKey, p) {
			return true
		}
	}
	// Surface cache-control only if non-trivial (e.g. max-age or no-store on debugging).
	if lowerKey == "cache-control" && strings.Contains(strings.ToLower(val), "no-store") {
		return true
	}
	return false
}
