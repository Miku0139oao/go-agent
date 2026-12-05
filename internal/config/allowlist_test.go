package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

func TestAllowlistValidate(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"blank allow_commands", func(c *Config) { c.Security.AllowCommands = []string{"  "} }, "empty pattern"},
		{"NUL allow_commands", func(c *Config) { c.Security.AllowCommands = []string{"echo\x00hi"} }, "NUL"},
		{"short hash", func(c *Config) { c.Security.AllowGoCode = []string{"sha256:xyz"} }, "sha256:<64 hex>"},
		{"glob hash", func(c *Config) { c.Security.AllowGoCode = []string{"sha256:*"} }, "sha256:<64 hex>"},
		{"unprefixed hash", func(c *Config) { c.Security.AllowGoCode = []string{strings.Repeat("a", 64)} }, "sha256:<64 hex>"},
		{"non-hex hash", func(c *Config) { c.Security.AllowGoCode = []string{"sha256:" + strings.Repeat("g", 64)} }, "sha256:<64 hex>"},
		{"unknown risk category", func(c *Config) { c.Security.AllowGoRisks = []string{"network-access"} }, "not a risk category"},
		{"blank risk category", func(c *Config) { c.Security.AllowGoRisks = []string{"  "} }, "not a risk category"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.mutate(cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want an error containing %q", err, tc.want)
			}
		})
	}

	// Valid entries pass, and digests are accepted case-insensitively.
	cfg := DefaultConfig()
	cfg.Security.AllowCommands = []string{"systemctl --user restart go-agent", "rm -rf /tmp/*"}
	cfg.Security.AllowGoCode = []string{"SHA256:" + strings.Repeat("AB", 32)}
	cfg.Security.AllowGoRisks = []string{"file-write", "FILE-DELETE"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid allowlist rejected: %v", err)
	}
}

func TestAllowlistYAMLRoundTrip(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Security.AllowCommands = []string{"rm -rf /tmp/*"}
	cfg.Security.AllowGoCode = []string{"sha256:" + strings.Repeat("ab", 32)}
	cfg.Security.AllowGoRisks = []string{"file-write", "file-delete"}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{"allow_commands:", "allow_go_code:", "allow_go_risks:"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("marshaled YAML lacks %q", want)
		}
	}
	var got Config
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got.Security.AllowCommands) != 1 || got.Security.AllowCommands[0] != "rm -rf /tmp/*" {
		t.Fatalf("allow_commands round-trip = %v", got.Security.AllowCommands)
	}
	if len(got.Security.AllowGoCode) != 1 || got.Security.AllowGoCode[0] != cfg.Security.AllowGoCode[0] {
		t.Fatalf("allow_go_code round-trip = %v", got.Security.AllowGoCode)
	}
	if len(got.Security.AllowGoRisks) != 2 || got.Security.AllowGoRisks[0] != "file-write" || got.Security.AllowGoRisks[1] != "file-delete" {
		t.Fatalf("allow_go_risks round-trip = %v", got.Security.AllowGoRisks)
	}
}

func TestAllowlistSetGet(t *testing.T) {
	cfg := DefaultConfig()
	if err := SetField(cfg, "security.allow_commands", "git push --force *, rm -rf /tmp/*"); err != nil {
		t.Fatalf("set allow_commands: %v", err)
	}
	if got, err := GetField(cfg, "security.allow_commands"); err != nil || got != "git push --force *,rm -rf /tmp/*" {
		t.Fatalf("get allow_commands = %q err=%v", got, err)
	}

	hash := "sha256:" + strings.Repeat("CD", 32)
	if err := SetField(cfg, "security.allow_go_code", " "+hash+" "); err != nil {
		t.Fatalf("set allow_go_code: %v", err)
	}
	if got, err := GetField(cfg, "security.allow_go_code"); err != nil || got != strings.ToLower(hash) {
		t.Fatalf("get allow_go_code = %q err=%v (want the lower-cased digest)", got, err)
	}
	if err := SetField(cfg, "security.allow_go_code", "not-a-hash"); err == nil {
		t.Fatal("SetField accepted a malformed allow_go_code entry")
	}
	cfg.Security.AllowGoCode = nil // the failed set left the bad entry in place

	if err := SetField(cfg, "security.allow_go_risks", " FILE-WRITE , file-delete "); err != nil {
		t.Fatalf("set allow_go_risks: %v", err)
	}
	if got, err := GetField(cfg, "security.allow_go_risks"); err != nil || got != "file-write,file-delete" {
		t.Fatalf("get allow_go_risks = %q err=%v (want lower-cased categories)", got, err)
	}
	if err := SetField(cfg, "security.allow_go_risks", "file-write,teleport"); err == nil {
		t.Fatal("SetField accepted an unknown allow_go_risks category")
	}
}

func TestNormalizeGoRisks(t *testing.T) {
	got := normalizeGoRisks([]string{" FILE-WRITE ", "file-write", "Network", ""})
	want := []string{"file-write", "network"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("normalizeGoRisks = %v, want %v", got, want)
	}
}

// TestValidGoRiskCategoriesMatchTools pins the config category list to the
// classifier's constants; drift between them would silently disable a
// category or let an unknown one slip through Validate.
func TestValidGoRiskCategoriesMatchTools(t *testing.T) {
	want := []string{tools.GoRiskFileWrite, tools.GoRiskFileDelete, tools.GoRiskProcessExec, tools.GoRiskNetwork, tools.GoRiskUnsafe}
	if len(ValidGoRiskCategories) != len(want) {
		t.Fatalf("ValidGoRiskCategories = %v, want %v", ValidGoRiskCategories, want)
	}
	for i := range want {
		if ValidGoRiskCategories[i] != want[i] {
			t.Fatalf("ValidGoRiskCategories = %v, want %v", ValidGoRiskCategories, want)
		}
	}
}

func TestNormalizeGoCodeHashes(t *testing.T) {
	got := normalizeGoCodeHashes([]string{" SHA256:AB ", "sha256:ab", "sha256:cd", ""})
	want := []string{"sha256:ab", "sha256:cd"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("normalizeGoCodeHashes = %v, want %v", got, want)
	}
}

func TestSecurityAllowlistSummary(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.SecurityAllowlistSummary() != "" {
		t.Fatal("an empty allowlist must have no startup summary")
	}
	cfg.Security.AllowCommands = []string{"x"}
	cfg.Security.AllowGoCode = []string{"sha256:" + strings.Repeat("ab", 32)}
	cfg.Security.AllowGoRisks = []string{"file-write", "file-delete"}
	summary := cfg.SecurityAllowlistSummary()
	if !strings.Contains(summary, "1 command pattern") || !strings.Contains(summary, "1 signed Go source hash") {
		t.Fatalf("summary = %q", summary)
	}
	if !strings.Contains(summary, "2 Go risk category(ies): file-write, file-delete") {
		t.Fatalf("summary lacks the risk categories: %q", summary)
	}
}

func TestDefaultYAMLDocumentsAllowlist(t *testing.T) {
	s := DefaultYAML()
	for _, want := range []string{"security.allow_commands", "security.allow_go_code", "allow-code", "security.allow_go_risks", "file-write"} {
		if !strings.Contains(s, want) {
			t.Fatalf("DefaultYAML lacks %q", want)
		}
	}
}
