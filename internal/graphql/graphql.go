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
    subscriptionType { name }
    types {
      kind
      name
      interfaces { name }
      possibleTypes { name }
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
				QueryType        *struct{ Name string } `json:"queryType"`
				MutationType     *struct{ Name string } `json:"mutationType"`
				SubscriptionType *struct{ Name string } `json:"subscriptionType"`
				Types            []struct {
					Kind          string `json:"kind"`
					Name          string `json:"name"`
					Interfaces    []struct{ Name string } `json:"interfaces"`
					PossibleTypes []struct{ Name string } `json:"possibleTypes"`
					EnumValues    []struct {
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
	var roots []string
	if resp.Data.Schema.QueryType != nil && resp.Data.Schema.QueryType.Name != "" {
		roots = append(roots, "query="+resp.Data.Schema.QueryType.Name)
	}
	if resp.Data.Schema.MutationType != nil && resp.Data.Schema.MutationType.Name != "" {
		roots = append(roots, "mutation="+resp.Data.Schema.MutationType.Name)
	}
	if resp.Data.Schema.SubscriptionType != nil && resp.Data.Schema.SubscriptionType.Name != "" {
		roots = append(roots, "subscription="+resp.Data.Schema.SubscriptionType.Name)
	}
	if len(roots) > 0 {
		b.WriteString(" (" + strings.Join(roots, ", ") + ")")
	}
	builtinScalars := map[string]bool{"String": true, "Int": true, "Float": true, "Boolean": true, "ID": true}
	var customScalars []string
	for _, t := range resp.Data.Schema.Types {
		if strings.HasPrefix(t.Name, "__") {
			continue
		}
		switch {
		case len(t.Fields) > 0:
			impl := ""
			if len(t.Interfaces) > 0 {
				ifaces := make([]string, 0, len(t.Interfaces))
				for _, inf := range t.Interfaces {
					ifaces = append(ifaces, inf.Name)
				}
				impl = " implements " + strings.Join(ifaces, "&")
			}
			fmt.Fprintf(&b, "\n%s %s%s {", strings.ToLower(t.Kind), t.Name, impl)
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

		case t.Kind == "UNION" && len(t.PossibleTypes) > 0:
			members := make([]string, 0, len(t.PossibleTypes))
			for _, pt := range t.PossibleTypes {
				members = append(members, pt.Name)
			}
			fmt.Fprintf(&b, "\nunion %s = %s", t.Name, strings.Join(members, " | "))

		case t.Kind == "SCALAR" && !builtinScalars[t.Name]:
			customScalars = append(customScalars, t.Name)
		}
	}
	if len(customScalars) > 0 {
		fmt.Fprintf(&b, "\nscalars: %s", strings.Join(customScalars, ", "))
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
