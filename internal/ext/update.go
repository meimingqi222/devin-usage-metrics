package ext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/model"
)

// UpdateInfo is the automatic update state for one row. Unsupported rows are
// left quiet; Checked distinguishes "no update" from "the check failed".
type UpdateInfo struct {
	Supported bool
	Checked   bool
	Available bool
	Current   string
	Latest    string
}

var (
	updateHTTPClient = http.DefaultClient
	githubAPIBase    = "https://api.github.com"
	npmRegistryBase  = "https://registry.npmjs.org"
)

func shortRevision(v string) string {
	if len(v) > 12 {
		return v[:12]
	}
	return v
}

type globalSkillLockEntry struct {
	Source          string `json:"source"`
	SourceType      string `json:"sourceType"`
	Ref             string `json:"ref"`
	SkillPath       string `json:"skillPath"`
	SkillFolderHash string `json:"skillFolderHash"`
}

type globalSkillLock struct {
	Skills map[string]globalSkillLockEntry `json:"skills"`
}

func globalSkillLockPath() string {
	if dir := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); dir != "" {
		return filepath.Join(dir, "skills", ".skill-lock.json")
	}
	return homePath(".agents", ".skill-lock.json")
}

func readGlobalSkillLock() (globalSkillLock, error) {
	b, err := os.ReadFile(globalSkillLockPath())
	if err != nil {
		return globalSkillLock{}, err
	}
	var lock globalSkillLock
	if err := json.Unmarshal(b, &lock); err != nil {
		return globalSkillLock{}, err
	}
	return lock, nil
}

func validGitHubOwnerRepo(source string) bool {
	parts := strings.Split(source, "/")
	if len(parts) != 2 {
		return false
	}
	for _, p := range parts {
		if p == "" || strings.ContainsAny(p, " \t\r\n?#") {
			return false
		}
	}
	return true
}

var sha40Pattern = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

type githubRepoTree struct {
	SHA   string
	Items []struct {
		Path string `json:"path"`
		Type string `json:"type"`
		SHA  string `json:"sha"`
	}
}

func fetchGitHubTree(ctx context.Context, repo, ref string) (githubRepoTree, error) {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		return githubRepoTree{}, errors.New("invalid GitHub source")
	}
	branches := []string{ref}
	if ref == "" {
		branches = []string{"HEAD", "main", "master"}
	}
	var lastErr error
	for _, branch := range branches {
		tree, err := fetchGitHubTreeBranch(ctx, parts[0], parts[1], branch)
		if err == nil {
			return tree, nil
		}
		lastErr = err
	}
	return githubRepoTree{}, lastErr
}

func fetchGitHubTreeBranch(ctx context.Context, owner, repo, ref string) (githubRepoTree, error) {
	endpoint := githubAPIBase + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/git/trees/" + url.PathEscape(ref) + "?recursive=1"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return githubRepoTree{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	} else if token := os.Getenv("GH_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := updateHTTPClient.Do(req)
	if err != nil {
		return githubRepoTree{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return githubRepoTree{}, fmt.Errorf("github tree HTTP %d", res.StatusCode)
	}
	var body struct {
		SHA  string `json:"sha"`
		Tree []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"tree"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<20)).Decode(&body); err != nil {
		return githubRepoTree{}, err
	}
	out := githubRepoTree{SHA: body.SHA}
	out.Items = append(out.Items, body.Tree...)
	return out, nil
}

func resolveSkillFolder(tree githubRepoTree, skillPath string) (hash, folder string) {
	folder = strings.ReplaceAll(skillPath, "\\", "/")
	folder = strings.TrimSuffix(folder, "/")
	lower := strings.ToLower(folder)
	if lower == "skill.md" {
		folder = ""
	} else if strings.HasSuffix(lower, "/skill.md") {
		folder = folder[:len(folder)-len("/skill.md")]
	}
	if folder == "" {
		return tree.SHA, ""
	}
	for _, item := range tree.Items {
		if item.Type == "tree" && item.Path == folder {
			return item.SHA, item.Path
		}
	}
	folder = strings.ToLower(folder)
	matched, matchedPath := "", ""
	count := 0
	for _, item := range tree.Items {
		if item.Type == "tree" && strings.ToLower(item.Path) == folder {
			matched, matchedPath = item.SHA, item.Path
			count++
		}
	}
	if count == 1 {
		return matched, matchedPath
	}
	return "", ""
}

