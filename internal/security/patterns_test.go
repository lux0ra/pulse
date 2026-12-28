package security

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPatternAutoRedactionUnknownFields(t *testing.T) {
	r := NewRedactor()
	sample := `{"note":"ghp_1234567890abcdefghij1234567890abcd","aws":"AKIAIOSFODNN7EXAMPLE","openai":"sk-proj-abcdefghijklmnopqrstuvwxyz123456","slack":"xoxb-1234567890-abcdefghijkl","pem":"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----","safe":"order-12345"}`

	out := r.RedactString(sample)
	for _, leaked := range []string{"ghp_123456", "AKIAIOSFODNN7EXAMPLE", "sk-proj-abcdef", "xoxb-123456", "MIIEowIBAAKCAQEA"} {
		if strings.Contains(out, leaked) {
			t.Fatalf("secret %q leaked after pattern redaction:\n%s", leaked, out)
		}
	}
	for _, want := range []string{"[REDACTED:GITHUB_TOKEN]", "[REDACTED:AWS_KEY]", "[REDACTED:API_KEY]", "[REDACTED:SLACK_TOKEN]", "[REDACTED:PRIVATE_KEY]", `"safe":"order-12345"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in redacted output:\n%s", want, out)
		}
	}

	// Byte variant must match string variant cleanly.
	bout := string(r.RedactBytes([]byte(sample)))
	if bout != out {
		t.Fatalf("RedactBytes mismatch:\ngot:  %s\nwant: %s", bout, out)
	}
}

func TestLoadProjectEnvIsolatesOSEnvForInterpolationButStillRedacts(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".env"), []byte("PROJECT_API_KEY=proj_secret_123456\nBASE_URL=https://local.test\n"), 0o600)
	t.Setenv("SUPER_HOST_SECRET_TOKEN", "host_machine_secret_987654")

	r := NewRedactor()
	vars := LoadProjectEnv(dir, "", r)

	if vars["BASE_URL"] != "https://local.test" || vars["PROJECT_API_KEY"] != "proj_secret_123456" {
		t.Fatalf("expected project .env vars, got %+v", vars)
	}
	if _, exposed := vars["SUPER_HOST_SECRET_TOKEN"]; exposed {
		t.Fatalf("LoadProjectEnv must NOT expose host os.Environ() vars for MCP interpolation")
	}
	// Host secret MUST still be redacted if echoed anywhere!
	redacted := r.RedactString("echoed host_machine_secret_987654 and proj_secret_123456")
	if strings.Contains(redacted, "host_machine_secret_987654") || strings.Contains(redacted, "proj_secret_123456") {
		t.Fatalf("expected both host and project secrets redacted, got: %s", redacted)
	}
}
