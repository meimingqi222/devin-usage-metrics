package quota

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The CLI's files are the user's own settings with the sign-in inside them:
// a switch touches that one key and leaves everything else byte for byte.
func TestWriteDevinCLIEditsOnlyTheSignIn(t *testing.T) {
	dir := t.TempDir()
	cred, cfg := filepath.Join(dir, "credentials.toml"), filepath.Join(dir, "config.json")
	before := "# written by hand\ngithub_token = \"keep\"\n\n# IDE settings\n[ide]\nwindsurf_api_key = \"devin-session-token$nested\"\n"
	if e := os.WriteFile(cred, []byte(before), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(cfg, []byte("{\"theme\":\"dark\",\"devin\":{\"org_id\":\"org-old\",\"keep\":true}}\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := writeDevinCLIAt(cred, cfg, "devin-session-token$new", "org-new"); e != nil {
		t.Fatal(e)
	}
	// The key was missing at the top level: it joins that table, not [ide].
	if got, _ := os.ReadFile(cred); string(got) != "# written by hand\ngithub_token = \"keep\"\nwindsurf_api_key = \"devin-session-token$new\"\n\n# IDE settings\n[ide]\nwindsurf_api_key = \"devin-session-token$nested\"\n" {
		t.Fatalf("credentials.toml was not edited in place: %q", got)
	}
	config, e := readDoc(cfg)
	if e != nil || str(at(config, "devin", "org_id")) != "org-new" || config["theme"] != "dark" || at(config, "devin", "keep") != true {
		t.Fatalf("config.json lost a setting: %+v %v", config, e)
	}
}

func TestWriteDevinCLIReplacesAnExistingKeyWhereItStands(t *testing.T) {
	for _, tt := range []struct{ name, before, want string }{
		{"quoted", "windsurf_api_key = \"devin-session-token$old\"\r\ngithub_token = \"keep\"\r\n", "windsurf_api_key = \"devin-session-token$new\"\r\ngithub_token = \"keep\"\r\n"},
		{"indented", "  windsurf_api_key = 'devin-session-token$old'\n", "  windsurf_api_key = \"devin-session-token$new\"\n"},
		{"table only", "[ide]\nwindsurf_api_key = \"devin-session-token$nested\"\n", "windsurf_api_key = \"devin-session-token$new\"\n[ide]\nwindsurf_api_key = \"devin-session-token$nested\"\n"},
		{"new file", "", "windsurf_api_key = \"devin-session-token$new\"\n"},
		{"no final newline", "github_token = \"keep\"", "github_token = \"keep\"\nwindsurf_api_key = \"devin-session-token$new\"\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cred, cfg := filepath.Join(dir, "credentials.toml"), filepath.Join(dir, "config.json")
			if e := os.WriteFile(cred, []byte(tt.before), 0600); e != nil {
				t.Fatal(e)
			}
			if e := writeDevinCLIAt(cred, cfg, "devin-session-token$new", "org-new"); e != nil {
				t.Fatal(e)
			}
			if got, _ := os.ReadFile(cred); string(got) != tt.want {
				t.Fatalf("credentials.toml: got %q, want %q", got, tt.want)
			}
		})
	}
}

// A switch writes two files. When the second one fails the first must not
// keep the new account, and it must not appear at all where there was none.
func TestWriteDevinCLIFailureLeavesTheLoginUntouched(t *testing.T) {
	dir := t.TempDir()
	cred := filepath.Join(dir, "credentials.toml")
	if e := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{not json"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := writeDevinCLIAt(cred, filepath.Join(dir, "config.json"), "devin-session-token$new", "org-new"); e == nil {
		t.Fatal("an unreadable config.json must stop the switch")
	}
	if _, err := os.Stat(cred); !os.IsNotExist(err) {
		t.Fatal("a refused switch created a credentials file")
	}

	// config.json can be read but not replaced: its folder is a plain file.
	before := "windsurf_api_key = \"devin-session-token$old\"\n"
	if e := os.WriteFile(cred, []byte(before), 0600); e != nil {
		t.Fatal(e)
	}
	blocked := filepath.Join(dir, "blocked")
	if e := os.WriteFile(blocked, []byte("{\"devin\":{\"org_id\":\"org-old\"}}"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := writeDevinCLIAt(cred, filepath.Join(blocked, "config.json"), "devin-session-token$new", "org-new"); e == nil {
		t.Fatal("a config.json that cannot be written must fail the switch")
	}
	if got, _ := os.ReadFile(cred); string(got) != before {
		t.Fatal("a failed switch did not put the previous login back")
	}
}

// A saved account answers quota with its own token, the way the CLI does.
func TestDevinSavedAccountQuota(t *testing.T) {
	fixtureHome(t)
	path := filepath.Join(t.TempDir(), "saved.json")
	if e := os.WriteFile(path, []byte(`{"windsurf_api_key":"devin-session-token$saved","org_id":"org-team","email":"two@example.com"}`), 0600); e != nil {
		t.Fatal(e)
	}
	localServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Basic devin-session-token$saved-devin-session-token$saved" {
			t.Error("saved account auth")
		}
		q := append(pbBytes(1, pbBytes(2, []byte("Teams"))), []byte{0x70, 72, 0x78, 68}...)
		_, _ = w.Write(pbBytes(1, pbBytes(13, q)))
	})
	r, e := Fetch(context.Background(), Account{Key: "profile-x", Provider: "devin", Label: "two@example.com", source: path}, true)
	if e != nil || r.Plan != "teams" || len(r.Windows) != 2 {
		t.Fatalf("saved account quota: %+v %v", r, e)
	}
}

func TestDevinCLIStringEscapesRoundTrip(t *testing.T) {
	for _, value := range []string{"devin-session-token$plain", "sk-ws-\"quoted\"\\back", "tab\thttps://example.com/?a=1&b=2", "中文 token"} {
		if got := parseTOMLString(tomlString(value)); got != value {
			t.Fatalf("%q round-tripped as %q", value, got)
		}
		if quoted := tomlString(value); strings.ContainsAny(quoted, "\t\n\r") || !strings.HasPrefix(quoted, `"`) {
			t.Fatalf("%q is not a TOML basic string: %q", value, quoted)
		}
	}
}
