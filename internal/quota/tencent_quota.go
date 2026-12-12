package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const tencentUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

func tencentDefaultDomain(provider string) string {
	switch provider {
	case "codebuddycn":
		return "www.codebuddy.cn"
	case "workbuddy":
		return "copilot.tencent.com"
	case "workbuddyai":
		return "www.workbuddy.ai"
	default:
		return "www.codebuddy.ai"
	}
}

// Tencent bearer and refresh tokens are issuer credentials. Quota traffic may
// use the domain recorded by the official client, but only an exact official
// HTTPS host; imported or corrupted state must not redirect them.
func tencentDomain(provider, raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	raw = strings.TrimPrefix(raw, "https://")
	if strings.HasPrefix(raw, "http://") || strings.ContainsAny(raw, "/\\?#@") {
		return tencentDefaultDomain(provider)
	}
	official := map[string]bool{
		"copilot.tencent.com": true,
		"www.workbuddy.ai":    true,
		"www.codebuddy.ai":    true,
		"www.codebuddy.cn":    true,
	}
	if official[raw] && (provider == "" || raw == tencentDefaultDomain(provider)) {
		return raw
	}
	return tencentDefaultDomain(provider)
}

func tencentBaseURL(a Account, doc object) string {
	return "https://" + tencentDomain(a.Provider, str(doc["domain"]))
}

func tencentHeaders(doc object, source string) map[string]string {
	h := bearer(str(doc["access_token"]))
	h["User-Agent"] = tencentUserAgent
	h["Accept-Language"] = "zh-CN,zh;q=0.9"
	if uid := str(doc["uid"]); uid != "" {
		h["X-User-Id"] = uid
	}
	if enterprise := str(doc["enterprise_id"]); enterprise != "" {
		h["X-Enterprise-Id"] = enterprise
		h["X-Tenant-Id"] = enterprise
	}
	if domain := str(doc["domain"]); domain != "" {
		h["X-Domain"] = tencentDomain("", domain)
	}
	if source != "" {
		h["X-Auth-Refresh-Source"] = source
	}
	return h
}

func tencentAPIData(root object, route string) (object, error) {
	if code := int64(numberValue(root["code"])); root["code"] != nil && code != 0 && code != 200 {
		message := str(root["message"])
		if message == "" {
			message = str(root["msg"])
		}
		if message == "" {
			message = "unknown error"
		}
		return nil, fmt.Errorf("%s failed (code=%d): %s", route, code, message)
	}
	data := obj(root["data"])
	if data == nil {
		return nil, fmt.Errorf("%s response missing data", route)
	}
	return data, nil
}

// tencentExpiryAt is the millisecond timestamp Tencent's auth payloads use.
func tencentExpiryAt(data object) int64 {
	for _, key := range []string{"expiresAt", "expires_at"} {
		if n := int64(numberValue(data[key])); n > 0 {
			if n < 100000000000 {
				return n * 1000
			}
			return n
		}
	}
	for _, key := range []string{"expiresIn", "expires_in"} {
		if n := int64(numberValue(data[key])); n > 0 {
			return time.Now().UnixMilli() + n*1000
		}
	}
	return 0
}

func refreshTencentCredential(ctx context.Context, a Account, doc object) (object, error) {
	refreshToken := str(doc["refresh_token"])
	if refreshToken == "" {
		return doc, nil
	}
	base := tencentBaseURL(a, doc)
	source := "plugin"
	if a.Provider == "codebuddy" || a.Provider == "codebuddycn" {
		source = "ide-main"
	}
	headers := tencentHeaders(doc, source)
	headers["X-Refresh-Token"] = refreshToken
	root, err := jsonRequest(ctx, "POST", base+"/v2/plugin/auth/token/refresh", "{}", headers, true)
	if err != nil {
		return doc, err
	}
	data, err := tencentAPIData(root, "auth token refresh")
	if err != nil {
		return doc, err
	}
	updated := cloneObject(doc)
	if access := firstString(data, "accessToken", "access_token"); access != "" {
		updated["access_token"] = access
	}
	if refresh := firstString(data, "refreshToken", "refresh_token"); refresh != "" {
		updated["refresh_token"] = refresh
	}
	if expires := tencentExpiryAt(data); expires > 0 {
		updated["expires_at"] = expires
	}
	if domain := str(data["domain"]); domain != "" {
		updated["domain"] = domain
	}
	if str(updated["access_token"]) != str(doc["access_token"]) || str(updated["refresh_token"]) != str(doc["refresh_token"]) {
		if err := writeProviderAccountCredentialIfUnchanged(a, doc, updated); err != nil {
			return updated, err
		}
	}
	return updated, nil
}

