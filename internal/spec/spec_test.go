package spec

import (
	"strings"
	"testing"
)

func TestOpenAPIParseFilterAndCollectionGen(t *testing.T) {
	raw := []byte(`{
		"openapi": "3.0.0",
		"info": {"title": "Orders API", "version": "1.2"},
		"servers": [{"url": "https://api.orders.test"}],
		"components": {
			"schemas": {
				"Order": {
					"type": "object",
					"properties": {
						"id": {"type": "integer"},
						"total": {"type": "number"},
						"status": {"type": "string"}
					}
				}
			}
		},
		"paths": {
			"/orders": {
				"get": {
					"summary": "List orders",
					"parameters": [{"name": "limit", "in": "query"}],
					"responses": {"200": {"content": {"application/json": {"schema": {"type": "array", "items": {"$ref": "#/components/schemas/Order"}}}}}}
				},
				"post": {
					"summary": "Create order",
					"requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Order"}}}},
					"responses": {"201": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Order"}}}}}
				}
			},
			"/health": {
				"get": {"summary": "Health check"}
			}
		}
	}`)

	doc, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(doc.Endpoints) != 3 {
		t.Fatalf("expected 3 endpoints, got %d", len(doc.Endpoints))
	}
	eps := doc.Filter("orders", "")
	if len(eps) != 2 {
		t.Fatalf("expected 2 filtered endpoints, got %d", len(eps))
	}
	out := doc.FormatCompact(eps, true)
	if !strings.Contains(out, "POST   /orders") || !strings.Contains(out, "[]{id:integer") {
		t.Fatalf("unexpected compact spec output:\n%s", out)
	}
	y, err := doc.ToCollection(eps)
	if err != nil || !strings.Contains(y, "base_url: https://api.orders.test") {
		t.Fatalf("unexpected generated collection:\n%s (err=%v)", y, err)
	}
}
