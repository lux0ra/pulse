package load

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLoadRunAndOneLineSummary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	rep, err := Run(context.Background(), Options{
		URL:         srv.URL,
		Requests:    20,
		Concurrency: 4,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if rep.Succeeded != 20 || rep.Errors != 0 {
		t.Fatalf("expected 20 ok / 0 err, got %+v", rep)
	}
	line := rep.FormatOneLine()
	if !strings.HasPrefix(line, "load: 20 reqs · 20 ok · 0 err") {
		t.Fatalf("unexpected 1-line summary: %s", line)
	}
}