func providerLiveCredentialPath(provider string) string {
	switch provider {
	case "workbuddy", "workbuddyai":
		return workBuddyAuthPath(provider)
	case "codebuddy", "codebuddycn":
		return codeBuddyStatePath(provider)
	case "trae", "traecn":
		return traeStoragePath(provider)
	}
	return ""
}

func readProviderLiveCredential(a Account) (object, error) {
	switch a.Provider {
	case "workbuddy", "workbuddyai":
		return readWorkBuddyAccount(a.Provider, a.source)
	case "codebuddy", "codebuddycn":
		return readCodeBuddyAccount(a.Provider, a.source)
	case "trae", "traecn":
		return readTraeAccount(a.Provider, a.source)
	}
	return nil, errors.New("unsupported provider credential")
}

func providerTokens(doc object) (string, string) {
	return str(doc["access_token"]), str(doc["refresh_token"])
}

// writeProviderAccountCredentialIfUnchanged keeps a slow renewal from
// undoing an explicit switch. The official store is re-read after the HTTP
// exchange; if its token pair no longer is the pair that was renewed, the
// renewed credential belongs to the outgoing login and must not be written.
func writeProviderAccountCredentialIfUnchanged(a Account, before, doc object) error {
	if live := providerLiveCredentialPath(a.Provider); live != "" && a.source == live {
		current, err := readProviderLiveCredential(a)
		if err != nil {
			return err
		}
		beforeAccess, beforeRefresh := providerTokens(before)
		currentAccess, currentRefresh := providerTokens(current)
		if currentAccess != beforeAccess || currentRefresh != beforeRefresh {
			return errors.New("the live sign-in changed during token renewal")
		}
	}
	return writeProviderAccountCredential(a, doc)
}

