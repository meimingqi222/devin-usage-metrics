package quota

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func quotaJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "x." + base64.RawURLEncoding.EncodeToString(b) + ".y"
}

// savedCodexCopy writes a saved profile's credential file and returns the
// account that addresses it, as the roster does.
func savedCodexCopy(t *testing.T, doc object) (Account, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "copy.json")
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	return ProfileAccount("profile-copy", "codex", "", path), path
}

// ranOutCodexCopy is a copy last refreshed nine days ago with an opaque
// access token: Codex refreshes it as soon as it loads it.
func ranOutCodexCopy(t *testing.T, refresh string) (Account, string) {
	t.Helper()
	last := time.Now().Add(-9 * 24 * time.Hour).UTC().Format(time.RFC3339)
	return savedCodexCopy(t, object{"auth_mode": "chatgpt", "last_refresh": last, "tokens": object{
		"access_token": "old-access", "refresh_token": refresh, "account_id": "acct", "id_token": "old-id",
	}})
}

func readCopy(t *testing.T, path string) object {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc object
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func copyRefreshToken(t *testing.T, path string) string {
	t.Helper()
	return str(obj(readCopy(t, path)["tokens"])["refresh_token"])
}

// TestCodexSignInDueFollowsCodex pins the rule to Codex's own: a JWT access
// token decides by its expiry, and only a token without one falls back to the
// age of the last refresh. A copy judged due by any other rule would be
// refreshed on every switch, rotating its refresh token for nothing.
func TestCodexSignInDueFollowsCodex(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	daysAgo := func(d int) string {
		return now.Add(-time.Duration(d) * 24 * time.Hour).Format(time.RFC3339)
	}
	at := func(exp time.Time) string { return quotaJWT(t, map[string]any{"exp": exp.Unix()}) }
	copy := func(access, last string) object {
		doc := object{"tokens": object{"access_token": access, "refresh_token": "r"}}
		if last != "" {
			doc["last_refresh"] = last
		}
		return doc
	}
	for _, tc := range []struct {
		name string
		doc  object
		due  bool
	}{
		{"jwt with days left, whatever the last refresh says", copy(at(now.Add(48*time.Hour)), daysAgo(30)), false},
		{"jwt inside the five minute window", copy(at(now.Add(4*time.Minute)), ""), true},
		{"jwt expired", copy(at(now.Add(-time.Hour)), ""), true},
		{"jwt without an expiry claim is opaque", copy(quotaJWT(t, map[string]any{"sub": "s"}), daysAgo(9)), true},
		{"opaque, refreshed seven days ago", copy("opaque", daysAgo(7)), false},
		{"opaque, refreshed nine days ago", copy("opaque", daysAgo(9)), true},
		{"opaque, no last refresh", copy("opaque", ""), false},
		{"malformed jwt is opaque", copy("a.!!!.d", daysAgo(9)), true},
	} {
		if got := CodexSignInDue(tc.doc, now); got != tc.due {
			t.Errorf("%s: due=%v", tc.name, got)
		}
	}
	// The older flat shape keeps its tokens at the top level.
	flat := object{"access_token": "opaque", "refresh_token": "r", "last_refresh": daysAgo(9)}
	if !CodexSignInDue(flat, now) {
		t.Error("flat document with a nine-day-old refresh: not due")
	}
	// Fractional seconds, as newer clients write the time.
	nano := copy("opaque", now.Add(-9*24*time.Hour).Format("2006-01-02T15:04:05.000000000Z07:00"))
	if !CodexSignInDue(nano, now) {
		t.Error("nanosecond last refresh: not due")
	}
}

// TestPrepareCodexSwitchRenewsDueCopy: a due copy is refreshed with its own
// refresh token and the rotated tokens replace the copy's, so the live store
// receives a sign-in that works and the copy keeps pace with it.
func TestPrepareCodexSwitchRenewsDueCopy(t *testing.T) {
	fixtureHome(t)
	a, path := ranOutCodexCopy(t, "old-refresh")
	before := time.Now()
	calls := 0
	localServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "POST" || r.URL.Path != "/oauth/token" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if err := r.ParseForm(); err != nil || r.PostForm.Get("grant_type") != "refresh_token" || r.PostForm.Get("refresh_token") != "old-refresh" {
			t.Errorf("refresh contract: %v", err)
		}
		fmt.Fprint(w, `{"access_token":"new-access","refresh_token":"new-refresh","id_token":"new-id","expires_in":864000}`)
	})
	if err := PrepareCodexSwitch(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("issuer calls: %d", calls)
	}
	doc := readCopy(t, path)
	tokens := obj(doc["tokens"])
	if str(tokens["access_token"]) != "new-access" || str(tokens["refresh_token"]) != "new-refresh" || str(tokens["id_token"]) != "new-id" {
		t.Fatal("the rotated tokens were not written back into the copy")
	}
	// The rest of the document is the copy's own.
	if doc["auth_mode"] != "chatgpt" || str(tokens["account_id"]) != "acct" {
		t.Fatalf("renewal changed fields that are not tokens: auth_mode=%v account_id=%q", doc["auth_mode"], str(tokens["account_id"]))
	}
	// RFC3339 keeps whole seconds; the test's own clock is finer.
	if last, err := time.Parse(time.RFC3339, str(doc["last_refresh"])); err != nil || last.Before(before.Add(-time.Second)) {
		t.Fatalf("last refresh not stamped: %q", str(doc["last_refresh"]))
	}
	// Nothing is due any more, so a second preparation leaves the copy alone.
	if err := PrepareCodexSwitch(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("a fresh copy was refreshed again: issuer calls %d", calls)
	}
}

