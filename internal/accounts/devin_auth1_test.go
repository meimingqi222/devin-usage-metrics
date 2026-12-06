package accounts

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// auth1Server mocks the four chain endpoints plus password login. The
// responses are protobuf-shaped exactly as the reference implementation
// decodes them: field 1 is the token string.
func auth1Server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/proto")
		switch {
		case strings.HasSuffix(r.URL.Path, "WindsurfPostAuth"):
			if r.Header.Get("x-devin-auth1-token") == "" {
				w.WriteHeader(400)
				return
			}
			body := auth1ProtoString(1, "devin-session-token$session")
			body = append(body, auth1ProtoString(3, "auth1_rotated")...)
			body = append(body, auth1ProtoString(4, "acc-42")...)
			body = append(body, auth1ProtoString(5, "org-42")...)
			w.Write(body)
		case strings.HasSuffix(r.URL.Path, "GetOneTimeAuthToken"):
			if r.Header.Get("x-devin-session-token") == "" {
				w.WriteHeader(400)
				return
			}
			w.Write(auth1ProtoString(1, "ott$one-time"))
		case strings.HasSuffix(r.URL.Path, "RegisterUser"):
			// The reference scans raw bytes for the token rather than
			// decoding fields, so answer with a non-proto body too.
			w.Write([]byte("\x00noise devin-session-token$ide-minted\x00tail"))
		case strings.HasSuffix(r.URL.Path, "GetCurrentUser"):
			w.Write([]byte("\x08\x01proto-bytes"))
		case strings.HasSuffix(r.URL.Path, "password/login"):
			w.Header().Set("Content-Type", "application/json")
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), "good@example.com") {
				w.Write([]byte(`{"token":"auth1_login-token","email":"good@example.com"}`))
				return
			}
			w.WriteHeader(401)
		default:
			w.WriteHeader(404)
		}
	}))
}

func useAuth1Server(t *testing.T, srv *httptest.Server) {
	t.Helper()
	old := devinAuth1Base
	devinAuth1Base = srv.URL
	oldIdentity := devinIdentityURL
	devinIdentityURL = srv.URL + "/GetCurrentUserName"
	// These tests drive the real refresh chain against the fake server, so
	// they take the implementation back from TestMain's no-op stub.
	oldRefresh := devinRefresh
	devinRefresh = RefreshDevinIDE
	t.Cleanup(func() { devinAuth1Base, devinIdentityURL, devinRefresh = old, oldIdentity, oldRefresh })
}

func TestRefreshDevinIDERunsTheChain(t *testing.T) {
	useAuth1Server(t, auth1Server(t))
	out, err := RefreshDevinIDE(context.Background(), "auth1_start")
	if err != nil {
		t.Fatal(err)
	}
	if out.IDEToken != "devin-session-token$ide-minted" {
		t.Fatalf("ide token = %q", out.IDEToken)
	}
	if out.SessionToken != "devin-session-token$session" || out.Auth1Token != "auth1_rotated" {
		t.Fatal("session/auth1 tokens were not taken from PostAuth")
	}
	if out.AccountID != "acc-42" || out.OrgID != "org-42" {
		t.Fatal("account identity missing")
	}
	if out.UserStatusB64 == "" {
		t.Fatal("the UserStatus protobuf was not captured")
	}
}

func TestRefreshDevinIDERejectsNonAuth1(t *testing.T) {
	if _, err := RefreshDevinIDE(context.Background(), "devin-session-token$x"); err == nil {
		t.Fatal("a session token must not enter the auth1 chain")
	}
}

func TestRefreshDevinIDEFailsWithoutPostAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()
	useAuth1Server(t, srv)
	if _, err := RefreshDevinIDE(context.Background(), "auth1_start"); err == nil {
		t.Fatal("a failing PostAuth must fail the chain")
	}
}

func TestLoginDevinPassword(t *testing.T) {
	useAuth1Server(t, auth1Server(t))
	token, err := LoginDevinPassword(context.Background(), "good@example.com", "pw")
	if err != nil {
		t.Fatal(err)
	}
	if token != "auth1_login-token" {
		t.Fatalf("token = %q", token)
	}
	if _, err := LoginDevinPassword(context.Background(), "bad@example.com", "pw"); err == nil {
		t.Fatal("a 401 must surface as an error")
	}
}

