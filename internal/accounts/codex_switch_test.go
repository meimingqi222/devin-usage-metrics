package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

// ranOutCodexProfile adds a saved Codex copy as a backup or another device
// delivers it: signed in nine days ago with an opaque access token and not
// refreshed since, so Codex would refresh it as soon as it loads it.
func ranOutCodexProfile(t *testing.T, s *Store, email, refresh string) Profile {
	t.Helper()
	return addCodexProfile(t, s, email, refresh, time.Now().Add(-9*24*time.Hour).UTC().Format(time.RFC3339))
}

func addCodexProfile(t *testing.T, s *Store, email, refresh, lastRefresh string) Profile {
	t.Helper()
	doc := map[string]any{"auth_mode": "chatgpt", "tokens": map[string]any{
		"access_token": "access-" + email, "refresh_token": refresh, "account_id": "acct",
		"id_token": jwt(map[string]any{"email": email}),
	}}
	// Codex keeps the refresh time beside its tokens, not inside them.
	if lastRefresh != "" {
		doc["last_refresh"] = lastRefresh
	}
	p, err := s.Add("codex", doc, "file")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// codexSwitchFixture is a healthy live Codex login and one saved copy that
// ran out.
func codexSwitchFixture(t *testing.T) (*Store, quota.Account, Profile) {
	t.Helper()
	h := fixture(t)
	write(t, h, ".codex/auth.json", codexDoc("one@example.test", "acct", "live-access", "live-refresh"))
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	live := live(t, "codex")
	if _, err := s.Reconcile([]quota.Account{live}); err != nil {
		t.Fatal(err)
	}
	return s, live, ranOutCodexProfile(t, s, "two@example.test", "stale-refresh")
}

func stubCodexIssuer(t *testing.T, fn func(copy quota.Account) error) *int {
	t.Helper()
	asks := 0
	old := renewCodexCopy
	t.Cleanup(func() { renewCodexCopy = old })
	renewCodexCopy = func(_ context.Context, copy quota.Account) error {
		asks++
		return fn(copy)
	}
	return &asks
}

func liveCodexRefresh(t *testing.T, live quota.Account) string {
	t.Helper()
	doc, err := live.CredentialDoc()
	if err != nil {
		t.Fatal(err)
	}
	return str(obj(doc["tokens"])["refresh_token"])
}

func profileReason(t *testing.T, s *Store, id string) (bool, string) {
	t.Helper()
	for _, p := range s.List() {
		if p.ID == id {
			return p.Writable, p.Reason
		}
	}
	t.Fatalf("profile %s is gone", id)
	return false, ""
}

// TestCodexSwitchRefusesExpiredCopy is the report behind the fix. A saved
// copy held tokens the issuer no longer accepted; the switch wrote them into
// auth.json, read them back unchanged and reported success, and Codex was
// left with a sign-in it could not refresh. The switch now stops before the
// live store, and the record says why it cannot switch.
func TestCodexSwitchRefusesExpiredCopy(t *testing.T) {
	s, live, stale := codexSwitchFixture(t)
	asks := stubCodexIssuer(t, func(quota.Account) error { return quota.ErrSignInExpired })

	err := s.Switch("codex", stale.ID, live)
	if !errors.Is(err, errSignInExpired) {
		t.Fatalf("switch to a copy the issuer refused: %v", err)
	}
	// The live sign-in is as it was, and nothing was left half done.
	if liveCodexRefresh(t, live) != "live-refresh" {
		t.Fatal("a refused switch changed the live sign-in")
	}
	if _, statErr := os.Stat(s.journalPath()); statErr == nil {
		t.Fatal("a refused switch left a journal behind")
	}
	if s.active["codex"] == stale.ID {
		t.Fatal("a refused switch marked the record in use")
	}
	if writable, reason := profileReason(t, s, stale.ID); writable || !strings.Contains(reason, "expired") {
		t.Fatalf("the expired record still reads as switchable: writable=%v reason=%q", writable, reason)
	}
	// The flag names the refused token: the issuer is not asked again.
	if err := s.Switch("codex", stale.ID, live); !errors.Is(err, errSignInExpired) || *asks != 1 {
		t.Fatalf("second switch: err=%v issuer calls=%d", err, *asks)
	}
	if code := DiagnosticErrorCode(err); code != "saved_sign_in_expired" {
		t.Fatalf("diagnostic code: %q", code)
	}
}

// TestCodexSwitchWritesRenewedCopy: a due copy is renewed first, and the live
// store receives the renewed tokens rather than the ones that ran out.
func TestCodexSwitchWritesRenewedCopy(t *testing.T) {
	s, live, stale := codexSwitchFixture(t)
	path := s.CredentialPath("codex", stale.ID)
	stubCodexIssuer(t, func(quota.Account) error {
		// The issuer's rotation, as the renewal writes it back into the copy.
		b, err := json.Marshal(map[string]any{"auth_mode": "chatgpt", "last_refresh": time.Now().UTC().Format(time.RFC3339), "tokens": map[string]any{
			"access_token": "renewed-access", "refresh_token": "renewed-refresh", "account_id": "acct",
			"id_token": jwt(map[string]any{"email": "two@example.test"}),
		}})
		if err != nil {
			return err
		}
		return os.WriteFile(path, b, 0600)
	})
	if err := s.Switch("codex", stale.ID, live); err != nil {
		t.Fatal(err)
	}
	if liveCodexRefresh(t, live) != "renewed-refresh" {
		t.Fatal("the live store did not receive the renewed sign-in")
	}
	if doc, err := s.ProfileCredential("codex", stale.ID); err != nil || str(obj(doc["tokens"])["refresh_token"]) != "renewed-refresh" {
		t.Fatalf("the copy did not keep the rotation: %v", err)
	}
	if s.active["codex"] != stale.ID {
		t.Fatal("the renewed record is not the one in use")
	}
	// The login that was live is captured, as after any switch.
	if doc, err := s.ProfileCredential("codex", profileOf(t, s, "one@example.test")); err != nil || str(obj(doc["tokens"])["refresh_token"]) != "live-refresh" {
		t.Fatalf("the previous live login was not captured: %v", err)
	}
}

// TestCodexSwitchRenewalFailureLeavesCopySwitchable: an issuer that is down
// fails the switch, since nobody can vouch for the tokens, but retires
// nothing. The next attempt asks again.
func TestCodexSwitchRenewalFailureLeavesCopySwitchable(t *testing.T) {
	s, live, stale := codexSwitchFixture(t)
	asks := stubCodexIssuer(t, func(quota.Account) error { return errors.New("HTTP 503") })

	err := s.Switch("codex", stale.ID, live)
	if err == nil || errors.Is(err, errSignInExpired) || !strings.Contains(err.Error(), "renew this saved sign-in") {
		t.Fatalf("an unavailable issuer: %v", err)
	}
	if errors.Is(err, quota.ErrSignInExpired) {
		t.Fatal("an unavailable issuer read as an expired sign-in")
	}
	if liveCodexRefresh(t, live) != "live-refresh" {
		t.Fatal("a failed renewal changed the live sign-in")
	}
	if writable, reason := profileReason(t, s, stale.ID); !writable || reason != "" {
		t.Fatalf("an unavailable issuer retired the record: writable=%v reason=%q", writable, reason)
	}
	_ = s.Switch("codex", stale.ID, live)
	if *asks != 2 {
		t.Fatalf("the issuer was not asked again: calls=%d", *asks)
	}
}

// TestExpiredCodexCopyRecoversWithANewSignIn: the flag names the refresh
// token the issuer refused. A copy that changed since is judged anew, so a
// new sign-in makes the record switchable again without a restart.
func TestExpiredCodexCopyRecoversWithANewSignIn(t *testing.T) {
	s, live, stale := codexSwitchFixture(t)
	asks := stubCodexIssuer(t, func(quota.Account) error { return quota.ErrSignInExpired })
	if err := s.Switch("codex", stale.ID, live); !errors.Is(err, errSignInExpired) {
		t.Fatalf("switch to the refused copy: %v", err)
	}

	fresh := addCodexProfile(t, s, "two@example.test", "fresh-refresh", "")
	if fresh.ID != stale.ID {
		t.Fatalf("the new sign-in became another record: %s", fresh.ID)
	}
	if writable, reason := profileReason(t, s, stale.ID); !writable || reason != "" {
		t.Fatalf("a new sign-in did not clear the flag: writable=%v reason=%q", writable, reason)
	}
	if err := s.Switch("codex", stale.ID, live); err != nil {
		t.Fatalf("switch after signing in again: %v", err)
	}
	if liveCodexRefresh(t, live) != "fresh-refresh" {
		t.Fatal("the live store did not receive the new sign-in")
	}
	// A fresh copy costs no issuer request: only the refused one was asked about.
	if *asks != 1 {
		t.Fatalf("issuer calls: %d", *asks)
	}
}

// TestCodexSwitchLeavesFreshCopyAlone: a copy Codex would not refresh on
// loading goes to the live store as it is, without asking the issuer.
func TestCodexSwitchLeavesFreshCopyAlone(t *testing.T) {
	s, live, _ := codexSwitchFixture(t)
	fresh := addCodexProfile(t, s, "two@example.test", "fresh-refresh", "")
	asks := stubCodexIssuer(t, func(quota.Account) error {
		return errors.New("a fresh copy reached the issuer")
	})
	if err := s.Switch("codex", fresh.ID, live); err != nil {
		t.Fatal(err)
	}
	if *asks != 0 {
		t.Fatalf("issuer calls for a fresh copy: %d", *asks)
	}
	if liveCodexRefresh(t, live) != "fresh-refresh" {
		t.Fatal("the fresh copy did not reach the live store unchanged")
	}
}

func profileOf(t *testing.T, s *Store, email string) string {
	t.Helper()
	for _, p := range s.List() {
		if p.Provider == "codex" && strings.EqualFold(p.Email, email) {
			return p.ID
		}
	}
	t.Fatalf("no saved Codex profile for %s", email)
	return ""
}
