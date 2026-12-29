package shrink

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lux0ra/pulse/internal/store"
)

func TestSummarizeCSVAndXML(t *testing.T) {
	// 1. Large CSV (100 rows) collapses to header + 4 sample rows + row count!
	var csvBuf strings.Builder
	csvBuf.WriteString("id,name,price,status\n")
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&csvBuf, "%d,Item %d,%.2f,active\n", i, i, float64(i)*1.5)
	}
	an, err := Analyze(store.EntryMeta{ContentType: "text/csv"}, strings.NewReader(csvBuf.String()), Options{MaxTokens: 400})
	if err != nil {
		t.Fatalf("Analyze CSV: %v", err)
	}
	if an.Kind != "csv" {
		t.Fatalf("expected kind=csv, got %q", an.Kind)
	}
	if !strings.Contains(an.Text, "csv: 100 rows × 4 cols") || !strings.Contains(an.Text, "...(+96 more rows)") {
		t.Fatalf("unexpected CSV summary:\n%s", an.Text)
	}

	// 2. RSS / Sitemap XML (50 items) folds repeated <item> into item[x50]!
	var xmlBuf strings.Builder
	xmlBuf.WriteString(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Pulse Blog</title>`)
	for i := 1; i <= 50; i++ {
		fmt.Fprintf(&xmlBuf, `<item id="%d"><title>Release %d</title><link>https://pulse.dev/%d</link></item>`, i, i, i)
	}
	xmlBuf.WriteString(`</channel></rss>`)

	anXML, err := Analyze(store.EntryMeta{ContentType: "application/rss+xml"}, strings.NewReader(xmlBuf.String()), Options{MaxTokens: 400})
	if err != nil {
		t.Fatalf("Analyze XML: %v", err)
	}
	if anXML.Kind != "xml" {
		t.Fatalf("expected kind=xml, got %q", anXML.Kind)
	}
	if !strings.Contains(anXML.Text, "item[x50]") || !strings.Contains(anXML.Text, "Pulse Blog") {
		t.Fatalf("unexpected XML summary:\n%s", anXML.Text)
	}
}
