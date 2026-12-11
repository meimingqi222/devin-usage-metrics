package accounts

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func overrideTraeEndpoints(t *testing.T, srv *httptest.Server) {
	t.Helper()
	guidance := traeLoginGuidanceURLs
	account := traeAccountAPIOrigins
	exchange := traeExchangeAPIOrigins
	t.Cleanup(func() {
		traeLoginGuidanceURLs = guidance
		traeAccountAPIOrigins = account
		traeExchangeAPIOrigins = exchange
	})
	for provider := range traeLoginGuidanceURLs {
		traeLoginGuidanceURLs[provider] = []string{srv.URL + "/cloudide/api/v3/trae/GetLoginGuidance"}
		traeAccountAPIOrigins[provider] = traeAccountAPI{normal: srv.URL}
		traeExchangeAPIOrigins[provider] = []string{srv.URL}
	}
}

func TestTraeLoginFullFlow(t *testing.T) {
	var mu sync.Mutex
	var challenge string
	var exchangeSaw struct {
		clientID, authCode, verifier, deviceKey, ideVersion string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cloudide/api/v3/trae/GetLoginGuidance":
			io.WriteString(w, `{"Result":{"LoginHost":"`+srvOrigin(r)+`"}}`)
		case "/trae/api/v3/oauth/ExchangeToken":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			exchangeSaw.clientID = str(body["ClientID"])
			exchangeSaw.authCode = str(body["AuthCode"])
			exchangeSaw.verifier = str(body["CodeVerifier"])
			exchangeSaw.ideVersion = str(body["IDEVersion"])
			exchangeSaw.deviceKey = traePickString(body, []string{"DeviceInfo", "DevicePublicKey"})
			sawChallenge := challenge
			mu.Unlock()
			if exchangeSaw.verifier == "" || exchangeSaw.authCode != "code-1" || exchangeSaw.clientID == "" {
				http.Error(w, `{"ResponseMetadata":{"Error":{"Message":"bad exchange request"}}}`, http.StatusBadRequest)
				return
			}
			if sum := sha256.Sum256([]byte(exchangeSaw.verifier)); base64.RawURLEncoding.EncodeToString(sum[:]) != sawChallenge {
				http.Error(w, `{"ResponseMetadata":{"Error":{"Message":"verifier mismatch"}}}`, http.StatusBadRequest)
				return
			}
			block, _ := pem.Decode([]byte(exchangeSaw.deviceKey))
			if block == nil || block.Type != "PUBLIC KEY" {
				http.Error(w, `{"ResponseMetadata":{"Error":{"Message":"bad device key"}}}`, http.StatusBadRequest)
				return
			}
			if _, err := x509.ParsePKIXPublicKey(block.Bytes); err != nil {
				http.Error(w, `{"ResponseMetadata":{"Error":{"Message":"bad device key"}}}`, http.StatusBadRequest)
				return
			}
			io.WriteString(w, `{"Result":{"AccessToken":"login-access","RefreshToken":"login-refresh","TokenType":"Bearer","ExpiresAt":1893456000}}`)
		case "/cloudide/api/v3/trae/GetUserInfo":
			if r.Header.Get("x-cloudide-token") != "login-access" {
				http.Error(w, `{"ResponseMetadata":{"Error":{"Message":"missing token"}}}`, http.StatusUnauthorized)
				return
			}
			io.WriteString(w, `{"Result":{"UserID":"user-9","ScreenName":"用户9527","Email":"user@example.test"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	overrideTraeEndpoints(t, srv)

	opened := make(chan string, 1)
	open := func(raw string) { opened <- raw }
	done := make(chan error, 1)
	var doc map[string]any
	var kind string
	go func() {
		var err error
		doc, kind, err = TraeLogin(context.Background(), "trae", open)
		done <- err
	}()

	var verification *url.URL
	select {
	case raw := <-opened:
		var err error
		verification, err = url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("open was never called")
	}
	q := verification.Query()
	if verification.Path != "/authorization" {
		t.Fatalf("verification path = %q", verification.Path)
	}
	if q.Get("client_id") == "" || q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" ||
		q.Get("login_trace_id") == "" || q.Get("machine_id") == "" {
		t.Fatalf("verification query = %s", verification.RawQuery)
	}
	mu.Lock()
	challenge = q.Get("code_challenge")
	mu.Unlock()
	callback := q.Get("auth_callback_url")
	if !strings.HasPrefix(callback, "http://127.0.0.1:") || !strings.HasSuffix(callback, "/authorize") {
		t.Fatalf("auth_callback_url = %q", callback)
	}
	if q.Get("device_id") == "" || q.Get("x_app_version") == "" {
		t.Fatalf("device context missing: %s", verification.RawQuery)
	}

	// Simulate the browser landing on the callback with an authCodeInfo
	// payload the official page produces.
	codeInfo, _ := json.Marshal(map[string]any{"AuthCode": "code-1", "ExpireAt": time.Now().Add(time.Hour).UnixMilli()})
	cbURL, err := url.Parse(callback)
	if err != nil {
		t.Fatal(err)
	}
	cbQ := cbURL.Query()
	cbQ.Set("authCodeInfo", string(codeInfo))
	cbQ.Set("userTag", "row")
	cbQ.Set("loginHost", srv.URL)
	cbQ.Set("loginTraceID", q.Get("login_trace_id"))
	cbURL.RawQuery = cbQ.Encode()
	resp, err := http.Get(cbURL.String())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "授权成功") {
		t.Fatalf("callback response = %d %s", resp.StatusCode, body)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("TraeLogin did not return")
	}
	if kind != "file" {
		t.Fatalf("kind = %q", kind)
	}
	if str(doc["access_token"]) != "login-access" || str(doc["refresh_token"]) != "login-refresh" ||
		str(doc["user_id"]) != "user-9" || str(doc["nickname"]) != "用户9527" || str(doc["email"]) != "user@example.test" {
		t.Fatalf("doc = %#v", doc)
	}
	if str(doc["provider_id"]) != "icube.cloudide" || str(doc["usertag_raw"]) != "row" {
		t.Fatalf("doc = %#v", doc)
	}
	auth := obj(doc["auth_raw"])
	if str(obj(auth["deviceKeyPair"])["privateKeyPEM"]) == "" || str(auth["userTag"]) != "row" ||
		str(auth["loginTraceID"]) == "" || str(obj(auth["account"])["username"]) != "用户9527" {
		t.Fatalf("auth_raw = %#v", auth)
	}
	mu.Lock()
	defer mu.Unlock()
	if exchangeSaw.ideVersion == "" || exchangeSaw.deviceKey == "" {
		t.Fatal("exchange request lost device info")
	}
}

func srvOrigin(r *http.Request) string {
	return "http://" + r.Host
}

func TestTraeLoginCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"Result":{"LoginHost":"`+srvOrigin(r)+`"}}`)
	}))
	defer srv.Close()
	overrideTraeEndpoints(t, srv)

	ctx, cancel := context.WithCancel(context.Background())
	var callbackURL string
	open := func(raw string) {
		if u, err := url.Parse(raw); err == nil {
			callbackURL = u.Query().Get("auth_callback_url")
		}
		cancel()
	}
	_, _, err := TraeLogin(ctx, "trae", open)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if callbackURL == "" {
		t.Fatal("open never delivered a verification URL")
	}
	// The callback listener must be released once the flow returns.
	cbHost := callbackURL
	if u, parseErr := url.Parse(callbackURL); parseErr == nil {
		cbHost = u.Host
	}
	for deadline := time.Now().Add(2 * time.Second); ; {
		conn, dialErr := net.DialTimeout("tcp", cbHost, 200*time.Millisecond)
		if dialErr != nil {
			break
		}
		conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("callback listener still accepts connections")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTraeLoginGuidanceError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusBadGateway)
	}))
	defer srv.Close()
	overrideTraeEndpoints(t, srv)
	_, _, err := TraeLogin(context.Background(), "trae", nil)
	if err == nil || !strings.Contains(err.Error(), "guidance") {
		t.Fatalf("err = %v", err)
	}
}
