package quota

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	tencentExtensionID          = "tencent-cloud.coding-copilot"
	codeBuddyDesktopSecretKey   = "planning-genie.new.accessToken"
	codeBuddyCNDesktopSecretKey = "planning-genie.new.accessTokencn"
)

func electronAppDataDir(name string) string {
	switch runtime.GOOS {
	case "windows":
		if base := os.Getenv("APPDATA"); base != "" {
			return filepath.Join(base, name)
		}
	case "darwin":
		return homePath("Library/Application Support/" + name)
	default:
		return homePath(".config/" + name)
	}
	return ""
}

func codeBuddyStatePath(provider string) string {
	name := "CodeBuddy"
	if provider == "codebuddycn" {
		name = "CodeBuddy CN"
	}
	root := electronAppDataDir(name)
	if root == "" {
		return ""
	}
	return filepath.Join(root, "User", "globalStorage", "state.vscdb")
}

func codeBuddySecretKey(provider string) string {
	if provider == "codebuddycn" {
		return codeBuddyCNDesktopSecretKey
	}
	return codeBuddyDesktopSecretKey
}

func codeBuddyMode(provider string) electronAppMode {
	if provider == "codebuddycn" {
		return electronCodeBuddyCN
	}
	return electronCodeBuddy
}

func isTencentProvider(provider string) bool {
	switch provider {
	case "workbuddy", "workbuddyai", "codebuddy", "codebuddycn":
		return true
	}
	return false
}

func cloneObject(v object) object {
	if v == nil {
		return object{}
	}
	b, _ := json.Marshal(v)
	out := object{}
	_ = json.Unmarshal(b, &out)
	return out
}

func firstString(v object, keys ...string) string {
	for _, key := range keys {
		if s := strings.TrimSpace(str(v[key])); s != "" {
			return s
		}
	}
	return ""
}

func numberValue(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	case string:
		var f float64
		if err := json.Unmarshal([]byte(n), &f); err == nil {
			return f
		}
	}
	return 0
}

func normalizeTencentToken(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.Index(raw, "+"); i >= 0 && i+1 < len(raw) {
		return strings.TrimSpace(raw[i+1:])
	}
	return raw
}

func tencentUIDFromToken(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.Index(raw, "+"); i > 0 {
		return strings.TrimSpace(raw[:i])
	}
	return ""
}

// tencentUIDFromJWT reads the JWT subject used by current WorkBuddy access
// tokens. It extracts only the account id; the token itself is never exposed.
func tencentUIDFromJWT(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		payload, err = base64.StdEncoding.DecodeString(parts[1])
		if err != nil {
			return ""
		}
	}
	var body object
	if json.Unmarshal(payload, &body) != nil {
		return ""
	}
	return strings.TrimSpace(str(body["sub"]))
}