func writeProviderAccountCredential(a Account, doc object) error {
	if live := providerLiveCredentialPath(a.Provider); live != "" && a.source == live {
		return a.WriteCredential(doc)
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteBytes(a.source, b, ".credential-*")
}

func tencentPostUsagePath(ctx context.Context, base, prefix, route string, headers map[string]string, body object, refresh bool) (object, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	root, err := jsonRequest(ctx, "POST", strings.TrimRight(base, "/")+prefix+route, string(payload), headers, refresh)
	if err != nil {
		return nil, err
	}
	return tencentAPIData(root, route)
}

// CodeBuddy's IDE endpoint is under /v2. WorkBuddy's package endpoints are
// verified by cockpit-tools at the unversioned /billing/meter path, while its
// enterprise endpoint is versioned.
func tencentPostUsage(ctx context.Context, base, route string, headers map[string]string, body object, refresh bool) (object, error) {
	return tencentPostUsagePath(ctx, base, "/v2/billing/meter/", route, headers, body, refresh)
}

func tencentPostWorkBuddyUsage(ctx context.Context, base, route string, headers map[string]string, body object, refresh bool) (object, error) {
	return tencentPostUsagePath(ctx, base, "/billing/meter/", route, headers, body, refresh)
}

var tencentPaidPackageCodes = []string{
	"TCACA_code_002_AkiJS3ZHF5", "TCACA_code_005_maRGyrHhw1", "TCACA_code_003_FAnt7lcmRT",
	"TCACA_code_023_4xbGhMrE6q", "TCACA_code_026_BaESVICNoi", "TCACA_code_027_0FCGVA6vSa",
	"TCACA_code_043_6oIkxT7Z0S", "TCACA_code_009_0XmEQc2xOf", "TCACA_code_038_OhvqZtiPKr",
	"TCACA_code_036_lupO5WgNdG",
}
var tencentFreePackageCodes = []string{
	"TCACA_code_001_PqouKr6QWV", "TCACA_code_008_cfWoLwvjU4", "TCACA_code_035_ArVxJcGDsm",
	"TCACA_code_006_DbXS0lrypC", "TCACA_code_039_KRcQj7wUat", "TCACA_code_040_mi9rCYg46x",
	"TCACA_code_007_nzdH5h4Nl0", "TCACA_code_028_NtpWi0jzXs", "TCACA_code_037_WxOD3MpI2o",
	"TCACA_code_029_6wCGEWquYy", "TCACA_code_030_BjSt89qTvr",
}

func tencentResourceGroup(ctx context.Context, base string, headers map[string]string, paid bool, refresh bool) ([]any, error) {
	route := "get-user-resource-free-packages"
	codes := tencentFreePackageCodes
	if paid {
		route = "get-user-resource-paid-packages"
		codes = tencentPaidPackageCodes
	}
	date := time.Now().Format("2006-01-02")
	var resources []any
	for page := 1; page <= 10; page++ {
		body := object{
			"PageNumber": page, "PageSize": 200, "PackageCodes": codes, "Status": []int{0, 3},
		}
		if paid {
			body["NeedRenewInfo"] = true
		} else {
			body["SlicePeriodStartTime"] = date + " 00:00:00"
			body["SlicePeriodEndTime"] = date + " 23:59:59"
		}
		data, err := tencentPostWorkBuddyUsage(ctx, base, route, headers, body, refresh)
		if err != nil {
			return nil, err
		}
		accounts := arr(data["Accounts"])
		resources = append(resources, accounts...)
		total := int64(numberValue(data["TotalCount"]))
		if total > 0 && int64(len(resources)) >= total {
			break
		}
		if len(accounts) < 200 {
			break
		}
	}
	return resources, nil
}

func fetchTencentResourceUsage(ctx context.Context, a Account, doc object, base string, headers map[string]string, refresh bool) (object, error) {
	if enterprise := str(doc["enterprise_id"]); enterprise != "" {
		root, err := jsonRequest(ctx, "POST", base+"/v2/billing/meter/get-enterprise-user-usage", "{}", headers, refresh)
		if err != nil {
			return nil, err
		}
		data, err := tencentAPIData(root, "get-enterprise-user-usage")
		if err != nil {
			return nil, err
		}
		if nested := obj(data["data"]); nested != nil {
			data = nested
		}
		limit := numberValue(firstValue(data, "limit_num", "limitNum"))
		used := numberValue(firstValue(data, "used_num", "usedNum", "credit"))
		unlimited := limit == -1
		remain := math.Max(0, limit-used)
		if unlimited {
			remain = -1
		}
		account := object{
			"Status": 0, "PackageCode": "TCACA_code_enterprise", "PackageName": "Enterprise",
			"CycleCapacitySizePrecise": creditText(limit), "CycleCapacityRemainPrecise": creditText(remain),
			"CycleCapacityUsedPrecise": creditText(used), "Unlimited": unlimited,
			"CycleStartTime": firstValue(data, "cycle_start_time", "cycleStartTime"),
			"CycleEndTime":   firstValue(data, "cycle_end_time", "cycleEndTime"),
			"CycleResetTime": firstValue(data, "cycle_reset_time", "cycleResetTime"),
		}
		return object{"resources": []any{account}}, nil
	}
	if a.Provider == "codebuddy" || a.Provider == "codebuddycn" {
		root, err := jsonRequest(ctx, "POST", base+"/v2/billing/meter/get-user-resource", "{}", headers, refresh)
		if err != nil {
			return nil, err
		}
		data, err := tencentAPIData(root, "get-user-resource")
		if err != nil {
			return nil, err
		}
		return object{"resources": arr(data["resources"]), "resourceSummary": data["resourceSummary"]}, nil
	}

	summary, err := tencentPostWorkBuddyUsage(ctx, base, "get-user-resource-summary", headers, object{}, refresh)
	if err != nil {
		return nil, err
	}
	paid, err := tencentResourceGroup(ctx, base, headers, true, refresh)
	if err != nil {
		return nil, err
	}
	free, err := tencentResourceGroup(ctx, base, headers, false, refresh)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	resources := make([]any, 0, len(paid)+len(free))
	for _, item := range append(paid, free...) {
		id := firstString(obj(item), "ResourceId", "resourceId")
		if id != "" {
			if seen[id] {
				continue
			}
			seen[id] = true
		}
		resources = append(resources, item)
	}
	return object{"resources": resources, "resourceSummary": summary}, nil
}

func parseTencentReset(v any) int64 {
	if n := when(v); n > 0 {
		return n
	}
	s := str(v)
	if s == "" {
		return 0
	}
	if n := numberValue(s); n > 0 {
		if n > 1e12 {
			n /= 1000
		}
		return int64(n)
	}
	for _, format := range []string{"2006-01-02 15:04:05", "2006/01/02 15:04:05", "2006-01-02", time.RFC3339} {
		if t, err := time.ParseInLocation(format, s, time.Local); err == nil {
			return t.Unix()
		}
	}
	return 0
}

func firstValue(v object, keys ...string) any {
	for _, key := range keys {
		if value, ok := v[key]; ok {
			return value
		}
	}
	return nil
}

func creditText(v float64) string {
	if math.Abs(v-math.Round(v)) < 0.000001 {
		return fmt.Sprintf("%.0f", v)
	}
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), ".")
}

