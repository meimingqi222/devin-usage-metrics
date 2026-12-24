package quota

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"

	"github.com/meimingqi222/devin-usage-metrics/internal/configfile"
)

// Test doubles avoid touching the real Credential Manager or macOS keychain.
var codexSecureRead = readCodexSecureAuth
var codexSecureWrite = writeCodexSecureAuth
var codexJSONWrite = atomicWrite
var codexConfigWrite = func(path, text string) error {
	return atomicWriteBytes(path, []byte(text), ".codex-config-*")
}

func codexConfigFile(base string) string { return filepath.Join(base, "config.toml") }

func codexConfiguredLogin(base string) (mode, forced string, err error) {
	raw, err := os.ReadFile(codexConfigFile(base))
	if os.IsNotExist(err) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("read Codex config.toml: %w", err)
	}
	return codexLoginConfig(raw)
}

// readEffectiveCodexAuth shares the configured store decision with writing
// and verification. A refresh-only secure record is still a usable sign-in.
func readEffectiveCodexAuth(a Account, allowKeychain bool) (object, error) {
	return readEffectiveCodexAuthAt(codexBaseDir(), a, allowKeychain)
}

func readEffectiveCodexAuthAt(base string, a Account, allowKeychain bool) (object, error) {
	mode, _, err := codexConfiguredLogin(base)
	if mode == "" && exists(a.source) {
		return readDoc(a.source)
	}
	if err != nil || mode != "keyring" && mode != "auto" && mode != "" {
		return readDoc(a.source)
	}
	if runtime.GOOS == "darwin" && !allowKeychain {
		if mode == "" {
			return readDoc(a.source)
		}
		return object{}, nil // no keychain read without consent
	}
	secure, found, secureErr := codexSecureRead(base)
	if secureErr != nil && mode == "keyring" {
		return nil, secureErr
	}
	if secureErr == nil && found && (mode == "keyring" || codexSupportsSwitch(secure)) {
		return secure, nil
	}
	if mode == "keyring" {
		return object{}, nil
	}
	return readDoc(a.source)
}

// Keep an unset store's legacy refresh behavior, but never let an old
// secure record replace the file login that current Codex uses by default.
// Explicit auto/keyring modes use the configured secure store.
func codexWriteStore(base string, switching bool) (mode string, secure bool, err error) {
	mode, _, err = codexConfiguredLogin(base)
	if err != nil {
		return "", false, err
	}
	switch mode {
	case "file":
		return mode, false, nil
	case "":
		// Current Codex defaults to auth.json. Never replace a file login
		// merely because a credential from an old keyring profile remains.
		return mode, false, nil
	case "auto", "keyring":
	default:
		return "", false, errors.New("Codex config.toml has an unsupported cli_auth_credentials_store")
	}
	if mode == "auto" && switching {
		if runtime.GOOS == "darwin" && !KeychainAllowed() {
			return mode, false, nil
		}
		_, found, storeErr := codexSecureRead(base)
		if storeErr != nil {
			return mode, false, nil
		}
		return mode, found, nil
	}
	if runtime.GOOS == "darwin" && !KeychainAllowed() {
		return "", false, errors.New("Codex keychain access is not enabled")
	}
	return mode, true, nil
}

func codexSupportsSwitch(d object) bool {
	if tokens, ok := d["tokens"].(object); ok {
		return str(tokens["access_token"]) != "" || str(tokens["accessToken"]) != "" || str(tokens["refresh_token"]) != "" || str(tokens["refreshToken"]) != ""
	}
	return codexAPIKeyAuth(d) || str(d["access_token"]) != "" || str(d["accessToken"]) != "" || str(d["refresh_token"]) != "" || str(d["refreshToken"]) != ""
}

func codexAPIKeyAuth(d object) bool {
	if str(d["OPENAI_API_KEY"]) != "" || str(d["openai_api_key"]) != "" {
		return true
	}
	if tokens, ok := d["tokens"].(object); ok {
		return str(tokens["OPENAI_API_KEY"]) != "" || str(tokens["openai_api_key"]) != ""
	}
	return false
}

// WriteCodexSwitch verifies the real configured store before accounts.Switch
// commits active-profile state. Ordinary refresh never changes login policy.
func (a Account) WriteCodexSwitch(d object) error { return writeCodexCredential(a, d, true) }

type codexLoginChange struct{ previous, applied string }

