package accounts

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

// The Tencent plugin gateway rejects requests without a browser User-Agent
// (403 / code=10085); cockpit-tools sends the same string for WorkBuddy and
// CodeBuddy.
const tencentLoginUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// var so tests can shrink the poll wait (see TestMain); production polls the
// gateway every 1.5s.
var tencentLoginPollInterval = 1500 * time.Millisecond

// tencentLoginBase is a variable so tests can point the flow at a local
// server.
var tencentLoginBase = map[string]string{
	"workbuddy":   "https://copilot.tencent.com",
	"codebuddy":   "https://www.codebuddy.ai",
	"codebuddycn": "https://www.codebuddy.cn",
}

var tencentLoginPlatform = map[string]string{
	"workbuddy":   "workbuddy",
	"codebuddy":   "ide",
	"codebuddycn": "ide",
}

// TencentLogin signs in through the Tencent plugin OAuth flow: the browser
// opens the returned login URL and this process polls until the gateway
// issues tokens. The live sign-in is never touched. open receives the URL
// once auth/state answers.
func TencentLogin(ctx context.Context, provider string, open func(string)) (map[string]any, string, error) {
	base, ok := tencentLoginBase[provider]
	if !ok {
		return nil, "", fmt.Errorf("%s does not support adding an account here", provider)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	state, authURL, err := tencentAuthState(ctx, client, base, tencentLoginPlatform[provider])
	if err != nil {
		return nil, "", err
	}
	loginURL := authURL
	if loginURL == "" {
		loginURL = base + "/login?state=" + url.QueryEscape(state)
	}
	if u, err := url.Parse(loginURL); err == nil {
		q := u.Query()
		q.Set("loginSessionId", tencentUUID())
		u.RawQuery = q.Encode()
		loginURL = u.String()
	}
	if open != nil {
		open(loginURL)
	}
	token, err := tencentPollToken(ctx, client, base, state)
	if err != nil {
		return nil, "", err
	}
	// The account lookup is best-effort: without it the uid still comes
	// from the token when canonicalTencentSession decodes it.
	account := tencentFetchAccount(ctx, client, base, state, token)
	return quota.TencentLoginDocument(token, account), quota.TencentCredentialKind(provider), nil
}

func tencentAuthState(ctx context.Context, client *http.Client, base, platform string) (state, authURL string, err error) {
	body, err := tencentRequest(ctx, client, http.MethodPost,
		base+"/v2/plugin/auth/state?platform="+url.QueryEscape(platform), true, "", "", []byte("{}"))
	if err != nil {
		return "", "", fmt.Errorf("request auth/state: %w", err)
	}
	data := obj(body["data"])
	if data == nil {
		return "", "", errors.New("auth/state response has no data")
	}
	state = str(data["state"])
	if state == "" {
		return "", "", errors.New("auth/state response has no state")
	}
	for _, key := range []string{"authUrl", "auth_url", "url"} {
		if authURL = str(data[key]); authURL != "" {
			break
		}
	}
	return state, authURL, nil
}

func tencentPollToken(ctx context.Context, client *http.Client, base, state string) (map[string]any, error) {
	for {
		body, err := tencentRequest(ctx, client, http.MethodGet,
			base+"/v2/plugin/auth/token?state="+url.QueryEscape(state), true, "", "", nil)
		if err == nil {
			if code := int64(numberValue(body["code"])); code == 0 || code == 200 {
				if data := obj(body["data"]); str(data["accessToken"]) != "" || str(data["access_token"]) != "" {
					return data, nil
				}
			}
		}
		timer := time.NewTimer(tencentLoginPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func tencentFetchAccount(ctx context.Context, client *http.Client, base, state string, token map[string]any) map[string]any {
	access := str(token["accessToken"])
	if access == "" {
		access = str(token["access_token"])
	}
	body, err := tencentRequest(ctx, client, http.MethodGet,
		base+"/v2/plugin/login/account?state="+url.QueryEscape(state), false, access, str(token["domain"]), nil)
	if err != nil {
		return nil
	}
	return obj(body["data"])
}

// tencentRequest sends one gateway request. unauthenticated marks the calls
// the gateway allows before a Bearer token exists.
func tencentRequest(ctx context.Context, client *http.Client, method, rawURL string, unauthenticated bool, access, domain string, payload []byte) (map[string]any, error) {
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", tencentLoginUserAgent)
	req.Header.Set("X-No-User-Id", "true")
	req.Header.Set("X-No-Enterprise-Id", "true")
	req.Header.Set("X-No-Department-Info", "true")
	if unauthenticated {
		req.Header.Set("X-No-Authorization", "true")
	} else if access != "" {
		req.Header.Set("Authorization", "Bearer "+access)
	}
	if domain != "" {
		req.Header.Set("X-Domain", domain)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var body map[string]any
	if json.Unmarshal(b, &body) != nil {
		return nil, fmt.Errorf("unreadable response (HTTP %d)", resp.StatusCode)
	}
	return body, nil
}

// tencentUUID makes a random version-4 UUID without a dependency.
func tencentUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	var out [36]byte
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], b[10:16])
	return string(out[:])
}

func numberValue(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case string:
		var f float64
		if json.Unmarshal([]byte(n), &f) == nil {
			return f
		}
	}
	return 0
}

// TencentLoginSupported reports whether TencentLogin can sign in for the
// provider here; the desktop uses it to hide dead sign-in buttons.
func TencentLoginSupported(provider string) bool {
	_, ok := tencentLoginBase[provider]
	return ok
}