// FormatCredits is a credit figure for people: whole numbers as they are, at
// most two decimals otherwise, and thousands separated, as cockpit-tools
// writes them.
func FormatCredits(v float64) string {
	text := creditText(v)
	sign := ""
	if strings.HasPrefix(text, "-") {
		sign, text = "-", text[1:]
	}
	whole, decimals := text, ""
	if i := strings.Index(text, "."); i >= 0 {
		whole, decimals = text[:i], text[i:]
	}
	// Group from the right, over the digits alone: a separator in the string
	// would count towards the next group's length.
	var groups []string
	for len(whole) > 3 {
		groups = append([]string{whole[len(whole)-3:]}, groups...)
		whole = whole[:len(whole)-3]
	}
	return sign + strings.Join(append([]string{whole}, groups...), ",") + decimals
}

func tencentActiveResource(m object) bool {
	if m["Unlimited"] == true || m["unlimited"] == true {
		return true
	}
	status := int64(numberValue(firstValue(m, "Status", "status")))
	return status == 0 || status == 3
}

func tencentSlice(m object) object {
	if int64(numberValue(firstValue(m, "CapacityType", "capacityType"))) != 4 {
		return nil
	}
	items := arr(m["SlicePeriodUsageDetails"])
	if len(items) == 0 {
		return nil
	}
	return obj(items[0])
}

func tencentCycleTotal(m object) float64 {
	if slice := tencentSlice(m); slice != nil {
		return math.Max(0, numberValue(firstValue(slice, "SlicePeriodCapacitySizePrecise", "slicePeriodCapacitySizePrecise")))
	}
	for _, key := range []string{"CycleCapacitySizePrecise", "CycleCapacitySize", "CapacitySizePrecise", "CapacitySize"} {
		if value := firstValue(m, key, strings.ToLower(key)); value != nil {
			return numberValue(value)
		}
	}
	return 0
}

func tencentCycleRemain(m object) float64 {
	if slice := tencentSlice(m); slice != nil {
		return math.Max(0, numberValue(firstValue(slice, "SlicePeriodCapacityRemainPrecise", "slicePeriodCapacityRemainPrecise")))
	}
	for _, key := range []string{"CycleCapacityRemainPrecise", "CycleCapacityRemain", "CapacityRemainPrecise", "CapacityRemain"} {
		if value := firstValue(m, key, strings.ToLower(key)); value != nil {
			return numberValue(value)
		}
	}
	return 0
}

