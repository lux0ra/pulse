package graphql

import (
	"encoding/json"
	"fmt"
	"strings"
)

// IntrospectionQuery is a minimal GraphQL schema query fetching only user-facing types & fields.
const IntrospectionQuery = `{
  __schema {
    queryType { name }
    mutationType { name }
    types {
      kind
      name
      fields {
        name
        args { name type { name kind ofType { name kind } } }
        type { name kind ofType { name kind ofType { name kind } } }
      }
    }
  }
}`

// BuildPayload encodes a GraphQL request JSON body from query + optional variables JSON.
func BuildPayload(query, varsJSON string) ([]byte, error) {
	payload := map[string]any{"query": query}
	if strings.TrimSpace(varsJSON) != "" {
		var vars any
		if err := json.Unmarshal([]byte(varsJSON), &vars); err != nil {
			return nil, fmt.Errorf("invalid --vars JSON: %w", err)
		}
		payload["variables"] = vars
	}
	return json.Marshal(payload)
}

// CompactIntrospection shrinks a huge GraphQL __schema introspection response (often 50KB+)
// into a dense SDL-like map (~90-98% fewer tokens).
func CompactIntrospection(raw []byte) (string, error) {
	var resp struct {
		Data struct {
			Schema struct {
				QueryType    *struct{ Name string } `json:"queryType"`
				MutationType *struct{ Name string } `json:"mutationType"`
				Types        []struct {
					Kind   string `json:"kind"`
					Name   string `json:"name"`
					Fields []struct {
						Name string `json:"name"`
						Args []struct {
							Name string    `json:"name"`
							Type gqlTypeRef `json:"type"`
						} `json:"args"`
						Type gqlTypeRef `json:"type"`
					} `json:"fields"`
				} `json:"types"`
			} `json:"__schema"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString("graphql_schema:")
	for _, t := range resp.Data.Schema.Types {
		if strings.HasPrefix(t.Name, "__") || len(t.Fields) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s %s {", strings.ToLower(t.Kind), t.Name)
		fields := make([]string, 0, len(t.Fields))
		for _, f := range t.Fields {
			sig := f.Name
			if len(f.Args) > 0 {
				args := make([]string, 0, len(f.Args))
				for _, a := range f.Args {
					args = append(args, a.Name+":"+a.Type.format())
				}
				sig += "(" + strings.Join(args, ",") + ")"
			}
			sig += ":" + f.Type.format()
			fields = append(fields, sig)
		}
		b.WriteString(" " + strings.Join(fields, "; ") + " }")
	}
	return b.String(), nil
}

type gqlTypeRef struct {
	Kind   string      `json:"kind"`
	Name   string      `json:"name"`
	OfType *gqlTypeRef `json:"ofType"`
}

func (r gqlTypeRef) format() string {
	switch r.Kind {
	case "NON_NULL":
		if r.OfType != nil {
			return r.OfType.format() + "!"
		}
	case "LIST":
		if r.OfType != nil {
			return "[" + r.OfType.format() + "]"
		}
	}
	if r.Name != "" {
		return r.Name
	}
	return "any"
}
