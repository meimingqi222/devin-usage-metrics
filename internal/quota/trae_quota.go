package quota

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	traeExchangeTokenPath       = "/trae/api/v3/oauth/ExchangeToken"
	traeLegacyExchangeTokenPath = "/cloudide/api/v3/trae/oauth/ExchangeToken"
	traePayStatusPath           = "/trae/api/v1/pay/ide_user_pay_status"
	traeEntUsagePath            = "/trae/api/v1/pay/ide_user_ent_usage"
	traeCNPayStatusPath         = "/trae/api/v2/pay/ide_user_pay_status"
	traeCNEntUsagePath          = "/trae/api/v2/pay/ide_user_ent_usage"
	traeCNEntitlementListPath   = "/trae/api/v2/pay/user_current_entitlement_list"
	traeIDEVersion              = "3.5.66"
)

func traeHeaders(access string, cloudToken bool, cookie string) map[string]string {
	h := map[string]string{
		"Accept":       "application/json",
		"Content-Type": "application/json",
		"User-Agent":   "Trae/1.0.0 agent-usage-metrics",
	}
	if cloudToken {
		h["Authorization"] = "Cloud-IDE-JWT " + access
	} else {
		h["Authorization"] = "Bearer " + access
		h["x-cloudide-token"] = access
	}
	if cookie != "" {
		h["Cookie"] = cookie
	}
	return h
}

func traeCookie(doc object) string {
	auth := obj(doc["auth_raw"])
	if cookie := firstString(auth, "cookie", "Cookie"); cookie != "" {
		return cookie
	}
	headers := obj(auth["headers"])
	return firstString(headers, "cookie", "Cookie")
}

func traeNormalizeRegion(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "china-north", "cn":
		return "CN"
	case "singapore-central", "sg":
		return "SG"
	case "us-east", "us-east-1", "us":
		return "US"
	case "usttp":
		return "USTTP"
	}
	return ""
}

func traeRegion(doc object) string {
	auth := obj(doc["auth_raw"])
	for _, value := range []string{
		str(auth["storeRegion"]), str(obj(auth["account"])["storeRegion"]),
		str(obj(auth["userRegion"])["region"]), str(obj(auth["userRegion"])["_aiRegion"]),
		str(auth["AIRegion"]), str(auth["loginRegion"]), str(obj(auth["callbackQuery"])["userRegion"]),
	} {
		if region := traeNormalizeRegion(value); region != "" {
			return region
		}
	}
	return ""
}

func traeOfficialHost(host string) string {
	host = strings.TrimRight(strings.TrimSpace(host), "/")
	switch host {
	case "https://grow-normal.trae.ai", "https://growsg-normal.trae.ai", "https://grow-normal.traeapi.us", "https://api.trae.cn", "https://api.trae.com.cn":
		return host
	}
	return ""
}

func traeHost(a Account, doc object) string {
	auth := obj(doc["auth_raw"])
	for _, key := range []string{"loginHost", "host"} {
		host := strings.TrimSpace(str(auth[key]))
		if host != "" && !strings.HasPrefix(host, "http") {
			host = "https://" + strings.TrimLeft(host, "/")
		}
		if official := traeOfficialHost(host); official != "" {
			return official
		}
	}
	if a.Provider == "traecn" {
		return "https://api.trae.cn"
	}
	switch traeRegion(doc) {
	case "SG", "US":
		return "https://growsg-normal.trae.ai"
	case "USTTP":
		return "https://grow-normal.traeapi.us"
	default:
		return "https://grow-normal.trae.ai"
	}
}

func traeResponseData(root object) object {
	for _, key := range []string{"data", "Result", "result", "payload"} {
		if data := obj(root[key]); data != nil {
			return data
		}
	}
	return root
}

func traeCheckAPIError(root object, route string) error {
	if root["code"] == nil {
		return nil
	}
	code := int64(numberValue(root["code"]))
	if code == 0 || code == 200 {
		return nil
	}
	message := firstString(root, "message", "msg", "Message")
	if message == "" {
		message = "unknown error"
	}
	return fmt.Errorf("%s failed (code=%d): %s", route, code, message)
}