func writeCodexCredential(a Account, d object, switchLogin bool) error {
	if !switchLogin {
		return writeCodexCredentialLocked(a, d, false)
	}
	base := codexBaseDir()
	if filepath.Base(a.source) == "auth.json" {
		base = filepath.Dir(a.source)
	}
	// Hold the same transaction lock as Codex MCP edits until policy,
	// credentials, and effective read-back have all been verified.
	return configfile.WithLock(codexConfigFile(base), func() error {
		return writeCodexCredentialLocked(a, d, true)
	})
}

func writeCodexCredentialLocked(a Account, d object, switchLogin bool) (err error) {
	base := codexBaseDir()
	if filepath.Base(a.source) == "auth.json" {
		base = filepath.Dir(a.source)
	}
	mode, secure, err := codexWriteStore(base, switchLogin)
	if err != nil {
		return err
	}
	var change *codexLoginChange
	if switchLogin {
		change, err = reconcileCodexConfig(base, d)
		if err != nil {
			return err
		}
		defer func() {
			if err == nil || change == nil {
				return
			}
			if restoreErr := restoreCodexForcedLoginLocked(base, change.previous, change.applied); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore Codex login mode: %w", restoreErr))
			}
		}()
	}
	if secure {
		secureErr := codexSecureWrite(base, d)
		if secureErr == nil {
			// Remove the fallback only after a successful secure write.
			if err := os.Remove(codexAuthPath(base)); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove replaced Codex auth file: %w", err)
			}
		} else if mode != "auto" {
			return secureErr
		} else {
			_, found, readErr := codexSecureRead(base)
			if readErr != nil {
				return readErr
			}
			if !found {
				if err := codexJSONWrite(codexAuthPath(base), d); err != nil {
					return err
				}
			} else {
				// Never accept a file fallback while a different secure login
				// remains visible in Codex's auto store.
				current, err := readEffectiveCodexAuthAt(base, a, true)
				if err != nil || !reflect.DeepEqual(current, d) {
					return secureErr
				}
			}
		}
	} else if err := codexJSONWrite(a.source, d); err != nil {
		return err
	}
	if switchLogin {
		// The final check follows discovery's precedence, including auto's
		// last usable secure/file fallback, not only the pre-write choice.
		actual, err := readEffectiveCodexAuthAt(base, a, true)
		if err != nil {
			return fmt.Errorf("read back effective Codex auth: %w", err)
		}
		if !reflect.DeepEqual(actual, d) {
			return errors.New("Codex read back a different account after the switch")
		}
		return verifyCodexLoginPolicy(base, d)
	}
	_, err = verifyCodexAccount(a, base)
	return err
}

func verifyCodexAccount(a Account, base string) (object, error) {
	_, secure, err := codexWriteStore(base, false)
	if err != nil {
		return nil, err
	}
	if secure {
		// Refresh-only records have no access token but may hold a refresh token.
		doc, found, err := codexSecureRead(base)
		if err != nil {
			return nil, fmt.Errorf("read back Codex auth store: %w", err)
		}
		if !found {
			return nil, errors.New("Codex secure auth store is empty")
		}
		return doc, nil
	}
	doc, err := readDoc(a.source)
	if err != nil {
		return nil, fmt.Errorf("read back Codex auth store: %w", err)
	}
	return doc, nil
}

func codexForcedLogin(d object) string {
	if codexAPIKeyAuth(d) {
		return "api"
	}
	return "chatgpt"
}

func verifyCodexLoginPolicy(base string, d object) error {
	_, forced, err := codexConfiguredLogin(base)
	if err != nil {
		return err
	}
	if forced != "" && forced != codexForcedLogin(d) {
		return errors.New("Codex config.toml login mode changed during the switch; retry")
	}
	return nil
}

// The legacy whole-file restore could replace newer unrelated configuration.
// Restore only when the target field still has the value this switch applied.
func restoreCodexForcedLoginLocked(base, previous, applied string) error {
	path := codexConfigFile(base)
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	_, current, err := codexLoginConfig(raw)
	if err != nil {
		return err
	}
	if current == previous {
		return nil
	}
	if current != applied {
		return errors.New("login policy changed concurrently; kept the newer edit")
	}
	reconciled, err := replaceCodexForcedLogin(raw, previous)
	if err != nil {
		return err
	}
	return codexConfigWrite(path, string(reconciled))
}