func canonicalTencentSession(session object) object {
	auth := obj(session["auth"])
	account := obj(session["account"])
	access := firstString(session, "accessToken", "access_token", "token")
	if access == "" {
		access = firstString(auth, "accessToken", "access_token")
	}
	uid := firstString(session, "uid")
	if uid == "" {
		uid = firstString(account, "uid", "id", "uin")
	}
	prefixed := access
	if tokenUID := tencentUIDFromToken(prefixed); uid == "" {
		uid = tokenUID
	}
	if uid == "" {
		uid = tencentUIDFromJWT(normalizeTencentToken(prefixed))
	}
	access = normalizeTencentToken(access)
	refresh := firstString(session, "refreshToken", "refresh_token")
	if refresh == "" {
		refresh = firstString(auth, "refreshToken", "refresh_token")
	}
	expires := session["expiresAt"]
	if expires == nil || numberValue(expires) == 0 {
		expires = session["expires_at"]
	}
	if expires == nil || numberValue(expires) == 0 {
		expires = auth["expiresAt"]
	}
	if expires == nil || numberValue(expires) == 0 {
		expires = auth["expires_at"]
	}
	if n := int64(numberValue(expires)); n > 0 {
		if n < 100000000000 {
			n *= 1000
		}
		expires = n
	}
	domain := firstString(session, "domain")
	if domain == "" {
		domain = firstString(auth, "domain")
	}
	tokenType := firstString(session, "tokenType", "token_type")
	if tokenType == "" {
		tokenType = firstString(auth, "tokenType", "token_type")
	}
	email := firstString(session, "email")
	if email == "" {
		email = firstString(account, "email", "mail")
	}
	if email == "" {
		email = firstString(auth, "email")
	}
	nickname := firstString(session, "nickname", "name")
	if nickname == "" {
		nickname = firstString(account, "nickname", "name", "label")
	}
	enterpriseID := firstString(session, "enterpriseId", "enterprise_id")
	if enterpriseID == "" {
		enterpriseID = firstString(account, "enterpriseId", "enterprise_id")
	}
	enterpriseName := firstString(session, "enterpriseName", "enterprise_name")
	if enterpriseName == "" {
		enterpriseName = firstString(account, "enterpriseName", "enterprise_name")
	}
	return object{
		"access_token":    access,
		"refresh_token":   refresh,
		"expires_at":      expires,
		"domain":          domain,
		"token_type":      tokenType,
		"uid":             uid,
		"email":           email,
		"nickname":        nickname,
		"enterprise_id":   enterpriseID,
		"enterprise_name": enterpriseName,
		"session":         cloneObject(session),
	}
}

func parseTencentSessionText(raw string) (object, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("empty account session")
	}
	var session object
	if json.Unmarshal([]byte(raw), &session) != nil {
		// A legacy state row can be only the uid+token string.
		token := normalizeTencentToken(raw)
		if token == "" {
			return nil, errors.New("invalid account session")
		}
		uid := tencentUIDFromToken(raw)
		if uid == "" {
			uid = tencentUIDFromJWT(token)
		}
		return object{"access_token": token, "uid": uid, "session": object{}}, nil
	}
	doc := canonicalTencentSession(session)
	if str(doc["access_token"]) == "" {
		return nil, errors.New("account session has no access token")
	}
	return doc, nil
}

func readCodeBuddyAccount(provider, statePath string) (object, error) {
	raw, err := readElectronSecret(statePath, tencentExtensionID, codeBuddySecretKey(provider), codeBuddyMode(provider))
	if err != nil {
		return nil, err
	}
	return parseTencentSessionText(raw)
}

// tencentCapturedAuth returns the selected account's auth object. Unlike the
// live store, it is safe to carry forward unknown auth fields: they describe
// the same login being switched to.
func tencentCapturedAuth(doc object) object {
	session := obj(doc["session"])
	if auth := obj(session["auth"]); auth != nil {
		out := cloneObject(auth)
		// Nested auth is authoritative over root mirrors. Fold its snake-case
		// fields first so those mirrors can only fill genuinely missing values.
		normalizeTencentAuthAliases(out)
		// Some desktop layouts keep login fields at the root even when a
		// nested auth object exists. Those root values belong to the selected
		// capture, so use them as fallbacks without consulting the live store.
		for _, key := range []string{
			"sessionState", "scope", "domain", "tokenType", "expiresAt", "expiresIn",
			"refreshExpiresAt", "refreshExpiresIn", "lastRefreshTime",
		} {
			mergeMissing(out, key, session[key])
		}
		return out
	}
	if session != nil && (session["accessToken"] != nil || session["access_token"] != nil || session["refreshToken"] != nil || session["refresh_token"] != nil) {
		out := cloneObject(session)
		normalizeTencentAuthAliases(out)
		return out
	}
	return object{}
}

// normalizeTencentAuthAliases folds snake-case copies into the camel-case
// fields the desktop writer owns, then removes the aliases. Leaving both forms
// in place would keep a pre-renewal token visible beside its replacement.
func normalizeTencentAuthAliases(auth object) {
	for camel, snake := range map[string]string{
		"accessToken": "access_token", "refreshToken": "refresh_token", "tokenType": "token_type",
		"expiresAt": "expires_at", "refreshExpiresAt": "refresh_expires_at",
		"refreshExpiresIn": "refresh_expires_in", "lastRefreshTime": "last_refresh_time",
	} {
		mergeMissing(auth, camel, auth[snake])
		delete(auth, snake)
	}
	delete(auth, "token")
}

