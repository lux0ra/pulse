package postman

import (
	"strings"
	"testing"
)

func TestConvertPostmanV21CollectionAndEnvironment(t *testing.T) {
	colJSON := `{
		"info": { "name": "Demo API", "schema": "https://schema.getpostman.com/json/collection/v2.1.0/collection.json" },
		"variable": [
			{ "key": "base_url", "value": "https://api.example.com" },
			{ "key": "api_secret", "value": "super_secret_raw_123456" }
		],
		"auth": {
			"type": "bearer",
			"bearer": [{ "key": "token", "value": "raw_hardcoded_token_999" }]
		},
		"item": [
			{
				"name": "Users",
				"item": [
					{
						"name": "Create User",
						"request": {
							"method": "POST",
							"header": [
								{ "key": "X-Api-Key", "value": "raw_key_secret_888" },
								{ "key": "Accept", "value": "application/json" },
								{ "key": "X-Disabled", "value": "skip", "disabled": true }
							],
							"url": {
								"raw": "{{base_url}}/v1/users",
								"host": ["{{base_url}}"],
								"path": ["v1", "users"]
							},
							"body": {
								"mode": "raw",
								"raw": "{\"name\":\"Ada\"}"
							}
						},
						"event": [
							{
								"listen": "test",
								"script": { "exec": ["pm.test('ok', () => { pm.response.to.have.status(201); });"] }
							}
						]
					}
				]
			}
		]
	}`

	envJSON := `{
		"name": "Staging Env",
		"values": [
			{ "key": "base_url", "value": "https://staging.example.com", "enabled": true },
			{ "key": "AUTH_TOKEN", "value": "raw_env_secret_777", "enabled": true },
			{ "key": "disabled_var", "value": "nope", "enabled": false }
		]
	}`

	col, err := Convert([]byte(colJSON), []byte(envJSON))
	if err != nil {
		t.Fatalf("Convert failed: %v", err)
	}
	if col.Name != "Demo API" || col.BaseURL != "https://api.example.com" || col.Env != "staging-env" {
		t.Fatalf("unexpected collection meta: %+v", col)
	}
	if len(col.Requests) != 1 {
		t.Fatalf("expected 1 flattened request, got %d", len(col.Requests))
	}
	req := col.Requests[0]
	if req.Name != "Users/Create User" || req.Method != "POST" || req.URL != "{{base_url}}/v1/users" {
		t.Fatalf("unexpected converted request: %+v", req)
	}
	if req.Assert == nil || req.Assert.Status != 201 {
		t.Fatalf("expected status 201 extracted from pm.test, got %+v", req.Assert)
	}
	if _, hasDisabled := req.Headers["X-Disabled"]; hasDisabled {
		t.Fatalf("disabled header should be skipped")
	}

	out, err := ToYAML(col)
	if err != nil {
		t.Fatal(err)
	}
	// None of the raw secrets may appear in the generated YAML!
	for _, secret := range []string{"super_secret_raw_123456", "raw_hardcoded_token_999", "raw_key_secret_888", "raw_env_secret_777"} {
		if strings.Contains(out, secret) {
			t.Fatalf("raw secret %q leaked into converted YAML:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "Authorization: Bearer {{API_TOKEN}}") || !strings.Contains(out, "X-Api-Key: '{{X_API_KEY}}'") {
		t.Fatalf("expected placeholder redaction in YAML:\n%s", out)
	}
}
