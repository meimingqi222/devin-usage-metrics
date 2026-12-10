package ext

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/meimingqi222/devin-usage-metrics/internal/model"
)

func TestPinnedNPXSpec(t *testing.T) {
	tests := []struct {
		name    string
		mcp     MCP
		pkg     string
		version string
		arg     int
		ok      bool
	}{
		{"plain", MCP{Command: "npx", Args: []string{"-y", "pkg@1.2.3", "--flag"}}, "pkg", "1.2.3", 1, true},
		{"scoped", MCP{Command: `C:\tools\npx.cmd`, Args: []string{"--yes", "@scope/pkg@2.0.3"}}, "@scope/pkg", "2.0.3", 1, true},
		{"unpinned", MCP{Command: "npx", Args: []string{"-y", "pkg"}}, "", "", 0, false},
		{"range", MCP{Command: "npx", Args: []string{"pkg@^1.2.3"}}, "", "", 0, false},
		{"complex npx", MCP{Command: "npx", Args: []string{"--package", "pkg@1.2.3", "pkg"}}, "", "", 0, false},
		{"not npx", MCP{Command: "uvx", Args: []string{"pkg@1.2.3"}}, "", "", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := pinnedNPXSpec(tt.mcp)
			if ok != tt.ok {
				t.Fatalf("ok=%v want %v", ok, tt.ok)
			}
			if !ok {
				return
			}
			if got.Package != tt.pkg || got.Version != tt.version || got.Arg != tt.arg {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestCheckMCPUpdates(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.EscapedPath(), "%2F") {
			t.Errorf("scoped package path was not escaped: %q", r.URL.EscapedPath())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"dist-tags": map[string]string{"latest": "1.3.0"}})
	}))
	defer server.Close()
	oldBase := npmRegistryBase
	npmRegistryBase = server.URL
	t.Cleanup(func() { npmRegistryBase = oldBase })

	mcp := MCP{Name: "demo", Command: "npx", Args: []string{"-y", "@scope/pkg@1.2.3"}}
	row := Row{Name: "demo", ByAgent: map[model.Agent]Placement{
		model.Claude: {Agent: model.Claude, MCP: mcp},
		model.Codex:  {Agent: model.Codex, MCP: mcp},
	}}
	got := CheckMCPUpdates(context.Background(), []Row{row})
	info := got["demo"]
	if !info.Supported || !info.Checked || !info.Available || info.Current != "1.2.3" || info.Latest != "1.3.0" {
		t.Fatalf("unexpected update info: %+v", info)
	}

	changed := MCP{Name: "demo", Command: "npx", Args: []string{"-y", "@scope/pkg@1.3.0"}}
	row.ByAgent[model.Claude] = Placement{Agent: model.Claude, MCP: changed}
	got = CheckMCPUpdates(context.Background(), []Row{row})
	if got["demo"].Supported {
		t.Fatal("mixed pinned versions must stay unsupported")
	}

	row.ByAgent[model.Codex] = Placement{Agent: model.Codex, MCP: changed}
	got = CheckMCPUpdates(context.Background(), []Row{row})
	info = got["demo"]
	if !info.Supported || !info.Checked || info.Available {
		t.Fatalf("up-to-date info: %+v", info)
	}
}

func writeGlobalSkillLockFixture(t *testing.T, home string, entry globalSkillLockEntry) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", "")
	path := filepath.Join(home, ".agents", ".skill-lock.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(globalSkillLock{Skills: map[string]globalSkillLockEntry{"foo": entry}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckSkillUpdatesUsesGitHubTreeHash(t *testing.T) {
	home := p0Home(t)
	oldHash := strings.Repeat("a", 40)
	newHash := strings.Repeat("b", 40)
	writeGlobalSkillLockFixture(t, home, globalSkillLockEntry{
		Source:          "owner/repo",
		SourceType:      "github",
		SkillPath:       "skills/foo/SKILL.md",
		SkillFolderHash: oldHash,
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/owner/repo/git/trees/HEAD" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sha":  strings.Repeat("c", 40),
			"tree": []map[string]string{{"path": "skills/foo", "type": "tree", "sha": newHash}, {"path": "skills/foo/SKILL.md", "type": "blob", "sha": strings.Repeat("f", 40)}},
		})
	}))
	defer server.Close()
	oldBase := githubAPIBase
	githubAPIBase = server.URL
	t.Cleanup(func() { githubAPIBase = oldBase })

	got := CheckSkillUpdates(context.Background(), []SkillRow{{Name: "foo"}})
	info := got["foo"]
	if !info.Supported || !info.Checked || !info.Available || info.Current != oldHash[:12] || info.Latest != newHash[:12] {
		t.Fatalf("unexpected update info: %+v", info)
	}
}