func skillFolderHash(tree githubRepoTree, skillPath string) string {
	hash, _ := resolveSkillFolder(tree, skillPath)
	return hash
}

func skillFolderHasSkillMD(tree githubRepoTree, folder string) bool {
	for _, item := range tree.Items {
		if item.Type != "blob" {
			continue
		}
		name := item.Path
		if folder != "" {
			prefix := folder + "/"
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			name = strings.TrimPrefix(name, prefix)
		}
		if !strings.Contains(name, "/") && strings.EqualFold(name, "skill.md") {
			return true
		}
	}
	return false
}

// CheckSkillUpdates checks only rows the global npx skills lock can prove are
// GitHub-managed. Other rows stay unsupported and quiet. The check is
// intentionally HTTP-only: a skill moved out of its locked path stays quiet
// rather than cloning repositories to resolve the relocation.
func CheckSkillUpdates(ctx context.Context, rows []SkillRow) map[string]UpdateInfo {
	out := map[string]UpdateInfo{}
	if len(rows) == 0 {
		return out
	}
	lock, err := readGlobalSkillLock()
	if err != nil {
		return out
	}
	type pendingSkill struct {
		name  string
		entry globalSkillLockEntry
	}
	groups := map[string][]pendingSkill{}
	for _, row := range rows {
		entry, ok := lock.Skills[row.Name]
		if !ok || entry.SourceType != "github" || !validGitHubOwnerRepo(entry.Source) || entry.SkillPath == "" || !sha40Pattern.MatchString(entry.SkillFolderHash) {
			continue
		}
		out[row.Name] = UpdateInfo{Supported: true, Current: shortRevision(entry.SkillFolderHash)}
		ref := entry.Ref
		key := entry.Source + "\n" + ref
		groups[key] = append(groups[key], pendingSkill{name: row.Name, entry: entry})
	}
	for key, items := range groups {
		parts := strings.SplitN(key, "\n", 2)
		tree, err := fetchGitHubTree(ctx, parts[0], parts[1])
		if err != nil {
			continue
		}
		for _, item := range items {
			latest, folder := resolveSkillFolder(tree, item.entry.SkillPath)
			if latest == "" || !skillFolderHasSkillMD(tree, folder) {
				continue
			}
			info := out[item.name]
			info.Checked = true
			info.Latest = shortRevision(latest)
			info.Available = !strings.EqualFold(latest, item.entry.SkillFolderHash)
			out[item.name] = info
		}
	}
	return out
}

func npxExecutable() string {
	if runtime.GOOS == "windows" {
		return "npx.cmd"
	}
	return "npx"
}

type cappedOutput struct {
	buf   bytes.Buffer
	limit int
}

func (w *cappedOutput) Write(p []byte) (int, error) {
	if remaining := w.limit - w.buf.Len(); remaining > 0 {
		if len(p) <= remaining {
			w.buf.Write(p)
		} else {
			w.buf.Write(p[:remaining])
		}
	}
	return len(p), nil
}

var execUpdateCommand = func(ctx context.Context, executable string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Stdin = nil
	output := &cappedOutput{limit: 64 << 10}
	cmd.Stdout = output
	cmd.Stderr = output
	err := cmd.Run()
	if bytes.Contains(output.buf.Bytes(), []byte("Security audits on skills.sh flag")) {
		return errors.New("skills security audit flagged this update")
	}
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return errors.New("skills update timed out")
		}
		return errors.New("npx skills update failed")
	}
	return nil
}

var runSkillsUpdateCommand = func(ctx context.Context, name string) error {
	return execUpdateCommand(ctx, npxExecutable(), "--yes", "skills", "update", name, "--global")
}

func skillsCLIClaudeSkillDir(name string) string {
	root := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR"))
	if root == "" {
		root = homePath(".claude")
	}
	return filepath.Join(root, "skills", name)
}