func normalizeTencentResource(value any) object {
	m := obj(value)
	if m == nil {
		return nil
	}
	if str(m["PackageCode"]) != "" {
		return m
	}
	code := firstString(m, "commodity_code", "commodityCode", "package_code", "packageCode")
	name := firstString(m, "name", "package_name", "packageName")
	total := numberValue(firstValue(m, "total", "limit_num", "limitNum"))
	remain := numberValue(firstValue(m, "remaining", "remain"))
	out := object{
		"Status":                     0,
		"PackageCode":                code,
		"PackageName":                name,
		"CycleCapacitySizePrecise":   creditText(total),
		"CycleCapacityRemainPrecise": creditText(remain),
	}
	if expire := firstValue(m, "expire_at", "expireAt"); expire != nil {
		out["DeductionEndTime"] = expire
	}
	return out
}

func tencentResources(usage object) []object {
	candidates := []object{usage}
	for _, key := range []string{"data", "Data"} {
		if nested := obj(usage[key]); nested != nil {
			candidates = append(candidates, nested)
			if deeper := obj(nested["data"]); deeper != nil {
				candidates = append(candidates, deeper)
			}
		}
	}
	var raw []any
	for _, candidate := range candidates {
		response := obj(firstValue(candidate, "Response", "response"))
		payload := obj(firstValue(response, "Data", "data"))
		if accounts := arr(firstValue(payload, "Accounts", "accounts")); len(accounts) > 0 && len(raw) == 0 {
			raw = accounts
		}
		if resources := arr(candidate["resources"]); len(resources) > 0 && len(raw) == 0 {
			raw = resources
		}
	}
	out := make([]object, 0, len(raw))
	for _, item := range raw {
		if normalized := normalizeTencentResource(item); normalized != nil && tencentActiveResource(normalized) {
			out = append(out, normalized)
		}
	}
	return out
}

func tencentPackageKind(code, name string) string {
	switch code {
	case "TCACA_code_enterprise":
		return "enterprise"
	case "TCACA_code_009_0XmEQc2xOf", "TCACA_code_036_lupO5WgNdG", "TCACA_code_038_OhvqZtiPKr":
		return "extra"
	case "TCACA_code_007_nzdH5h4Nl0", "TCACA_code_028_NtpWi0jzXs", "TCACA_code_029_6wCGEWquYy", "TCACA_code_030_BjSt89qTvr", "TCACA_code_037_WxOD3MpI2o":
		return "activity"
	case "TCACA_code_002_AkiJS3ZHF5", "TCACA_code_003_FAnt7lcmRT", "TCACA_code_005_maRGyrHhw1", "TCACA_code_023_4xbGhMrE6q", "TCACA_code_026_BaESVICNoi", "TCACA_code_027_0FCGVA6vSa":
		return "pro"
	case "TCACA_code_039_KRcQj7wUat", "TCACA_code_040_mi9rCYg46x":
		return "trial"
	case "TCACA_code_001_PqouKr6QWV", "TCACA_code_006_DbXS0lrypC", "TCACA_code_008_cfWoLwvjU4", "TCACA_code_035_ArVxJcGDsm":
		return "free"
	}
	if strings.Contains(name, "赠") {
		return "activity"
	}
	if strings.Contains(name, "基础") {
		return "free"
	}
	return "other"
}