// An import holding only auth1 must come out a full CLI-capable document:
// the refresh chain mints everything the account needs.
func TestEnrichDevinAuth1ExpandsBareAuth1(t *testing.T) {
	useAuth1Server(t, auth1Server(t))
	docs := []map[string]any{{"auth1_token": "auth1_start"}}
	if err := EnrichDevinAuth1(context.Background(), docs); err != nil {
		t.Fatal(err)
	}
	doc := docs[0]
	if str(doc["windsurf_api_key"]) != "devin-session-token$session" {
		t.Fatal("the session token was not minted")
	}
	if str(doc["org_id"]) != "org-42" || str(doc["account_id"]) != "acc-42" {
		t.Fatal("org/account identity missing")
	}
	if str(doc["devin_user_status_proto_b64"]) == "" {
		t.Fatal("the display protobuf was not captured")
	}

	// A document that already carries the CLI sign-in is left alone.
	untouched := []map[string]any{{
		"auth1_token": "auth1_start", "windsurf_api_key": "devin-session-token$mine", "org_id": "org-mine",
	}}
	if err := EnrichDevinAuth1(context.Background(), untouched); err != nil {
		t.Fatal(err)
	}
	if str(untouched[0]["windsurf_api_key"]) != "devin-session-token$mine" {
		t.Fatal("an existing CLI sign-in was overwritten")
	}
}

func TestParseDevinImportAcceptsBareAuth1(t *testing.T) {
	docs, err := ParseDevinImport("auth1_direct", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 || str(docs[0]["auth1_token"]) != "auth1_direct" {
		t.Fatalf("auth1 paste mis-parsed: %v", docs)
	}
	if str(docs[0]["windsurf_api_key"]) == "auth1_direct" {
		t.Fatal("auth1 must not become the CLI token")
	}
}

// The UserStatus protobuf is the identity source cockpit-tools relies on:
// field 3 is the display name, field 7 the email. Enrich must lift them into
// the document, because the separate GetCurrentUserName RPC can be absent
// for session tokens the IDE never uses that way.
func TestEnrichDevinAuth1TakesIdentityFromUserStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "WindsurfPostAuth"):
			body := auth1ProtoString(1, "devin-session-token$session")
			body = append(body, auth1ProtoString(4, "acc-42")...)
			body = append(body, auth1ProtoString(5, "org-42")...)
			w.Write(body)
		case strings.HasSuffix(r.URL.Path, "GetOneTimeAuthToken"):
			w.Write(auth1ProtoString(1, "ott$one-time"))
		case strings.HasSuffix(r.URL.Path, "RegisterUser"):
			w.Write([]byte("noise devin-session-token$ide-minted tail"))
		case strings.HasSuffix(r.URL.Path, "GetCurrentUser"):
			// The session token, not the machine-bound ide_token, must be
			// what the chain asks with.
			raw, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(raw), "devin-session-token$session") {
				w.WriteHeader(400)
				return
			}
			// The measured response layout: the user message nests in field
			// 1, with the name at field 2 and the email at field 3 inside.
			user := auth1ProtoString(2, "Test User")
			user = append(user, auth1ProtoString(3, "user@example.com")...)
			body := auth1ProtoString(1, string(user))
			body = append(body, auth1ProtoString(13, "plan-bytes")...)
			w.Write(body)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	useAuth1Server(t, srv)

	doc := map[string]any{"auth1_token": "auth1_start"}
	if err := EnrichDevinAuth1(context.Background(), []map[string]any{doc}); err != nil {
		t.Fatal(err)
	}
	if str(doc["email"]) != "user@example.com" {
		t.Fatalf("email not lifted from the UserStatus protobuf: %v", doc["email"])
	}
	if str(doc["name"]) != "Test User" {
		t.Fatalf("name not lifted from the UserStatus protobuf: %v", doc["name"])
	}
	if str(doc["windsurf_api_key"]) != "devin-session-token$session" {
		t.Fatal("session token missing")
	}
}

func TestParseUserStatusIdentity(t *testing.T) {
	// The live-service layout, measured 2026-12: user message in field 1,
	// inside it field 2 is the name and field 3 the email. Outer garbage
	// that resembles identity (the team descriptor in field 7 embeds an
	// email lookalike) must never leak into the answer.
	inner := auth1ProtoString(1, "devin-synthetic-apikey$account-x$user-y")
	inner = append(inner, auth1ProtoString(2, "Jane Doe")...)
	inner = append(inner, auth1ProtoString(3, "jane@example.com")...)
	inner = append(inner, auth1ProtoString(6, "user-y")...)
	body := auth1ProtoString(1, string(inner))
	body = append(body, auth1ProtoString(2, "devin.admin")...)
	body = append(body, auth1ProtoString(7, "team-descriptor jane@example.com inside")...)
	body = append(body, auth1ProtoString(13, "plan")...)
	name, email := parseUserStatusIdentity(body)
	if name != "Jane Doe" || email != "jane@example.com" {
		t.Fatalf("name=%q email=%q", name, email)
	}
}