func traePOST(ctx context.Context, base, path, access, body string, cloudToken bool, refresh bool) (object, error) {
	return traePOSTWithCookie(ctx, base, path, access, body, cloudToken, "", refresh)
}

func traePOSTWithCookie(ctx context.Context, base, path, access, body string, cloudToken bool, cookie string, refresh bool) (object, error) {
	root, err := jsonRequest(ctx, "POST", strings.TrimRight(base, "/")+path, body, traeHeaders(access, cloudToken, cookie), refresh)
	if err != nil {
		return nil, err
	}
	if err := traeCheckAPIError(root, path); err != nil {
		return nil, err
	}
	return root, nil
}

func traeNormalizeTimestamp(n int64) int64 {
	if n > 10000000000 {
		return n / 1000
	}
	return n
}

func traeDeviceKeyPair(doc object) (string, string) {
	auth := obj(doc["auth_raw"])
	for _, candidate := range []object{obj(auth["deviceKeyPair"]), auth} {
		private := firstString(candidate, "privateKeyPEM", "private_key_pem")
		public := firstString(candidate, "publicKeyPEM", "public_key_pem")
		if private != "" && public != "" {
			return private, public
		}
	}
	return "", ""
}

func traeDeviceProof(refreshToken, privatePEM, clientID string) (object, error) {
	block, _ := pem.Decode([]byte(privatePEM))
	if block == nil {
		return nil, errors.New("invalid Trae device private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("invalid Trae device private key")
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("Trae device key is not ECDSA")
	}
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return nil, err
	}
	nonce := hex.EncodeToString(nonceBytes)
	timestamp := time.Now().Unix()
	message := strings.Join([]string{"POST", traeExchangeTokenPath, clientID, refreshToken, fmt.Sprint(timestamp), nonce}, "\n")
	digest := sha256.Sum256([]byte(message))
	signature, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		return nil, err
	}
	return object{
		"Signature": base64.StdEncoding.EncodeToString(signature),
		"Timestamp": timestamp,
		"Nonce":     nonce,
	}, nil
}

