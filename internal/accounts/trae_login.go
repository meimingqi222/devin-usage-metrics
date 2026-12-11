package accounts

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
	"github.com/meimingqi222/devin-usage-metrics/internal/syncdiag"
)

// Trae's OAuth flow signs the browser into the official login page, which
// calls back on a loopback URL with an auth code (PKCE) or a refresh token.
const (
	traeCallbackPath         = "/authorize"
	traeAuthorizationPath    = "/authorization"
	traeMinAuthAppVersion    = "3.5.54"
	traeDefaultDeviceID      = "0"
	traeDefaultAppType       = "stable"
	traeExchangeClientSecret = "-"
	traeAuthClientIDFallback = "ono9krqynydwx5"
	traeExchangeTokenPath    = "/cloudide/api/v3/trae/oauth/ExchangeToken"
	traeAuthCodeExchangePath = "/trae/api/v3/oauth/ExchangeToken"
	traeGetUserInfoPath      = "/cloudide/api/v3/trae/GetUserInfo"
)

// The guidance URL lists, account API origins and exchange API origins are
// variables so tests can point the flow at a local server.
var traeLoginGuidanceURLs = map[string][]string{
	"trae": {
		"https://api.marscode.com/cloudide/api/v3/trae/GetLoginGuidance",
		"https://api.trae.ai/cloudide/api/v3/trae/GetLoginGuidance",
		"https://www.trae.ai/cloudide/api/v3/trae/GetLoginGuidance",
	},
	"traecn": {
		"https://api.trae.cn/cloudide/api/v3/trae/GetLoginGuidance",
		"https://api.trae.com.cn/cloudide/api/v3/trae/GetLoginGuidance",
		"https://www.trae.cn/cloudide/api/v3/trae/GetLoginGuidance",
	},
}

var traeAccountAPIOrigins = map[string]traeAccountAPI{
	"trae": {
		normal: "https://grow-normal.trae.ai",
		sg:     "https://growsg-normal.trae.ai",
		us:     "https://growsg-normal.trae.ai",
		usttp:  "https://grow-normal.traeapi.us",
	},
	"traecn": {normal: "https://api.trae.cn"},
}

var traeExchangeAPIOrigins = map[string][]string{
	"trae": {
		"https://api.marscode.com",
		"https://api.trae.ai",
		"https://www.trae.ai",
		"https://www.marscode.com",
	},
	"traecn": {
		"https://api.trae.cn",
		"https://api.trae.com.cn",
		"https://www.trae.cn",
	},
}

type traeAccountAPI struct {
	normal, sg, us, usttp string
}

// TraeLoginSupported reports whether TraeLogin can sign in for the provider.
func TraeLoginSupported(provider string) bool {
	_, ok := traeLoginGuidanceURLs[provider]
	return ok
}

func traeIsCN(provider string) bool { return provider == "traecn" }

func traePlatformKey(provider string) string {
	if provider == "traecn" {
		return "trae_cn"
	}
	return "trae"
}

func traePlatformName(provider string) string {
	if provider == "traecn" {
		return "Trae CN"
	}
	return "Trae"
}

func traeAuthDomain(provider string) string {
	if provider == "traecn" {
		return "www.trae.cn"
	}
	return "www.trae.ai"
}