func mergeMissing(dst object, key string, value any) {
	if value == nil {
		return
	}
	if existing, ok := dst[key]; ok && existing != nil {
		if text, isString := existing.(string); !isString || strings.TrimSpace(text) != "" {
			return
		}
	}
	dst[key] = value
}

func tencentAccountObject(doc, base object) object {
	current := cloneObject(obj(obj(doc["session"])["account"]))
	if len(current) == 0 {
		current = cloneObject(obj(base["account"]))
	}
	// Identity and tenant fields belong to the selected account. Never fill
	// them from the outgoing session: an enterprise sign-out followed by a
	// personal sign-in would otherwise keep querying the old tenant.
	uid := str(doc["uid"])
	nickname := str(doc["nickname"])
	email := str(doc["email"])
	enterpriseID := str(doc["enterprise_id"])
	enterpriseName := str(doc["enterprise_name"])
	for key, value := range map[string]string{
		"id": uid, "uid": uid, "label": nickname, "nickname": nickname, "email": email,
		"enterpriseId": enterpriseID, "enterpriseName": enterpriseName,
	} {
		current[key] = value
	}
	current["pluginEnabled"] = true
	current["lastLogin"] = true
	return current
}

func clearTencentAuthIdentity(auth object) {
	for _, key := range []string{"email", "mail", "uid", "enterpriseId", "enterprise_id", "enterpriseName", "enterprise_name"} {
		delete(auth, key)
	}
}

func updateTencentSession(doc, _ object, international bool) object {
	// CodeBuddy's desktop session is a small converted credential document.
	// Build it fresh rather than merging the outgoing live object: any root
	// alias or auth field left behind would be read back as part of the new
	// account.
	root := object{}
	access := str(doc["access_token"])
	refresh := str(doc["refresh_token"])
	expires := doc["expires_at"]
	if expires == nil || numberValue(expires) == 0 {
		expires = at(doc, "session", "auth", "expiresAt")
	}
	domain := str(doc["domain"])
	if domain == "" {
		if international {
			domain = "www.codebuddy.ai"
		} else {
			domain = "www.codebuddy.cn"
		}
	}
	uid := str(doc["uid"])
	account := tencentAccountObject(doc, root)
	if uid == "" {
		uid = firstString(account, "uid", "id")
	}
	auth := tencentCapturedAuth(doc)
	clearTencentAuthIdentity(auth)
	if expires == nil || numberValue(expires) == 0 {
		expires = auth["expiresAt"]
	}
	tokenType := firstString(auth, "tokenType", "token_type")
	if tokenType == "" {
		tokenType = str(doc["token_type"])
	}
	if tokenType == "" {
		tokenType = "Bearer"
	}
	auth["accessToken"] = access
	auth["refreshToken"] = refresh
	auth["tokenType"] = tokenType
	auth["domain"] = domain
	auth["expiresAt"] = expires
	auth["expiresIn"] = expires
	if _, ok := auth["refreshExpiresIn"]; !ok {
		auth["refreshExpiresIn"] = 0
	}
	if _, ok := auth["refreshExpiresAt"]; !ok {
		auth["refreshExpiresAt"] = 0
	}
	auth["lastRefreshTime"] = time.Now().UnixMilli()

	id := "Tencent-Cloud.genie-ide"
	if !international {
		id = "Tencent-Cloud.genie-ide-cn"
	}
	root["id"] = id
	root["token"] = access
	root["refreshToken"] = refresh
	root["expiresAt"] = expires
	root["domain"] = domain
	if uid != "" {
		root["accessToken"] = uid + "+" + access
	} else {
		root["accessToken"] = access
	}
	// The merged official payload can carry top-level identity fields from
	// the outgoing login even though the minimal session shape does not need
	// them. Dropping them prevents read-back from preferring a stale uid or
	// tenant over the account object below.
	for _, key := range []string{"uid", "email", "nickname", "enterpriseId", "enterprise_id", "enterpriseName", "enterprise_name"} {
		delete(root, key)
	}
	root["converted"] = true
	root["account"] = account
	root["auth"] = auth
	return root
}