func refreshTraeCredential(ctx context.Context, a Account, doc object) (object, error) {
	refreshToken := str(doc["refresh_token"])
	if refreshToken == "" {
		return doc, nil
	}
	privateKey, publicKey := traeDeviceKeyPair(doc)
	if privateKey == "" || publicKey == "" {
		return doc, errors.New("Trae device key is missing")
	}
	auth := obj(doc["auth_raw"])
	clientID := firstString(auth, "authClientId", "clientId", "client_id")
	if clientID == "" {
		clientID = traeIntlClientID
	}
	deviceInfo := cloneObject(obj(auth["deviceInfo"]))
	deviceInfo["DevicePublicKey"] = publicKey
	if _, ok := deviceInfo["PlatformCode"]; !ok {
		deviceInfo["PlatformCode"] = "IDE_PC"
	}
	if _, ok := deviceInfo["DeviceType"]; !ok {
		deviceInfo["DeviceType"] = "PC"
	}
	if _, ok := deviceInfo["ClientVersion"]; !ok {
		deviceInfo["ClientVersion"] = traeIDEVersion
	}
	proof, err := traeDeviceProof(refreshToken, privateKey, clientID)
	if err != nil {
		return doc, err
	}
	payload := object{
		"ClientID":     clientID,
		"ClientSecret": "",
		"RefreshToken": refreshToken,
		"DeviceInfo":   deviceInfo,
		"DeviceProof":  proof,
		"IDEVersion":   firstString(deviceInfo, "ClientVersion"),
	}
	body, _ := json.Marshal(payload)
	base := traeHost(a, doc)
	root, err := traePOSTWithCookie(ctx, base, traeExchangeTokenPath, str(doc["access_token"]), string(body), false, traeCookie(doc), true)
	if err != nil {
		legacyPayload := object{
			"ClientID": clientID, "RefreshToken": refreshToken, "ClientSecret": "-", "UserID": "",
			"refreshToken": refreshToken, "refresh_token": refreshToken, "token": str(doc["access_token"]),
		}
		legacyBody, _ := json.Marshal(legacyPayload)
		root, err = traePOSTWithCookie(ctx, base, traeLegacyExchangeTokenPath, str(doc["access_token"]), string(legacyBody), false, traeCookie(doc), true)
		if err != nil {
			return doc, err
		}
	}
	data := traeResponseData(root)
	updated := cloneObject(doc)
	accessToken := firstString(data, "Token", "accessToken", "access_token", "token")
	if accessToken != "" {
		updated["access_token"] = accessToken
	}
	refreshTokenNew := firstString(data, "RefreshToken", "refreshToken", "refresh_token")
	if refreshTokenNew != "" {
		updated["refresh_token"] = refreshTokenNew
	}
	tokenType := firstString(data, "TokenType", "tokenType", "token_type")
	if tokenType != "" {
		updated["token_type"] = tokenType
	}
	expires := traeNormalizeTimestamp(int64(numberValue(firstValue(data, "TokenExpireAt", "expiresAt", "expires_at", "expired_at"))))
	if expires > 0 {
		updated["expires_at"] = expires
	}
	authUpdated := cloneObject(obj(updated["auth_raw"]))
	if len(authUpdated) > 0 {
		authUpdated["exchangeResponse"] = root
		if accessToken != "" {
			authUpdated["token"] = accessToken
			authUpdated["accessToken"] = accessToken
		}
		if refreshTokenNew != "" {
			authUpdated["refreshToken"] = refreshTokenNew
		}
		if tokenType != "" {
			authUpdated["tokenType"] = tokenType
		}
		if expires > 0 {
			authUpdated["expiredAt"] = traeRFC3339Millis(expires)
		}
		updated["auth_raw"] = authUpdated
	}
	if str(updated["access_token"]) != str(doc["access_token"]) || str(updated["refresh_token"]) != str(doc["refresh_token"]) {
		if err := writeProviderAccountCredentialIfUnchanged(a, doc, updated); err != nil {
			return updated, err
		}
	}
	return updated, nil
}

func traeObject(value any) object {
	return jsonStringObject(value)
}

func traeArray(value any) []any {
	if items := arr(value); len(items) > 0 {
		return items
	}
	if text := str(value); text != "" {
		var decoded []any
		if json.Unmarshal([]byte(text), &decoded) == nil {
			return decoded
		}
	}
	return nil
}

func traeUsageRoots(raw object) []object {
	roots := []object{raw}
	for _, key := range []string{"data", "Result", "result", "payload", "user_current_entitlement_list", "ide_user_ent_usage"} {
		if nested := traeObject(raw[key]); nested != nil {
			roots = append(roots, nested)
		}
	}
	return roots
}

func traeUsagePacks(raw object) []object {
	for _, root := range traeUsageRoots(raw) {
		if packs := traeArray(root["user_entitlement_pack_list"]); len(packs) > 0 {
			out := make([]object, 0, len(packs))
			for _, item := range packs {
				if pack := obj(item); pack != nil {
					out = append(out, pack)
				}
			}
			return out
		}
	}
	return nil
}

func traePackProductType(pack object) int64 {
	base := traeObject(pack["entitlement_base_info"])
	if n := int64(numberValue(base["product_type"])); n != 0 || base["product_type"] != nil {
		return n
	}
	return int64(numberValue(pack["product_type"]))
}

func traePackUsage(pack object) object { return traeObject(pack["usage"]) }

func traePackQuota(pack object) object {
	base := traeObject(pack["entitlement_base_info"])
	if quota := traeObject(base["quota"]); quota != nil {
		return quota
	}
	extra := traeObject(base["product_extra"])
	for _, key := range []string{"subscription_extra", "package_extra"} {
		if quota := traeObject(traeObject(extra[key])["quota"]); quota != nil {
			return quota
		}
	}
	return nil
}

