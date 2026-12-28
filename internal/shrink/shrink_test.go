package shrink

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/lux0ra/pulse/internal/store"
)

func TestSummarizeJSONStreamFoldingAndBlobs(t *testing.T) {
	items := make([]map[string]any, 100)
	for i := 0; i < 100; i++ {
		items[i] = map[string]any{
			"id":     i + 1,
			"name":   fmt.Sprintf("User %d", i+1),
			"active": i%2 == 0,
			"avatar": "data:image/png;base64," + strings.Repeat("A", 2048),
		}
	}
	payload := map[string]any{
		"total":       100,
		"next_cursor": "cur_42",
		"items":       items,
	}
	raw, _ := json.Marshal(payload)

	sum, err := SummarizeJSONStream(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("SummarizeJSONStream: %v", err)
	}
	if !strings.Contains(sum.Schema, "items:[100]{") {
		t.Fatalf("expected folded array count in schema, got: %s", sum.Schema)
	}
	if !strings.Contains(sum.Sample, "<data-uri:image/png,") {
		t.Fatalf("expected data-uri collapse in sample, got: %s", sum.Sample)
	}
	if EstimateTokens(sum.Schema+sum.Sample) >= EstimateTokens(string(raw))/20 {
		t.Fatalf("expected >95%% token reduction, raw=%d summary=%d",
			EstimateTokens(string(raw)), EstimateTokens(sum.Schema+sum.Sample))
	}
}

func TestPickExpressions(t *testing.T) {
	raw := `{"total":3,"users":[{"id":1,"email":"a@x.io","role":"admin"},{"id":2,"email":"b@x.io","role":"user"},{"id":3,"email":"c@x.io","role":"user"}]}`

	v, err := Pick(strings.NewReader(raw), ".users[0:2].{id,email}")
	if err != nil {
		t.Fatalf("Pick failed: %v", err)
	}
	b, _ := json.Marshal(v)
	if !strings.Contains(string(b), `"email":"a@x.io"`) || strings.Contains(string(b), `"role"`) || strings.Contains(string(b), `"c@x.io"`) {
		t.Fatalf("unexpected pick projection: %s", b)
	}

	v2, err := Pick(strings.NewReader(raw), "$.users[*].id")
	if err != nil {
		t.Fatalf("Pick wildcard failed: %v", err)
	}
	b2, _ := json.Marshal(v2)
	if string(b2) != "[1,2,3]" {
		t.Fatalf("expected [1,2,3], got %s", b2)
	}

	// Nested paths inside projection: .[0:2].{id,name,company.name}
	nested := `[{"id":1,"name":"Leanne","company":{"name":"Romaguera-Crona"}},{"id":2,"name":"Ervin","company":{"name":"Deckow-Crist"}}]`
	v3, err := Pick(strings.NewReader(nested), ".[0:2].{id,name,company.name}")
	if err != nil {
		t.Fatalf("Pick nested projection failed: %v", err)
	}
	tbl := FormatPickedCompact(v3)
	if !strings.Contains(tbl, "company.name") || !strings.Contains(tbl, "Romaguera-Crona") || !strings.Contains(tbl, "Deckow-Crist") {
		t.Fatalf("expected nested company.name in table output, got:\n%s", tbl)
	}
}

func TestHTMLToMarkdownStripsNoise(t *testing.T) {
	doc := `<!doctype html><html><head><title>502 Bad Gateway</title><style>body{color:red}</style><script>alert(1)</script></head>
	<body><nav>Home Pricing Docs</nav><main><h1>502 Bad Gateway</h1><p>Upstream server timed out.</p></main><footer>Copyright 2026</footer></body></html>`

	md := HTMLToMarkdown(strings.NewReader(doc), 502, 1000)
	if strings.Contains(md, "alert(1)") || strings.Contains(md, "color:red") || strings.Contains(md, "Pricing") || strings.Contains(md, "Copyright") {
		t.Fatalf("HTML noise leaked into markdown: %s", md)
	}
	if !strings.Contains(md, "502 Bad Gateway") || !strings.Contains(md, "Upstream server timed out.") {
		t.Fatalf("missing signal content: %s", md)
	}
}

func TestSummarizeSSE(t *testing.T) {
	sse := "data: {\"choices\":[{\"delta\":{\"content\":\"Hello \"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"Pulse!\"}}]}\n\n" +
		"data: [DONE]\n\n"
	out := SummarizeSSE(strings.NewReader(sse))
	if !strings.Contains(out, "sse: 2 events") || !strings.Contains(out, "assembled: Hello Pulse!") {
		t.Fatalf("unexpected SSE summary: %s", out)
	}
}

