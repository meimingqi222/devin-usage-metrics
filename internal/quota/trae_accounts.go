package quota

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/credentialid"
)

const (
	traeDefaultProviderID    = "icube.cloudide"
	traeAuthKeyPrefix        = "iCubeAuthInfo://"
	traeServerKeyPrefix      = "iCubeServerData://"
	traeEntitlementKeyPrefix = "iCubeEntitlementInfo://"
	traeDeviceKeyPrefix      = "iCubeAuthInfo://icube-dc:"
	traeUserTagKey           = "iCubeAuthInfo://usertag"
	traeIntlClientID         = "ono9krqynydwx5"
)

func isTraeProvider(provider string) bool { return provider == "trae" || provider == "traecn" }

func traeStoragePath(provider string) string {
	name := "Trae"
	if provider == "traecn" {
		name = "Trae CN"
	}
	root := electronAppDataDir(name)
	if runtime.GOOS == "darwin" {
		root = homePath("Library/Application Support/" + name)
	}
	if root == "" {
		return ""
	}
	return filepath.Join(root, "User", "globalStorage", "storage.json")
}

func readJSONObjectFile(path string) (object, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var root object
	if json.Unmarshal(b, &root) != nil {
		return nil, errors.New("invalid Trae storage JSON")
	}
	return root, nil
}

func jsonStringObject(value any) object {
	switch v := value.(type) {
	case map[string]any:
		return cloneObject(v)
	case string:
		var out object
		if json.Unmarshal([]byte(v), &out) == nil {
			return out
		}
	}
	return nil
}

func traeDecodeStorageObject(value any) object {
	decoded := traeDecodePossiblyEncryptedJSON(value)
	return jsonStringObject(decoded)
}

func traeIsDeviceAuthKey(key string) bool { return strings.HasPrefix(key, traeDeviceKeyPrefix) }
func traeIsUserAuthKey(key string) bool {
	return strings.HasPrefix(key, traeAuthKeyPrefix) && key != traeUserTagKey && !traeIsDeviceAuthKey(key)
}

func traeStorageProviderID(root object) string {
	keys := make([]string, 0, len(root))
	for key := range root {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if traeIsUserAuthKey(key) {
			return strings.TrimPrefix(key, traeAuthKeyPrefix)
		}
	}
	for _, prefix := range []string{traeServerKeyPrefix, traeEntitlementKeyPrefix} {
		for _, key := range keys {
			if strings.HasPrefix(key, prefix) {
				provider := strings.TrimPrefix(key, prefix)
				if provider != "" && !strings.HasPrefix(provider, "icube-dc:") {
					return provider
				}
			}
		}
	}
	return traeDefaultProviderID
}

func pickPath(v any, path ...string) any {
	current := v
	for _, key := range path {
		m := obj(current)
		if m == nil {
			return nil
		}
		current = m[key]
	}
	return current
}

func pickString(v any, paths ...[]string) string {
	for _, path := range paths {
		value := pickPath(v, path...)
		if s := strings.TrimSpace(str(value)); s != "" {
			return s
		}
		switch n := value.(type) {
		case float64:
			if n != 0 {
				return jsonNumber(n)
			}
		}
	}
	return ""
}

func jsonNumber(n float64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func pickInt(v any, paths ...[]string) int64 {
	for _, path := range paths {
		if n := numberValue(pickPath(v, path...)); n != 0 {
			return int64(n)
		}
	}
	return 0
}

func normalizeUnixSeconds(n int64) int64 {
	if n > 10000000000 {
		return n / 1000
	}
	return n
}

func pickTimestamp(v any, paths ...[]string) int64 {
	for _, path := range paths {
		value := pickPath(v, path...)
		if n := numberValue(value); n != 0 {
			return normalizeUnixSeconds(int64(n))
		}
		if text := strings.TrimSpace(str(value)); text != "" {
			for _, format := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.000Z", "2006-01-02 15:04:05"} {
				if parsed, err := time.Parse(format, text); err == nil {
					return parsed.Unix()
				}
			}
		}
	}
	return 0
}

