package graphql

import (
	"encoding/json"
	"fmt"
	"strings"
)

// IntrospectionQuery is a minimal GraphQL schema query fetching user-facing types,
// input types, enums, and up to 6 levels of ofType wrapping (handling [Type!]!).
const IntrospectionQuery = `{
  __schema {
    queryType { name }
    mutationType { name }
    types {
      kind
      name
      enumValues { name }
      inputFields {
        name
        type { name kind ofType { name kind ofType { name kind ofType { name kind ofType { name kind } } } } }
      }
      fields {
        name
        args {
          name
          type { name kind ofType { name kind ofType { name kind ofType { name kind ofType { name kind } } } } }
        }
        type { name kind ofType { name kind ofType { name kind ofType { name kind ofType { name kind } } } } }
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
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
		Data struct {
			Schema struct {
				QueryType    *struct{ Name string } `json:"queryType"`
				MutationType *struct{ Name string } `json:"mutationType"`
				Types        []struct {
					Kind       string `json:"kind"`
					Name       string `json:"name"`
					EnumValues []struct {
						Name string `json:"name"`
					} `json:"enumValues"`
					InputFields []struct {
						Name string     `json:"name"`
						Type gqlTypeRef `json:"type"`
					} `json:"inputFields"`
					Fields []struct {
						Name string `json:"name"`
						Args []struct {
							Name string     `json:"name"`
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
	if len(resp.Errors) > 0 && len(resp.Data.Schema.Types) == 0 {
		msgs := make([]string, 0, len(resp.Errors))
		for _, e := range resp.Errors {
			if e.Message != "" {
				msgs = append(msgs, e.Message)
			}
		}
		return "", fmt.Errorf("graphql introspection error: %s", strings.Join(msgs, "; "))
	}

	var b strings.Builder
	b.WriteString("graphql_schema:")
	for _, t := range resp.Data.Schema.Types {
		if strings.HasPrefix(t.Name, "__") {
			continue
		}
		switch {
		case len(t.Fields) > 0:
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

		case len(t.InputFields) > 0:
			fmt.Fprintf(&b, "\ninput %s {", t.Name)
			fields := make([]string, 0, len(t.InputFields))
			for _, f := range t.InputFields {
				fields = append(fields, f.Name+":"+f.Type.format())
			}
			b.WriteString(" " + strings.Join(fields, "; ") + " }")

		case len(t.EnumValues) > 0:
			vals := make([]string, 0, len(t.EnumValues))
			for _, ev := range t.EnumValues {
				vals = append(vals, ev.Name)
			}
			fmt.Fprintf(&b, "\nenum %s { %s }", t.Name, strings.Join(vals, " | "))
		}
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
