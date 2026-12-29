package collection

import (
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lux0ra/pulse/internal/security"
)

type junitTestSuites struct {
	XMLName  xml.Name         `xml:"testsuites"`
	Tests    int              `xml:"tests,attr"`
	Failures int              `xml:"failures,attr"`
	Time     string           `xml:"time,attr"`
	Suites   []junitTestSuite `xml:"testsuite"`
}

type junitTestSuite struct {
	Name     string          `xml:"name,attr"`
	Tests    int             `xml:"tests,attr"`
	Failures int             `xml:"failures,attr"`
	Time     string          `xml:"time,attr"`
	Cases    []junitTestCase `xml:"testcase"`
}

type junitTestCase struct {
	ClassName string        `xml:"classname,attr"`
	Name      string        `xml:"name,attr"`
	Time      string        `xml:"time,attr"`
	Failure   *junitFailure `xml:"failure,omitempty"`
}

type junitFailure struct {
	Message string `xml:"message,attr"`
	Type    string `xml:"type,attr"`
	Body    string `xml:",chardata"`
}

// FormatJUnit renders one or more RunReports as standard JUnit XML (compatible with GitHub Actions, GitLab CI, Jenkins).
func FormatJUnit(reports []*RunReport) ([]byte, error) {
	root := junitTestSuites{}
	var totalMs int64

	for _, r := range reports {
		if r == nil {
			continue
		}
		suiteName := security.StripANSI(r.Collection)
		if suiteName == "" {
			suiteName = "pulse"
		}
		suite := junitTestSuite{
			Name:     suiteName,
			Tests:    r.Total,
			Failures: r.Failed,
			Time:     fmt.Sprintf("%.3f", float64(r.DurationMs)/1000.0),
		}
		totalMs += r.DurationMs
		root.Tests += r.Total
		root.Failures += r.Failed

		for _, step := range r.Steps {
			tc := junitTestCase{
				ClassName: suiteName,
				Name:      security.StripANSI(step.Name),
				Time:      fmt.Sprintf("%.3f", float64(step.DurationMs)/1000.0),
			}
			if !step.Passed {
				var lines []string
				failType := "assertion"
				if step.Method != "" || step.URL != "" {
					metaLine := fmt.Sprintf("%s %s", security.StripANSI(step.Method), security.StripANSI(step.URL))
					if step.StatusCode > 0 {
						metaLine += fmt.Sprintf(" (status=%d", step.StatusCode)
						if step.Ref != "" {
							metaLine += " ref=" + security.StripANSI(step.Ref)
						}
						metaLine += ")"
					}
					lines = append(lines, metaLine)
				}
				if step.Error != "" {
					failType = "error"
					lines = append(lines, security.StripANSI(step.Error))
				}
				for _, f := range step.Failures {
					lines = append(lines, security.StripANSI(f.String()))
				}
				msg := "assertion failed"
				if step.Error != "" {
					msg = security.StripANSI(step.Error)
				} else if len(step.Failures) > 0 {
					msg = security.StripANSI(step.Failures[0].String())
				}
				tc.Failure = &junitFailure{
					Message: msg,
					Type:    failType,
					Body:    strings.Join(lines, "\n"),
				}
			}
			suite.Cases = append(suite.Cases, tc)
		}
		root.Suites = append(root.Suites, suite)
	}
	root.Time = fmt.Sprintf("%.3f", float64(totalMs)/1000.0)

	body, err := xml.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, err
	}
	out := append([]byte(xml.Header), body...)
	out = append(out, '\n')
	return out, nil
}

// WriteJUnit writes JUnit XML for one or more RunReports to path, creating parent directories if needed.
func WriteJUnit(path string, reports []*RunReport) error {
	data, err := FormatJUnit(reports)
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, data, 0o644)
}
