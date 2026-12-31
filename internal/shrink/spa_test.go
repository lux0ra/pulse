package shrink

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lux0ra/pulse/internal/store"
)

func TestSPAExtractionNextRSCStateLinksFormsAndSSELimit(t *testing.T) {
	// 1. Next.js __NEXT_DATA__ + --pick composition
	nextHTML := `<!doctype html><html><head><title>Shop</title></head><body><div id="__next"></div>` +
		`<script id="__NEXT_DATA__" type="application/json">{"props":{"pageProps":{"items":[{"id":1,"title":"Keyboard","price":99},{"id":2,"title":"Mouse","price":49},{"id":3,"title":"Pad","price":19}]}}}</script></body></html>`
	an, err := Analyze(store.EntryMeta{ContentType: "text/html", URL: "https://shop.example/"}, strings.NewReader(nextHTML), Options{
		Extract: "next",
		Pick:    ".props.pageProps.items[0:2].{id,title}",
	})
	if err != nil || !strings.Contains(an.Picked, "[__NEXT_DATA__]") || !strings.Contains(an.Picked, "Keyboard") || strings.Contains(an.Picked, "Pad") {
		t.Fatalf("Next.js __NEXT_DATA__ extract+pick failed: an=%+v err=%v", an, err)
	}

	// 2. Next.js App Router RSC (`self.__next_f.push([1,"..."])`)
	rscHTML := `<!doctype html><html><body>` +
		`<script>self.__next_f.push([1,"1:{\"product\":\"Pulse Pro\",\"price\":0}\n2:{\"tags\":[\"cli\",\"mcp\"]}\n"])</script></body></html>`
	exRSC, err := ExtractSPA(strings.NewReader(rscHTML), "next")
	if err != nil || exRSC.Source != "next-rsc (__next_f)" || !strings.Contains(string(exRSC.JSONBytes), "Pulse Pro") {
		t.Fatalf("Next.js RSC extraction failed: ex=%+v err=%v", exRSC, err)
	}

	// 3. Remix JSON.parse hydration + SvelteKit + Pure CSR diagnostics
	remixHTML := `<html><body><script>window.__remixContext = JSON.parse("{\"routeData\":{\"root\":{\"user\":\"ada\"}}}");</script></body></html>`
	exRemix, err := ExtractSPA(strings.NewReader(remixHTML), "state")
	if err != nil || !strings.Contains(string(exRemix.JSONBytes), `"user":"ada"`) {
		t.Fatalf("Remix state extraction failed: ex=%+v err=%v", exRemix, err)
	}

	csrHTML := `<html><head><link rel="preload" as="fetch" href="/api/v1/feed"></head><body><div id="root"></div><script src="/assets/index.js"></script></body></html>`
	anCSR, err := Analyze(store.EntryMeta{ContentType: "text/html"}, strings.NewReader(csrHTML), Options{Extract: "auto"})
	if err != nil || !strings.Contains(anCSR.Text, "framework: react-csr") || !strings.Contains(anCSR.Text, "/api/v1/feed") || !strings.Contains(anCSR.Text, "/assets/index.js") {
		t.Fatalf("CSR diagnostics failed: an=%+v err=%v", anCSR, err)
	}

	// 4. Links (internal vs external) and Forms (with hidden CSRF)
	pageHTML := `<html><body>` +
		`<a href="/docs">Docs</a><a href="https://shop.example/pricing">Pricing</a><a href="https://github.com/lux0ra/pulse">GitHub</a>` +
		`<form method="post" action="/login"><input type="hidden" name="_csrf" value="tok123"><input type="email" name="email"><input type="password" name="pass"></form>` +
		`</body></html>`
	intLinks := ExtractHTMLLinks(strings.NewReader(pageHTML), "https://shop.example/home", "internal", 50)
	if !strings.Contains(intLinks, "https://shop.example/docs") || !strings.Contains(intLinks, "https://shop.example/pricing") || strings.Contains(intLinks, "github.com") {
		t.Fatalf("internal links failed:\n%s", intLinks)
	}
	extLinks := ExtractHTMLLinks(strings.NewReader(pageHTML), "https://shop.example/home", "external", 50)
	if !strings.Contains(extLinks, "https://github.com/lux0ra/pulse") || strings.Contains(extLinks, "/docs") {
		t.Fatalf("external links failed:\n%s", extLinks)
	}
	forms := ExtractHTMLForms(strings.NewReader(pageHTML), "https://shop.example/home")
	if !strings.Contains(forms, "POST https://shop.example/login") || !strings.Contains(forms, `_csrf(hidden="tok123")`) {
		t.Fatalf("forms extraction failed:\n%s", forms)
	}

	// 5. SummarizeSSELimit stops immediately after maxEvents on an infinite stream
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		for i := 0; i < 1000; i++ {
			if _, wErr := io.WriteString(pw, "data: {\"choices\":[{\"delta\":{\"content\":\"hi \"}}]}\n\n"); wErr != nil {
				return
			}
		}
	}()
	sseOut := SummarizeSSELimit(pr, 3)
	_ = pr.Close()
	if !strings.Contains(sseOut, "sse: 3 events (stopped at --max-events)") || !strings.Contains(sseOut, "assembled: hi hi hi") {
		t.Fatalf("SummarizeSSELimit failed: %q", sseOut)
	}

	// 6. SliceLines, TailLines & FormatSetCookies
	lines, tot := SliceLines(strings.NewReader("a\nb\nc\nd\ne\n"), 2, 4)
	if tot != 5 || len(lines) != 3 || lines[0] != "L2: b" || lines[2] != "L4: d" {
		t.Fatalf("SliceLines failed: tot=%d lines=%v", tot, lines)
	}
	tail, tot2 := TailLines(strings.NewReader("a\nb\nc\nd\ne\n"), 2)
	if tot2 != 5 || len(tail) != 2 || tail[0] != "L4: d" || tail[1] != "L5: e" {
		t.Fatalf("TailLines failed: tot=%d tail=%v", tot2, tail)
	}
	ck := FormatSetCookies(map[string][]string{"Set-Cookie": {"sid=secret; Path=/; HttpOnly; Secure; SameSite=Lax"}})
	if !strings.Contains(ck, "sid | Path=/; HttpOnly; Secure; SameSite=Lax") || strings.Contains(ck, "secret") {
		t.Fatalf("FormatSetCookies failed: %q", ck)
	}
}

