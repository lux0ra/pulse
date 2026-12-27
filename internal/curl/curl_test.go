package curl

import (
	"strings"
	"testing"
)

func TestParseCurlAndRedactExport(t *testing.T) {
	cmd := `curl -X POST 'https://api.example.com/v1/items' \
  -H 'Authorization: Bearer secret_token_123456' \
  -H 'Content-Type: application/json' \
  -d '{"name":"Pulse"}'`

	p, err := Parse(cmd)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if p.Method != "POST" || p.URL != "https://api.example.com/v1/items" || p.Body != `{"name":"Pulse"}` {
		t.Fatalf("unexpected parsed result: %+v", p)
	}

	pulseCmd := p.ToPulseCommand()
	if strings.Contains(pulseCmd, "secret_token_123456") {
		t.Fatalf("secret leaked in ToPulseCommand: %s", pulseCmd)
	}
	if !strings.Contains(pulseCmd, "pulse post") {
		t.Fatalf("unexpected pulse command: %s", pulseCmd)
	}

	y, err := p.ToYAML("create-item")
	if err != nil || strings.Contains(y, "secret_token_123456") || !strings.Contains(y, "name: create-item") {
		t.Fatalf("unexpected YAML: %s (err=%v)", y, err)
	}
}