func traePackNumber(pack object, keys ...string) (float64, bool) {
	for _, key := range keys {
		if value, ok := pack[key]; ok {
			return numberValue(value), true
		}
	}
	return 0, false
}

func traePackBasicUsage(pack object) float64 {
	usage := traePackUsage(pack)
	if usage == nil {
		return 0
	}
	n, _ := traePackNumber(usage, "basic_usage_amount")
	return n
}

func traePackBasicQuota(pack object) (float64, bool) {
	quota := traePackQuota(pack)
	if quota == nil {
		return 0, false
	}
	n, ok := traePackNumber(quota, "basic_usage_limit")
	if !ok || n < 0 {
		return 0, false
	}
	return n, true
}

func traePackBonusUsage(pack object) float64 {
	usage := traePackUsage(pack)
	if usage == nil {
		return 0
	}
	n, _ := traePackNumber(usage, "bonus_usage_amount")
	return n
}

func traePackBonusQuota(pack object) (float64, bool) {
	quota := traePackQuota(pack)
	if quota == nil {
		return 0, false
	}
	n, ok := traePackNumber(quota, "bonus_usage_limit")
	if !ok || n < 0 {
		return 0, false
	}
	return n, true
}

func traeVisibleActivePack(pack object) bool {
	if hidden, ok := pack["is_hide"].(bool); ok && hidden {
		return false
	}
	status, present := traePackNumber(pack, "status", "entitlement_status")
	return !present || int64(status) == 1
}

func traeProductIdentity(productType int64) string {
	switch productType {
	case 100:
		return "CNExpress"
	case 6:
		return "Ultra"
	case 4, 5:
		return "Pro+"
	case 1, 9:
		return "Pro"
	case 8:
		return "Lite"
	case 0:
		return "Free"
	}
	return ""
}

func traePackResetAt(pack object) int64 {
	base := traeObject(pack["entitlement_base_info"])
	end := traeNormalizeTimestamp(int64(numberValue(base["end_time"])))
	if end > 0 {
		return end + 1
	}
	return 0
}

func traeSelectPack(packs []object, preferCN bool) object {
	byType := map[int64]object{}
	for _, pack := range packs {
		product := traePackProductType(pack)
		if product == 3 {
			continue
		}
		if _, exists := byType[product]; !exists {
			byType[product] = pack
		}
	}
	order := []int64{6, 4, 1, 9, 8, 0}
	if preferCN {
		order = []int64{100, 6, 5, 4, 1, 9, 8, 0}
	}
	for _, product := range order {
		if pack := byType[product]; pack != nil {
			return pack
		}
	}
	return nil
}

func traeFastRequestUsage(packs []object) (used, limit float64, evidence bool) {
	active := make([]object, 0, len(packs))
	for _, pack := range packs {
		if traeVisibleActivePack(pack) {
			active = append(active, pack)
		}
	}
	if len(active) == 0 {
		return 0, 0, false
	}
	anyLimit := false
	unlimited := false
	for _, pack := range active {
		usage := traePackUsage(pack)
		quota := traePackQuota(pack)
		if usage != nil {
			if amount, ok := traePackNumber(usage, "premium_model_fast_amount"); ok {
				evidence = true
				used += amount
			}
		}
		if quota != nil {
			if packLimit, ok := traePackNumber(quota, "premium_model_fast_request_limit"); ok {
				evidence = true
				anyLimit = true
				if packLimit == -1 {
					unlimited = true
				} else {
					limit += packLimit
				}
			}
		}
	}
	if !anyLimit {
		limit = 0
	} else if unlimited {
		limit = -1
	}
	return used, limit, evidence
}

func traePackCreditUsage(pack object) float64 {
	usage := traePackUsage(pack)
	if usage == nil {
		return 0
	}
	n, _ := traePackNumber(usage, "credits_amount")
	return n
}