// UpdateSkill delegates the source-specific update to the skills CLI, but
// snapshots every local copy this app can see first so its ordinary undo path
// still covers the externally performed write.
func UpdateSkill(ctx context.Context, name string) error {
	if err := validSkillID(name); err != nil {
		return err
	}
	lock, err := readGlobalSkillLock()
	if err != nil {
		return errors.New("npx skills lock is unavailable")
	}
	entry, ok := lock.Skills[name]
	if !ok || entry.SourceType != "github" {
		return errors.New("skill is not managed by npx skills")
	}
	row, found, err := findSkill(name)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("skill not installed")
	}
	paths := []string{globalSkillLockPath(), skillsCLIClaudeSkillDir(name)}
	for _, p := range row.Places {
		if p.Dir != "" {
			paths = append(paths, p.Dir)
		}
	}
	snaps, err := captureFiles(paths)
	if err != nil {
		return err
	}
	if err := runSkillsUpdateCommand(ctx, name); err != nil {
		if restoreErr := restoreSnaps(snaps); restoreErr != nil {
			return fmt.Errorf("%w (rollback failed: %v)", err, restoreErr)
		}
		return err
	}
	return saveSnapshot("skill-update", name, snaps)
}

type npmSpec struct {
	Package string
	Version string
	Arg     int
}

var numericVersionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func validNpmPackage(pkg string) bool {
	if pkg == "" || len(pkg) > 214 || strings.ContainsAny(pkg, " \t\r\n\\") {
		return false
	}
	if strings.HasPrefix(pkg, "@") {
		parts := strings.Split(pkg, "/")
		return len(parts) == 2 && len(parts[0]) > 1 && parts[1] != "" && !strings.Contains(parts[1], "@")
	}
	return !strings.Contains(pkg, "/") && !strings.HasPrefix(pkg, ".")
}

func splitPinnedNpmPackage(spec string) (pkg, version string, ok bool) {
	var at int
	if strings.HasPrefix(spec, "@") {
		slash := strings.Index(spec, "/")
		if slash < 0 {
			return "", "", false
		}
		at = strings.LastIndex(spec, "@")
		if at <= slash {
			return "", "", false
		}
	} else {
		at = strings.LastIndex(spec, "@")
		if at <= 0 {
			return "", "", false
		}
	}
	pkg, version = spec[:at], spec[at+1:]
	if !validNpmPackage(pkg) || !numericVersionPattern.MatchString(version) {
		return "", "", false
	}
	return pkg, version, true
}

func executableBase(command string) string {
	command = strings.ReplaceAll(command, "\\", "/")
	return strings.ToLower(path.Base(strings.TrimSpace(command)))
}

// pinnedNPXSpec recognizes only the simple, unambiguous npx form used by MCP
// configs: npx [boolean npx flags] <package@x.y.z> [server args...]. More
// complex npx invocations stay unsupported instead of being guessed.
func pinnedNPXSpec(m MCP) (npmSpec, bool) {
	base := executableBase(m.Command)
	if base != "npx" && base != "npx.cmd" && base != "npx.exe" {
		return npmSpec{}, false
	}
	for i, arg := range m.Args {
		switch arg {
		case "-y", "--yes", "-q", "--quiet", "--silent", "--prefer-online", "--prefer-offline", "--ignore-existing", "--no-audit", "--no-fund":
			continue
		}
		if strings.HasPrefix(arg, "-") {
			return npmSpec{}, false
		}
		pkg, version, ok := splitPinnedNpmPackage(arg)
		if !ok {
			return npmSpec{}, false
		}
		return npmSpec{Package: pkg, Version: version, Arg: i}, true
	}
	return npmSpec{}, false
}

func compareNumericVersions(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		x, y := as[i], bs[i]
		if len(x) != len(y) {
			if len(x) < len(y) {
				return -1
			}
			return 1
		}
		if x < y {
			return -1
		}
		if x > y {
			return 1
		}
	}
	return 0
}

func npmPackagePath(pkg string) string {
	return url.PathEscape(pkg)
}

