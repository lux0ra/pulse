package shrink

import (
	"strings"
	"testing"
)

func TestPickArrayFilterOperatorsAndNestedFields(t *testing.T) {
	// Realistic Warframe Market style payload!
	raw := `{
		"data": [
			{"id":"o1","type":"sell","platinum":45,"user":{"ingameName":"TennoA","status":"ingame"}},
			{"id":"o2","type":"sell","platinum":80,"user":{"ingameName":"TennoB","status":"ingame"}},
			{"id":"o3","type":"buy","platinum":30,"user":{"ingameName":"TennoC","status":"ingame"}},
			{"id":"o4","type":"sell","platinum":40,"user":{"ingameName":"TennoD","status":"offline"}},
			{"id":"o5","type":"sell","platinum":50,"user":{"ingameName":"ShadowTenno","status":"ingame"}}
		]
	}`

	// 1. Multi-condition filter + nested field + numeric comparison + nested projection
	got, err := Pick(strings.NewReader(raw), `.data[type=sell,user.status=ingame,platinum<=50].{platinum,user.ingameName}`)
	if err != nil {
		t.Fatalf("Pick filter: %v", err)
	}
	arr, ok := got.([]any)
	if !ok || len(arr) != 2 {
		t.Fatalf("expected 2 matching orders, got %#v", got)
	}
	table := FormatPickedCompact(arr)
	if !strings.Contains(table, "TennoA") || !strings.Contains(table, "ShadowTenno") || strings.Contains(table, "TennoB") || strings.Contains(table, "TennoD") {
		t.Fatalf("unexpected filtered table:\n%s", table)
	}

	// 2. Substring match ~= (case-insensitive) + !=
	got2, err := Pick(strings.NewReader(raw), `.data[user.ingameName~=shadow,type!=buy].id`)
	if err != nil {
		t.Fatalf("Pick ~=: %v", err)
	}
	arr2, ok := got2.([]any)
	if !ok || len(arr2) != 1 || arr2[0] != "o5" {
		t.Fatalf("expected [o5], got %#v", got2)
	}
}