// TOML parsing below is deliberately limited to simple root-level auth-policy
// settings. Other values are not parsed, reconstructed, or formatted.
type codexTOMLSetting struct {
	key, value string
	start, end int
}

func leadingTOMLSpace(s string) int { return len(s) - len(strings.TrimLeft(s, " \t")) }

func codexTOMLEquals(line string) int {
	quote := byte(0)
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			if quote == '"' {
				i++
			}
		case '\'', '"':
			if quote == 0 {
				quote = line[i]
			} else if quote == line[i] {
				quote = 0
			}
		case '=':
			if quote == 0 {
				return i
			}
		case '#':
			if quote == 0 {
				return -1
			}
		}
	}
	return -1
}

func codexTOMLKey(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if raw[0] != '"' && raw[0] != '\'' {
		return raw, nil
	}
	quote := raw[0]
	end := 1
	for end < len(raw) && raw[end] != quote {
		if quote == '"' && raw[end] == '\\' {
			end++
		}
		end++
	}
	if end >= len(raw) || strings.TrimSpace(raw[end+1:]) != "" {
		return "", errors.New("invalid quoted TOML key")
	}
	if quote == '"' {
		return strconv.Unquote(raw)
	}
	return raw[1 : len(raw)-1], nil
}

func codexRootSetting(line string) (codexTOMLSetting, error) {
	var setting codexTOMLSetting
	eq := codexTOMLEquals(line)
	if eq < 0 {
		return setting, nil
	}
	key, err := codexTOMLKey(line[:eq])
	if err != nil {
		return setting, err
	}
	if key != "forced_login_method" && key != "cli_auth_credentials_store" {
		return setting, nil
	}
	value, consumed, ok := scanTOMLString(line[eq+1:])
	if !ok {
		return setting, errors.New("unsupported non-string " + key)
	}
	return codexTOMLSetting{key: key, value: value, start: eq + 1 + leadingTOMLSpace(line[eq+1:]), end: eq + 1 + consumed}, nil
}

func scanTOMLString(rhs string) (string, int, bool) {
	start := leadingTOMLSpace(rhs)
	if start >= len(rhs) || rhs[start] != '\'' && rhs[start] != '"' {
		return "", 0, false
	}
	quote := rhs[start]
	for i := start + 1; i < len(rhs); i++ {
		if quote == '"' && rhs[i] == '\\' {
			i++
			continue
		}
		if rhs[i] != quote {
			continue
		}
		rest := strings.TrimSpace(rhs[i+1:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", 0, false
		}
		if quote == '"' {
			value, err := strconv.Unquote(rhs[start : i+1])
			return value, i + 1, err == nil
		}
		return rhs[start+1 : i], i + 1, true
	}
	return "", 0, false
}

func codexTableHeader(line string) bool {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "[") {
		return false
	}
	pair := strings.HasPrefix(line, "[[")
	quote := byte(0)
	for i := 1; i < len(line); i++ {
		switch line[i] {
		case '\\':
			if quote == '"' {
				i++
			}
		case '\'', '"':
			if quote == 0 {
				quote = line[i]
			} else if quote == line[i] {
				quote = 0
			}
		case ']':
			if quote != 0 || pair && (i+1 >= len(line) || line[i+1] != ']') {
				continue
			}
			rest := line[i+1:]
			if pair {
				rest = line[i+2:]
			}
			rest = strings.TrimSpace(rest)
			return rest == "" || strings.HasPrefix(rest, "#")
		}
	}
	return false
}

func codexRootMultiline(lines []string, line int) (int, bool) {
	eq := codexTOMLEquals(lines[line])
	if eq < 0 {
		return line, false
	}
	rhs := lines[line][eq+1:]
	start := leadingTOMLSpace(rhs)
	if start+3 > len(rhs) {
		return line, false
	}
	quote := rhs[start]
	if quote != '\'' && quote != '"' || start+2 >= len(rhs) || rhs[start+1] != quote || rhs[start+2] != quote {
		return line, false
	}
	for end := line; end < len(lines); end++ {
		text, offset := lines[end], 0
		if end == line {
			offset = eq + 1 + start + 3
		}
		for offset < len(text) {
			if quote == '"' && text[offset] == '\\' {
				offset += 2
				continue
			}
			if offset+3 > len(text) || text[offset] != quote || text[offset+1] != quote || text[offset+2] != quote {
				offset++
				continue
			}
			rest := strings.TrimSpace(text[offset+3:])
			if rest != "" && !strings.HasPrefix(rest, "#") {
				return line, false
			}
			return end, true
		}
	}
	return line, true
}

