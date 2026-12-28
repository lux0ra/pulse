package spec

import (
	"strings"
	"testing"
)

func TestGenerateCollectionFromOpenAPI3(t *testing.T) {
	raw := []byte(`{
		"openapi": "3.0.3",
		"info": {"title": "Petstore API", "version": "1.0.0"},
		"servers": [{"url": "https://pets.example.com/v1"}],
		"components": {
			"securitySchemes": {"bearerAuth": {"type": "http", "scheme": "bearer"}},
			"schemas": {
				"NewPet": {
					"type": "object",
					"properties": {
						"name": {"type": "string", "example": "Milo"},
						"age": {"type": "integer"},
						"id": {"type": "string", "readOnly": true}
					}
				}
			}
		},
		"paths": {
			"/pets": {
				"get": {
					"operationId": "listPets",
					"responses": {"200": {"description": "ok"}}
				},
				"post": {
					"operationId": "createPet",
					"requestBody": {
						"content": {
							"application/json": {
								"schema": {"$ref": "#/components/schemas/NewPet"}
							}
						}
					},
					"responses": {"201": {"description": "created"}}
				}
			},
			"/pets/{petId}": {
				"get": {
					"operationId": "getPet",
					"responses": {"200": {"description": "ok"}}
				}
			}
		}
	}`)

	col, err := GenerateCollection(raw, "", "")
	if err != nil {
		t.Fatalf("GenerateCollection: %v", err)
	}
	if col.Name != "Petstore API" || col.BaseURL != "https://pets.example.com/v1" {
		t.Fatalf("unexpected collection metadata: %+v", col)
	}
	if col.Headers["Authorization"] != "Bearer {{API_TOKEN}}" {
		t.Fatalf("expected Authorization placeholder header, got %+v", col.Headers)
	}
	if len(col.Requests) != 3 {
		t.Fatalf("expected 3 requests, got %d", len(col.Requests))
	}

	// Verify POST step got synthesized body (excluding readOnly id) and assert status 201!
	var postFound, paramFound bool
	for _, r := range col.Requests {
		if r.Method == "POST" {
			postFound = true
			if r.Assert == nil || r.Assert.Status != 201 {
				t.Fatalf("expected assert status 201 on POST, got %+v", r.Assert)
			}
			bodyMap, ok := r.Body.(map[string]any)
			if !ok {
				t.Fatalf("expected map body, got %T (%v)", r.Body, r.Body)
			}
			if bodyMap["name"] != "Milo" || bodyMap["age"] != 1 {
				t.Fatalf("unexpected synthesized body: %+v", bodyMap)
			}
			if _, hasRO := bodyMap["id"]; hasRO {
				t.Fatalf("readOnly field 'id' should be omitted from request body")
			}
		}
		if strings.Contains(r.URL, "{{petId}}") {
			paramFound = true
		}
	}
	if !postFound || !paramFound {
		t.Fatalf("expected POST step and {{petId}} URL conversion: %+v", col.Requests)
	}

	y, err := MarshalCollectionYAML(col)
	if err != nil || !strings.Contains(string(y), "status: 201") {
		t.Fatalf("unexpected YAML output (err=%v):\n%s", err, y)
	}
}