// TestPrepareCodexSwitchRefusesWhatTheIssuerRefuses: the answers Codex treats
// as permanent end the switch before anything is written, and the copy stays
// as it was for the user to sign in again.
func TestPrepareCodexSwitchRefusesWhatTheIssuerRefuses(t *testing.T) {
	for _, answer := range []struct {
		name   string
		status int
		body   string
	}{
		{"unauthorized", http.StatusUnauthorized, `{"error":"invalid_grant"}`},
		{"invalid grant", http.StatusBadRequest, `{"error":"invalid_grant","error_description":"The refresh token is invalid"}`},
		{"expired", http.StatusBadRequest, `{"error_code":"refresh_token_expired"}`},
		{"reused by another client", http.StatusForbidden, `{"error":"invalid_request","error_description":"error_code=refresh_token_reused"}`},
		{"revoked", http.StatusBadRequest, `{"error":"refresh_token_invalidated"}`},
	} {
		t.Run(answer.name, func(t *testing.T) {
			fixtureHome(t)
			a, path := ranOutCodexCopy(t, "old-refresh")
			localServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(answer.status)
				fmt.Fprint(w, answer.body)
			})
			if err := PrepareCodexSwitch(context.Background(), a); !errors.Is(err, ErrSignInExpired) {
				t.Fatalf("a refused refresh token did not read as expired: %v", err)
			}
			if got := copyRefreshToken(t, path); got != "old-refresh" {
				t.Fatalf("the refused copy was rewritten: refresh token changed")
			}
		})
	}
}

// TestPrepareCodexSwitchKeepsCopyWhenIssuerFails: a busy or unreachable
// issuer says nothing about the copy. The switch still does not go ahead
// with tokens nobody could vouch for, but the error is not the expiry and
// the copy is not retired.
func TestPrepareCodexSwitchKeepsCopyWhenIssuerFails(t *testing.T) {
	fixtureHome(t)
	a, path := ranOutCodexCopy(t, "old-refresh")
	localServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	err := PrepareCodexSwitch(context.Background(), a)
	if err == nil || errors.Is(err, ErrSignInExpired) || IsSignInExpired(err) {
		t.Fatalf("an unavailable issuer read as an expired sign-in: %v", err)
	}
	if got := copyRefreshToken(t, path); got != "old-refresh" {
		t.Fatal("a failed renewal rewrote the copy")
	}
	if status(err) != http.StatusServiceUnavailable {
		t.Fatalf("the issuer's status was lost: %v", err)
	}
}

// TestPrepareCodexSwitchAsksOnlyADueCopy: a copy Codex would not refresh goes
// to the live store as it is, without a request.
func TestPrepareCodexSwitchAsksOnlyADueCopy(t *testing.T) {
	fixtureHome(t)
	last := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)
	a, path := savedCodexCopy(t, object{"last_refresh": last, "tokens": object{"access_token": "opaque", "refresh_token": "r"}})
	calls := 0
	localServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	})
	if err := PrepareCodexSwitch(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("issuer calls for a fresh copy: %d", calls)
	}
	if copyRefreshToken(t, path) != "r" {
		t.Fatal("a fresh copy was rewritten")
	}
}

// TestPrepareCodexSwitchWithoutRefreshToken: Codex cannot refresh a due
// sign-in that has no refresh token either, and refuses it the same way.
func TestPrepareCodexSwitchWithoutRefreshToken(t *testing.T) {
	fixtureHome(t)
	a, path := ranOutCodexCopy(t, "")
	localServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a copy without a refresh token reached the issuer")
	})
	if err := PrepareCodexSwitch(context.Background(), a); !errors.Is(err, ErrSignInExpired) {
		t.Fatalf("a due copy with no refresh token: %v", err)
	}
	if copyRefreshToken(t, path) != "" {
		t.Fatal("the copy was rewritten")
	}
}

// TestIsSignInExpiredNamesOnlyRefusals: the classification must not stretch
// to the failures a retry repairs, or a saved copy would be retired for a
// rate limit.
func TestIsSignInExpiredNamesOnlyRefusals(t *testing.T) {
	for _, err := range []error{
		nil,
		errors.New("quota network request failed"),
		&httpError{status: 429, body: `{"error":"slow_down"}`},
		&httpError{status: 500, body: `{"error":"server_error"}`},
		&httpError{status: 400, body: `{"error":"invalid_request"}`},
		&httpError{status: 403, body: `not json`},
	} {
		if IsSignInExpired(err) {
			t.Errorf("%v read as an expired sign-in", err)
		}
	}
	for _, err := range []error{
		ErrSignInExpired,
		fmt.Errorf("wrapped: %w", ErrSignInExpired),
		&httpError{status: 401, body: ``},
	} {
		if !IsSignInExpired(err) {
			t.Errorf("%v did not read as an expired sign-in", err)
		}
	}
}