func decodeTraeUserTagMap(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parse := func(text string) map[string]string {
		var value object
		if json.Unmarshal([]byte(text), &value) != nil {
			return nil
		}
		out := map[string]string{}
		for uid, item := range value {
			uid = strings.TrimSpace(uid)
			tag := strings.ToLower(strings.TrimSpace(str(item)))
			if uid != "" && tag != "" {
				out[uid] = tag
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	if parsed := parse(raw); parsed != nil {
		return parsed
	}
	encoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil
	}
	plain, err := traeDecryptValue(encoded)
	if err != nil {
		return nil
	}
	return parse(string(plain))
}

func encodeTraeUserTagMap(values map[string]string) (string, error) {
	if len(values) == 0 {
		return "", nil
	}
	data, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	encrypted, err := traeEncryptValue(data)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(encrypted), nil
}

func traeUserTag(root object, userID string, auth, server object) string {
	raw := str(root[traeUserTagKey])
	var values map[string]string
	legacy := ""
	if raw != "" {
		values = decodeTraeUserTagMap(raw)
		if userID != "" && values[userID] != "" {
			return values[userID]
		}
		if values == nil && !strings.Contains(raw, "{") && len(raw) < 128 && !strings.ContainsAny(raw, "+/=") {
			// A legacy single tag is lower-case text and remains authoritative
			// over older auth mirrors.
			legacy = strings.ToLower(strings.TrimSpace(raw))
		}
	}
	if legacy != "" {
		return legacy
	}
	for _, source := range []object{auth, server} {
		for _, path := range [][]string{{"account", "userTag"}, {"userTag"}, {"callbackQuery", "userTag"}, {"rawQuery", "userTag"}, {"data", "userTag"}} {
			if tag := strings.ToLower(strings.TrimSpace(str(pickPath(source, path...)))); tag != "" {
				return tag
			}
		}
	}
	// The sole-entry map is only a compatibility fallback for captures whose
	// auth payload omitted the tag. An explicit auth tag must win because the
	// sole entry can belong to another account after a switch.
	if len(values) == 1 {
		for _, tag := range values {
			return tag
		}
	}
	return ""
}

func traeStorageDeviceKeyPair(root, auth, server object) (object, string) {
	want := pickString(auth,
		[]string{"deviceInfo", "DeviceID"}, []string{"deviceInfo", "deviceId"}, []string{"DeviceID"}, []string{"deviceId"}, []string{"callbackQuery", "device_id"}, []string{"callbackQuery", "x_device_id"})
	if want == "" {
		want = pickString(server,
			[]string{"deviceInfo", "DeviceID"}, []string{"deviceInfo", "deviceId"}, []string{"DeviceID"}, []string{"deviceId"}, []string{"callbackQuery", "device_id"}, []string{"callbackQuery", "x_device_id"})
	}
	keys := make([]string, 0, len(root))
	for key := range root {
		if traeIsDeviceAuthKey(key) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	var fallback object
	var fallbackID string
	for _, key := range keys {
		deviceID := strings.TrimPrefix(key, traeDeviceKeyPrefix)
		pair := traeDecodeStorageObject(root[key])
		if pair == nil || firstString(pair, "privateKeyPEM", "private_key_pem") == "" || firstString(pair, "publicKeyPEM", "public_key_pem") == "" {
			continue
		}
		if want != "" && deviceID == want {
			return pair, deviceID
		}
		if fallback == nil {
			fallback, fallbackID = pair, deviceID
		}
	}
	return fallback, fallbackID
}

func readTraeAccount(provider, path string) (object, error) {
	root, err := readJSONObjectFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("Trae is %w", ErrSignedOut)
	}
	if err != nil {
		return nil, err
	}
	providerID := traeStorageProviderID(root)
	authKey := traeAuthKeyPrefix + providerID
	serverKey := traeServerKeyPrefix + providerID
	entitlementKey := traeEntitlementKeyPrefix + providerID
	auth := traeDecodeStorageObject(root[authKey])
	if auth == nil {
		auth = traeDecodeStorageObject(root[traeAuthKeyPrefix+traeDefaultProviderID])
	}
	server := jsonStringObject(root[serverKey])
	if server == nil {
		server = jsonStringObject(root[traeServerKeyPrefix+traeDefaultProviderID])
	}
	entitlement := jsonStringObject(root[entitlementKey])
	if entitlement == nil {
		entitlement = jsonStringObject(root[traeEntitlementKeyPrefix+traeDefaultProviderID])
	}
	if auth == nil {
		auth = object{}
	}
	access := pickString(auth,
		[]string{"accessToken"}, []string{"access_token"}, []string{"token"},
		[]string{"data", "accessToken"}, []string{"data", "access_token"}, []string{"auth", "accessToken"}, []string{"auth", "token"})
	if access == "" {
		access = pickString(server, []string{"accessToken"}, []string{"access_token"}, []string{"token"}, []string{"data", "accessToken"}, []string{"data", "token"})
	}
	refresh := pickString(auth,
		[]string{"refreshToken"}, []string{"refresh_token"}, []string{"RefreshToken"},
		[]string{"exchangeResponse", "Result", "RefreshToken"}, []string{"data", "refreshToken"}, []string{"data", "refresh_token"})
	userID := pickString(auth,
		[]string{"userId"}, []string{"user_id"}, []string{"uid"}, []string{"id"}, []string{"data", "userId"}, []string{"data", "uid"}, []string{"user", "id"})
	if userID == "" {
		userID = pickString(server, []string{"userId"}, []string{"user_id"}, []string{"uid"}, []string{"id"}, []string{"account", "uid"}, []string{"data", "userId"}, []string{"data", "uid"}, []string{"user", "id"})
	}
	if access == "" {
		if refresh == "" && userID == "" {
			// Nothing of an account is stored: the user signed out, or never
			// signed in. A saved account may be written here. A token or an
			// identity without an access token is something else, and it is
			// not overwritten.
			return nil, fmt.Errorf("Trae is %w", ErrSignedOut)
		}
		return nil, errors.New("Trae local storage has no access token")
	}
	email := pickString(auth,
		[]string{"email"}, []string{"account", "email"}, []string{"account", "nonPlainTextEmail"}, []string{"NonPlainTextEmail"}, []string{"data", "email"}, []string{"user", "email"}, []string{"userInfo", "email"})
	if email == "" {
		email = pickString(server, []string{"email"}, []string{"data", "email"}, []string{"user", "email"})
	}
	nickname := pickString(auth,
		[]string{"nickname"}, []string{"name"}, []string{"displayName"}, []string{"account", "username"}, []string{"data", "nickname"}, []string{"user", "nickname"}, []string{"user", "name"})
	if nickname == "" {
		nickname = pickString(server, []string{"nickname"}, []string{"name"}, []string{"displayName"}, []string{"data", "nickname"}, []string{"user", "name"})
	}
	expires := pickTimestamp(auth,
		[]string{"expiresAt"}, []string{"expiredAt"}, []string{"expires_at"}, []string{"TokenExpireAt"}, []string{"exchangeResponse", "Result", "TokenExpireAt"}, []string{"data", "expiresAt"})
	if expires == 0 {
		expires = pickTimestamp(server, []string{"expiresAt"}, []string{"expires_at"}, []string{"data", "expiresAt"})
	}
	plan := pickString(entitlement,
		[]string{"identityStr"}, []string{"identity_str"}, []string{"user_pay_identity_str"}, []string{"entitlementInfo", "identityStr"}, []string{"data", "user_pay_identity_str"})
	if plan == "" {
		plan = pickString(server, []string{"entitlementInfo", "identityStr"}, []string{"identityStr"}, []string{"data", "entitlementInfo", "identityStr"})
	}
	planReset := pickTimestamp(entitlement,
		[]string{"detail", "subscription_renew_time"}, []string{"detail", "subscriptionRenewTime"}, []string{"data", "detail", "subscription_renew_time"}, []string{"entitlementInfo", "detail", "subscription_renew_time"}, []string{"entitlementInfo", "detail", "subscriptionRenewTime"})
	if planReset == 0 {
		planReset = pickTimestamp(server, []string{"entitlementInfo", "detail", "subscription_renew_time"}, []string{"entitlementInfo", "detail", "subscriptionRenewTime"})
	}
	if pair, deviceID := traeStorageDeviceKeyPair(root, auth, server); pair != nil {
		if obj(auth["deviceKeyPair"]) == nil {
			auth["deviceKeyPair"] = pair
		}
		if deviceID != "" && pickString(auth, []string{"deviceInfo", "DeviceID"}, []string{"deviceInfo", "deviceId"}, []string{"DeviceID"}, []string{"deviceId"}) == "" {
			deviceInfo := cloneObject(obj(auth["deviceInfo"]))
			deviceInfo["DeviceID"] = deviceID
			auth["deviceInfo"] = deviceInfo
		}
	}
	usertag := traeUserTag(root, userID, auth, server)
	return object{
		"access_token": access, "refresh_token": refresh,
		"token_type": pickString(auth, []string{"tokenType"}, []string{"token_type"}, []string{"TokenType"}, []string{"data", "tokenType"}),
		"expires_at": expires, "email": email, "user_id": userID, "nickname": nickname,
		"plan_type": plan, "plan_reset_at": planReset,
		"auth_raw": auth, "entitlement_raw": entitlement, "server_raw": server,
		"usertag_raw": usertag, "provider_id": providerID,
	}, nil
}

func mergeMissingObjects(primary, fallback object) object {
	out := cloneObject(primary)
	for key, value := range fallback {
		if _, exists := out[key]; !exists {
			out[key] = value
		}
	}
	return out
}

func traeRFC3339Millis(seconds int64) string {
	if seconds <= 0 {
		seconds = time.Now().Add(24 * time.Hour).Unix()
	}
	return time.Unix(seconds, 0).UTC().Format("2006-01-02T15:04:05.000Z")
}

func updateTraeAuth(doc, existing object, provider string) object {
	incoming := cloneObject(obj(doc["auth_raw"]))
	if len(incoming) == 0 {
		incoming = object{}
	}
	incomingAccount := cloneObject(obj(incoming["account"]))
	incomingUserRegion := cloneObject(obj(incoming["userRegion"]))
	auth := mergeMissingObjects(incoming, existing)
	access := str(doc["access_token"])
	refresh := str(doc["refresh_token"])
	auth["token"] = access
	auth["accessToken"] = access
	if refresh != "" {
		auth["refreshToken"] = refresh
	}
	if tokenType := firstString(doc, "token_type", "tokenType"); tokenType != "" {
		if _, existed := auth["tokenType"]; existed {
			auth["tokenType"] = tokenType
		} else if _, existed := auth["token_type"]; existed {
			auth["token_type"] = tokenType
		}
	}
	if uid := str(doc["user_id"]); uid != "" {
		auth["userId"] = uid
	}
	expires := normalizeUnixSeconds(int64(numberValue(doc["expires_at"])))
	expiredAt := traeRFC3339Millis(expires)
	auth["expiredAt"] = expiredAt
	if _, ok := auth["refreshExpiredAt"]; !ok {
		auth["refreshExpiredAt"] = expiredAt
	}
	if _, ok := auth["tokenReleaseAt"]; !ok {
		auth["tokenReleaseAt"] = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	host := pickString(auth, []string{"host"}, []string{"loginHost"}, []string{"callbackQuery", "host"}, []string{"Result", "AIPayHost"}, []string{"Result", "AIHost"})
	if host == "" {
		if provider == "traecn" {
			host = "https://api.trae.cn"
		} else {
			host = "https://grow-normal.trae.ai"
		}
	}
	if !strings.HasPrefix(host, "http") {
		host = "https://" + strings.TrimLeft(host, "/")
	}
	auth["host"] = host
	auth["loginHost"] = host
	if str(auth["authClientId"]) == "" {
		auth["authClientId"] = traeIntlClientID
	}
	account := mergeMissingObjects(incomingAccount, obj(existing["account"]))
	if len(account) == 0 {
		account = cloneObject(obj(auth["account"]))
	}
	if username := str(doc["nickname"]); username != "" {
		account["username"] = username
	} else if str(account["username"]) == "" {
		account["username"] = str(doc["email"])
	}
	if email := str(doc["email"]); email != "" {
		account["email"] = email
	}
	if _, ok := account["iss"]; !ok {
		account["iss"] = ""
	}
	if _, ok := account["iat"]; !ok {
		account["iat"] = 0
	}
	if _, ok := account["organization"]; !ok {
		account["organization"] = ""
	}
	if _, ok := account["work_country"]; !ok {
		account["work_country"] = ""
	}
	if scope := str(account["scope"]); strings.EqualFold(scope, "trae") {
		account["scope"] = "marscode"
	} else if scope == "" {
		account["scope"] = "marscode"
	}
	if _, ok := account["loginScope"]; !ok {
		account["loginScope"] = "trae"
	}
	// These profile fields can live either on the auth root or inside the
	// nested account in official captures. Write the resolved value even when
	// it is empty; otherwise a sparse target inherits the outgoing account's
	// profile through the merge above.
	for _, item := range []struct {
		key  string
		path [][]string
	}{
		{"avatar_url", [][]string{{"AvatarUrl"}, {"avatar_url"}, {"account", "avatar_url"}}},
		{"description", [][]string{{"Description"}, {"description"}, {"account", "description"}}},
		{"storeCountryCode", [][]string{{"StoreCountry"}, {"storeCountry"}, {"account", "storeCountryCode"}}},
		{"storeCountrySrc", [][]string{{"StoreCountrySrc"}, {"storeCountrySrc"}, {"account", "storeCountrySrc"}}},
	} {
		// Resolve profile data only from the selected sign-in (and its
		// server capture). Never use the merged live object here: its missing
		// fields describe the outgoing account, not the target.
		value := pickString(incoming, item.path...)
		if value == "" {
			value = pickString(obj(doc["server_raw"]), item.path...)
		}
		account[item.key] = value
	}
	region := ""
	for _, source := range []object{incoming, obj(doc["server_raw"])} {
		region = pickString(source,
			[]string{"account", "storeRegion"}, []string{"storeRegion"}, []string{"loginRegion"},
			[]string{"callbackQuery", "userRegion"}, []string{"userRegion"}, []string{"userRegion", "region"}, []string{"userRegion", "_aiRegion"},
			[]string{"AIRegion"}, []string{"region"}, []string{"aiRegion"})
		if region != "" {
			break
		}
	}
	if region == "" {
		region = "UNKNOWN"
	} else {
		switch strings.ToLower(region) {
		case "cn", "china-north":
			region = "CN"
		case "sg", "singapore-central":
			region = "SG"
		case "us", "us-east", "us-east-1":
			region = "US"
		case "usttp":
			region = "USTTP"
		case "unknown":
			region = "UNKNOWN"
		}
	}
	account["storeRegion"] = region
	userTag := strings.ToLower(str(doc["usertag_raw"]))
	if userTag == "" {
		// Official Trae payloads use row as the default tag rather than an
		// empty string.
		userTag = "row"
	}
	account["userTag"] = userTag
	auth["account"] = account
	userRegion := mergeMissingObjects(incomingUserRegion, obj(existing["userRegion"]))
	userRegion["region"] = region
	userRegion["_aiRegion"] = region
	auth["userRegion"] = userRegion
	if provider == "traecn" {
		auth["platformId"] = "trae_cn"
		auth["platformName"] = "Trae CN"
		auth["authDomain"] = "www.trae.cn"
	} else {
		auth["platformId"] = "trae"
		auth["platformName"] = "Trae"
		auth["authDomain"] = "www.trae.ai"
	}
	auth["authClientId"] = traeIntlClientID
	// Trae treats these as optional legacy mirrors. Keep them when the
	// official auth object had them, but do not introduce new copies.
	if _, existed := auth["region"]; existed {
		auth["region"] = region
	}
	if _, existed := auth["aiRegion"]; existed {
		auth["aiRegion"] = region
	}
	return auth
}

func traeJSONString(value any) (string, error) {
	b, err := json.Marshal(value)
	return string(b), err
}

func traeEncryptedJSONString(value any) (string, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	encrypted, err := traeEncryptValue(b)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(encrypted), nil
}

func writeTraeAccount(provider, path string, doc object) error {
	if str(doc["access_token"]) == "" {
		return errors.New("credential has no access token")
	}
	root := object{}
	if existing, err := readJSONObjectFile(path); err == nil {
		root = existing
	}
	providerID := str(doc["provider_id"])
	if providerID == "" {
		providerID = traeStorageProviderID(root)
	}
	authKey := traeAuthKeyPrefix + providerID
	existingAuth := traeDecodeStorageObject(root[authKey])
	if existingAuth == nil {
		existingAuth = object{}
	}
	auth := updateTraeAuth(doc, existingAuth, provider)
	encodedAuth, err := traeEncryptedJSONString(auth)
	if err != nil {
		return err
	}
	root[authKey] = encodedAuth

	// Trae requires the device proof beside the account auth. The proof is
	// account/device-bound, so it must be carried in the captured auth payload.
	keyPair := obj(auth["deviceKeyPair"])
	if keyPair == nil && firstString(auth, "privateKeyPEM", "private_key_pem") != "" && firstString(auth, "publicKeyPEM", "public_key_pem") != "" {
		keyPair = auth
	}
	if keyPair != nil {
		deviceID := pickString(auth,
			[]string{"deviceInfo", "DeviceID"}, []string{"deviceInfo", "deviceId"}, []string{"DeviceID"}, []string{"deviceId"}, []string{"callbackQuery", "device_id"}, []string{"callbackQuery", "x_device_id"})
		if deviceID == "" {
			deviceID = pickString(obj(doc["server_raw"]),
				[]string{"deviceInfo", "DeviceID"}, []string{"deviceInfo", "deviceId"}, []string{"DeviceID"}, []string{"deviceId"}, []string{"callbackQuery", "device_id"}, []string{"callbackQuery", "x_device_id"})
		}
		if deviceID == "" {
			for key := range root {
				if traeIsDeviceAuthKey(key) {
					deviceID = strings.TrimPrefix(key, traeDeviceKeyPrefix)
					break
				}
			}
		}
		if deviceID != "" {
			encodedPair, err := traeEncryptedJSONString(object{
				"privateKeyPEM": firstString(keyPair, "privateKeyPEM", "private_key_pem"),
				"publicKeyPEM":  firstString(keyPair, "publicKeyPEM", "public_key_pem"),
			})
			if err != nil {
				return err
			}
			root[traeDeviceKeyPrefix+deviceID] = encodedPair
		}
	}

	if entitlement := obj(doc["entitlement_raw"]); len(entitlement) > 0 {
		encoded, err := traeJSONString(entitlement)
		if err != nil {
			return err
		}
		root[traeEntitlementKeyPrefix+providerID] = encoded
	}
	if server := obj(doc["server_raw"]); len(server) > 0 {
		encoded, err := traeJSONString(server)
		if err != nil {
			return err
		}
		root[traeServerKeyPrefix+providerID] = encoded
	}

	userID := str(doc["user_id"])
	tag := strings.ToLower(str(doc["usertag_raw"]))
	if tag == "" {
		tag = "row"
	}
	if userID != "" && tag != "" {
		values := decodeTraeUserTagMap(str(root[traeUserTagKey]))
		if values == nil {
			values = map[string]string{}
		}
		values[userID] = tag
		if encoded, err := encodeTraeUserTagMap(values); err == nil && encoded != "" {
			root[traeUserTagKey] = encoded
		} else if err != nil {
			return err
		}
	} else if tag != "" {
		// Without a user ID the target tag cannot be keyed into Trae's
		// per-account map. Preserve that map rather than replacing every other
		// account's tag with the global default.
		if decodeTraeUserTagMap(str(root[traeUserTagKey])) == nil {
			root[traeUserTagKey] = tag
		}
	}

	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteBytes(path, data, ".trae-*")
}

// TraeStoragePath returns Trae's global storage.json path for the provider.
func TraeStoragePath(provider string) string { return traeStoragePath(provider) }

// TraeDataDir returns Trae's per-user data directory for the provider.
func TraeDataDir(provider string) string {
	name := "Trae"
	if provider == "traecn" {
		name = "Trae CN"
	}
	return electronAppDataDir(name)
}

// TraeLoginResult carries the identity and raw captures an in-app Trae
// OAuth sign-in produced, for TraeLoginDocument.
type TraeLoginResult struct {
	AccessToken      string
	RefreshToken     string
	TokenType        string
	ExpiresAt        int64
	Email            string
	UserID           string
	Nickname         string
	LoginHost        string
	LoginRegion      string
	LoginTraceID     string
	PlatformID       string
	PlatformName     string
	AuthClientID     string
	AuthDomain       string
	CallbackQuery    map[string]any
	ExchangeResponse map[string]any
	APIHost          string
	DeviceInfo       map[string]any
	DeviceKeyPair    map[string]any
	UserTag          string
}

// TraeLoginDocument assembles the credential document an in-app Trae OAuth
// sign-in produces, in the same shape readTraeAccount returns, so
// writeTraeAccount and the identity code work unchanged.
func TraeLoginDocument(provider string, in TraeLoginResult) map[string]any {
	auth := object{
		"accessToken":      in.AccessToken,
		"loginHost":        in.LoginHost,
		"loginRegion":      in.LoginRegion,
		"loginTraceID":     in.LoginTraceID,
		"platformId":       in.PlatformID,
		"platformName":     in.PlatformName,
		"authClientId":     in.AuthClientID,
		"authDomain":       in.AuthDomain,
		"callbackQuery":    cloneObject(in.CallbackQuery),
		"exchangeResponse": cloneObject(in.ExchangeResponse),
	}
	if in.RefreshToken != "" {
		auth["refreshToken"] = in.RefreshToken
	}
	if in.UserID != "" {
		auth["userId"] = in.UserID
	}
	if in.Nickname != "" {
		auth["account"] = object{"username": in.Nickname}
	}
	if in.APIHost != "" {
		auth["apiHost"] = in.APIHost
	}
	if len(in.DeviceInfo) > 0 {
		auth["deviceInfo"] = in.DeviceInfo
	}
	if len(in.DeviceKeyPair) > 0 {
		auth["deviceKeyPair"] = in.DeviceKeyPair
	}
	if in.UserTag != "" {
		auth["userTag"] = in.UserTag
	}
	// A masked or placeholder address is not an account name.
	email := credentialid.PlausibleEmail(in.Email)
	if strings.Contains(email, "*") {
		email = ""
	}
	server := object{
		"loginHost":    in.LoginHost,
		"loginRegion":  in.LoginRegion,
		"loginTraceID": in.LoginTraceID,
		"platform": object{
			"platformId":   in.PlatformID,
			"platformName": in.PlatformName,
			"authClientId": in.AuthClientID,
			"authDomain":   in.AuthDomain,
		},
	}
	return object{
		"access_token": in.AccessToken, "refresh_token": in.RefreshToken,
		"token_type": in.TokenType, "expires_at": normalizeUnixSeconds(in.ExpiresAt),
		"email": email, "user_id": in.UserID, "nickname": in.Nickname,
		"plan_type": "", "plan_reset_at": int64(0),
		"auth_raw": auth, "entitlement_raw": object{}, "server_raw": server,
		"usertag_raw": in.UserTag, "provider_id": traeDefaultProviderID,
	}
}