func traePackCreditLimit(pack object) (float64, bool) {
	quota := traePackQuota(pack)
	if quota == nil {
		return 0, false
	}
	return traePackNumber(quota, "credits_limit")
}

func traePackHasCreditEvidence(pack object) bool {
	usage := traePackUsage(pack)
	quota := traePackQuota(pack)
	return usage != nil && usage["credits_amount"] != nil || quota != nil && quota["credits_limit"] != nil
}

func traeCNCreditBaseProduct(product int64) bool {
	switch product {
	case 0, 1, 4, 5, 6, 8, 9, 100:
		return true
	}
	return false
}

// traeCreditPack is one pack as the credits model sees it. A cap of -1 is
// unlimited, and a missing cap is not zero: the pack then only reports what
// was spent of it.
func traeCreditPack(pack object) CreditPack {
	limit, hasLimit := traePackCreditLimit(pack)
	base := traeObject(pack["entitlement_base_info"])
	item := CreditPack{
		Name:      firstString(pack, "display_desc"),
		Used:      traePackCreditUsage(pack),
		ExpiresAt: traeNormalizeTimestamp(int64(numberValue(base["end_time"]))),
	}
	if item.Name == "" {
		item.Name = firstString(pack, "entitlement_id")
	}
	if item.Name == "" {
		item.Name = firstString(base, "entitlement_id")
	}
	switch {
	case hasLimit && limit == -1:
		item.Unlimited, item.Total, item.Remaining, item.Used = true, -1, -1, 0
	case hasLimit:
		item.Total = math.Max(0, limit)
		item.Remaining = math.Max(0, item.Total-traePackCreditUsage(pack))
	}
	return item
}

// traeCredits pools the credit packs of an account billed in credits, the
// way cockpit-tools and the official dashboard do. Every pack counts towards
// the total, hidden or spent or not; a pack with no cap makes the balance
// unlimited. CN's dashboard also pools the packs by kind: the plan's own
// credits, and everything handed out beside them. nil when the account is
// not billed in credits.
func traeCredits(usage object, preferCN bool) *Credits {
	packs := traeUsagePacks(usage)
	if len(packs) == 0 {
		return nil
	}
	evidence := false
	for _, pack := range packs {
		evidence = evidence || traePackHasCreditEvidence(pack)
	}
	if !traeUsageHasCreditsBilling(usage) && !(preferCN && evidence) {
		return nil
	}
	out := &Credits{}
	for _, pack := range packs {
		limit, hasLimit := traePackCreditLimit(pack)
		used := traePackCreditUsage(pack)
		switch {
		case hasLimit && limit == -1:
			out.Known, out.Unlimited = true, true
		case hasLimit && limit > 0:
			out.Known = true
			out.Total += limit
			out.Remaining += math.Max(limit-used, 0)
		}
		if hasLimit && limit != 0 {
			out.Used += used
		}
	}
	if !preferCN || !evidence {
		return out
	}
	member, bonus := CreditGroup{Label: "Member credits"}, CreditGroup{Label: "Bonus credits"}
	for _, pack := range packs {
		if !traePackHasCreditEvidence(pack) {
			continue
		}
		item := traeCreditPack(pack)
		group := &bonus
		if traeCNCreditBaseProduct(traePackProductType(pack)) {
			group = &member
		}
		group.Total += item.Total
		group.Remaining += item.Remaining
		group.Used += item.Used
		group.Unlimited = group.Unlimited || item.Unlimited
		group.Items = append(group.Items, item)
	}
	for _, group := range []CreditGroup{member, bonus} {
		// A pool with nothing to spend is not shown, as on the dashboard.
		if !group.Unlimited && group.Total <= 0 {
			continue
		}
		if group.Unlimited {
			group.Used, group.Total, group.Remaining = 0, -1, -1
		} else if group.Total > 0 {
			group.UsedPercent = math.Max(0, math.Min(100, group.Used/group.Total*100))
		}
		out.Groups = append(out.Groups, group)
	}
	return out
}

