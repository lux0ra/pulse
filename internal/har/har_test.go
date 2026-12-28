package har

import (
	"strings"
	"testing"
)

func TestHARConvertFiltersNoiseAndMasksSecrets(t *testing.T) {
	raw := []byte(`{
		"log": {
			"version": "1.2",
			"entries": [
				{
					"request": {
						"method": "GET",
						"url": "https://api.myapp.io/static/bundle.js",
						"headers": []
					},
					"response": {"status": 200, "content": {"mimeType": "application/javascript"}}
				},
				{
					"request": {
						"method": "OPTIONS",
						"url": "https://api.myapp.io/v1/login",
						"headers": []
					},
					"response": {"status": 204, "content": {"mimeType": ""}}
				},
				{
					"request": {
						"method": "POST",
						"url": "https://www.google-analytics.com/g/collect",
						"headers": []
					},
					"response": {"status": 204, "content": {"mimeType": ""}}
				},
				{
					"request": {
						"method": "POST",
						"url": "https://api.myapp.io/v1/login?api_key=raw_secret_key_123",
						"headers": [
							{"name": ":authority", "value": "api.myapp.io"},
							{"name": "sec-ch-ua", "value": "Chromium"},
							{"name": "User-Agent", "value": "Mozilla/5.0"},
							{"name": "Authorization", "value": "Bearer eyJverysecretjwt"},
							{"name": "Content-Type", "value": "application/json"}
						],
						"postData": {
							"mimeType": "application/json",
							"text": "{\"email\":\"u@test.io\",\"password\":\"supersecret123\"}"
						}
					},
					"response": {"status": 200, "content": {"mimeType": "application/json"}}
				},
				{
					"request": {
						"method": "GET",
						"url": "https://api.myapp.io/v1/profile",
						"headers": [
							{"name": "Cookie", "value": "session=secret_cookie_val"},
							{"name": "Accept", "value": "application/json"}
						]
					},
					"response": {"status": 200, "content": {"mimeType": "application/json"}}
				}
			]
		}
	}`)

	res, err := Convert(raw, Options{Name: "MyApp Flow"})
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	if res.Imported != 2 || res.Skipped != 3 {
		t.Fatalf("expected 2 imported & 3 skipped, got imported=%d skipped=%d", res.Imported, res.Skipped)
	}
	if res.Collection.BaseURL != "https://api.myapp.io" {
		t.Fatalf("expected factored base_url https://api.myapp.io, got %q", res.Collection.BaseURL)
	}

	y, err := MarshalYAML(res.Collection)
	if err != nil {
		t.Fatalf("MarshalYAML: %v", err)
	}
	ys := string(y)
	for _, leaked := range []string{"raw_secret_key_123", "eyJverysecretjwt", "supersecret123", "secret_cookie_val", "sec-ch-ua", "User-Agent"} {
		if strings.Contains(ys, leaked) {
			t.Fatalf("secret or browser noise %q leaked into YAML:\n%s", leaked, ys)
		}
	}
	for _, want := range []string{"Bearer {{BEARER_TOKEN}}", "{{PASSWORD}}", "{{COOKIE}}", "{{API_KEY}}", "{{base_url}}/v1/profile"} {
		if !strings.Contains(ys, want) {
			t.Fatalf("expected %q in YAML:\n%s", want, ys)
		}
	}
}