// TraeLogin signs in through Trae's official browser OAuth flow and returns
// the credential in the shape Trae's own storage.json holds it. The live
// sign-in is never touched. open receives the login URL once the guidance
// lookup answers.
func TraeLogin(ctx context.Context, provider string, open func(string)) (map[string]any, string, error) {
	if !TraeLoginSupported(provider) {
		return nil, "", fmt.Errorf("%s does not support adding an account here", provider)
	}
	loginTraceID := tencentUUID()
	loginCtx := collectTraeLoginContext(ctx, provider)
	codeVerifier, codeChallenge := traePKCEPair()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", fmt.Errorf("start the Trae sign-in callback listener: %w", err)
	}
	defer ln.Close()
	callbackURL := fmt.Sprintf("http://127.0.0.1:%d%s", ln.Addr().(*net.TCPAddr).Port, traeCallbackPath)

	loginHost, err := traeLoginGuidance(ctx, provider, loginTraceID)
	if err != nil {
		return nil, "", err
	}
	verificationURI, err := traeVerificationURI(provider, loginHost, loginTraceID, callbackURL, loginCtx, codeChallenge)
	if err != nil {
		return nil, "", err
	}

	type callback struct {
		refreshToken  string
		authCode      string
		loginHost     string
		loginRegion   string
		cloudideToken string
		userTag       string
		rawQuery      map[string]string
		err           error
	}
	resultCh := make(chan callback, 1)
	var once sync.Once
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != traeCallbackPath {
			http.NotFound(w, r)
			return
		}
		params := map[string]string{}
		for key, values := range r.URL.Query() {
			if len(values) > 0 {
				params[key] = values[0]
			}
		}
		fail := func(message string) {
			traeCallbackPage(w, http.StatusBadRequest, "授权失败", message)
			once.Do(func() { resultCh <- callback{err: errors.New(message)} })
		}
		if code := traePickQuery(params, "error", "error_code", "err", "errorCode"); code != "" {
			desc := traePickQuery(params, "error_description", "error_desc", "errorDescription", "message")
			if desc != "" {
				fail(fmt.Sprintf("authorization failed: %s (%s)", code, desc))
			} else {
				fail(fmt.Sprintf("authorization failed: %s", code))
			}
			return
		}
		if redirect, ok := traeParseBool(traePickQuery(params, "isRedirect", "is_redirect")); ok && !redirect {
			fail("callback carried isRedirect=false")
			return
		}
		refreshToken := traePickQuery(params, "refreshToken", "refresh_token", "RefreshToken", "refresh-token")
		authCode, extractErr := traeCallbackAuthCode(params)
		if extractErr != nil {
			fail(extractErr.Error())
			return
		}
		if refreshToken == "" && authCode == "" {
			// The browser first lands here with the payload in the URL
			// fragment, which a server cannot see: the page resubmits it as a
			// query. A non-empty query without credentials is a real failure.
			traeCallbackPage(w, http.StatusOK, "正在处理", "请稍候，页面将自动完成回调。")
			if len(params) > 0 {
				once.Do(func() {
					resultCh <- callback{err: errors.New("callback carried neither an auth code nor a refresh token")}
				})
			}
			return
		}
		host := traePickQuery(params, "loginHost", "login_host", "LoginHost", "host", "consoleHost")
		if host == "" {
			host = loginHost
		}
		if host == "" {
			fail("callback carried no loginHost")
			return
		}
		traeCallbackPage(w, http.StatusOK, "授权成功", "登录成功，可以关闭此页面。")
		once.Do(func() {
			resultCh <- callback{
				refreshToken:  refreshToken,
				authCode:      authCode,
				loginHost:     host,
				loginRegion:   traePickQuery(params, "loginRegion", "login_region", "region", "Region", "userRegion", "user_region", "UserRegion", "AIRegion", "aiRegion", "storeRegion", "StoreRegion"),
				cloudideToken: traeCloudideToken(params),
				userTag:       traePickQuery(params, "userTag", "user_tag", "UserTag"),
				rawQuery:      params,
			}
		})
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutdownCtx, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		if srv.Shutdown(shutdownCtx) != nil {
			_ = srv.Close()
		}
	}()
	if open != nil {
		open(verificationURI)
	}

	var cb callback
	select {
	case cb = <-resultCh:
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
	if cb.err != nil {
		return nil, "", cb.err
	}
	if trace := cb.rawQuery["loginTraceID"]; trace != "" && trace != loginTraceID {
		syncdiag.Log(ctx, "trae_login_trace_mismatch")
	}

	client := &http.Client{Timeout: 20 * time.Second}
	var exchangeResponse map[string]any
	var apiHost string
	var deviceInfo, deviceKeyPair map[string]any
	if cb.authCode != "" {
		response, host, info, pair, err := traeExchangeByAuthCode(ctx, client, provider, cb.userTag, cb.authCode, codeVerifier, loginCtx)
		if err != nil {
			return nil, "", err
		}
		exchangeResponse, apiHost, deviceInfo, deviceKeyPair = response, host, info, pair
	} else {
		response, err := traeExchangeByRefresh(ctx, client, provider, cb.loginHost, cb.refreshToken, cb.cloudideToken, loginCtx)
		if err != nil {
			return nil, "", err
		}
		exchangeResponse = response
	}

	access := traePickString(exchangeResponse,
		[]string{"Result", "AccessToken"}, []string{"Result", "accessToken"}, []string{"Result", "Token"}, []string{"Result", "token"},
		[]string{"result", "accessToken"}, []string{"result", "access_token"}, []string{"result", "Token"}, []string{"result", "token"},
		[]string{"data", "accessToken"}, []string{"data", "access_token"}, []string{"data", "Token"}, []string{"data", "token"},
		[]string{"Token"}, []string{"accessToken"}, []string{"access_token"}, []string{"token"})
	if access == "" {
		return nil, "", errors.New("Trae ExchangeToken response has no access token")
	}
	refresh := traePickString(exchangeResponse,
		[]string{"Result", "RefreshToken"}, []string{"Result", "refreshToken"}, []string{"result", "refreshToken"}, []string{"result", "refresh_token"},
		[]string{"data", "refreshToken"}, []string{"data", "refresh_token"}, []string{"refreshToken"}, []string{"refresh_token"})
	if refresh == "" {
		refresh = cb.refreshToken
	}
	tokenType := traePickString(exchangeResponse,
		[]string{"Result", "TokenType"}, []string{"Result", "tokenType"}, []string{"result", "tokenType"}, []string{"result", "token_type"},
		[]string{"data", "tokenType"}, []string{"data", "token_type"}, []string{"tokenType"}, []string{"token_type"})
	expiresAt := traePickInt64(exchangeResponse,
		[]string{"Result", "ExpiresAt"}, []string{"Result", "expiresAt"}, []string{"Result", "expiredAt"}, []string{"Result", "TokenExpireAt"},
		[]string{"Result", "tokenExpireAt"}, []string{"result", "expiresAt"}, []string{"result", "expires_at"}, []string{"result", "tokenExpireAt"},
		[]string{"data", "expiresAt"}, []string{"data", "expires_at"}, []string{"data", "tokenExpireAt"},
		[]string{"TokenExpireAt"}, []string{"expiresAt"}, []string{"expires_at"})

	userInfoHost := apiHost
	if userInfoHost == "" {
		userInfoHost = cb.loginHost
	}
	userInfo, _ := traeRequestUserInfo(ctx, client, provider, userInfoHost, access)
	var callbackUserInfo map[string]any
	if raw := cb.rawQuery["userInfo"]; raw != "" {
		_ = json.Unmarshal([]byte(raw), &callbackUserInfo)
	}

	email := traePickString(userInfo,
		[]string{"Result", "NonPlainTextEmail"}, []string{"Result", "Email"}, []string{"Result", "email"},
		[]string{"NonPlainTextEmail"}, []string{"result", "email"}, []string{"data", "email"}, []string{"data", "user", "email"}, []string{"email"})
	if email == "" {
		email = traePickString(callbackUserInfo, []string{"NonPlainTextEmail"}, []string{"Email"}, []string{"email"})
	}
	userID := traePickString(userInfo,
		[]string{"Result", "UserID"}, []string{"Result", "userId"}, []string{"Result", "UID"}, []string{"result", "userId"},
		[]string{"result", "uid"}, []string{"data", "userId"}, []string{"data", "uid"}, []string{"userId"}, []string{"uid"})
	if userID == "" {
		userID = traePickString(callbackUserInfo, []string{"UserID"}, []string{"userId"}, []string{"uid"})
	}
	nickname := traePickString(userInfo,
		[]string{"Result", "ScreenName"}, []string{"Result", "Nickname"}, []string{"Result", "nickname"}, []string{"Result", "Name"},
		[]string{"result", "nickname"}, []string{"result", "name"}, []string{"data", "nickname"}, []string{"data", "name"},
		[]string{"nickname"}, []string{"name"})
	if nickname == "" {
		nickname = traePickString(callbackUserInfo, []string{"ScreenName"}, []string{"Nickname"}, []string{"Name"}, []string{"name"})
	}

	rawQuery := make(map[string]any, len(cb.rawQuery))
	for key, value := range cb.rawQuery {
		rawQuery[key] = value
	}
	result := quota.TraeLoginResult{
		AccessToken:      access,
		RefreshToken:     refresh,
		TokenType:        tokenType,
		ExpiresAt:        expiresAt,
		Email:            email,
		UserID:           userID,
		Nickname:         nickname,
		LoginHost:        cb.loginHost,
		LoginRegion:      traeInferLoginRegion(cb.loginRegion, cb.loginHost),
		LoginTraceID:     loginTraceID,
		PlatformID:       traePlatformKey(provider),
		PlatformName:     traePlatformName(provider),
		AuthClientID:     loginCtx.clientID,
		AuthDomain:       traeAuthDomain(provider),
		CallbackQuery:    rawQuery,
		ExchangeResponse: exchangeResponse,
		APIHost:          apiHost,
		DeviceInfo:       deviceInfo,
		DeviceKeyPair:    deviceKeyPair,
		UserTag:          cb.userTag,
	}
	return quota.TraeLoginDocument(provider, result), "file", nil
}