func TestSemanticDiff(t *testing.T) {
	metaA := store.EntryMeta{ID: "r_1", StatusCode: 500, BodySize: 30, Headers: http.Header{"X-Ratelimit-Remaining": []string{"10"}}}
	metaB := store.EntryMeta{ID: "r_2", StatusCode: 200, BodySize: 40, Headers: http.Header{"X-Ratelimit-Remaining": []string{"9"}}}
	bodyA := `{"user":{"role":"viewer","name":"Ada"},"items":[1,2]}`
	bodyB := `{"user":{"role":"admin","name":"Ada"},"items":[1,2,3]}`

	d, err := Diff(metaA, strings.NewReader(bodyA), metaB, strings.NewReader(bodyB))
	if err != nil {
		t.Fatalf("Diff failed: %v", err)
	}
	txt := FormatDiff(d)
	if !strings.Contains(txt, "status: 500 -> 200") ||
		!strings.Contains(txt, `~ $.user.role: "viewer" -> "admin"`) ||
		!strings.Contains(txt, "~ $.items.length: 2 -> 3") {
		t.Fatalf("unexpected diff output:\n%s", txt)
	}
}

func TestFilterHeadersSignalOnly(t *testing.T) {
	h := http.Header{
		"Cf-Ray":                        []string{"12345-FRA"},
		"X-Amz-Request-Id":              []string{"abc"},
		"Server":                        []string{"cloudflare"},
		"X-Ratelimit-Remaining":         []string{"42"},
		"X-Ratelimit-Limit":             []string{"60"},
		"Location":                      []string{"/v2/items"},
		"Access-Control-Allow-Origin":   []string{"*"},
		"Access-Control-Expose-Headers": []string{"ETag, Link, Location, X-GitHub-Request-Id"},
	}
	kept, omitted := FilterHeaders(h, HeadersSignal)
	if len(kept) != 3 || omitted != 5 {
		t.Fatalf("expected 3 kept / 5 omitted, got %d / %d (%+v)", len(kept), omitted, kept)
	}
}

func TestTabularPickEnumsAndStackFolding(t *testing.T) {
	// 1. Enum inference in schema
	enumJSON := `{"items":[{"id":1,"status":"active"},{"id":2,"status":"paused"},{"id":3,"status":"active"}]}`
	sum, err := SummarizeJSONStream(strings.NewReader(enumJSON))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sum.Schema, `"active"|"paused"`) {
		t.Fatalf("expected enum values in schema, got: %s", sum.Schema)
	}

	// 2. Tabular --pick saves tokens on arrays of flat objects
	val, err := Pick(strings.NewReader(enumJSON), ".items[*].{id,status}")
	if err != nil {
		t.Fatal(err)
	}
	tbl := FormatPickedCompact(val)
	if !strings.HasPrefix(tbl, "id | status\n1 | active\n2 | paused") {
		t.Fatalf("expected compact table, got:\n%s", tbl)
	}

	// 3. Stack trace folding keeps project frames and drops framework noise
	stack := "Error: db pool exhausted\n" +
		"    at queryUser (/app/src/users.ts:42:11)\n" +
		"    at Layer.handle (/app/node_modules/express/lib/router/layer.js:95:5)\n" +
		"    at next (/app/node_modules/express/lib/router/route.js:144:13)\n" +
		"    at processTicks (node:internal/modules/cjs/loader.js:110:5)\n" +
		"    at handleRequest (/app/src/handler.ts:18:3)\n" + strings.Repeat(" ", 40)
	folded := foldStackTrace(stack)
	if strings.Contains(folded, "node_modules/") || !strings.Contains(folded, "users.ts:42") || !strings.Contains(folded, "framework frames omitted") {
		t.Fatalf("unexpected folded stack: %s", folded)
	}
}

