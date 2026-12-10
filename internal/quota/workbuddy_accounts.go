package quota

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func workBuddySharedAuthDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "CodeBuddyExtension", "Data", "Public", "auth")
	case "windows":
		return filepath.Join(home, "AppData", "Local", "CodeBuddyExtension", "Data", "Public", "auth")
	default:
		return filepath.Join(home, ".local", "share", "CodeBuddyExtension", "Data", "Public", "auth")
	}
}

func workBuddyAuthPath(provider string) string {
	dir := workBuddySharedAuthDir()
	if dir == "" {
		return ""
	}
	name := "workbuddy-desktop.info"
	if provider == "workbuddyai" {
		name = "workbuddy-desktop-ai.info"
	}
	return filepath.Join(dir, name)
}

func workBuddyLogoutMarker(path string) string { return path + ".logged-out" }

func readWorkBuddyAccount(provider, path string) (object, error) {
	if _, err := os.Stat(workBuddyLogoutMarker(path)); err == nil {
		return nil, errors.New("WorkBuddy is signed out")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var session object
	if json.Unmarshal(b, &session) != nil {
		return nil, errors.New("invalid WorkBuddy login JSON")
	}
	international := provider == "workbuddyai"
	encrypted := wbContainsEncrypted(session)
	rootFields := object{}
	if encrypted {
		for _, name := range wbRootTokenFields {
			if wbContainsEncrypted(session[name]) {
				rootFields[name] = true
			}
		}
		session, err = wbDecodeSession(session, international)
		if err != nil {
			return nil, err
		}
	}
	doc := canonicalTencentSession(session)
	if encrypted {
		// Capture decrypts the session for quota and identity use, but the
		// writer still needs to know the official file's native envelope when
		// the live file is absent or signed out. Root token copies are only
		// encrypted in some domestic layouts, so remember their field names
		// without retaining any ciphertext.
		doc["workbuddy_encrypted"] = true
		if len(rootFields) > 0 {
			doc["workbuddy_root_encrypted"] = rootFields
		}
	}
	if str(doc["access_token"]) == "" {
		return nil, errors.New("WorkBuddy login has no access token")
	}
	return doc, nil
}

func workBuddyAccountObject(doc, base object) object {
	account := tencentAccountObject(doc, base)
	for key, value := range map[string]any{
		"type": "personal", "accountType": "", "idp": "", "oneidAccountId": "",
		"areaInfoComplete": false, "isCurrentOneIdEnterprise": false,
		"isFirstLogin": false, "pluginEnabled": true,
	} {
		if _, ok := account[key]; !ok {
			account[key] = value
		}
	}
	if _, ok := account["deployStatus"]; !ok {
		account["deployStatus"] = object{"statusCode": 0, "statusMsg": "", "detailMsg": ""}
	}
	if _, ok := account["sso"]; !ok {
		account["sso"] = object{"domain": "", "domainModifiedTimes": 0}
	}
	return account
}

func mergeWorkBuddyAccounts(items []any, current object) []any {
	out := make([]any, 0, len(items)+1)
	uid := str(current["uid"])
	found := false
	for _, item := range items {
		account := cloneObject(obj(item))
		if len(account) == 0 {
			continue
		}
		if uid != "" && str(account["uid"]) == uid {
			account = cloneObject(current)
			found = true
		} else {
			account["lastLogin"] = false
		}
		out = append(out, account)
	}
	if !found {
		out = append(out, cloneObject(current))
	}
	return out
}

func updateWorkBuddySession(doc, base object, international bool) object {
	// Keep the live root layout and account lists. The target capture supplies
	// auth/profile data; combining the two avoids both outgoing login-state
	// leakage and loss of accounts added after the target was captured.
	root := cloneObject(base)
	if len(root) == 0 {
		root = cloneObject(obj(doc["session"]))
	}
	access := str(doc["access_token"])
	refresh := str(doc["refresh_token"])
	expires := doc["expires_at"]
	if expires == nil || numberValue(expires) == 0 {
		expires = at(doc, "session", "auth", "expiresAt")
	}
	domain := str(doc["domain"])
	if domain == "" {
		domain = firstString(obj(root["auth"]), "domain")
	}
	account := workBuddyAccountObject(doc, root)
	auth := tencentCapturedAuth(doc)
	clearTencentAuthIdentity(auth)
	tokenType := firstString(auth, "tokenType", "token_type")
	if tokenType == "" {
		tokenType = "Bearer"
	}
	now := time.Now().UnixMilli()
	expiresAt := int64(numberValue(expires))
	auth["accessToken"] = access
	auth["refreshToken"] = refresh
	auth["tokenType"] = tokenType
	auth["domain"] = domain
	auth["lastRefreshTime"] = now
	if expiresAt > 0 {
		auth["expiresAt"] = expiresAt
		auth["expiresIn"] = maxInt64(0, (expiresAt-now)/1000)
		refreshExpiresAt := int64(numberValue(auth["refreshExpiresAt"]))
		if refreshExpiresAt <= 0 {
			refreshExpiresAt = expiresAt
		}
		auth["refreshExpiresAt"] = refreshExpiresAt
		auth["refreshExpiresIn"] = maxInt64(0, (refreshExpiresAt-now)/1000)
	} else {
		if _, ok := auth["expiresIn"]; !ok {
			auth["expiresIn"] = 0
		}
		if _, ok := auth["refreshExpiresIn"]; !ok {
			auth["refreshExpiresIn"] = 0
		}
	}
	if _, ok := auth["scope"]; !ok {
		auth["scope"] = "openid profile offline_access email"
	}

	// WorkBuddy's desktop auth file has evolved through mixed layouts. Update
	// token copies already present, but do not introduce copies a minimal new
	// file never had.
	for key, authKey := range map[string]string{
		"accessToken": "accessToken", "access_token": "accessToken", "token": "accessToken",
		"refreshToken": "refreshToken", "refresh_token": "refreshToken", "tokenType": "tokenType",
		"token_type": "tokenType", "domain": "domain", "sessionState": "sessionState", "scope": "scope",
		"expiresAt": "expiresAt", "expires_at": "expiresAt", "refreshExpiresAt": "refreshExpiresAt",
		"expiresIn": "expiresIn", "refreshExpiresIn": "refreshExpiresIn", "lastRefreshTime": "lastRefreshTime",
	} {
		previousValue, exists := root[key]
		if !exists {
			continue
		}
		if (authKey == "accessToken" || authKey == "refreshToken") && strings.TrimSpace(str(previousValue)) == "" {
			delete(root, key)
			continue
		}
		value := auth[authKey]
		if value == nil {
			delete(root, key)
			continue
		}
		if authKey == "accessToken" {
			uid := str(account["uid"])
			if previous := str(previousValue); strings.Contains(previous, "+") && uid != "" {
				value = uid + "+" + access
			}
		}
		root[key] = value
	}
	for key, accountKey := range map[string]string{
		"uid": "uid", "nickname": "nickname", "name": "nickname",
		"enterpriseId": "enterpriseId", "enterprise_id": "enterpriseId",
		"enterpriseName": "enterpriseName", "enterprise_name": "enterpriseName",
	} {
		if _, exists := root[key]; exists {
			root[key] = account[accountKey]
		}
	}
	if _, exists := root["email"]; exists {
		root["email"] = account["email"]
	}
	root["account"] = account
	root["auth"] = auth
	root["accounts"] = mergeWorkBuddyAccounts(arr(root["accounts"]), account)
	root["allAccounts"] = mergeWorkBuddyAccounts(arr(root["allAccounts"]), account)
	return root
}

func writeWorkBuddyAccount(provider, path string, doc object) error {
	if str(doc["access_token"]) == "" {
		return errors.New("credential has no access token")
	}
	international := provider == "workbuddyai"
	var existingRaw []byte
	var existing object
	encrypted := doc["workbuddy_encrypted"] == true
	if b, err := os.ReadFile(path); err == nil {
		existingRaw = b
		if json.Unmarshal(b, &existing) == nil {
			encrypted = wbContainsEncrypted(existing) || doc["workbuddy_encrypted"] == true
			if encrypted {
				if decoded, err := wbDecodeSession(existing, international); err == nil {
					existing = decoded
				} else {
					return err
				}
			}
		} else {
			return errors.New("existing WorkBuddy login is invalid JSON")
		}
	}
	base := existing
	if len(base) == 0 {
		base = cloneObject(obj(doc["session"]))
	}
	session := updateWorkBuddySession(doc, base, international)
	written := session
	if encrypted {
		var err error
		template := object{}
		_ = json.Unmarshal(existingRaw, &template)
		if len(template) == 0 {
			if rootFields := obj(doc["workbuddy_root_encrypted"]); rootFields != nil {
				for name := range rootFields {
					template[name] = object{"$wbEncrypted": 1}
				}
			}
		}
		written, err = wbEncodeSession(session, template, international)
		if err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(written, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWriteBytes(path, data, ".workbuddy-*"); err != nil {
		return err
	}
	_ = os.Remove(workBuddyLogoutMarker(path))
	return nil
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