// traePKCEPair generates a PKCE S256 verifier/challenge pair.
func traePKCEPair() (verifier, challenge string) {
	b := make([]byte, 48)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	verifier = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// traeDeviceKeyPair generates the P-256 key pair Trae's device proof uses,
// PEM-wrapped like the official client writes it.
func traeDeviceKeyPair() (privatePEM, publicPEM string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	privateDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", err
	}
	publicDER, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})), nil
}

type traeLoginContext struct {
	clientID      string
	pluginVersion string
	machineID     string
	deviceID      string
	deviceBrand   string
	deviceType    string
	osVersion     string
	env           string
	appVersion    string
	appType       string
	accountAPI    traeAccountAPI
}

func collectTraeLoginContext(ctx context.Context, provider string) traeLoginContext {
	var storage map[string]any
	if path := quota.TraeStoragePath(provider); path != "" {
		if b, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(b, &storage)
		}
	}
	product := detectTraeProductInfo(provider)
	accountAPI := product.accountAPI
	if accountAPI.normal == "" {
		accountAPI = traeAccountAPIOrigins2(provider)
	}
	clientID := product.clientID
	if clientID == "" {
		clientID = traeAuthClientIDFallback
	}
	pluginVersion := product.pluginVersion
	if pluginVersion == "" {
		pluginVersion = traePickStorage(storage, "iCubeLastVersion")
	}
	if pluginVersion == "" {
		pluginVersion = "local"
	}
	appVersion := product.appVersion
	if appVersion == "" {
		appVersion = traePickStorage(storage, "appVersion")
	}
	if appVersion == "" {
		appVersion = traeMinAuthAppVersion
	}
	appType := product.appType
	if appType == "" {
		appType = strings.ToLower(traePickStorage(storage, "quality", "appType"))
	}
	if appType == "" {
		appType = traeDefaultAppType
	}
	machineID := traePickStorage(storage, "telemetry.machineId", "machine_id", "x_machine_id")
	if machineID == "" {
		machineID = tencentUUID()
	}
	deviceID := traeNormalizeDeviceID(traePickStorage(storage,
		"device_id", "deviceId", "x_device_id", "iCubeDeviceId", "iCubeDeviceID", "icube.device_id"))
	if deviceID == "" {
		deviceID = traeDeviceIDFromLogs(provider)
	}
	if deviceID == "" {
		deviceID = traeDefaultDeviceID
	}
	deviceType := traeDeviceType()
	return traeLoginContext{
		clientID:      clientID,
		pluginVersion: pluginVersion,
		machineID:     machineID,
		deviceID:      deviceID,
		deviceBrand:   traeDeviceBrand(ctx, provider, deviceType),
		deviceType:    deviceType,
		osVersion:     traeOSVersion(ctx, deviceType),
		env:           traePickStorage(storage, "ai_assistant.request.env", "ai_assistant.env", "x_env"),
		appVersion:    appVersion,
		appType:       appType,
		accountAPI:    accountAPI,
	}
}

