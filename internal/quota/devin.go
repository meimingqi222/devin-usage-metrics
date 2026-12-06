package quota

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const devinCLISourcePrefix = "devin-cli:"

func devinCLIPaths() (string, string) {
	cred := homePath(".local/share/devin/credentials.toml")
	if _, err := os.Stat(cred); err != nil {
		if dir, _ := os.UserConfigDir(); dir != "" {
			cred = filepath.Join(dir, "devin", "credentials.toml")
		}
	}
	cfg := homePath(".config/devin/config.json")
	if _, err := os.Stat(cfg); err != nil {
		if dir, _ := os.UserConfigDir(); dir != "" {
			cfg = filepath.Join(dir, "devin", "config.json")
		}
	}
	return cred, cfg
}

func devinCLI() (string, string) {
	cred, cfg := devinCLIPaths()
	b, _ := os.ReadFile(cred)
	token := ""
	for _, line := range strings.Split(string(b), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(key) == "windsurf_api_key" {
			token = parseTOMLString(strings.TrimSpace(value))
		}
	}
	d, _ := readDoc(cfg)
	return token, str(at(d, "devin", "org_id"))
}

func devinCLIDoc() (object, error) {
	token, org := devinCLI()
	if token == "" {
		return nil, errors.New("Devin CLI credential is unavailable")
	}
	return object{"windsurf_api_key": token, "org_id": org}, nil
}

// DevinCLIStoreAccount names the Devin CLI's live sign-in store even when it
// holds no login yet. A switch must create the first CLI login instead of
// refusing because nothing is signed in there.
func DevinCLIStoreAccount() Account {
	cred, _ := devinCLIPaths()
	return Account{Key: "devin-cli", Provider: "devin", Label: "Devin CLI", source: devinCLISourcePrefix + cred}
}

// DevinAPIKey returns the CLI/IDE token from a normalized or cockpit-tools
// account document. Cookie-only quota accounts intentionally return empty.
func DevinAPIKey(doc map[string]any) string {
	for _, key := range []string{"windsurf_api_key", "api_key", "session_token", "devin_session_token", "github_access_token", "copilot_token"} {
		if value := str(doc[key]); value != "" {
			return value
		}
	}
	return ""
}

func DevinOrg(doc map[string]any) string {
	if value := str(doc["org_id"]); value != "" {
		return value
	}
	return str(doc["devin_org_id"])
}

// DevinCLIAccount reports whether a saved document can be injected into the
// Devin CLI. Web cookie records remain quota-only.
func DevinCLIAccount(doc map[string]any) bool {
	return DevinAPIKey(doc) != "" && DevinOrg(doc) != ""
}

func writeDevinCLI(doc map[string]any) error {
	token, org := DevinAPIKey(doc), DevinOrg(doc)
	if token == "" || org == "" {
		return errors.New("Devin CLI account requires an API key and organization ID")
	}
	credPath, cfgPath := devinCLIPaths()
	return writeDevinCLIAt(credPath, cfgPath, token, org)
}

// writeDevinCLIAt puts a sign-in into the CLI's own files: the session token
// in credentials.toml and the organization in config.json. Every other
// setting stays as it is, and a config write that fails puts the previous
// login back.
func writeDevinCLIAt(credPath, cfgPath, token, org string) error {
	oldCred, credErr := os.ReadFile(credPath)
	cfg, _ := os.ReadFile(cfgPath)
	if len(bytes.TrimSpace(cfg)) == 0 {
		cfg = []byte("{}\n")
	}
	var config object
	if err := json.Unmarshal(cfg, &config); err != nil || config == nil {
		return errors.New("Devin config.json is unreadable")
	}
	if config["devin"] == nil {
		config["devin"] = object{}
	}
	devin := obj(config["devin"])
	if devin == nil {
		return errors.New("Devin config.json has an unexpected devin section")
	}
	devin["org_id"] = org
	encoded, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWriteBytes(credPath, []byte(replaceTOMLString(string(oldCred), "windsurf_api_key", token)), ".devin-*"); err != nil {
		return err
	}
	if err := atomicWriteBytes(cfgPath, append(encoded, '\n'), ".devin-*"); err != nil {
		// Put the previous login back so a failed switch leaves nothing
		// half-written, and no file behind where there was none.
		if os.IsNotExist(credErr) {
			_ = os.Remove(credPath)
		} else {
			_ = atomicWriteBytes(credPath, oldCred, ".devin-*")
		}
		return err
	}
	return nil
}

func parseTOMLString(value string) string {
	value = strings.TrimSpace(value)
	if unquoted, err := strconv.Unquote(value); err == nil {
		return unquoted
	}
	if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
		return value[1 : len(value)-1]
	}
	return strings.TrimSpace(value)
}

// replaceTOMLString sets a top-level key of a TOML document in place:
// comments, other keys and every table stay as they are, and a missing key
// joins the top-level table instead of whichever table ends the file.
func replaceTOMLString(content, key, value string) string {
	lines := strings.Split(content, "\n")
	top, last := len(lines), 0
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "[") {
			top = i
			break
		}
	}
	entry := key + " = " + tomlString(value)
	for i := 0; i < top; i++ {
		body := strings.TrimSuffix(lines[i], "\r")
		trimmed := strings.TrimSpace(body)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if trimmed != "" {
			last = i + 1
		}
		if name, _, ok := strings.Cut(trimmed, "="); ok && strings.Trim(strings.TrimSpace(name), `"`) == key {
			lines[i] = body[:len(body)-len(strings.TrimLeft(body, " \t"))] + entry + lines[i][len(body):]
			return strings.Join(lines, "\n")
		}
	}
	lines = append(lines, "")
	copy(lines[last+1:], lines[last:])
	lines[last] = entry
	if content != "" && !strings.HasSuffix(content, "\n") {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

// tomlString quotes a value as a TOML basic string. JSON's escapes are all
// valid there, and unlike strconv.Quote it never emits \x or \v.
func tomlString(value string) string {
	b, _ := json.Marshal(value)
	return string(b)
}
