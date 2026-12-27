package agent

import (
	"strings"
	"testing"

	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/store"
)

func TestFormatResponseOmitsRedundantSchemaOnSmallJSON(t *testing.T) {
	meta := store.EntryMeta{
		ID:          "r_small1",
		Status:      "200 OK",
		StatusCode:  200,
		BodySize:    297,
		ContentType: "application/json",
	}
	analysis := &shrink.Analysis{
		Kind:   "json",
		Schema: "{args: {from: str, hello: str}, method: str}",
		Sample: `{args={from="pulse", hello="world"}, method="GET"}`,
	}

	out := FormatResponse(meta, analysis, FormatOptions{MaxTokens: 400})
	if strings.Contains(out, "schema:") {
		t.Fatalf("expected redundant schema line to be omitted on small complete JSON, got:\n%s", out)
	}
	if strings.Contains(out, "sample:") {
		t.Fatalf("expected sample prefix to be omitted when schema is omitted, got:\n%s", out)
	}
	if !strings.Contains(out, `{args={from="pulse", hello="world"}, method="GET"}`) {
		t.Fatalf("expected sample content to be present, got:\n%s", out)
	}
}

func TestFormatResponseKeepsSchemaOnFoldedOrLargeJSON(t *testing.T) {
	meta := store.EntryMeta{
		ID:          "r_large1",
		Status:      "200 OK",
		StatusCode:  200,
		BodySize:    420,
		ContentType: "application/json",
	}
	analysis := &shrink.Analysis{
		Kind:   "json",
		Schema: "[{id: int, name: str}] (len=10)",
		Sample: `[{id=1, name="a"}, ...+9]`,
	}

	out := FormatResponse(meta, analysis, FormatOptions{MaxTokens: 400})
	if !strings.Contains(out, "schema: [{id: int, name: str}] (len=10)") {
		t.Fatalf("expected schema line on folded JSON array, got:\n%s", out)
	}
	if !strings.Contains(out, `sample: [{id=1, name="a"}, ...+9]`) {
		t.Fatalf("expected sample line on folded JSON array, got:\n%s", out)
	}
}