// traeAccountAPIOrigins2 returns the default account API config for the
// provider when product.json names none.
func traeAccountAPIOrigins2(provider string) traeAccountAPI {
	return traeAccountAPIOrigins[provider]
}

func traePickStorage(root map[string]any, keys ...string) string {
	for _, key := range keys {
		if s := str(root[key]); s != "" {
			return s
		}
		if n := numberValue(root[key]); n != 0 {
			return fmt.Sprintf("%v", n)
		}
	}
	return ""
}

func traeNormalizeDeviceID(value string) string {
	value = strings.TrimSpace(value)
	if len(value) < 8 || len(value) > 24 {
		return ""
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return value
}

type traeProductInfo struct {
	pluginVersion string
	appVersion    string
	appType       string
	clientID      string
	accountAPI    traeAccountAPI
}

func detectTraeProductInfo(provider string) traeProductInfo {
	for _, base := range traeProductBasePaths(provider) {
		for _, candidate := range traeProductFileCandidates(base) {
			if info, ok := readTraeProductInfo(candidate, provider); ok {
				return info
			}
		}
	}
	return traeProductInfo{}
}

func traeProductBasePaths(provider string) []string {
	name := "Trae"
	binary := "trae"
	if provider == "traecn" {
		name = "Trae CN"
		binary = "trae-cn"
	}
	switch runtime.GOOS {
	case "darwin":
		app := filepath.Join("/Applications", name+".app")
		return []string{app,
			filepath.Join(app, "Contents"),
			filepath.Join(app, "Contents", "MacOS", "Trae"),
			filepath.Join(app, "Contents", "MacOS", "Electron")}
	case "windows":
		var out []string
		exeNames := []string{name + ".exe", "Trae.exe", "Electron.exe"}
		var bases []string
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			bases = append(bases, filepath.Join(local, "Programs"))
		}
		if pf := os.Getenv("ProgramFiles"); pf != "" {
			bases = append(bases, pf)
		}
		for _, base := range bases {
			dir := filepath.Join(base, name)
			for _, exe := range exeNames {
				out = append(out, filepath.Join(dir, exe))
			}
			out = append(out, dir)
		}
		return out
	default:
		return []string{
			filepath.Join("/usr/bin", binary),
			filepath.Join("/usr/local/bin", binary),
			filepath.Join("/opt", binary, binary),
			filepath.Join("/opt", name),
		}
	}
}

func traeProductFileCandidates(base string) []string {
	var roots []string
	if i := strings.Index(base, ".app"); i >= 0 {
		roots = append(roots, base[:i+4])
	}
	if info, err := os.Stat(base); err == nil && info.IsDir() {
		roots = append(roots, base)
	} else if err == nil {
		roots = append(roots, filepath.Dir(base))
	} else {
		roots = append(roots, base)
	}
	seen := map[string]bool{}
	var out []string
	for _, root := range roots {
		for _, file := range []string{
			filepath.Join(root, "Contents", "Resources", "app", "product.json"),
			filepath.Join(root, "Contents", "Resources", "app", "package.json"),
			filepath.Join(root, "resources", "app", "product.json"),
			filepath.Join(root, "resources", "app", "package.json"),
			filepath.Join(root, "product.json"),
			filepath.Join(root, "package.json"),
		} {
			if !seen[file] {
				seen[file] = true
				out = append(out, file)
			}
		}
	}
	return out
}

func readTraeProductInfo(path, provider string) (traeProductInfo, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return traeProductInfo{}, false
	}
	var root map[string]any
	if json.Unmarshal(b, &root) != nil {
		return traeProductInfo{}, false
	}
	pick := func(paths ...[]string) string { return traePickString(root, paths...) }
	pluginVersion := pick([]string{"tronBuildVersion"}, []string{"buildVersion"}, []string{"productVersion"}, []string{"version"})
	appVersion := pick([]string{"appVersion"}, []string{"productVersion"}, []string{"version"})
	appType := strings.ToLower(pick([]string{"quality"}))

	var clientID string
	if entries := obj(obj(obj(root["iCubeApp"])["authConfig"])["TRAE"]); entries != nil {
		if appType != "" {
			clientID = traeScalarString(entries[appType])
		}
		if clientID == "" {
			clientID = traeScalarString(entries[traeDefaultAppType])
		}
		if clientID == "" {
			for _, value := range entries {
				if clientID = traeScalarString(value); clientID != "" {
					break
				}
			}
		}
	}

	var api traeAccountAPI
	if trae := obj(obj(obj(root["bootConfig"])["account"])["trae"]); trae != nil {
		api.normal = traePickString(trae, []string{"normal"}, []string{"NORMAL"}, []string{"prod"}, []string{"production"})
		if api.normal != "" {
			if !traeIsCN(provider) {
				api.sg = traePickString(trae, []string{"SG"}, []string{"sg"})
				api.us = traePickString(trae, []string{"US"}, []string{"us"})
				api.usttp = traePickString(trae, []string{"USTTP"}, []string{"usttp"})
			}
		}
	}
	info := traeProductInfo{pluginVersion: pluginVersion, appVersion: appVersion, appType: appType, clientID: clientID, accountAPI: api}
	if pluginVersion == "" && appVersion == "" && appType == "" && clientID == "" && api.normal == "" {
		return traeProductInfo{}, false
	}
	return info, true
}