func TestUpdateMCPPreservesEntryStateAndKeys(t *testing.T) {
	home := p0Home(t)
	config := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(config, []byte(`{"mcpServers":{"demo":{"command":"npx","args":["-y","pkg@1.2.3"],"disabled":true,"timeout":30,"env":{"TOKEN":"secret"}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	rows, err := InventoryMCP()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows=%d", len(rows))
	}
	row := rows[0]
	row.Update = UpdateInfo{Supported: true, Checked: true, Available: true, Current: "1.2.3", Latest: "1.3.0"}
	if err := UpdateMCP(row); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	for _, want := range []string{"pkg@1.3.0", `"disabled":true`, `"timeout":30`, `"TOKEN":"secret"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %s in %s", want, text)
		}
	}
	if strings.Contains(text, "pkg@1.2.3") {
		t.Fatalf("old version remains: %s", text)
	}
	kind, summary, ok := LastUndo()
	if !ok || kind != "mcp-update" || summary != "demo" {
		t.Fatalf("undo=(%q,%q,%v)", kind, summary, ok)
	}
}

func TestSkillFolderHash(t *testing.T) {
	want := strings.Repeat("d", 40)
	tree := githubRepoTree{SHA: strings.Repeat("e", 40)}
	tree.Items = append(tree.Items, struct {
		Path string `json:"path"`
		Type string `json:"type"`
		SHA  string `json:"sha"`
	}{Path: "skills/foo", Type: "tree", SHA: want})
	if got := skillFolderHash(tree, `skills\foo\SKILL.md`); got != want {
		t.Fatalf("hash=%q", got)
	}
	if got := skillFolderHash(tree, ""); got != tree.SHA {
		t.Fatalf("root hash=%q", got)
	}
	if got := skillFolderHash(tree, "SKILL.md"); got != tree.SHA {
		t.Fatalf("root SKILL.md hash=%q", got)
	}
}

func TestUpdateSkillUsesGlobalCLIAndUndoSnapshot(t *testing.T) {
	home := p0Home(t)
	claudeHome := filepath.Join(home, "claude-custom")
	t.Setenv("CLAUDE_CONFIG_DIR", claudeHome)
	dir := filepath.Join(home, ".agents", "skills", "foo")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	skillFile := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(skillFile, []byte("---\nname: foo\ndescription: old\n---\nold\n"), 0600); err != nil {
		t.Fatal(err)
	}
	claudeFile := filepath.Join(claudeHome, "skills", "foo", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(claudeFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeFile, []byte("claude old"), 0600); err != nil {
		t.Fatal(err)
	}
	writeGlobalSkillLockFixture(t, home, globalSkillLockEntry{Source: "owner/repo", SourceType: "github", SkillPath: "skills/foo/SKILL.md", SkillFolderHash: strings.Repeat("a", 40)})
	lockPath := filepath.Join(home, ".agents", ".skill-lock.json")
	oldLock, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}

	oldExec := execUpdateCommand
	var gotExe string
	var gotArgs []string
	execUpdateCommand = func(ctx context.Context, executable string, args ...string) error {
		gotExe = executable
		gotArgs = append([]string(nil), args...)
		if err := os.WriteFile(skillFile, []byte("---\nname: foo\ndescription: new\n---\nnew\n"), 0600); err != nil {
			return err
		}
		if err := os.WriteFile(claudeFile, []byte("claude new"), 0600); err != nil {
			return err
		}
		return os.WriteFile(lockPath, []byte(`{"version":1,"skills":{"foo":{"source":"owner/repo","sourceType":"github","skillPath":"skills/foo/SKILL.md","skillFolderHash":"`+strings.Repeat("b", 40)+`"}}}`), 0600)
	}
	t.Cleanup(func() { execUpdateCommand = oldExec })

	if err := UpdateSkill(context.Background(), "foo"); err != nil {
		t.Fatal(err)
	}
	wantArgs := []string{"--yes", "skills", "update", "foo", "--global"}
	if gotExe != npxExecutable() || strings.Join(gotArgs, "\x00") != strings.Join(wantArgs, "\x00") {
		t.Fatalf("command=%q %#v", gotExe, gotArgs)
	}
	b, err := os.ReadFile(skillFile)
	if err != nil || !strings.Contains(string(b), "new") {
		t.Fatalf("fake update did not apply: %q %v", b, err)
	}
	kind, summary, ok := LastUndo()
	if !ok || kind != "skill-update" || summary != "foo" {
		t.Fatalf("undo=(%q,%q,%v)", kind, summary, ok)
	}
	if err := UndoLast(); err != nil {
		t.Fatal(err)
	}
	b, err = os.ReadFile(skillFile)
	if err != nil || !strings.Contains(string(b), "old") {
		t.Fatalf("undo did not restore skill: %q %v", b, err)
	}
	lockNow, err := os.ReadFile(lockPath)
	if err != nil || string(lockNow) != string(oldLock) {
		t.Fatalf("undo did not restore lock: %q %v", lockNow, err)
	}
	claudeNow, err := os.ReadFile(claudeFile)
	if err != nil || string(claudeNow) != "claude old" {
		t.Fatalf("undo did not restore CLAUDE_CONFIG_DIR copy: %q %v", claudeNow, err)
	}
}