// traeCreditsWindows are the bars other views draw for a credits balance: one
// per pool on CN, and none when there is no pool. Credits do not reset: a
// pack ends and the next one is a different pack. An international balance
// is one bar that renews with the plan period.
func traeCreditsWindows(credits *Credits, preferCN bool, planReset int64) []Window {
	if preferCN {
		windows := make([]Window, 0, len(credits.Groups))
		for _, group := range credits.Groups {
			windows = append(windows, Window{Label: group.Label, UsedPercent: group.UsedPercent})
		}
		return windows
	}
	used := 0.0
	if !credits.Unlimited && credits.Total > 0 {
		used = math.Max(0, math.Min(100, credits.Used/credits.Total*100))
	}
	return []Window{{Label: "Credits", UsedPercent: used, ResetsAt: planReset}}
}

func parseTraeQuota(usage, entitlement, doc object, preferCN bool) Result {
	packs := traeUsagePacks(usage)
	candidates := make([]object, 0, len(packs))
	for _, pack := range packs {
		if traePackProductType(pack) != 3 {
			candidates = append(candidates, pack)
		}
	}
	if len(candidates) == 0 {
		return Result{Plan: "free"}
	}
	selected := traeSelectPack(candidates, preferCN)
	if selected == nil {
		selected = candidates[0]
	}
	product := traePackProductType(selected)
	plan := ""
	if preferCN {
		plan = firstString(selected, "display_desc", "displayDesc")
	}
	if plan == "" {
		plan = traeProductIdentity(product)
	}
	if plan == "" {
		plan = firstString(entitlement, "user_pay_identity_str", "identityStr", "identity_str")
	}
	if plan == "" {
		plan = str(doc["plan_type"])
	}
	if plan == "" {
		plan = "free"
	}
	basicUsage := traePackBasicUsage(selected)
	basicQuota, hasBasicQuota := traePackBasicQuota(selected)
	reset := traePackResetAt(selected)
	usedPercent := 0.0
	if hasBasicQuota && basicQuota > 0 {
		usedPercent = math.Max(0, math.Min(100, math.Round(basicUsage/basicQuota*100)))
	}
	label := traeProductIdentity(product)
	if label == "" {
		label = "Usage"
	}

	// Credits billing replaces the request and dollar quotas altogether.
	if credits := traeCredits(usage, preferCN); credits != nil {
		return Result{Plan: strings.ToLower(plan), Credits: credits, Windows: traeCreditsWindows(credits, preferCN, reset)}
	}

	fastUsed, fastLimit, fastEvidence := traeFastRequestUsage(candidates)
	if preferCN && fastEvidence {
		if fastLimit == -1 {
			usedPercent = 0
		} else if fastLimit > 0 {
			usedPercent = math.Max(0, math.Min(100, math.Round(fastUsed/fastLimit*100)))
		} else {
			usedPercent = 0
		}
	}
	windows := []Window{{Label: label, UsedPercent: usedPercent, ResetsAt: reset}}

	bonusQuota, hasBonusQuota := traePackBonusQuota(selected)
	if hasBonusQuota && bonusQuota > 0 {
		bonusUsage := traePackBonusUsage(selected)
		windows = append(windows, Window{Label: "Bonus", UsedPercent: math.Max(0, math.Min(100, bonusUsage/bonusQuota*100)), ResetsAt: reset})
	}

	extra := ""
	if preferCN && fastEvidence && fastLimit > 0 {
		extra = creditText(math.Max(0, fastLimit-fastUsed)) + " / " + creditText(fastLimit) + " fast requests"
	} else if hasBasicQuota && basicQuota > 0 {
		extra = creditText(math.Max(0, basicQuota-basicUsage)) + " / " + creditText(basicQuota)
	}
	return Result{Plan: strings.ToLower(plan), Extra: extra, Windows: windows}
}