func TestHTMLToDOMFoldsRepeatedCardsAndKeepsSelectors(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<!doctype html><html><head><style>.x{color:red}</style><script>window.track()</script></head><body>`)
	b.WriteString(`<main id="catalog"><h1 class="page-title">Catalog</h1><ul class="products">`)
	for i := 1; i <= 48; i++ {
		fmt.Fprintf(&b, `<li class="product-card" data-sku="SKU-%d"><a class="product-link" href="/p/%d">Product #%d</a><span class="price">$%d.99</span><img class="thumb" src="/img/%d.webp"><svg><path d="M0 0h10"/></svg></li>`, i, i, i, 99+i, i)
	}
	b.WriteString(`</ul><nav class="pagination"><a class="next" href="/catalog?page=2">Next</a></nav></main></body></html>`)

	dom := HTMLToDOM(strings.NewReader(b.String()), 2000)
	if strings.Contains(dom, "window.track") || strings.Contains(dom, "<svg") || strings.Contains(dom, "color:red") {
		t.Fatalf("noise leaked into DOM skeleton:\n%s", dom)
	}
	for _, want := range []string{"main#catalog", "ul.products", "li.product-card[x48]", `data-sku="SKU-1"`, `a.product-link [href="/p/1"]`, "span.price", `a.next [href="/catalog?page=2"]`} {
		if !strings.Contains(dom, want) {
			t.Fatalf("expected %q in DOM skeleton, got:\n%s", want, dom)
		}
	}
}

func TestAuditShrinkRegressions(t *testing.T) {
	// 1. TruncateToTokens must terminate immediately on non-UTF-8 continuation bytes (0x80..0xBF).
	nonUTF8 := strings.Repeat("\x80\x9f\xbf", 40) + " tail"
	out, trunc := TruncateToTokens(nonUTF8, 10, "...")
	if !trunc || out == "" {
		t.Fatalf("expected truncation on non-UTF-8 payload, got trunc=%v out=%q", trunc, out)
	}

	// 2. GrepStream handles >1.2MB single-line minified JSON without bufio.ErrTooLong.
	hugeLine := `{"pad":"` + strings.Repeat("a", 1_200_000) + `","needle":"FOUND_ME_999"}`
	matches, total := GrepStream(strings.NewReader(hugeLine), "FOUND_ME_999", 5)
	if total != 1 || len(matches) != 1 || !strings.Contains(matches[0], "FOUND_ME_999") {
		t.Fatalf("GrepStream failed on >1MB line: total=%d matches=%v", total, matches)
	}

	// 3. HTMLToDOM works on valid HTML5 omitting </head>.
	html5 := `<!doctype html><html><head><title>Hi</title><meta charset="utf-8"><body><main id="app"><h1>Hello HTML5</h1></main></body></html>`
	dom := HTMLToDOM(strings.NewReader(html5), 2000)
	if !strings.Contains(dom, "main#app") || !strings.Contains(dom, "Hello HTML5") {
		t.Fatalf("HTMLToDOM dropped body on omitted </head>:\n%s", dom)
	}

	// 4. Semantic Diff detects array diffs past index 25 AND primitive type changes (42 vs "42").
	var arrA, arrB []int
	for i := 0; i < 30; i++ {
		arrA = append(arrA, i)
		arrB = append(arrB, i)
	}
	arrB[27] = 9999
	ba, _ := json.Marshal(map[string]any{"id": 42, "items": arrA})
	bb, _ := json.Marshal(map[string]any{"id": "42", "items": arrB})
	d, err := Diff(store.EntryMeta{ID: "r_a", StatusCode: 200}, bytes.NewReader(ba), store.EntryMeta{ID: "r_b", StatusCode: 200}, bytes.NewReader(bb))
	if err != nil {
		t.Fatal(err)
	}
	if d.Same {
		t.Fatalf("expected diff to detect type change and index 27 change, got Same=true")
	}
	joined := FormatDiff(d)
	if !strings.Contains(joined, "$.id") || !strings.Contains(joined, "first at [27]") {
		t.Fatalf("missing expected diffs:\n%s", joined)
	}
}

func TestGrepStreamCentersWindowAndFindsMultipleMatchesOnMinifiedLine(t *testing.T) {
	minifiedHead := "<head>" + strings.Repeat(`<link rel="preload" href="/asset.js">`, 40) +
		`<meta name="robots" content="index,follow">` +
		strings.Repeat(`<script src="/chunk.js"></script>`, 40) +
		`<meta name="robots-extra" content="noindex"></head>`
	matches, total := GrepStream(strings.NewReader(minifiedHead), "robots", 10)
	if total != 2 || len(matches) != 2 {
		t.Fatalf("expected 2 matches on single minified line, got total=%d matches=%v", total, matches)
	}
	if !strings.Contains(matches[0], `content="index,follow"`) || !strings.Contains(matches[1], `content="noindex"`) {
		t.Fatalf("expected ±80 char centered windows around each match, got: %v", matches)
	}
}
