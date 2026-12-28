package collection

import (
	"encoding/xml"
	"strings"
	"testing"

	"github.com/lux0ra/pulse/internal/assert"
)

func TestFormatJUnitXML(t *testing.T) {
	rep := &RunReport{
		Collection: "Checkout API",
		Total:      2,
		Passed:     1,
		Failed:     1,
		DurationMs: 250,
		Steps: []StepResult{
			{Name: "get-cart", Passed: true, DurationMs: 100},
			{
				Name:       "submit-order",
				Passed:     false,
				DurationMs: 150,
				Failures: []assert.Failure{
					{Check: "status", Expected: "201", Actual: "500"},
				},
			},
		},
	}

	raw, err := FormatJUnit([]*RunReport{rep})
	if err != nil {
		t.Fatalf("FormatJUnit: %v", err)
	}
	xmlStr := string(raw)
	if !strings.HasPrefix(xmlStr, "<?xml") {
		t.Fatalf("missing XML header:\n%s", xmlStr)
	}

	var parsed junitTestSuites
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("invalid JUnit XML: %v\n%s", err, xmlStr)
	}
	if parsed.Tests != 2 || parsed.Failures != 1 || len(parsed.Suites) != 1 || len(parsed.Suites[0].Cases) != 2 {
		t.Fatalf("unexpected parsed JUnit: %+v", parsed)
	}
	if parsed.Suites[0].Cases[1].Failure == nil || !strings.Contains(parsed.Suites[0].Cases[1].Failure.Body, "500") {
		t.Fatalf("expected failure details in testcase 2: %+v", parsed.Suites[0].Cases[1])
	}
}