func TestCheckSkillUpdatesFallsBackToDefaultBranches(t *testing.T) {
	home := p0Home(t)
	oldHash := strings.Repeat("a", 40)
	newHash := strings.Repeat("b", 40)
	writeGlobalSkillLockFixture(t, home, globalSkillLockEntry{Source: "owner/repo", SourceType: "github", SkillPath: "skills/foo/SKILL.md", SkillFolderHash: oldHash})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/git/trees/master":
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": strings.Repeat("c", 40), "tree": []map[string]string{{"path": "skills/foo", "type": "tree", "sha": newHash}, {"path": "skills/foo/SKILL.md", "type": "blob", "sha": strings.Repeat("f", 40)}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	oldBase := githubAPIBase
	githubAPIBase = server.URL
	t.Cleanup(func() { githubAPIBase = oldBase })

	got := CheckSkillUpdates(context.Background(), []SkillRow{{Name: "foo"}})
	if info := got["foo"]; !info.Checked || !info.Available {
		t.Fatalf("branch fallback did not check update: %+v", info)
	}
}

func TestConsistentRowNPXSpecChecksEveryWorkBuddyCopy(t *testing.T) {
	home := p0Home(t)
	root1 := filepath.Join(home, "wb-one")
	root2 := filepath.Join(home, "wb-two")
	t.Setenv("WORKBUDDY_CONFIG_DIR", root1)
	t.Setenv("CODEBUDDY_CONFIG_DIR", root2)
	t.Setenv("WORKBUDDY_DIR", "")
	write := func(root, version string) {
		t.Helper()
		if err := os.MkdirAll(root, 0700); err != nil {
			t.Fatal(err)
		}
		text := `{"mcpServers":{"demo":{"command":"npx","args":["-y","pkg@` + version + `"]}}}`
		if err := os.WriteFile(filepath.Join(root, "mcp.json"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(root1, "1.2.3")
	write(root2, "1.0.0")
	rows, err := InventoryMCP()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows=%d", len(rows))
	}
	if _, ok := consistentRowNPXSpec(rows[0]); ok {
		t.Fatal("hidden WorkBuddy copy with a different pin must make the row unsupported")
	}
	write(root2, "1.2.3")
	if spec, ok := consistentRowNPXSpec(rows[0]); !ok || spec.Version != "1.2.3" {
		t.Fatalf("consistent WorkBuddy copies rejected: %+v %v", spec, ok)
	}
	for _, root := range []string{root1, root2} {
		text := `{"mcpServers":{"demo":{"command":"npx","args":["-y","replacement@1.2.3"]}}}`
		if err := os.WriteFile(filepath.Join(root, "mcp.json"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := consistentRowNPXSpec(rows[0]); ok {
		t.Fatal("a live package replacement must not inherit the checked package's update")
	}
}

func TestCheckSkillUpdatesSkipsDeletedSkillMD(t *testing.T) {
	home := p0Home(t)
	writeGlobalSkillLockFixture(t, home, globalSkillLockEntry{Source: "owner/repo", SourceType: "github", SkillPath: "skills/foo/SKILL.md", SkillFolderHash: strings.Repeat("a", 40)})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sha": strings.Repeat("c", 40),
			"tree": []map[string]string{
				{"path": "skills/foo", "type": "tree", "sha": strings.Repeat("b", 40)},
				{"path": "skills/foo/helper.txt", "type": "blob", "sha": strings.Repeat("d", 40)},
			},
		})
	}))
	defer server.Close()
	oldBase := githubAPIBase
	githubAPIBase = server.URL
	t.Cleanup(func() { githubAPIBase = oldBase })

	got := CheckSkillUpdates(context.Background(), []SkillRow{{Name: "foo"}})
	if info := got["foo"]; info.Checked || info.Available {
		t.Fatalf("deleted upstream SKILL.md offered an update: %+v", info)
	}
}