func traeScalarString(v any) string {
	if s := str(v); s != "" {
		return s
	}
	if n := numberValue(v); n != 0 {
		return fmt.Sprintf("%v", n)
	}
	return ""
}

var traeDeviceIDPatterns = []*regexp.Regexp{
	regexp.MustCompile(`resolve device_id:\s*([0-9]{8,24})`),
	regexp.MustCompile(`"device_id"\s*:\s*"([0-9]{8,24})"`),
	regexp.MustCompile(`device_id[:=]\s*"?\s*([0-9]{8,24})`),
	regexp.MustCompile(`"X-Device-Id"\s*:\s*"([0-9]{8,24})"`),
}

var traeDeviceBrandPatterns = []*regexp.Regexp{
	regexp.MustCompile(`"device_model"\s*:\s*"([^"]+)"`),
	regexp.MustCompile(`"X-Device-Brand"\s*:\s*"([^"]+)"`),
	regexp.MustCompile(`device_brand:\s*([A-Za-z0-9,%._+-]+)`),
}

func traeRecentLogFiles(provider string) []string {
	root := quota.TraeDataDir(provider)
	if root == "" {
		return nil
	}
	logsRoot := filepath.Join(root, "logs")
	entries, err := os.ReadDir(logsRoot)
	if err != nil {
		return nil
	}
	var dirs []string
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(logsRoot, entry.Name()))
		}
	}
	for i, j := 0, len(dirs)-1; i < j; i, j = i+1, j-1 {
		dirs[i], dirs[j] = dirs[j], dirs[i]
	}
	var files []string
	for _, dir := range dirs {
		if len(dirs) > 10 && len(files) > 0 {
			break
		}
		for _, rel := range []string{
			"sharedprocess.log",
			"main.log",
			filepath.Join("window1", "renderer.log"),
			filepath.Join("window1", "exthost", "trae.ai-code-completion", "Trae AI Code Client.log"),
			filepath.Join("window1", "exthost", "trae.ai-code-completion", "Trae AI Code Completion.log"),
			filepath.Join("window1", "exthost", "trae.ai-code-completion", "completion.log"),
		} {
			if info, err := os.Stat(filepath.Join(dir, rel)); err == nil && !info.IsDir() {
				files = append(files, filepath.Join(dir, rel))
			}
		}
	}
	return files
}

func traeDeviceIDFromLogs(provider string) string {
	for _, file := range traeRecentLogFiles(provider) {
		content, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		text := string(content)
		for _, pattern := range traeDeviceIDPatterns {
			var candidate string
			for _, match := range pattern.FindAllStringSubmatch(text, -1) {
				candidate = traeNormalizeDeviceID(match[1])
			}
			if candidate != "" {
				return candidate
			}
		}
	}
	return ""
}

func traeDeviceBrandFromLogs(provider string) string {
	for _, file := range traeRecentLogFiles(provider) {
		content, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		text := string(content)
		for _, pattern := range traeDeviceBrandPatterns {
			var candidate string
			for _, match := range pattern.FindAllStringSubmatch(text, -1) {
				decoded := match[1]
				if unescaped, err := url.QueryUnescape(decoded); err == nil {
					decoded = unescaped
				}
				candidate = strings.TrimSpace(decoded)
			}
			if candidate != "" {
				return candidate
			}
		}
	}
	return ""
}

func traeRunCommand(ctx context.Context, name string, args ...string) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func traeDeviceType() string {
	switch runtime.GOOS {
	case "darwin":
		return "mac"
	case "windows":
		return "windows"
	case "linux":
		return "linux"
	}
	return "unknown"
}

func traeOSVersion(ctx context.Context, deviceType string) string {
	if runtime.GOOS == "darwin" {
		if version := traeRunCommand(ctx, "sw_vers", "-productVersion"); version != "" {
			return "macOS " + version
		}
		return "macOS"
	}
	if deviceType != "unknown" {
		return deviceType
	}
	return "unknown"
}

func traeDeviceBrand(ctx context.Context, provider, deviceType string) string {
	if runtime.GOOS == "darwin" {
		if model := traeRunCommand(ctx, "sysctl", "-n", "hw.model"); model != "" {
			return model
		}
	}
	if brand := traeDeviceBrandFromLogs(provider); brand != "" {
		return brand
	}
	switch deviceType {
	case "mac":
		return "Mac"
	case "windows":
		return "Windows"
	case "linux":
		return "Linux"
	}
	return "unknown"
}

func traeEnsureHTTPS(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("empty Trae host")
	}
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		raw = "https://" + strings.TrimLeft(raw, "/")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid Trae login host: %w", err)
	}
	return u.String(), nil
}

