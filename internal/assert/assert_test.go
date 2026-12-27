package assert

import (
	"testing"

	"github.com/lux0ra/pulse/internal/store"
)

func TestAuditAssertPrecisionTypesAndNullExists(t *testing.T) {
	body := []byte(`{"id":9007199254740993,"count":123,"active":true,"deleted_at":null}`)
	meta := store.EntryMeta{StatusCode: 200}

	tr := true
	// 1. 64-bit integer precision: 9007199254740993 != 9007199254740992
	fails := Evaluate(Spec{
		JSON: []JSONCheck{{Path: "$.id", Equals: int64(9007199254740992)}},
	}, meta, body)
	if len(fails) == 0 {
		t.Fatalf("expected int64 precision mismatch to fail")
	}
	fails = Evaluate(Spec{
		JSON: []JSONCheck{{Path: "$.id", Equals: int64(9007199254740993)}},
	}, meta, body)
	if len(fails) != 0 {
		t.Fatalf("expected exact int64 match to pass, got %+v", fails)
	}

	// 2. Strict JSON type equality: 123 != "123"
	fails = Evaluate(Spec{
		JSON: []JSONCheck{{Path: "$.count", Equals: "123"}},
	}, meta, body)
	if len(fails) == 0 {
		t.Fatalf("expected number 123 != string \"123\"")
	}

	// 3. exists: true passes on present null field; contains fails on null; type: boolean passes on bool.
	fails = Evaluate(Spec{
		JSON: []JSONCheck{
			{Path: "$.deleted_at", Exists: &tr},
			{Path: "$.active", Type: "boolean"},
		},
	}, meta, body)
	if len(fails) != 0 {
		t.Fatalf("expected null exists and type:boolean to pass, got %+v", fails)
	}

	fails = Evaluate(Spec{
		JSON: []JSONCheck{{Path: "$.deleted_at", Contains: "nil"}},
	}, meta, body)
	if len(fails) == 0 {
		t.Fatalf("expected contains:'nil' on JSON null to fail")
	}
}