func codexRootSettingAt(lines []string, i int) (codexTOMLSetting, int, error) {
	eq := codexTOMLEquals(lines[i])
	if eq < 0 {
		return codexTOMLSetting{}, i, nil
	}
	key, err := codexTOMLKey(lines[i][:eq])
	if err != nil {
		return codexTOMLSetting{}, i, err
	}
	if end, multiline := codexRootMultiline(lines, i); multiline {
		if key == "cli_auth_credentials_store" || key == "forced_login_method" {
			return codexTOMLSetting{}, end, errors.New(key + " must be a basic or literal string")
		}
		return codexTOMLSetting{key: key}, end, nil
	}
	setting, err := codexRootSetting(lines[i])
	return setting, i, err
}

func scanCodexLoginConfig(raw []byte, fn func(codexTOMLSetting) error) error {
	root := true
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		if codexTableHeader(lines[i]) {
			root = false
			continue
		}
		if !root {
			continue
		}
		setting, end, err := codexRootSettingAt(lines, i)
		i = end
		if err != nil {
			return err
		}
		if setting.key == "" {
			continue
		}
		if err := fn(setting); err != nil {
			return err
		}
	}
	return nil
}

func codexLoginConfig(raw []byte) (mode, forced string, err error) {
	err = scanCodexLoginConfig(raw, func(s codexTOMLSetting) error {
		switch s.key {
		case "cli_auth_credentials_store":
			if s.value != "auto" && s.value != "file" && s.value != "keyring" {
				return fmt.Errorf("unsupported %s", s.key)
			}
			mode = s.value
		case "forced_login_method":
			if s.value != "chatgpt" && s.value != "api" {
				return fmt.Errorf("unsupported %s", s.key)
			}
			forced = s.value
		}
		return nil
	})
	return mode, forced, err
}

func replaceCodexForcedLogin(raw []byte, value string) ([]byte, error) {
	newline := "\n"
	if bytes.Contains(raw, []byte("\r\n")) {
		newline = "\r\n"
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	root := true
	changed := false
	for i := 0; i < len(lines); i++ {
		if codexTableHeader(lines[i]) {
			root = false
			continue
		}
		if !root {
			continue
		}
		setting, end, err := codexRootSettingAt(lines, i)
		i = end
		if err != nil {
			return nil, err
		}
		if setting.key == "forced_login_method" {
			lines[i] = lines[i][:setting.start] + strconv.Quote(value) + lines[i][setting.end:]
			changed = true
		}
	}
	if !changed {
		return nil, errors.New("Codex login policy was removed concurrently; kept the newer edit")
	}
	return []byte(strings.Join(lines, newline)), nil
}

func reconcileCodexConfig(base string, d object) (*codexLoginChange, error) {
	return reconcileCodexConfigLocked(base, d)
}

func reconcileCodexConfigLocked(base string, d object) (*codexLoginChange, error) {
	path := codexConfigFile(base)
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil // no explicit policy to conflict with the selected login
	}
	if err != nil {
		return nil, fmt.Errorf("read Codex config.toml: %w", err)
	}
	_, previous, err := codexLoginConfig(raw)
	if err != nil {
		return nil, fmt.Errorf("read Codex config.toml: %w", err)
	}
	applied := codexForcedLogin(d)
	if previous == "" || previous == applied {
		return nil, nil
	}
	reconciled, err := replaceCodexForcedLogin(raw, applied)
	if err != nil {
		return nil, fmt.Errorf("read Codex config.toml: %w", err)
	}
	// Preserve an unrelated edit already visible before writing. Post-write
	// policy and document reads prevent false success; rollback is field-only.
	current, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(current, raw) {
		return nil, errors.New("Codex config.toml changed while switching; retry")
	}
	if err := codexConfigWrite(path, string(reconciled)); err != nil {
		return nil, fmt.Errorf("update Codex config.toml: %w", err)
	}
	if err := verifyCodexLoginPolicy(base, d); err != nil {
		return nil, errors.New("Codex config.toml did not retain the required login mode")
	}
	return &codexLoginChange{previous: previous, applied: applied}, nil
}
