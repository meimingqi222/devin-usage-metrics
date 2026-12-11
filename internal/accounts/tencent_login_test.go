package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type tencentRequestLog struct {
	path            string
	userAgent       string
	authorization   string
	noAuthorization string
}

func tencentLoginServer(t *testing.T, tokenResponses func(call int) any) (*httptest.Server, func() []tencentRequestLog) {
	t.Helper()
	var calls atomic.Int32
	var mu sync.Mutex
	var logs []tencentRequestLog
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		logs = append(logs, tencentRequestLog{
			path:            r.URL.Path,
			userAgent:       r.Header.Get("User-Agent"),
			authorization:   r.Header.Get("Authorization"),
			noAuthorization: r.Header.Get("X-No-Authorization"),
		})
		mu.Unlock()
		var body any
		switch r.URL.Path {
		case "/v2/plugin/auth/state":
			body = map[string]any{"code": 0, "data": map[string]any{"state": "state-1", "authUrl": ""}}
		case "/v2/plugin/auth/token":
			body = tokenResponses(int(calls.Add(1)))
		case "/v2/plugin/login/account":
			body = map[string]any{"code": 0, "data": map[string]any{"uid": "uid-1", "nickname": "buddy", "email": "b@example.com"}}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []tencentRequestLog {
		mu.Lock()
		defer mu.Unlock()
		return append([]tencentRequestLog(nil), logs...)
	}
}

func TestTencentLoginFlow(t *testing.T) {
	srv, requests := tencentLoginServer(t, func(call int) any {
		if call == 1 {
			return map[string]any{"code": 1}
		}
		return map[string]any{"code": 0, "data": map[string]any{
			"accessToken": "access-1", "refreshToken": "refresh-1",
			"expiresIn": 3600, "tokenType": "Bearer", "domain": "copilot.tencent.com",
		}}
	})
	old := tencentLoginBase["workbuddy"]
	tencentLoginBase["workbuddy"] = srv.URL
	defer func() { tencentLoginBase["workbuddy"] = old }()

	var opened string
	doc, kind, err := TencentLogin(context.Background(), "workbuddy", func(u string) { opened = u })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(opened, "loginSessionId=") {
		t.Fatalf("login URL misses loginSessionId: %q", opened)
	}
	if str(doc["access_token"]) != "access-1" || str(doc["refresh_token"]) != "refresh-1" {
		t.Fatalf("tokens missing from doc: %v", doc)
	}
	if str(doc["uid"]) != "uid-1" || str(doc["nickname"]) != "buddy" || str(doc["email"]) != "b@example.com" {
		t.Fatalf("account fields missing from doc: %v", doc)
	}
	expires := numberValue(doc["expires_at"])
	if expires < 1e12 || expires > float64(time.Now().UnixMilli()+3600*1000+60000) {
		t.Fatalf("expires_at is not a future millisecond timestamp: %v", doc["expires_at"])
	}
	if kind != "file" {
		t.Fatalf("workbuddy kind: %q", kind)
	}
	var sawState, sawToken, sawAccount bool
	for _, r := range requests() {
		if r.userAgent != tencentLoginUserAgent {
			t.Fatalf("request %s misses the browser user agent: %q", r.path, r.userAgent)
		}
		switch r.path {
		case "/v2/plugin/auth/state":
			sawState = true
			if r.noAuthorization != "true" || r.authorization != "" {
				t.Fatalf("auth/state headers: %+v", r)
			}
		case "/v2/plugin/auth/token":
			sawToken = true
			if r.noAuthorization != "true" || r.authorization != "" {
				t.Fatalf("auth/token headers: %+v", r)
			}
		case "/v2/plugin/login/account":
			sawAccount = true
			if r.authorization != "Bearer access-1" || r.noAuthorization != "" {
				t.Fatalf("login/account headers: %+v", r)
			}
		}
	}
	if !sawState || !sawToken || !sawAccount {
		t.Fatalf("missing requests: %+v", requests())
	}
}

func TestTencentLoginCancel(t *testing.T) {
	srv, _ := tencentLoginServer(t, func(call int) any {
		return map[string]any{"code": 1}
	})
	old := tencentLoginBase["workbuddy"]
	tencentLoginBase["workbuddy"] = srv.URL
	defer func() { tencentLoginBase["workbuddy"] = old }()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, err := TencentLogin(ctx, "workbuddy", nil)
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not stop the login")
	}
}