// traeEncode encodes a query component the way cockpit's urlencoding does:
// every byte outside RFC 3986 unreserved characters is percent-encoded.
func traeEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func traeVerificationURI(provider, loginHost, loginTraceID, callbackURL string, lc traeLoginContext, codeChallenge string) (string, error) {
	raw, err := traeEnsureHTTPS(loginHost)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	u.Path = traeAuthorizationPath
	u.RawQuery = ""
	var q strings.Builder
	pair := func(key, value string, encode bool) {
		if q.Len() > 0 {
			q.WriteByte('&')
		}
		q.WriteString(key)
		q.WriteByte('=')
		if encode {
			q.WriteString(traeEncode(value))
		} else {
			q.WriteString(value)
		}
	}
	pair("login_version", "1", false)
	pair("auth_from", "trae", false)
	pair("login_channel", "native_ide", false)
	pair("plugin_version", lc.pluginVersion, true)
	pair("auth_type", "local", false)
	pair("client_id", lc.clientID, false)
	pair("redirect", "0", false)
	pair("login_trace_id", loginTraceID, true)
	pair("auth_callback_url", callbackURL, false)
	pair("machine_id", lc.machineID, true)
	pair("device_id", lc.deviceID, true)
	pair("x_device_id", lc.deviceID, true)
	pair("x_machine_id", lc.machineID, true)
	pair("x_device_brand", lc.deviceBrand, true)
	pair("x_device_type", lc.deviceType, true)
	pair("x_os_version", lc.osVersion, true)
	pair("x_env", lc.env, true)
	pair("x_app_version", lc.appVersion, true)
	pair("x_app_type", lc.appType, true)
	pair("code_challenge", codeChallenge, true)
	pair("code_challenge_method", "S256", false)
	u.RawQuery = q.String()
	return u.String(), nil
}

func traeLoginGuidance(ctx context.Context, provider, loginTraceID string) (string, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	var errs []string
	for _, endpoint := range traeLoginGuidanceURLs[provider] {
		payload, _ := json.Marshal(map[string]string{"loginTraceID": loginTraceID, "login_trace_id": loginTraceID})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(payload)))
		if err != nil {
			return "", err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "Trae/1.0.0 devin-usage-metrics")
		resp, err := client.Do(req)
		if err != nil {
			errs = append(errs, endpoint+" => "+err.Error())
			continue
		}
		text, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			errs = append(errs, endpoint+" => read response failed")
			continue
		}
		if resp.StatusCode >= 300 {
			errs = append(errs, fmt.Sprintf("%s => HTTP %d (body_len=%d)", endpoint, resp.StatusCode, len(text)))
			continue
		}
		var value map[string]any
		if json.Unmarshal(text, &value) != nil {
			errs = append(errs, endpoint+" => unreadable JSON")
			continue
		}
		if host := traePickString(value,
			[]string{"Result", "LoginHost"}, []string{"Result", "loginHost"}, []string{"Result", "LoginURL"}, []string{"Result", "loginUrl"},
			[]string{"result", "LoginHost"}, []string{"result", "loginHost"}, []string{"result", "loginUrl"},
			[]string{"data", "Result", "LoginHost"}, []string{"data", "result", "loginHost"}, []string{"data", "loginHost"}, []string{"data", "loginUrl"},
			[]string{"LoginHost"}, []string{"loginHost"}, []string{"loginUrl"}); host != "" {
			return host, nil
		}
		errs = append(errs, endpoint+" => response has no LoginHost")
	}
	if traeIsCN(provider) {
		syncdiag.Log(ctx, "trae_login_guidance_fallback", "provider", provider)
		return "https://" + traeAuthDomain(provider), nil
	}
	return "", fmt.Errorf("Trae login guidance lookup failed: %s", strings.Join(errs, " | "))
}

func traeInferLoginRegion(region, loginHost string) string {
	if region = strings.ToLower(strings.TrimSpace(region)); region != "" {
		return region
	}
	host := strings.ToLower(loginHost)
	if strings.Contains(host, ".cn") {
		return "cn"
	}
	if strings.Contains(host, ".us") {
		return "us"
	}
	return "sg"
}

func traePickQuery(params map[string]string, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(params[key]); value != "" {
			return value
		}
	}
	return ""
}

func traeParseBool(value string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes":
		return true, true
	case "0", "false", "no":
		return false, true
	}
	return false, false
}

func traeCallbackAuthCode(params map[string]string) (string, error) {
	if code := traePickQuery(params, "authCode", "auth_code", "AuthCode", "authorization_code", "code"); code != "" {
		return code, nil
	}
	raw := traePickQuery(params, "authCodeInfo", "auth_code_info", "AuthCodeInfo")
	if raw == "" {
		return "", nil
	}
	var value map[string]any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return "", fmt.Errorf("unreadable authCodeInfo: %w", err)
	}
	code := traePickString(value,
		[]string{"AuthCode"}, []string{"authCode"}, []string{"auth_code"}, []string{"code"},
		[]string{"Result", "AuthCode"}, []string{"result", "authCode"})
	if code == "" {
		return "", nil
	}
	if expireAt := traePickInt64(value,
		[]string{"ExpireAt"}, []string{"expireAt"}, []string{"expire_at"}, []string{"expiresAt"},
		[]string{"Result", "ExpireAt"}, []string{"result", "expireAt"}); expireAt > 0 && expireAt <= time.Now().UnixMilli() {
		return "", errors.New("Trae authCodeInfo expired; sign in again")
	}
	return code, nil
}