func TestAuditShrinkFixes(t *testing.T) {
	// 1. Live <512B SSE stream through Analyze returns immediately at MaxEvents without blocking for 512 bytes
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, "data: {\"delta\":\"one \"}\n\ndata: {\"delta\":\"two\"}\n\n")
		// Keep pipe open intentionally (simulating live SSE stream!) until reader closes.
	}()
	done := make(chan *Analysis, 1)
	go func() {
		an, _ := Analyze(store.EntryMeta{ContentType: "text/event-stream"}, pr, Options{MaxEvents: 2})
		done <- an
	}()
	select {
	case an := <-done:
		_ = pr.Close()
		_ = pw.Close()
		if an == nil || !strings.Contains(an.Text, "sse: 2 events (stopped at --max-events)") || !strings.Contains(an.Text, "assembled: one two") {
			t.Fatalf("live <512B SSE Analyze failed: %+v", an)
		}
	case <-time.After(2 * time.Second):
		_ = pr.Close()
		_ = pw.Close()
		t.Fatal("Analyze stalled waiting for 512 bytes on live <512B SSE stream")
	}

	// 2. SummarizeNDJSONLimit stops cleanly at maxEvents on an infinite pipe
	npr, npw := io.Pipe()
	go func() {
		defer npw.Close()
		for i := 0; i < 1000; i++ {
			if _, err := io.WriteString(npw, "{\"id\":1,\"ok\":true}\n"); err != nil {
				return
			}
		}
	}()
	ndOut := SummarizeNDJSONLimit(npr, 3)
	_ = npr.Close()
	if !strings.Contains(ndOut, "ndjson[3, capped]:") {
		t.Fatalf("SummarizeNDJSONLimit failed: %q", ndOut)
	}

	// 3. SliceLines & TailLines bounded on >2MB single-line body
	bigLine := strings.Repeat("x", 2*1024*1024) + "\nsecond\n"
	sl, tot := SliceLines(strings.NewReader(bigLine), 1, 1)
	if tot != 2 || len(sl) != 1 || len(sl[0]) > 420 || !strings.HasSuffix(sl[0], "...") {
		t.Fatalf("SliceLines bounded failed: tot=%d len=%d", tot, len(sl))
	}
	tl, totT := TailLines(strings.NewReader(bigLine), 1)
	if totT != 2 || len(tl) != 1 || tl[0] != "L2: second" {
		t.Fatalf("TailLines bounded failed: tot=%d tl=%v", totT, tl)
	}

	// 4. Exact MatchCount + HasCount on JSON, HTML CSS, XML, links, forms
	anJSON, _ := Analyze(store.EntryMeta{ContentType: "application/json"}, strings.NewReader(`{"items":[1,2,3,4]}`), Options{Pick: ".items"})
	if !anJSON.HasCount || anJSON.MatchCount != 4 {
		t.Fatalf("expected JSON MatchCount=4, got %+v", anJSON)
	}
	anLinks, _ := Analyze(store.EntryMeta{ContentType: "text/html", URL: "https://ex.com/"}, strings.NewReader(`<a href="/a">A</a><a href="/b">B</a>`), Options{Links: true})
	if !anLinks.HasCount || anLinks.MatchCount != 2 {
		t.Fatalf("expected Links MatchCount=2, got %+v", anLinks)
	}

	// 5. FormatSetCookies strips ANSI & ExtractSPA handles ld+json; charset=utf-8
	ck := FormatSetCookies(map[string][]string{"Set-Cookie": {"sid\x1b[31m=val; Path=/\x1b[0m; HttpOnly"}})
	if strings.Contains(ck, "\x1b") {
		t.Fatalf("FormatSetCookies leaked ANSI: %q", ck)
	}
	exLD, err := ExtractSPA(strings.NewReader(`<script type="application/ld+json; charset=utf-8">{"@type":"Product","name":"Pulse"}</script>`), "ld+json")
	if err != nil || exLD.Source != "ld+json" || !strings.Contains(string(exLD.JSONBytes), `"Pulse"`) {
		t.Fatalf("ExtractSPA ld+json with charset failed: ex=%+v err=%v", exLD, err)
	}
}
