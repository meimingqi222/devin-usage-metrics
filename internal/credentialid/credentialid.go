// Package credentialid names the account a provider credential document
// belongs to. It reads only identity claims, never a token.
package credentialid

import (
	"encoding/base64"
	"encoding/json"
	"sort"
	"strings"
)

// grokIssuer is the only token issuer the Grok CLI writes into auth.json.
const grokIssuer = "https://auth.x.ai"

// GrokEntry selects the Grok login inside an auth.json-shaped document. The
// file can hold foreign entries — a `cursor::session` object with the same
// refresh_token shape has been observed in the wild — so an entry counts
// only when it credibly belongs to x.ai, and iteration is sorted so every
// reader (identity, tokens, quota) picks the same entry every time. Go map
// order is random; picking "the first entry with a refresh_token" produced
// a different account per process and unstable stable keys.
func GrokEntry(doc map[string]any) (string, map[string]any) {
	keys := make([]string, 0, len(doc))
	for k := range doc {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		entry := obj(doc[k])
		if entry == nil {
			continue
		}
		if str(entry["refresh_token"]) == "" {
			continue
		}
		if str(entry["oidc_issuer"]) != grokIssuer && !strings.HasPrefix(k, grokIssuer+"::") {
			continue
		}
		return k, entry
	}
	return "", nil
}

// Identity is what a credential document says about its account. Stable is
// the provider's own account key, empty when the document carries none.
// Name is a display name the document carries (a nickname); it never feeds
// the stable key.
type Identity struct {
	Stable string
	Email  string
	Name   string
	Plan   string
}

// Of reads provider's identity claims from its credential document.
func Of(provider string, doc map[string]any) Identity {
	switch provider {
	case "claude":
		oauth := obj(doc["claudeAiOauth"])
		accountInfo := obj(doc["oauthAccount"])
		email := str(oauth["emailAddress"])
		if email == "" {
			email = str(accountInfo["emailAddress"])
		}
		if email == "" {
			email = str(doc["email"])
		}
		account := str(accountInfo["accountUuid"])
		if account == "" {
			account = str(oauth["accountUuid"])
		}
		// The organization stays out of the key. It is the workspace a
		// sign-in is used in, not who signed in: a copy this app completed
		// from .claude.json keyed email|org|account, the same login keyed
		// email|account where Claude Code keeps its organization inside
		// claudeAiOauth, and a device with another organization selected
		// keyed a third. One account then listed once per shape after a
		// sync. The account ID extends the key when a document carries it.
		return Identity{Stable: join(email, account), Email: email, Plan: str(oauth["subscriptionType"])}
	case "codex":
		tokens := obj(doc["tokens"])
		claims := jwtClaims(str(tokens["id_token"]))
		auth := obj(claims["https://api.openai.com/auth"])
		email := str(claims["email"])
		if email == "" {
			email = str(obj(claims["https://api.openai.com/profile"])["email"])
		}
		if email == "" {
			email = str(doc["email"])
		}
		account := str(tokens["account_id"])
		if account == "" {
			account = str(auth["chatgpt_account_id"])
		}
		return Identity{Stable: join(email, account), Email: email, Plan: str(auth["chatgpt_plan_type"])}
	case "antigravity":
		token := doc
		if nested := obj(doc["token"]); nested != nil {
			token = nested
		}
		idToken := str(token["id_token"])
		if idToken == "" {
			// The macOS keychain value keeps id_token beside token{}.
			idToken = str(doc["id_token"])
		}
		claims := jwtClaims(idToken)
		email := str(claims["email"])
		if email == "" {
			// Windows Antigravity state and some keychain payloads keep the
			// account email beside the opaque tokens instead of an id_token.
			email = str(doc["id_token_email"])
		}
		if email == "" {
			email = str(doc["email"])
		}
		return Identity{Stable: join(email, str(claims["sub"])), Email: email}
	case "grok":
		if _, entry := GrokEntry(doc); entry != nil {
			email := str(entry["email"])
			if email == "" {
				email = str(entry["email_address"])
			}
			return Identity{Stable: join(email, str(entry["user_id"])), Email: email, Plan: str(entry["plan"])}
		}
	case "workbuddy", "workbuddyai", "codebuddy", "codebuddycn":
		email := PlausibleEmail(str(doc["email"]))
		uid := str(doc["uid"])
		enterprise := str(doc["enterprise_id"])
		return Identity{Stable: join(email, uid, enterprise), Email: email, Name: str(doc["nickname"])}
	case "trae", "traecn":
		email := PlausibleEmail(str(doc["email"]))
		uid := str(doc["user_id"])
		if uid == "" {
			uid = str(doc["uid"])
		}
		return Identity{Stable: join(email, uid), Email: email, Name: str(doc["nickname"]), Plan: str(doc["plan_type"])}
	case "devin":
		email := str(doc["email"])
		if email == "" {
			email = str(doc["github_email"])
		}
		// A UserStatus protobuf read into the email slot (the shape a wrong
		// field read stamped once) is not an identity: keeping it files the
		// account under binary noise and syncs that noise to every device.
		email = PlausibleEmail(email)
		account := str(doc["account_id"])
		if account == "" {
			account = str(doc["devin_account_id"])
		}
		// The org ID stays out of the key. Every member shares it, and each
		// device's CLI keeps whichever organization it had selected: one
		// account reached sync as email|org-a from one device and email|org-b
		// from another, and listed twice. It is the workspace a switch writes
		// back with the sign-in, not a claim of who signed in. Alone it is no
		// identity either: two logins in one organization would file under one
		// record. The account ID extends the key when a document carries it.
		return Identity{Stable: join(email, account), Email: email, Plan: str(doc["plan"])}
	}
	return Identity{}
}