func traeCloudideToken(params map[string]string) string {
	if token := traePickQuery(params, "x-cloudide-token", "xCloudideToken", "accessToken", "access_token", "token"); token != "" {
		return token
	}
	raw := traePickQuery(params, "userJwt", "user_jwt")
	if raw == "" {
		return ""
	}
	var value map[string]any
	if json.Unmarshal([]byte(raw), &value) != nil {
		return ""
	}
	return traePickString(value,
		[]string{"Token"}, []string{"token"}, []string{"AccessToken"}, []string{"accessToken"}, []string{"access_token"})
}

func traeCallbackPage(w http.ResponseWriter, status int, badge, message string) {
	var script string
	if badge == "正在处理" {
		script = `<script>(function(){if(window.location.hash&&window.location.hash.length>1){var hash=window.location.hash.slice(1);var target=window.location.origin+window.location.pathname+'?'+hash;window.location.replace(target);return;}document.getElementById('hint').textContent='未检测到授权参数，请完成登录后重试。';})();</script>`
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><title>Trae</title></head>`+
		`<body style="font-family:sans-serif;display:grid;place-items:center;min-height:100vh;margin:0;background:#0f172a;color:#e5edf8">`+
		`<main style="max-width:520px;padding:30px;border:1px solid rgba(148,163,184,.24);border-radius:18px">`+
		`<div style="margin-bottom:12px;font-size:13px;font-weight:650">%s</div><p id="hint" style="color:#9aa7bc">%s</p>`+
		`<div style="margin-top:24px;padding-top:16px;border-top:1px solid rgba(148,163,184,.24);color:#64748b;font-size:13px">完成后可以关闭此页面，回到应用继续操作。</div>`+
		`</main>%s</body></html>`, escapeHTML(badge), escapeHTML(message), script)
}

func escapeHTML(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;", "'", "&#39;")
	return r.Replace(s)
}

func traeIsUSTTP(userTag string) bool {
	switch strings.ToLower(strings.TrimSpace(userTag)) {
	case "usttp", "us_ttp", "us-ttp":
		return true
	}
	return false
}

func traeAccountOrigin(provider string, api traeAccountAPI, userTag string) string {
	if traeIsCN(provider) {
		return api.normal
	}
	if traeIsUSTTP(userTag) && api.usttp != "" {
		return api.usttp
	}
	for _, origin := range []string{api.sg, api.us} {
		if origin != "" {
			return origin
		}
	}
	return api.normal
}

func traeAPIOrigins(provider, loginHost string) []string {
	var origins []string
	if raw, err := traeEnsureHTTPS(loginHost); err == nil {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			origins = append(origins, u.Scheme+"://"+u.Host)
			if stripped := strings.TrimPrefix(u.Hostname(), "www."); stripped != u.Hostname() {
				origins = append(origins, u.Scheme+"://api."+stripped)
			}
		}
	}
	origins = append(origins, traeExchangeAPIOrigins[provider]...)
	var out []string
	seen := map[string]bool{}
	for _, origin := range origins {
		if origin = strings.TrimSuffix(origin, "/"); origin != "" && !seen[origin] {
			seen[origin] = true
			out = append(out, origin)
		}
	}
	return out
}

func traePostJSON(ctx context.Context, client *http.Client, endpoint string, payload map[string]any, cloudideToken string) (map[string]any, int, error) {
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-cloudide-token", cloudideToken)
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	var value map[string]any
	if json.Unmarshal(b, &value) != nil {
		return nil, resp.StatusCode, errors.New("unreadable JSON")
	}
	return value, resp.StatusCode, nil
}

func traeHTTPError(status int, body map[string]any) string {
	var details []string
	if code := traePickString(body,
		[]string{"ResponseMetadata", "Error", "Code"}, []string{"Error", "Code"}, []string{"error", "code"}, []string{"code"}); code != "" {
		details = append(details, "code="+code)
	}
	if standard := traePickString(body,
		[]string{"ResponseMetadata", "Error", "StandardCode"}, []string{"Error", "StandardCode"}, []string{"error", "standardCode"}, []string{"standardCode"}); standard != "" {
		details = append(details, "standard_code="+standard)
	}
	if msg := traeErrorMessage(body); msg != "" {
		details = append(details, "message="+msg)
	}
	if len(details) == 0 {
		return fmt.Sprintf("HTTP %d", status)
	}
	return fmt.Sprintf("HTTP %d (%s)", status, strings.Join(details, ", "))
}

func traeErrorMessage(body map[string]any) string {
	return traePickString(body,
		[]string{"ResponseMetadata", "Error", "Message"}, []string{"ResponseMetadata", "Error", "Data", "__Message.error"},
		[]string{"message"}, []string{"msg"}, []string{"error"}, []string{"errorMsg"}, []string{"error_msg"},
		[]string{"Result", "Message"}, []string{"result", "message"})
}

func traeExchangeAccessToken(value map[string]any) string {
	return traePickString(value,
		[]string{"Result", "AccessToken"}, []string{"Result", "accessToken"}, []string{"Result", "Token"}, []string{"Result", "token"},
		[]string{"result", "accessToken"}, []string{"result", "access_token"}, []string{"result", "Token"}, []string{"result", "token"},
		[]string{"data", "accessToken"}, []string{"data", "access_token"}, []string{"data", "Token"}, []string{"data", "token"},
		[]string{"Token"}, []string{"accessToken"}, []string{"access_token"}, []string{"token"})
}

func traeExchangeByAuthCode(ctx context.Context, client *http.Client, provider, userTag, authCode, codeVerifier string, lc traeLoginContext) (map[string]any, string, map[string]any, map[string]any, error) {
	privatePEM, publicPEM, err := traeDeviceKeyPair()
	if err != nil {
		return nil, "", nil, nil, err
	}
	deviceType := lc.deviceType
	deviceBrand := lc.deviceBrand
	switch deviceType {
	case "mac":
		deviceBrand = "Apple"
	case "windows":
		deviceBrand = "Microsoft"
	case "linux":
		deviceBrand = "Linux"
	}
	deviceName := str(os.Getenv("USER"))
	if deviceName == "" {
		deviceName = str(os.Getenv("USERNAME"))
	}
	if deviceName == "" {
		deviceName = str(os.Getenv("HOSTNAME"))
	}
	if deviceName == "" {
		deviceName = "PC"
	}
	deviceInfo := map[string]any{
		"DeviceID":        lc.deviceID,
		"MachineID":       lc.machineID,
		"PlatformCode":    "IDE_PC",
		"DeviceType":      "PC",
		"DeviceName":      deviceName,
		"DeviceModel":     lc.deviceBrand,
		"ClientVersion":   lc.appVersion,
		"DevicePublicKey": publicPEM,
		"DeviceBrand":     deviceBrand,
		"DeviceCPU":       "",
		"OSInfo":          deviceType,
		"OSVersion":       lc.osVersion,
	}
	keyPair := map[string]any{"privateKeyPEM": privatePEM, "publicKeyPEM": publicPEM}
	var errs []string
	origin := strings.TrimSuffix(traeAccountOrigin(provider, lc.accountAPI, userTag), "/")
	for _, endpoint := range []string{origin + traeAuthCodeExchangePath} {
		body, status, err := traePostJSON(ctx, client, endpoint, map[string]any{
			"ClientID":     lc.clientID,
			"AuthCode":     authCode,
			"CodeVerifier": codeVerifier,
			"DeviceInfo":   deviceInfo,
			"IDEVersion":   lc.appVersion,
		}, "")
		if err != nil {
			errs = append(errs, endpoint+" => "+err.Error())
			continue
		}
		if status >= 300 {
			errs = append(errs, endpoint+" => "+traeHTTPError(status, body))
			continue
		}
		if traeExchangeAccessToken(body) != "" {
			if u, err := url.Parse(endpoint); err == nil {
				return body, u.Scheme + "://" + u.Host, deviceInfo, keyPair, nil
			}
			return body, "", deviceInfo, keyPair, nil
		}
		msg := traeErrorMessage(body)
		if msg == "" {
			msg = "response has no access token"
		}
		errs = append(errs, endpoint+" => "+msg)
	}
	return nil, "", nil, nil, fmt.Errorf("Trae AuthCode ExchangeToken failed: %s", strings.Join(errs, " | "))
}

func traeExchangeByRefresh(ctx context.Context, client *http.Client, provider, loginHost, refreshToken, cloudideToken string, lc traeLoginContext) (map[string]any, error) {
	var errs []string
	for _, origin := range traeAPIOrigins(provider, loginHost) {
		endpoint := origin + traeExchangeTokenPath
		body, status, err := traePostJSON(ctx, client, endpoint, map[string]any{
			"ClientID":     lc.clientID,
			"RefreshToken": refreshToken,
			"ClientSecret": traeExchangeClientSecret,
			"UserID":       "",
		}, cloudideToken)
		if err != nil {
			errs = append(errs, endpoint+" => "+err.Error())
			continue
		}
		if status >= 300 {
			errs = append(errs, endpoint+" => "+traeHTTPError(status, body))
			continue
		}
		if traeExchangeAccessToken(body) != "" {
			return body, nil
		}
		msg := traeErrorMessage(body)
		if msg == "" {
			msg = "response has no access token"
		}
		errs = append(errs, endpoint+" => "+msg)
	}
	return nil, fmt.Errorf("Trae ExchangeToken failed: %s", strings.Join(errs, " | "))
}

func traeRequestUserInfo(ctx context.Context, client *http.Client, provider, loginHost, accessToken string) (map[string]any, error) {
	var errs []string
	for _, origin := range traeAPIOrigins(provider, loginHost) {
		endpoint := origin + traeGetUserInfoPath
		body, status, err := traePostJSON(ctx, client, endpoint, map[string]any{}, accessToken)
		if err != nil {
			errs = append(errs, endpoint+" => "+err.Error())
			continue
		}
		if status >= 300 {
			errs = append(errs, fmt.Sprintf("%s => HTTP %d", endpoint, status))
			continue
		}
		return body, nil
	}
	return nil, fmt.Errorf("Trae GetUserInfo failed: %s", strings.Join(errs, " | "))
}

// traePickString reads a string at any of the nested paths.
func traePickString(root map[string]any, paths ...[]string) string {
	for _, path := range paths {
		var current any = root
		for _, key := range path {
			current = obj(current)[key]
		}
		if s := str(current); s != "" {
			return s
		}
		if n := numberValue(current); n != 0 {
			return fmt.Sprintf("%v", n)
		}
	}
	return ""
}

func traePickInt64(root map[string]any, paths ...[]string) int64 {
	for _, path := range paths {
		var current any = root
		for _, key := range path {
			current = obj(current)[key]
		}
		if n := numberValue(current); n != 0 {
			return int64(n)
		}
	}
	return 0
}