func latestNpmVersion(ctx context.Context, pkg string) (string, error) {
	endpoint := npmRegistryBase + "/" + npmPackagePath(pkg)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	res, err := updateHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("npm registry HTTP %d", res.StatusCode)
	}
	var body struct {
		DistTags map[string]string `json:"dist-tags"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&body); err != nil {
		return "", err
	}
	latest := body.DistTags["latest"]
	if !numericVersionPattern.MatchString(latest) {
		return "", errors.New("npm latest version is not an exact numeric version")
	}
	return latest, nil
}

func consistentRowNPXSpec(row Row) (npmSpec, bool) {
	if len(row.ByAgent) == 0 {
		return npmSpec{}, false
	}
	var first npmSpec
	for agent, visible := range row.ByAgent {
		places := []Placement{visible}
		if agent == model.WorkBuddy {
			target, ok := targetFor(agent)
			if !ok {
				return npmSpec{}, false
			}
			live, err := agentMCPPlacements(target, row.Name)
			if err != nil || len(live) == 0 {
				return npmSpec{}, false
			}
			places = append(places, live...)
		}
		for _, place := range places {
			spec, ok := pinnedNPXSpec(place.MCP)
			if !ok {
				return npmSpec{}, false
			}
			if first.Package == "" {
				first = spec
				continue
			}
			if spec.Package != first.Package || spec.Version != first.Version {
				return npmSpec{}, false
			}
		}
	}
	return first, first.Package != ""
}

// CheckMCPUpdates checks npm only when every copy of the MCP uses the same
// exact pinned package version. Floating or unpinned npx specs have no reliable
// installed version to compare, so they stay unsupported.
func CheckMCPUpdates(ctx context.Context, rows []Row) map[string]UpdateInfo {
	out := map[string]UpdateInfo{}
	latest := map[string]string{}
	failed := map[string]bool{}
	for _, row := range rows {
		spec, ok := consistentRowNPXSpec(row)
		if !ok {
			continue
		}
		info := UpdateInfo{Supported: true, Current: spec.Version}
		version, ok := latest[spec.Package]
		if !ok && !failed[spec.Package] {
			var err error
			version, err = latestNpmVersion(ctx, spec.Package)
			if err != nil {
				failed[spec.Package] = true
			} else {
				latest[spec.Package] = version
			}
		}
		if failed[spec.Package] {
			out[row.Name] = info
			continue
		}
		info.Checked = true
		info.Latest = version
		info.Available = compareNumericVersions(version, spec.Version) > 0
		out[row.Name] = info
	}
	return out
}

func replacePinnedPackageVersion(spec, version string) string {
	pkg, _, ok := splitPinnedNpmPackage(spec)
	if !ok {
		return spec
	}
	return pkg + "@" + version
}

type mcpUpdateWrite struct {
	agent model.Agent
	place Placement
	mcp   MCP
}

// UpdateMCP rewrites pinned npx package specs in place. Unlike ApplyMCP it
// preserves disabled state, extra config keys and per-agent drift.
func UpdateMCP(row Row) error {
	if !row.Update.Supported || !row.Update.Checked || !row.Update.Available || !numericVersionPattern.MatchString(row.Update.Current) || !numericVersionPattern.MatchString(row.Update.Latest) {
		return errors.New("MCP update is unavailable")
	}
	expected, ok := consistentRowNPXSpec(row)
	if !ok || expected.Version != row.Update.Current {
		return errors.New("installed npm package spec changed")
	}
	return withLock(func() error {
		var writes []mcpUpdateWrite
		var paths []string
		for _, agent := range MatrixAgents() {
			if _, ok := row.ByAgent[agent]; !ok {
				continue
			}
			target, ok := targetFor(agent)
			if !ok || target.cap != CapMCPSkills {
				return fmt.Errorf("%s does not support MCP writes", agent.Label())
			}
			places, err := agentMCPPlacements(target, row.Name)
			if err != nil {
				return err
			}
			if len(places) == 0 {
				return fmt.Errorf("%s: %s is not configured", agent.Label(), row.Name)
			}
			for _, place := range places {
				spec, ok := pinnedNPXSpec(place.MCP)
				if !ok || spec.Package != expected.Package || spec.Version != row.Update.Current {
					return fmt.Errorf("%s: installed npm package spec changed", agent.Label())
				}
				updated := place.MCP
				updated.Name = row.Name
				updated.Args[spec.Arg] = replacePinnedPackageVersion(updated.Args[spec.Arg], row.Update.Latest)
				writes = append(writes, mcpUpdateWrite{agent: agent, place: place, mcp: updated})
				paths = append(paths, place.Path)
			}
		}
		if len(writes) == 0 {
			return errors.New("MCP is not configured")
		}
		snaps, err := captureFiles(paths)
		if err != nil {
			return err
		}
		for _, write := range writes {
			target, _ := targetFor(write.agent)
			target.mcpPath = write.place.Path
			target.mcpDialect = write.place.Dialect
			if write.place.Dialect == dialectServers && write.agent == model.OpenCode {
				target.mcpKey = "mcpServers"
			}
			if err := writeOneMCP(target, write.mcp); err != nil {
				_ = restoreSnaps(snaps)
				return err
			}
		}
		return saveSnapshot("mcp-update", row.Name, snaps)
	})
}