// Claims is the identity the agent or issuer actually wrote, without the
// fields this app stamps for naming. Of merges those stamped values back in
// (doc["email"], Antigravity's id_token_email row) because they are the only
// name some documents carry; comparing two documents' provenance needs the
// unmerged form - a stamped name cannot testify which account signed the
// tokens.
func Claims(provider string, doc map[string]any) Identity {
	switch provider {
	case "claude":
		oauth := obj(doc["claudeAiOauth"])
		accountInfo := obj(doc["oauthAccount"])
		email := str(oauth["emailAddress"])
		if email == "" {
			email = str(accountInfo["emailAddress"])
		}
		account := str(accountInfo["accountUuid"])
		if account == "" {
			account = str(oauth["accountUuid"])
		}
		// No organization here either: Of and Claims must agree on the key.
		return Identity{Stable: join(email, account), Email: email, Plan: str(oauth["subscriptionType"])}
	case "codex":
		tokens := obj(doc["tokens"])
		claims := jwtClaims(str(tokens["id_token"]))
		auth := obj(claims["https://api.openai.com/auth"])
		email := str(claims["email"])
		if email == "" {
			email = str(obj(claims["https://api.openai.com/profile"])["email"])
		}
		account := str(tokens["account_id"])
		if account == "" {
			account = str(auth["chatgpt_account_id"])
		}
		return Identity{Stable: join(email, account), Email: email, Plan: str(auth["chatgpt_plan_type"])}
	case "antigravity":
		token := doc
		if nested := obj(doc["token"]); nested != nil {
			token = nested
		}
		idToken := str(token["id_token"])
		if idToken == "" {
			idToken = str(doc["id_token"])
		}
		claims := jwtClaims(idToken)
		return Identity{Stable: join(str(claims["email"]), str(claims["sub"])), Email: str(claims["email"])}
	case "grok":
		return Of(provider, doc)
	case "workbuddy", "workbuddyai", "codebuddy", "codebuddycn", "trae", "traecn", "devin":
		return Of(provider, doc)
	}
	return Identity{}
}

// Label is the account name a person reads: email first, then the document's
// display name, then the stable key.
func Label(provider string, id Identity) string {
	if id.Email != "" {
		return id.Email
	}
	if id.Name != "" {
		return id.Name
	}
	if id.Stable != "" {
		return id.Stable
	}
	switch provider {
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	case "antigravity":
		return "Antigravity"
	case "grok":
		return "Grok"
	case "workbuddy":
		return "WorkBuddy"
	case "workbuddyai":
		return "WorkBuddy AI"
	case "codebuddy":
		return "CodeBuddy"
	case "codebuddycn":
		return "CodeBuddy CN"
	case "trae":
		return "Trae"
	case "traecn":
		return "Trae CN"
	case "devin":
		return "Devin"
	}
	return provider
}

func join(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "|")
}

// plausibleEmail keeps an address that could name an account and drops the
// binary noise a wrong protobuf read once stamped into the email slot.
func PlausibleEmail(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || strings.Count(value, "@") != 1 {
		return ""
	}
	local, domain, _ := strings.Cut(value, "@")
	if local == "" || !strings.Contains(domain, ".") {
		return ""
	}
	for _, r := range value {
		if r < 0x20 || r > 0x7e || r == '$' || r == ' ' {
			return ""
		}
	}
	return value
}

func jwtClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	if json.Unmarshal(b, &claims) != nil {
		return nil
	}
	return claims
}

func obj(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func str(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}
