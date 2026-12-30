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

func TestGrepRegexAlternationAndHTMLMetaAndDOMHeadSEO(t *testing.T) {
	seoHTML := `<!doctype html><html lang="en"><head>` +
		`<title>Luxora — Portfolio</title>` +
		`<meta name="description" content="Systems engineer and CLI builder">` +
		`<meta name="robots" content="index, follow">` +
		`<link rel="canonical" href="https://luxora.lol/">` +
		`<link rel="alternate" hreflang="en" href="https://luxora.lol/en">` +
		`<link rel="alternate" hreflang="ru" href="https://luxora.lol/ru">` +
		`<meta property="og:title" content="Luxora">` +
		`<meta property="og:url" content="https://luxora.lol/">` +
		`<meta property="og:image" content="https://luxora.lol/og.png">` +
		`<meta name="twitter:card" content="summary_large_image">` +
		`<script type="application/ld+json">{"@context":"https://schema.org","@graph":[{"@type":"WebSite"},{"@type":"Person"}]}</script>` +
		`</head><body><main><h1>BODY_SENTINEL_ONLY</h1><p>Query https://luxora.lol/?a=1&b=2 and [unclosed</p></main></body></html>`

	// 1. Grep alternation `canonical|hreflang|og:url` works out of the box (RE2 regex)!
	matches, total := GrepStream(strings.NewReader(seoHTML), `canonical|hreflang|og:url`, 10)
	if total != 4 || len(matches) != 4 {
		t.Fatalf("expected 4 matches for canonical|hreflang|og:url (canonical + 2 hreflang + og:url), got total=%d matches=%v", total, matches)
	}

	// 2. Fixed-strings (-F) treats `canonical|hreflang` literally (0 matches)
	_, fixedTotal, err := GrepStreamWithOptions(strings.NewReader(seoHTML), `canonical|hreflang`, GrepOptions{MaxMatches: 10, Fixed: true})
	if err != nil || fixedTotal != 0 {
		t.Fatalf("expected 0 fixed matches for literal pipe, got total=%d err=%v", fixedTotal, err)
	}

	// 3. Strict regex (-E) rejects invalid regex, while auto-mode falls back to literal `[unclosed`
	if _, _, err := GrepStreamWithOptions(strings.NewReader(seoHTML), `[unclosed`, GrepOptions{Regex: true}); err == nil {
		t.Fatalf("expected error in strict regex mode for [unclosed")
	}
	if _, autoTotal := GrepStream(strings.NewReader(seoHTML), `[unclosed`, 5); autoTotal != 1 {
		t.Fatalf("expected auto-mode literal fallback for [unclosed, got %d", autoTotal)
	}

	// 4. Bare URL with `?` matches literally without regex escaping
	if _, urlTotal := GrepStream(strings.NewReader(seoHTML), `https://luxora.lol/?a=1&b=2`, 5); urlTotal != 1 {
		t.Fatalf("expected bare URL literal match, got %d", urlTotal)
	}

	// 5. HTMLToDOM includes full SEO <head> summary (title, canonical, robots, alternates, og, twitter)
	dom := HTMLToDOM(strings.NewReader(seoHTML), 4000)
	for _, want := range []string{
		`title "Luxora — Portfolio"`,
		`canonical "https://luxora.lol/"`,
		`robots "index, follow"`,
		`alternates [en="https://luxora.lol/en" ru="https://luxora.lol/ru"]`,
		`og: title="Luxora" url="https://luxora.lol/" image="https://luxora.lol/og.png"`,
		`twitter: card="summary_large_image"`,
	} {
		if !strings.Contains(dom, want) {
			t.Fatalf("--dom missing SEO head item %q:\n%s", want, dom)
		}
	}

	// 6. HTMLToMeta extracts full <head> SEO/OG/LD+JSON and stops before <body>
	metaOut := HTMLToMeta(strings.NewReader(seoHTML), 2400)
	for _, want := range []string{
		`meta:`,
		`lang: "en"`,
		`title: "Luxora — Portfolio"`,
		`description: "Systems engineer and CLI builder"`,
		`canonical: "https://luxora.lol/"`,
		`robots: "index, follow"`,
		`alternates: en="https://luxora.lol/en" · ru="https://luxora.lol/ru"`,
		`og:title: "Luxora"`,
		`og:url: "https://luxora.lol/"`,
		`og:image: "https://luxora.lol/og.png"`,
		`twitter:card: "summary_large_image"`,
		`ld+json: [WebSite, Person]`,
	} {
		if !strings.Contains(metaOut, want) {
			t.Fatalf("--meta missing %q:\n%s", want, metaOut)
		}
	}
	if strings.Contains(metaOut, "BODY_SENTINEL_ONLY") {
		t.Fatalf("--meta must stop at <body>, leaked body content:\n%s", metaOut)
	}

	// 7. Analyze with Meta:true on non-HTML returns helpful error hint
	an, err := Analyze(store.EntryMeta{ContentType: "application/json"}, strings.NewReader(`{"ok":true}`), Options{Meta: true})
	if err != nil || !strings.Contains(an.ErrorHint, "--meta is only supported for HTML") {
		t.Fatalf("expected non-HTML --meta error hint, got an=%+v err=%v", an, err)
	}
}