func parseTencentQuota(usage object, doc object) Result {
	resources := tencentResources(usage)
	type aggregate struct {
		kind, label            string
		total, remain, used    float64
		reset                  int64
		unlimited, singleNamed bool
	}
	groups := map[string]*aggregate{}
	order := []string{"enterprise", "pro", "trial", "activity", "free", "extra", "other"}
	var totalAll, remainAll float64
	for _, resource := range resources {
		code := firstString(resource, "PackageCode", "packageCode")
		name := firstString(resource, "PackageName", "packageName")
		kind := tencentPackageKind(code, name)
		group := groups[kind]
		if group == nil {
			group = &aggregate{kind: kind}
			groups[kind] = group
		}
		total := tencentCycleTotal(resource)
		remain := tencentCycleRemain(resource)
		used := numberValue(firstValue(resource, "CycleCapacityUsedPrecise", "CycleCapacityUsed", "CapacityUsedPrecise", "CapacityUsed"))
		if used == 0 && total > 0 {
			used = math.Max(0, total-remain)
		}
		unlimited := resource["Unlimited"] == true || resource["unlimited"] == true || total == -1
		if unlimited {
			group.unlimited = true
		} else {
			group.total += math.Max(0, total)
			group.remain += math.Max(0, remain)
			group.used += math.Max(0, used)
			totalAll += math.Max(0, total)
			remainAll += math.Max(0, remain)
		}
		if group.label == "" && name != "" {
			group.label = name
			group.singleNamed = true
		} else if name != group.label {
			group.singleNamed = false
		}
		reset := int64(0)
		for _, key := range []string{"CycleResetTime", "DeductionEndTime", "ExpiredTime", "CycleEndTime", "EndTime", "PackageEndTime"} {
			if n := parseTencentReset(resource[key]); n > 0 {
				reset = n
				break
			}
		}
		if reset > time.Now().Unix() && (group.reset == 0 || reset < group.reset) {
			group.reset = reset
		}
	}
	kindLabels := map[string]string{"enterprise": "Enterprise", "pro": "Pro", "trial": "Trial", "activity": "Bonus", "free": "Free", "extra": "Add-on", "other": "Other"}
	windows := []Window{}
	plan := "free"
	for _, kind := range order {
		group := groups[kind]
		if group == nil || (!group.unlimited && group.total <= 0 && group.remain <= 0) {
			continue
		}
		label := kindLabels[kind]
		if group.singleNamed && group.label != "" {
			label = group.label
		}
		usedPercent := 0.0
		if !group.unlimited && group.total > 0 {
			usedPercent = math.Max(0, math.Min(100, group.used/group.total*100))
		}
		windows = append(windows, Window{Label: label, UsedPercent: usedPercent, ResetsAt: group.reset})
		switch kind {
		case "enterprise":
			plan = "enterprise"
		case "pro":
			if plan != "enterprise" {
				plan = "pro"
			}
		case "trial":
			if plan == "free" {
				plan = "trial"
			}
		}
	}
	extra := ""
	if totalAll > 0 {
		extra = creditText(remainAll) + " / " + creditText(totalAll) + " credits"
	}
	return Result{Plan: plan, Extra: extra, Windows: windows}
}

func quotaHTTPStatus(err error, status int) bool {
	var httpErr *httpError
	return errors.As(err, &httpErr) && httpErr.status == status
}

func fetchTencentQuota(ctx context.Context, a Account, refresh bool) (Result, error) {
	doc, err := loadAccount(a)
	if err != nil {
		return Result{}, err
	}
	if str(doc["access_token"]) == "" {
		return Result{}, errors.New("credential has no access token")
	}
	base := tencentBaseURL(a, doc)
	headers := tencentHeaders(doc, "")
	usage, err := fetchTencentResourceUsage(ctx, a, doc, base, headers, refresh)
	if err != nil && quotaHTTPStatus(err, 401) && str(doc["refresh_token"]) != "" {
		if updated, refreshErr := refreshTencentCredential(ctx, a, doc); refreshErr == nil {
			doc = updated
			base = tencentBaseURL(a, doc)
			headers = tencentHeaders(doc, "")
			usage, err = fetchTencentResourceUsage(ctx, a, doc, base, headers, refresh)
		}
	}
	if err != nil {
		return Result{}, err
	}
	result := parseTencentQuota(usage, doc)
	result.ExtraKind = ExtraBalance
	return result, nil
}
