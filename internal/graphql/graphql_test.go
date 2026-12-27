package graphql

import (
	"strings"
	"testing"
)

func TestCompactIntrospection(t *testing.T) {
	raw := []byte(`{"data":{"__schema":{"queryType":{"name":"Query"},"types":[
		{"kind":"OBJECT","name":"__Schema","fields":[{"name":"types","type":{"kind":"LIST","ofType":{"name":"__Type"}}}]},
		{"kind":"OBJECT","name":"Query","fields":[{"name":"user","args":[{"name":"id","type":{"kind":"NON_NULL","ofType":{"name":"ID"}}}],"type":{"name":"User"}}]}
	]}}}`)

	out, err := CompactIntrospection(raw)
	if err != nil {
		t.Fatalf("CompactIntrospection failed: %v", err)
	}
	if strings.Contains(out, "__Schema") || !strings.Contains(out, "user(id:ID!):User") {
		t.Fatalf("unexpected compact GraphQL schema:\n%s", out)
	}
}