func writeCodeBuddyAccount(provider, statePath string, doc object) error {
	if str(doc["access_token"]) == "" {
		return errors.New("credential has no access token")
	}
	base := object{}
	if raw, err := readElectronSecret(statePath, tencentExtensionID, codeBuddySecretKey(provider), codeBuddyMode(provider)); err == nil {
		var existing object
		if json.Unmarshal([]byte(raw), &existing) == nil {
			base = existing
		}
	}
	if len(base) == 0 {
		base = cloneObject(obj(doc["session"]))
	}
	session := updateTencentSession(doc, base, provider == "codebuddy")
	plain, err := json.Marshal(session)
	if err != nil {
		return err
	}
	return writeElectronSecret(statePath, tencentExtensionID, codeBuddySecretKey(provider), string(plain), codeBuddyMode(provider))
}

func tencentLabel(doc object, fallback string) string {
	if email := strings.TrimSpace(str(doc["email"])); email != "" {
		return email
	}
	if nickname := strings.TrimSpace(str(doc["nickname"])); nickname != "" {
		return nickname
	}
	if uid := strings.TrimSpace(str(doc["uid"])); uid != "" {
		return uid
	}
	return fallback
}

// TencentLoginDocument assembles the credential document an in-app Tencent
// OAuth sign-in produces. token is the auth/token data object, account the
// login/account data object (nil when that lookup failed). The result is
// the same canonical shape readWorkBuddyAccount/readCodeBuddyAccount
// yield, so the store writers and identity code work unchanged.
func TencentLoginDocument(token, account map[string]any) map[string]any {
	session := object{
		"accessToken":    firstString(token, "accessToken", "access_token", "token"),
		"refreshToken":   firstString(token, "refreshToken", "refresh_token"),
		"expiresAt":      tencentLoginExpiry(token),
		"domain":         firstString(token, "domain"),
		"tokenType":      firstString(token, "tokenType", "token_type"),
		"uid":            firstString(account, "uid", "id", "uin"),
		"nickname":       firstString(account, "nickname", "name", "label"),
		"email":          firstString(account, "email", "mail"),
		"enterpriseId":   firstString(account, "enterpriseId", "enterprise_id"),
		"enterpriseName": firstString(account, "enterpriseName", "enterprise_name"),
		"account":        cloneObject(account),
		"auth":           cloneObject(token),
	}
	return canonicalTencentSession(session)
}

// tencentLoginExpiry mirrors the gateway's token_expiry_at: expiresAt is a
// timestamp that seconds values take a millisecond conversion, while
// expiresIn is a lifetime measured from now.
func tencentLoginExpiry(token object) int64 {
	n := int64(numberValue(token["expiresAt"]))
	if n == 0 {
		n = int64(numberValue(token["expires_at"]))
	}
	if n > 0 {
		if n < 100000000000 {
			n *= 1000
		}
		return n
	}
	seconds := int64(numberValue(token["expiresIn"]))
	if seconds == 0 {
		seconds = int64(numberValue(token["expires_in"]))
	}
	if seconds > 0 {
		return time.Now().UnixMilli() + seconds*1000
	}
	return 0
}

// TencentCredentialKind names the store a fresh Tencent sign-in lands in,
// matching what Account.CredentialKind reports for the live account.
func TencentCredentialKind(provider string) string {
	switch provider {
	case "codebuddy", "codebuddycn":
		if filepath.Ext(codeBuddyStatePath(provider)) == ".vscdb" {
			return "vscdb"
		}
	}
	return "file"
}
