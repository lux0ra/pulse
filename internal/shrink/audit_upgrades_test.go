package shrink

import (
	"bytes"
	"strings"
	"testing"

	"github.com/lux0ra/pulse/internal/store"
)

func TestAuditShrinkUpgrades(t *testing.T) {
	// 1. Dynamic JSON map collapses to map[N]{...}
	var mb strings.Builder
	mb.WriteString("{")
	for i := 0; i < 12; i++ {
		if i > 0 {
			mb.WriteByte(',')
		}
		mb.WriteString(`"usr_` + string(rune('a'+i)) + `":{"id":1,"name":"Alice"}`)
	}
	mb.WriteString("}")
	sum, err := SummarizeJSONStream(strings.NewReader(mb.String()))
	if err != nil {
		t.Fatalf("SummarizeJSONStream map: %v", err)
	}
	if !strings.HasPrefix(sum.Schema, "map[12]{") {
		t.Fatalf("expected map[12]{...}, got %q", sum.Schema)
	}

	// 2. {"err": 0, "data": "ok"} does NOT trigger false ErrorHint
	sum2, err := SummarizeJSONStream(strings.NewReader(`{"err":0,"data":"ok"}`))
	if err != nil {
		t.Fatal(err)
	}
	if sum2.ErrorHint != "" {
		t.Fatalf("expected empty ErrorHint for err=0, got %q", sum2.ErrorHint)
	}

	// 3. UTF-8 BOM + NDJSON auto-detect
	bomJSON := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"id":1}`)...)
	aBom, err := Analyze(store.EntryMeta{ContentType: "application/json"}, bytes.NewReader(bomJSON), Options{})
	if err != nil || aBom.Kind != "json" {
		t.Fatalf("UTF-8 BOM JSON failed: kind=%q err=%v", aBom.Kind, err)
	}
	nd := "{\"id\":1}\n{\"id\":2}\n{\"id\":3}\n"
	aND, err := Analyze(store.EntryMeta{ContentType: "text/plain"}, strings.NewReader(nd), Options{})
	if err != nil || aND.Kind != "ndjson" || !strings.Contains(aND.Text, "ndjson[3]") {
		t.Fatalf("NDJSON auto-detect failed: kind=%q text=%q err=%v", aND.Kind, aND.Text, err)
	}

	// 4. --pick: slice typo returns error, project all-miss returns error, left-most operator & numeric equality
	sample := `{"items":[{"id":1,"price":100.0,"url":"https://x?a=1&b>=2"},{"id":2,"price":50,"url":"ok"}]}`
	if _, err := Pick(strings.NewReader(sample), ".items[0:2].nmae"); err == nil {
		t.Fatalf("expected error on slice field typo")
	}
	if _, err := Pick(strings.NewReader(sample), ".items[0:2].{emial,roel}"); err == nil {
		t.Fatalf("expected error on all-missing projection")
	}
	v1, err := Pick(strings.NewReader(sample), `.items[price=100].id`)
	if err != nil || FormatPickedCompact(v1) != "[1]" {
		t.Fatalf("numeric equality [price=100] vs 100.0 failed: v=%v err=%v", v1, err)
	}
	v2, err := Pick(strings.NewReader(sample), `.items[url=https://x?a=1&b>=2].id`)
	if err != nil || FormatPickedCompact(v2) != "[1]" {
		t.Fatalf("left-most operator filter failed: v=%v err=%v", v2, err)
	}

	// 5. --dom preserves <title>, csrf meta, __NEXT_DATA__ hint, semantic class over Tailwind, and doesn't fold th+td
	htmlDoc := `<html><head><title>Shop</title><meta name="csrf-token" content="tok123"><script id="__NEXT_DATA__">{"props":{}}</script></head>` +
		`<body><div class="flex items-center justify-between gap-4 product-card"><input type="hidden" name="_token" value="abc"></div>` +
		`<table><tr><th>Name</th><th>Price</th></tr><tr><td>A</td><td>10</td></tr><tr><td>B</td><td>20</td></tr></table></body></html>`
	dom := HTMLToDOM(strings.NewReader(htmlDoc), 4000)
	for _, want := range []string{`title "Shop"`, `csrf-token`, `script#__NEXT_DATA__`, `product-card`, `value="abc"`, `th "Name"`, `th "Price"`, `td "A"`, `td "10"`} {
		if !strings.Contains(dom, want) {
			t.Fatalf("--dom missing %q:\n%s", want, dom)
		}
	}

	// 6. SSE OpenAI Responses API & Gemini
	sse := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello \"}\n\ndata: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"world\"}]}}]}\n\n"
	if got := SummarizeSSE(strings.NewReader(sse)); !strings.Contains(got, "assembled: Hello world") {
		t.Fatalf("SSE 2026 formats failed: %q", got)
	}

	// 7. Diff: timing difference doesn't break Same=true; ID-keyed prepend diff stays tiny
	mA := store.EntryMeta{ID: "r_1", StatusCode: 200, BodySize: 10, SHA256: "abc", Timings: store.Timings{TotalMs: 12}}
	mB := store.EntryMeta{ID: "r_2", StatusCode: 200, BodySize: 10, SHA256: "abc", Timings: store.Timings{TotalMs: 45}}
	dSame, err := Diff(mA, nil, mB, nil)
	if err != nil || !dSame.Same {
		t.Fatalf("expected Same=true despite timing delta, got %+v", dSame)
	}
	arrA := `{"items":[{"id":1,"name":"A"},{"id":2,"name":"B"}]}`
	arrB := `{"items":[{"id":3,"name":"C"},{"id":1,"name":"A"},{"id":2,"name":"B"}]}`
	dPrepend, err := Diff(
		store.EntryMeta{ID: "r_1", StatusCode: 200, BodySize: int64(len(arrA))}, strings.NewReader(arrA),
		store.EntryMeta{ID: "r_2", StatusCode: 200, BodySize: int64(len(arrB))}, strings.NewReader(arrB),
	)
	if err != nil || len(dPrepend.BodyDiffs) != 2 { // length + 1 added item
		t.Fatalf("expected compact ID-keyed prepend diff (2 lines), got %d: %v", len(dPrepend.BodyDiffs), dPrepend.BodyDiffs)
	}
}