func TestPickHTMLCSSAndPickXMLSitemapAndRSS(t *testing.T) {
	htmlDoc := `<!doctype html><html><head>` +
		`<title>Portfolio</title>` +
		`<link rel="canonical" href="https://luxora.lol/">` +
		`<meta name="robots" content="index, follow">` +
		`<meta property="og:title" content="Luxora">` +
		`<meta property="og:url" content="https://luxora.lol/">` +
		`</head><body><main><h1>Hello</h1><p class="lead">Intro text</p>` +
		`<ul class="products"><li><a class="product-link" href="/p/1">Alpha</a></li><li><a class="product-link" href="/p/2">Beta</a></li></ul>` +
		`</main></body></html>`

	// 1. Comma-separated CSS selectors with descendant + attribute match
	got, err := PickHTML(strings.NewReader(htmlDoc), `head link[rel=canonical], head meta[name=robots]`)
	if err != nil {
		t.Fatalf("PickHTML failed: %v", err)
	}
	if !strings.Contains(got, `link [rel="canonical" href="https://luxora.lol/"]`) || !strings.Contains(got, `meta [name="robots" content="index, follow"]`) {
		t.Fatalf("unexpected PickHTML canonical+robots:\n%s", got)
	}

	// 2. Prefix attribute selector + @attr / ::text extractors + combinators (>, +)
	ogOut, err := PickHTML(strings.NewReader(htmlDoc), `meta[property^=og:]`)
	if err != nil || !strings.Contains(ogOut, `og:title`) || !strings.Contains(ogOut, `og:url`) {
		t.Fatalf("PickHTML og prefix failed: %v\n%s", err, ogOut)
	}
	hrefs, err := PickHTML(strings.NewReader(htmlDoc), `ul.products a.product-link@href`)
	if err != nil || hrefs != "/p/1\n/p/2" {
		t.Fatalf("PickHTML @href failed: %q (err=%v)", hrefs, err)
	}
	lead, err := PickHTML(strings.NewReader(htmlDoc), `main > h1 + p.lead::text`)
	if err != nil || lead != "Intro text" {
		t.Fatalf("PickHTML > and + ::text failed: %q (err=%v)", lead, err)
	}

	// 3. Analyze integrates PickHTML cleanly
	anHTML, err := Analyze(store.EntryMeta{ContentType: "text/html"}, strings.NewReader(htmlDoc), Options{Pick: `link[rel=canonical]@href`})
	if err != nil || anHTML.Picked != "https://luxora.lol/" {
		t.Fatalf("Analyze HTML pick failed: an=%+v err=%v", anHTML, err)
	}

	// 4. XML sitemap projection: loc, url.loc, //loc, url.{loc,lastmod}, slices, and Atom link@href
	sitemap := `<?xml version="1.0" encoding="UTF-8"?>` +
		`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` +
		`<url><loc>https://luxora.lol/</loc><lastmod>2026-12-30</lastmod></url>` +
		`<url><loc>https://luxora.lol/license/</loc><lastmod>2026-12-29</lastmod></url>` +
		`<url><loc>https://luxora.lol/projects/</loc><lastmod>2026-12-28</lastmod></url>` +
		`</urlset>`

	locs, err := PickXML(strings.NewReader(sitemap), "loc")
	if err != nil || strings.Count(locs, "https://luxora.lol/") != 3 {
		t.Fatalf("PickXML loc failed: %q (err=%v)", locs, err)
	}
	locs2, err := PickXML(strings.NewReader(sitemap), ".url[0:2].loc")
	if err != nil || locs2 != "https://luxora.lol/\nhttps://luxora.lol/license/" {
		t.Fatalf("PickXML slice failed: %q (err=%v)", locs2, err)
	}
	tbl, err := PickXML(strings.NewReader(sitemap), "url.{loc,lastmod}")
	if err != nil || !strings.Contains(tbl, "loc | lastmod") || !strings.Contains(tbl, "https://luxora.lol/license/ | 2026-12-29") {
		t.Fatalf("PickXML table failed: %q (err=%v)", tbl, err)
	}

	atom := `<?xml version="1.0"?><feed><entry><title>Post 1</title><link rel="alternate" href="https://luxora.lol/p1"/></entry></feed>`
	atomLink, err := PickXML(strings.NewReader(atom), "entry.link@href")
	if err != nil || atomLink != "https://luxora.lol/p1" {
		t.Fatalf("PickXML @href failed: %q (err=%v)", atomLink, err)
	}

	anXML, err := Analyze(store.EntryMeta{ContentType: "application/xml"}, strings.NewReader(sitemap), Options{Pick: "//loc"})
	if err != nil || strings.Count(anXML.Picked, "https://luxora.lol/") != 3 {
		t.Fatalf("Analyze XML pick failed: an=%+v err=%v", anXML, err)
	}
}
