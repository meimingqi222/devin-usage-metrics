package quota

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCanonicalTencentSessionExtractsJWTSubjectUID(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"uid-jwt"}`))
	doc := canonicalTencentSession(object{"accessToken": "header." + payload + ".sig"})
	if str(doc["uid"]) != "uid-jwt" {
		t.Fatalf("uid = %q", str(doc["uid"]))
	}
}

func TestTencentPostUsageUsesV2BillingRoute(t *testing.T) {
	var gotPath, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(body)
		gotBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`))
	}))
	defer server.Close()
	_, err := tencentPostUsage(t.Context(), server.URL, "get-user-resource-summary", map[string]string{}, object{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v2/billing/meter/get-user-resource-summary" {
		t.Fatalf("path = %q body %q", gotPath, gotBody)
	}
}

func TestWorkBuddyPackageUsageUsesUnversionedBillingRoute(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"Accounts":[],"TotalCount":0}}`))
	}))
	defer server.Close()
	_, err := tencentPostWorkBuddyUsage(t.Context(), server.URL, "get-user-resource-summary", map[string]string{}, object{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/billing/meter/get-user-resource-summary" {
		t.Fatalf("path = %q", gotPath)
	}
}

func TestParseTencentQuotaOfficialResourceShape(t *testing.T) {
	usage := object{"data": object{"Response": object{"Data": object{"Accounts": []any{
		object{"Status": 0, "PackageCode": "TCACA_code_002_AkiJS3ZHF5", "PackageName": "Pro", "CycleCapacitySizePrecise": "100", "CycleCapacityRemainPrecise": "25", "DeductionEndTime": time.Now().Add(48 * time.Hour).Unix()},
		object{"Status": 0, "PackageCode": "TCACA_code_009_0XmEQc2xOf", "PackageName": "Add-on", "CycleCapacitySizePrecise": "50", "CycleCapacityRemainPrecise": "40"},
		object{"Status": 2, "PackageCode": "TCACA_code_001_PqouKr6QWV", "PackageName": "Expired", "CycleCapacitySizePrecise": "999", "CycleCapacityRemainPrecise": "999"},
	}}}}}
	result := parseTencentQuota(usage, object{})
	if result.Plan != "pro" {
		t.Fatalf("plan = %q", result.Plan)
	}
	if len(result.Windows) != 2 {
		t.Fatalf("windows = %#v", result.Windows)
	}
	if result.Windows[0].UsedPercent != 75 {
		t.Fatalf("pro percent = %v", result.Windows[0].UsedPercent)
	}
	if result.Windows[1].UsedPercent != 20 {
		t.Fatalf("add-on percent = %v", result.Windows[1].UsedPercent)
	}
	if result.Extra != "65 / 150 credits" {
		t.Fatalf("extra = %q", result.Extra)
	}
}

func TestParseTencentQuotaNormalizesCreditsResources(t *testing.T) {
	usage := object{"resources": []any{
		object{"commodity_code": "TCACA_code_enterprise", "name": "Enterprise", "total": "200", "remaining": "150"},
	}}
	result := parseTencentQuota(usage, object{})
	if result.Plan != "enterprise" || len(result.Windows) != 1 || result.Windows[0].UsedPercent != 25 {
		t.Fatalf("result = %#v", result)
	}
}

func TestCanonicalTencentSessionReadsRootAndNestedFields(t *testing.T) {
	doc := canonicalTencentSession(object{
		"accessToken": "u-1+access", "refreshToken": "refresh", "expiresAt": float64(1800000000),
		"domain": "copilot.tencent.com", "uid": "u-1", "enterpriseId": "ent-1",
		"account": object{"nickname": "User", "enterpriseName": "Enterprise"},
		"auth":    object{"accessToken": "nested-access"},
	})
	if doc["access_token"] != "access" || doc["refresh_token"] != "refresh" || doc["uid"] != "u-1" {
		t.Fatalf("doc = %#v", doc)
	}
	if doc["expires_at"] != int64(1800000000000) || doc["enterprise_id"] != "ent-1" || doc["email"] != "" {
		t.Fatalf("doc = %#v", doc)
	}
}

func TestUpdateTencentSessionKeepsRelativeExpiresIn(t *testing.T) {
	expires := time.Now().Add(time.Hour).UnixMilli()
	doc := object{"access_token": "access", "refresh_token": "refresh", "expires_at": expires, "uid": "u", "nickname": "n", "email": "e"}
	session := updateTencentSession(doc, object{}, true)
	auth := obj(session["auth"])
	if auth["accessToken"] != "access" || auth["expiresAt"] != expires {
		t.Fatalf("auth = %#v", auth)
	}
	// Desktop CodeBuddy historically writes the absolute timestamp here; this
	// mirrors cockpit-tools' desktop session contract.
	if auth["expiresIn"] != expires {
		t.Fatalf("expiresIn = %#v", auth["expiresIn"])
	}
	if session["accessToken"] != "u+access" || session["id"] != "Tencent-Cloud.genie-ide" {
		t.Fatalf("session = %#v", session)
	}
}

func TestWorkBuddyWriteAndReadPlainSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workbuddy-desktop.info")
	old := object{
		"accessToken": "old-token", "refreshToken": "old-refresh", "uid": "old",
		"auth":     object{"accessToken": "old-token", "refreshToken": "old-refresh", "domain": "copilot.tencent.com"},
		"accounts": []any{object{"uid": "old", "lastLogin": true}, object{"uid": "other", "lastLogin": false}},
	}
	b, _ := json.Marshal(old)
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	doc := object{"access_token": "new-token", "refresh_token": "new-refresh", "expires_at": time.Now().Add(time.Hour).UnixMilli(), "uid": "new", "nickname": "New", "email": "new@example.test", "domain": "copilot.tencent.com"}
	if err := writeWorkBuddyAccount("workbuddy", path, doc); err != nil {
		t.Fatal(err)
	}
	got, err := readWorkBuddyAccount("workbuddy", path)
	if err != nil {
		t.Fatal(err)
	}
	if got["access_token"] != "new-token" || got["refresh_token"] != "new-refresh" || got["uid"] != "new" {
		t.Fatalf("got = %#v", got)
	}
	var written object
	b, _ = os.ReadFile(path)
	if err := json.Unmarshal(b, &written); err != nil {
		t.Fatal(err)
	}
	if written["accessToken"] != "new-token" || str(obj(written["auth"])["accessToken"]) != "new-token" {
		t.Fatalf("written tokens = %#v", written)
	}
	accounts := arr(written["accounts"])
	if len(accounts) != 3 || obj(accounts[1])["lastLogin"] != false {
		t.Fatalf("accounts = %#v", accounts)
	}
}

func TestTraeCryptoRoundTrip(t *testing.T) {
	plain := []byte(`{"accessToken":"token"}`)
	encrypted, err := traeEncryptValue(plain)
	if err != nil {
		t.Fatal(err)
	}
	got, err := traeDecryptValue(encrypted)
	if err != nil || string(got) != string(plain) {
		t.Fatalf("roundtrip %v %q", err, got)
	}
}

func TestTraeWriteAndReadAccount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "storage.json")
	expires := time.Now().Add(time.Hour).Unix()
	doc := object{
		"access_token": "new-access", "refresh_token": "new-refresh", "expires_at": expires,
		"user_id": "user-1", "email": "user@example.test", "nickname": "User", "usertag_raw": "row",
		"provider_id": traeDefaultProviderID,
		"auth_raw": object{
			"deviceInfo": object{"DeviceID": "device-1"}, "deviceKeyPair": object{"privateKeyPEM": "private", "publicKeyPEM": "public"},
		},
		"server_raw":      object{"entitlementInfo": object{"identityStr": "Pro"}},
		"entitlement_raw": object{"identityStr": "Pro"},
	}
	if err := writeTraeAccount("trae", path, doc); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "new-access") {
		t.Fatal("auth token was written unencrypted")
	}
	got, err := readTraeAccount("trae", path)
	if err != nil {
		t.Fatal(err)
	}
	if got["access_token"] != "new-access" || got["refresh_token"] != "new-refresh" || got["user_id"] != "user-1" || got["plan_type"] != "Pro" {
		t.Fatalf("got = %#v", got)
	}
	root, _ := readJSONObjectFile(path)
	if str(root[traeDeviceKeyPrefix+"device-1"]) == "" || str(root[traeUserTagKey]) == "" {
		t.Fatalf("missing device proof or usertag: %#v", root)
	}
}

func TestTraeUserTagPrefersSelectedAuthOverAmbiguousMap(t *testing.T) {
	encoded, err := encodeTraeUserTagMap(map[string]string{"other-user": "pro"})
	if err != nil {
		t.Fatal(err)
	}
	root := object{traeUserTagKey: encoded}
	auth := object{"account": object{"userTag": "row"}}
	if got := traeUserTag(root, "", auth, object{}); got != "row" {
		t.Fatalf("tag = %q", got)
	}
	if got := traeUserTag(root, "", object{}, object{}); got != "pro" {
		t.Fatalf("legacy sole-entry fallback = %q", got)
	}
}

func TestWriteTraeAccountWithoutUserIDPreservesTagMap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "storage.json")
	encoded, err := encodeTraeUserTagMap(map[string]string{"other-user": "pro"})
	if err != nil || encoded == "" {
		t.Fatalf("encode tag map: %v %q", err, encoded)
	}
	initial, _ := json.Marshal(object{traeUserTagKey: encoded})
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatal(err)
	}
	doc := object{"access_token": "new-access", "provider_id": traeDefaultProviderID}
	if err := writeTraeAccount("trae", path, doc); err != nil {
		t.Fatal(err)
	}
	root, _ := readJSONObjectFile(path)
	if str(root[traeUserTagKey]) != encoded {
		t.Fatalf("tag map replaced: %#v", root[traeUserTagKey])
	}
}

func TestParseTraeQuotaOfficialPackShape(t *testing.T) {
	reset := time.Now().Add(72 * time.Hour).Unix()
	usage := object{"data": object{"user_entitlement_pack_list": []any{
		object{"status": 1, "entitlement_base_info": object{"product_type": 0, "end_time": reset, "quota": object{"basic_usage_limit": 10, "bonus_usage_limit": 5}}, "usage": object{"basic_usage_amount": 5, "bonus_usage_amount": 1}},
		object{"status": 1, "entitlement_base_info": object{"product_type": 6, "end_time": reset, "quota": object{"basic_usage_limit": 100, "premium_model_fast_request_limit": 1000}}, "usage": object{"basic_usage_amount": 25, "premium_model_fast_amount": 250}},
	}}}
	international := parseTraeQuota(usage, object{}, object{}, false)
	if international.Plan != "ultra" || len(international.Windows) == 0 || international.Windows[0].UsedPercent != 25 {
		t.Fatalf("international = %#v", international)
	}
	cn := parseTraeQuota(usage, object{}, object{}, true)
	if cn.Windows[0].UsedPercent != 25 || cn.Extra != "750 / 1000 fast requests" {
		t.Fatalf("cn = %#v", cn)
	}
	if cn.Windows[0].ResetsAt != reset+1 {
		t.Fatalf("reset = %d want %d", cn.Windows[0].ResetsAt, reset+1)
	}
}

func TestParseTraeQuotaNestedQuotaAndCNExpressSelection(t *testing.T) {
	usage := object{"user_current_entitlement_list": object{"user_entitlement_pack_list": []any{
		object{"status": 1, "display_desc": "CNExpress", "entitlement_base_info": object{"product_type": 100, "product_extra": object{"subscription_extra": object{"quota": object{"basic_usage_limit": 50, "premium_model_fast_request_limit": 200}}}}, "usage": object{"basic_usage_amount": 10, "premium_model_fast_amount": 100}},
		object{"status": 1, "entitlement_base_info": object{"product_type": 6, "quota": object{"basic_usage_limit": 100}}, "usage": object{"basic_usage_amount": 90}},
	}}}
	result := parseTraeQuota(usage, object{}, object{}, true)
	if result.Plan != "cnexpress" || result.Windows[0].UsedPercent != 50 || result.Extra != "100 / 200 fast requests" {
		t.Fatalf("result = %#v", result)
	}
}

func TestTraeCNCreditBaseProductIncludesProPlusPack(t *testing.T) {
	if !traeCNCreditBaseProduct(5) {
		t.Fatal("product type 5 should be member credits")
	}
}

func TestParseTraeQuotaUsesCNCreditsModel(t *testing.T) {
	usage := object{"user_entitlement_pack_list": []any{
		object{"product_type": float64(100), "display_desc": "CNExpress", "usage": object{"credits_amount": float64(250)}, "entitlement_base_info": object{"product_type": float64(100), "quota": object{"credits_limit": float64(1000)}, "end_time": float64(1800000000)}},
		object{"product_type": float64(2), "usage": object{"credits_amount": float64(50)}, "entitlement_base_info": object{"product_type": float64(2), "quota": object{"credits_limit": float64(200)}}},
	}}
	result := parseTraeQuota(usage, object{}, object{}, true)
	if len(result.Windows) != 2 {
		t.Fatalf("windows = %#v", result.Windows)
	}
	if result.Windows[0].Label != "Member credits" || result.Windows[0].UsedPercent != 25 || result.Windows[1].Label != "Bonus credits" || result.Windows[1].UsedPercent != 25 {
		t.Fatalf("windows = %#v", result.Windows)
	}
	if result.Extra != "900 / 1200 credits" || result.ExtraKind != ExtraBalance {
		t.Fatalf("result = %#v", result)
	}
}

func TestUpdateWorkBuddySessionPreservesLiveAccountListAndTokenLayout(t *testing.T) {
	doc := object{
		"access_token": "target-access", "uid": "target-uid",
		"session": object{
			"accessToken": "target-access",
			"accounts":    []any{object{"uid": "stale-capture-account"}},
			"auth":        object{"accessToken": "target-access"},
		},
	}
	base := object{
		"auth":         object{"accessToken": "outgoing-access", "sessionState": "outgoing-session"},
		"accounts":     []any{object{"uid": "new-live-account"}},
		"sessionState": "outgoing-session",
	}
	updated := updateWorkBuddySession(doc, base, false)
	if updated["accessToken"] != nil {
		t.Fatalf("switch introduced a root accessToken copy: %#v", updated["accessToken"])
	}
	accounts := arr(updated["accounts"])
	if len(accounts) != 2 || str(obj(accounts[0])["uid"]) != "new-live-account" {
		t.Fatalf("accounts = %#v", accounts)
	}
	if obj(updated["auth"])["sessionState"] != nil || updated["sessionState"] != nil {
		t.Fatalf("session inherited outgoing state: %#v", updated)
	}
}

func TestTencentCapturedAuthKeepsNestedNumericRefreshExpiry(t *testing.T) {
	doc := object{"session": object{
		"refreshExpiresAt": float64(1000),
		"auth":             object{"accessToken": "target-access", "refreshExpiresAt": float64(2000)},
	}}
	auth := tencentCapturedAuth(doc)
	if int64(numberValue(auth["refreshExpiresAt"])) != 2000 {
		t.Fatalf("refreshExpiresAt = %#v", auth["refreshExpiresAt"])
	}
	doc = object{"session": object{
		"refreshExpiresAt": float64(1000),
		"auth":             object{"accessToken": "target-access", "refresh_expires_at": float64(3000)},
	}}
	auth = tencentCapturedAuth(doc)
	if int64(numberValue(auth["refreshExpiresAt"])) != 3000 {
		t.Fatalf("snake nested refreshExpiresAt = %#v", auth["refreshExpiresAt"])
	}
}

func TestUpdateWorkBuddySessionUsesTargetRootLoginState(t *testing.T) {
	doc := object{
		"access_token": "target-access",
		"session": object{
			"sessionState": "target-session", "scope": "target-scope",
			"auth": object{"accessToken": "target-access"},
		},
	}
	base := object{"sessionState": "outgoing-session", "scope": "outgoing-scope"}
	updated := updateWorkBuddySession(doc, base, false)
	if updated["sessionState"] != "target-session" || updated["scope"] != "target-scope" {
		t.Fatalf("root login state = %#v", updated)
	}
}

func TestUpdateTencentSessionDropsOutgoingTokenAliases(t *testing.T) {
	base := object{
		"access_token": "outgoing-access", "refresh_token": "outgoing-refresh",
		"auth": object{"accessToken": "outgoing-access", "refreshToken": "outgoing-refresh"},
	}
	doc := object{"access_token": "target-access", "uid": "target-uid"}
	session := updateTencentSession(doc, base, true)
	canonical := canonicalTencentSession(session)
	if canonical["access_token"] != "target-access" || canonical["refresh_token"] != "" {
		t.Fatalf("canonical = %#v session=%#v", canonical, session)
	}
}

func TestUpdateTencentSessionPreservesSelectedLoginMetadata(t *testing.T) {
	refreshExpires := time.Now().Add(24 * time.Hour).UnixMilli()
	doc := object{
		"access_token": "target-access",
		"session": object{"auth": object{
			"accessToken": "target-access", "sessionState": "target-session", "scope": "target-scope",
			"refreshExpiresAt": refreshExpires, "refreshExpiresIn": float64(3600),
		}},
	}
	session := updateTencentSession(doc, object{}, true)
	auth := obj(session["auth"])
	if auth["sessionState"] != "target-session" || auth["scope"] != "target-scope" || int64(numberValue(auth["refreshExpiresAt"])) != refreshExpires || int64(numberValue(auth["refreshExpiresIn"])) != 3600 {
		t.Fatalf("auth = %#v", auth)
	}
}

func TestUpdateTencentSessionRemovesSnakeCaseTokenAliases(t *testing.T) {
	doc := object{
		"access_token": "renewed-access", "refresh_token": "renewed-refresh",
		"session": object{"auth": object{
			"access_token": "old-access", "refresh_token": "old-refresh", "expires_at": float64(123),
		}},
	}
	session := updateTencentSession(doc, object{}, true)
	auth := obj(session["auth"])
	if auth["access_token"] != nil || auth["refresh_token"] != nil || auth["expires_at"] != nil {
		t.Fatalf("snake aliases retained: %#v", auth)
	}
	canonical := canonicalTencentSession(session)
	if canonical["access_token"] != "renewed-access" || canonical["refresh_token"] != "renewed-refresh" || int64(numberValue(canonical["expires_at"])) != 123000 {
		t.Fatalf("canonical = %#v auth=%#v", canonical, auth)
	}
}

func TestTencentSessionSwitchDoesNotRetainOutgoingPrivateAuthState(t *testing.T) {
	doc := object{
		"access_token": "target-access",
		"session": object{
			"account": object{"uid": "target-uid"},
			"auth":    object{"accessToken": "target-access"},
		},
	}
	base := object{"auth": object{"accessToken": "outgoing-access", "sessionState": "outgoing-session", "scope": "outgoing-scope"}}
	for name, updated := range map[string]object{
		"codebuddy": updateTencentSession(doc, base, true),
		"workbuddy": updateWorkBuddySession(doc, base, false),
	} {
		auth := obj(updated["auth"])
		if auth["sessionState"] != nil || str(auth["accessToken"]) != "target-access" {
			t.Fatalf("%s auth = %#v", name, auth)
		}
	}
}

func TestUpdateTraeAuthDoesNotInheritOutgoingProfileAliases(t *testing.T) {
	doc := object{
		"access_token": "new-access",
		"auth_raw": object{"account": object{
			"username": "target", "email": "target@example.com",
			"avatar_url": "target.png", "storeCountryCode": "US", "storeCountrySrc": "target-src",
		}},
	}
	existing := object{
		"AvatarUrl": "outgoing.png", "StoreCountry": "outgoing-country", "StoreCountrySrc": "outgoing-src",
		"account": object{"avatar_url": "outgoing.png", "storeCountryCode": "outgoing-country", "storeCountrySrc": "outgoing-src"},
	}
	updated := updateTraeAuth(doc, existing, "trae")
	account := obj(updated["account"])
	if str(account["avatar_url"]) != "target.png" || str(account["storeCountryCode"]) != "US" || str(account["storeCountrySrc"]) != "target-src" {
		t.Fatalf("account = %#v", account)
	}
}

func TestUpdateTraeAuthReadsLegacyRegionMirrors(t *testing.T) {
	doc := object{"access_token": "new-access", "auth_raw": object{"region": "SG"}}
	updated := updateTraeAuth(doc, object{}, "trae")
	if str(obj(updated["account"])["storeRegion"]) != "SG" || str(updated["region"]) != "SG" {
		t.Fatalf("region = %#v store=%#v", updated["region"], obj(updated["account"])["storeRegion"])
	}
}

func TestTraeCNPayPathsPreferV2(t *testing.T) {
	pay, usage := traePayPaths("traecn")
	if pay[0] != traeCNPayStatusPath || usage[0] != traeCNEntUsagePath {
		t.Fatalf("paths = %#v %#v", pay, usage)
	}
	pay, usage = traePayPaths("trae")
	if pay[0] != traePayStatusPath || usage[0] != traeEntUsagePath || len(pay) != 1 || len(usage) != 1 {
		t.Fatalf("paths = %#v %#v", pay, usage)
	}
}

func TestTraeHostUsesOnlyOfficialOrigins(t *testing.T) {
	a := Account{Provider: "trae"}
	doc := object{"auth_raw": object{"loginHost": "https://evil.example"}}
	if got := traeHost(a, doc); got != "https://grow-normal.trae.ai" {
		t.Fatalf("host = %q", got)
	}
	doc["auth_raw"] = object{"loginHost": "https://api.trae.com.cn"}
	if got := traeHost(a, doc); got != "https://api.trae.com.cn" {
		t.Fatalf("host = %q", got)
	}
	doc["auth_raw"] = object{"userRegion": object{"region": "SG"}}
	if got := traeHost(a, doc); got != "https://growsg-normal.trae.ai" {
		t.Fatalf("host = %q", got)
	}
}

func TestUpdateTencentSessionDropsOutgoingIdentityAndTenant(t *testing.T) {
	expires := time.Now().Add(time.Hour).UnixMilli()
	base := object{
		"uid": "old-uid", "email": "old@example.com", "enterpriseId": "old-tenant",
		"account": object{"uid": "old-uid", "email": "old@example.com", "enterpriseId": "old-tenant", "enterpriseName": "Old tenant"},
		"auth":    object{"email": "old@example.com", "uid": "old-uid", "enterpriseId": "old-tenant"},
	}
	doc := object{"access_token": "new-access", "refresh_token": "new-refresh", "expires_at": expires, "uid": "new-uid", "email": "new@example.com"}
	session := updateTencentSession(doc, base, true)
	if _, exists := session["uid"]; exists {
		t.Fatalf("stale top-level uid retained: %#v", session["uid"])
	}
	account := obj(session["account"])
	if account["uid"] != "new-uid" || account["email"] != "new@example.com" || account["enterpriseId"] != "" || account["enterpriseName"] != "" {
		t.Fatalf("account = %#v", account)
	}
	auth := obj(session["auth"])
	if auth["email"] != nil || auth["uid"] != nil || auth["enterpriseId"] != nil {
		t.Fatalf("stale auth identity retained: %#v", auth)
	}
}

func TestUpdateTencentSessionDropsOutgoingAuthEmailWhenTargetHasNone(t *testing.T) {
	base := object{"auth": object{"email": "old@example.com"}}
	doc := object{"access_token": "new-access", "refresh_token": "new-refresh", "uid": "new-uid"}
	session := updateTencentSession(doc, base, true)
	canonical := canonicalTencentSession(session)
	if canonical["email"] != "" {
		t.Fatalf("outgoing email read back: %#v", canonical["email"])
	}
}

func TestTencentDomainRejectsNonOfficialOrigins(t *testing.T) {
	if got := tencentDomain("workbuddy", "http://copilot.tencent.com"); got != "copilot.tencent.com" {
		t.Fatalf("http domain = %q", got)
	}
	if got := tencentDomain("workbuddy", "evil.example"); got != "copilot.tencent.com" {
		t.Fatalf("evil domain = %q", got)
	}
	if got := tencentDomain("workbuddyai", "https://www.workbuddy.ai"); got != "www.workbuddy.ai" {
		t.Fatalf("official domain = %q", got)
	}
	if got := tencentBaseURL(Account{Provider: "codebuddycn"}, object{"domain": "https://evil.example/path"}); got != "https://www.codebuddy.cn" {
		t.Fatalf("base = %q", got)
	}
}

func TestTraePickStringKeepsNumericTrailingZeros(t *testing.T) {
	if got := pickString(object{"userId": float64(1200)}, []string{"userId"}); got != "1200" {
		t.Fatalf("user id = %q", got)
	}
}

func TestReadTraeAccountCapturesSeparateDeviceKey(t *testing.T) {
	pair := object{"privateKeyPEM": "private", "publicKeyPEM": "public"}
	encodedPair, err := traeEncryptedJSONString(pair)
	if err != nil {
		t.Fatal(err)
	}
	auth := object{"accessToken": "access", "refreshToken": "refresh", "userId": "u", "deviceInfo": object{"DeviceID": "device-1"}}
	encodedAuth, err := traeEncryptedJSONString(auth)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "storage.json")
	root := object{
		traeAuthKeyPrefix + traeDefaultProviderID: encodedAuth,
		traeDeviceKeyPrefix + "device-1":          encodedPair,
	}
	data, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := readTraeAccount("trae", path)
	if err != nil {
		t.Fatal(err)
	}
	got := obj(obj(doc["auth_raw"])["deviceKeyPair"])
	if got["privateKeyPEM"] != "private" || got["publicKeyPEM"] != "public" {
		t.Fatalf("device key = %#v", got)
	}
}

func TestTencentLoginDocumentShape(t *testing.T) {
	doc := TencentLoginDocument(
		object{"accessToken": "a1", "refreshToken": "r1", "expiresIn": 3600, "tokenType": "Bearer", "domain": "copilot.tencent.com"},
		object{"uid": "u1", "nickname": "nick", "email": "n@example.com", "enterpriseId": "e1", "enterpriseName": "E"},
	)
	if str(doc["access_token"]) != "a1" || str(doc["refresh_token"]) != "r1" || str(doc["token_type"]) != "Bearer" {
		t.Fatalf("token fields: %v", doc)
	}
	if str(doc["uid"]) != "u1" || str(doc["nickname"]) != "nick" || str(doc["email"]) != "n@example.com" {
		t.Fatalf("account fields: %v", doc)
	}
	if str(doc["enterprise_id"]) != "e1" || str(doc["enterprise_name"]) != "E" || str(doc["domain"]) != "copilot.tencent.com" {
		t.Fatalf("tenant fields: %v", doc)
	}
	if expires := numberValue(doc["expires_at"]); expires < 1e12 || expires > float64(time.Now().UnixMilli()+3600*1000+60000) {
		t.Fatalf("expires_at is not a future millisecond timestamp: %v", doc["expires_at"])
	}
	// The switch writers read the account and auth payloads back out of the
	// embedded session.
	session := obj(doc["session"])
	if str(obj(session["account"])["uid"]) != "u1" || str(obj(session["auth"])["refreshToken"]) != "r1" {
		t.Fatalf("session payload: %v", session)
	}
}

func TestTencentLoginDocumentExpiresAtSeconds(t *testing.T) {
	doc := TencentLoginDocument(
		object{"accessToken": "a1", "expiresAt": 1700000000},
		nil,
	)
	if numberValue(doc["expires_at"]) != 1700000000000 {
		t.Fatalf("expires_at: %v", doc["expires_at"])
	}
}

func TestTraeLoginDocumentRoundTripsThroughStorage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "storage.json")
	expires := time.Now().Add(time.Hour).Unix()
	doc := TraeLoginDocument("trae", TraeLoginResult{
		AccessToken: "login-access", RefreshToken: "login-refresh", TokenType: "Bearer",
		ExpiresAt: expires, Email: "user@example.test", UserID: "user-9", Nickname: "用户9527",
		LoginHost: "https://www.trae.ai", LoginRegion: "sg", LoginTraceID: "trace-1",
		PlatformID: "trae", PlatformName: "Trae", AuthClientID: "ono9krqynydwx5", AuthDomain: "www.trae.ai",
		CallbackQuery:    object{"authCode": "code-1"},
		ExchangeResponse: object{"Result": object{"AccessToken": "login-access"}},
		APIHost:          "https://growsg-normal.trae.ai",
		DeviceInfo:       object{"DeviceID": "device-9"},
		DeviceKeyPair:    object{"privateKeyPEM": "private", "publicKeyPEM": "public"},
		UserTag:          "row",
	})
	if got := str(doc["email"]); got != "user@example.test" {
		t.Fatalf("email = %q", got)
	}
	if str(doc["provider_id"]) != traeDefaultProviderID {
		t.Fatalf("provider_id = %v", doc["provider_id"])
	}
	if doc["expires_at"] != expires {
		t.Fatalf("expires_at = %v", doc["expires_at"])
	}
	if err := writeTraeAccount("trae", path, doc); err != nil {
		t.Fatal(err)
	}
	got, err := readTraeAccount("trae", path)
	if err != nil {
		t.Fatal(err)
	}
	if got["access_token"] != "login-access" || got["refresh_token"] != "login-refresh" ||
		got["user_id"] != "user-9" || got["nickname"] != "用户9527" || got["email"] != "user@example.test" {
		t.Fatalf("got = %#v", got)
	}
	root, _ := readJSONObjectFile(path)
	pair := obj(traeDecodeStorageObject(str(root[traeDeviceKeyPrefix+"device-9"])))
	if str(pair["privateKeyPEM"]) != "private" || str(pair["publicKeyPEM"]) != "public" {
		t.Fatalf("device key pair = %#v", pair)
	}
	if str(root[traeUserTagKey]) == "" {
		t.Fatal("usertag was not persisted")
	}
}

func TestTraeLoginDocumentDropsMaskedEmail(t *testing.T) {
	doc := TraeLoginDocument("trae", TraeLoginResult{
		AccessToken: "a", Email: "u***r@example.test", UserID: "user-9",
	})
	if str(doc["email"]) != "" {
		t.Fatalf("masked email kept: %q", doc["email"])
	}
	doc = TraeLoginDocument("traecn", TraeLoginResult{AccessToken: "a", Email: "unknown"})
	if str(doc["email"]) != "" {
		t.Fatalf("placeholder email kept: %q", doc["email"])
	}
}