func traePayPaths(provider string) ([]string, []string) {
	if provider == "traecn" {
		return []string{traeCNPayStatusPath, traePayStatusPath}, []string{traeCNEntUsagePath, traeEntUsagePath}
	}
	return []string{traePayStatusPath}, []string{traeEntUsagePath}
}

func traePOSTCandidates(ctx context.Context, base string, paths []string, access, body string, cookie string, refresh bool) (object, error) {
	var firstErr error
	for _, path := range paths {
		root, err := traePOSTWithCookie(ctx, base, path, access, body, true, cookie, refresh)
		if err == nil {
			return root, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		firstErr = errors.New("Trae request failed")
	}
	return nil, firstErr
}

func traeUsageHasCreditsBilling(usage object) bool {
	for _, root := range traeUsageRoots(usage) {
		if value, ok := root["is_credits_billing"].(bool); ok {
			return value
		}
	}
	return false
}

func traeUsageHasPacks(usage object) bool { return len(traeUsagePacks(usage)) > 0 }

func fetchTraeQuota(ctx context.Context, a Account, refresh bool) (Result, error) {
	doc, err := loadAccount(a)
	if err != nil {
		return Result{}, err
	}
	if str(doc["access_token"]) == "" {
		return Result{}, errors.New("credential has no access token")
	}
	// ExchangeToken rotates the refresh token. Do it only when the access
	// token is inside the official client's refresh window; rotating on every
	// quota read can race the desktop client's own session refresh.
	expires := normalizeUnixSeconds(int64(numberValue(doc["expires_at"])))
	refreshed := false
	if expires > 0 && time.Until(time.Unix(expires, 0)) < 24*time.Hour {
		if updated, refreshErr := refreshTraeCredential(ctx, a, doc); refreshErr == nil {
			doc = updated
			refreshed = true
		}
	}
	base := traeHost(a, doc)
	access := str(doc["access_token"])
	cookie := traeCookie(doc)
	payPaths, usagePaths := traePayPaths(a.Provider)
	entitlement, err := traePOSTCandidates(ctx, base, payPaths, access, "{}", cookie, refresh)
	if err != nil && quotaHTTPStatus(err, 401) && !refreshed {
		if updated, refreshErr := refreshTraeCredential(ctx, a, doc); refreshErr == nil {
			doc = updated
			refreshed = true
			base = traeHost(a, doc)
			access = str(doc["access_token"])
			cookie = traeCookie(doc)
			entitlement, err = traePOSTCandidates(ctx, base, payPaths, access, "{}", cookie, refresh)
		}
	}
	if err != nil {
		return Result{}, err
	}
	usageBody := `{"require_usage":true}`
	if a.Provider == "traecn" {
		usageBody = `{"require_usage":true,"req_source":2}`
	}
	usage, err := traePOSTCandidates(ctx, base, usagePaths, access, usageBody, cookie, refresh)
	if err != nil && quotaHTTPStatus(err, 401) && !refreshed {
		if updated, refreshErr := refreshTraeCredential(ctx, a, doc); refreshErr == nil {
			doc = updated
			base = traeHost(a, doc)
			access = str(doc["access_token"])
			cookie = traeCookie(doc)
			usage, err = traePOSTCandidates(ctx, base, usagePaths, access, usageBody, cookie, refresh)
		}
	}
	if err != nil {
		return Result{}, err
	}
	// CN's older dashboard endpoint still carries fast-request details for
	// accounts whose ide_user_ent_usage response does not use credits billing.
	if a.Provider == "traecn" && (!traeUsageHasCreditsBilling(usage) || !traeUsageHasPacks(usage)) {
		if dashboard, dashboardErr := traePOSTWithCookie(ctx, base, traeCNEntitlementListPath, access, usageBody, true, cookie, refresh); dashboardErr == nil && traeUsageHasPacks(dashboard) {
			usage = dashboard
		}
	}
	return parseTraeQuota(usage, entitlement, doc, a.Provider == "traecn"), nil
}
