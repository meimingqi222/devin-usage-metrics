package quota

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Codex refreshes a sign-in as soon as it loads one whose access token
// expires within minutes, or that was last refreshed eight days ago
// (CHATGPT_ACCESS_TOKEN_REFRESH_WINDOW_MINUTES and TOKEN_REFRESH_INTERVAL in
// its login crate). A saved copy that is due reaches Codex as a refresh, so
// the copy's refresh token has to work.
const (
	codexRefreshInterval = 8 * 24 * time.Hour
	codexExpiryWindow    = 5 * time.Minute
)

// ErrSignInExpired is a refresh the issuer refused for good: the refresh
// token was rotated, expired or revoked, and only a new sign-in repairs the
// copy. A network failure or a busy issuer is not this and says nothing
// about the copy.
var ErrSignInExpired = errors.New("the saved sign-in has expired")

// CodexSignInDue reports whether Codex would refresh this sign-in on loading
// it. The access token decides when it carries an expiry; only when it does
// not does the age of the last refresh count.
func CodexSignInDue(doc object, now time.Time) bool {
	if expiry, ok := codexAccessTokenExpiry(doc); ok {
		return !expiry.After(now.Add(codexExpiryWindow))
	}
	last, err := time.Parse(time.RFC3339, str(doc["last_refresh"]))
	return err == nil && now.Sub(last) > codexRefreshInterval
}

// codexAccessTokenExpiry reads the expiry a JWT access token carries. ok is
// false for an opaque token or claims that do not parse, which Codex treats
// the same way: as carrying no expiry.
func codexAccessTokenExpiry(doc object) (time.Time, bool) {
	tokens := obj(doc["tokens"])
	if tokens == nil {
		tokens = doc
	}
	parts := strings.Split(str(tokens["access_token"]), ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp *int64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Exp == nil {
		return time.Time{}, false
	}
	return time.Unix(*claims.Exp, 0), true
}

// PrepareCodexSwitch readies a saved Codex copy for the live store, as
// cockpit-tools prepares an account before it commits a switch. A copy Codex
// would refresh on loading is refreshed here first and the rotated tokens go
// back into the copy, so the sign-in Codex receives works from its first
// request. A copy whose refresh token the issuer refuses fails with
// ErrSignInExpired before anything reaches the live store: writing it would
// put a sign-in into Codex that cannot be refreshed, which reads as a switch
// that only changed this app's display. The quota gate serializes this with a
// quota refresh of the same copy, so one refresh token is never sent twice.
func PrepareCodexSwitch(ctx context.Context, a Account) error {
	_, _, release, err := lockAccount(ctx, a)
	if err != nil {
		return err
	}
	defer release()
	doc, err := loadAccount(a)
	if err != nil || !CodexSignInDue(doc, time.Now()) {
		return err
	}
	l, err := openLogin(a)
	if err != nil {
		return err
	}
	// Codex cannot refresh without one either, and refuses the sign-in.
	if str(l.c[l.refreshKey]) == "" {
		return ErrSignInExpired
	}
	err = l.refresh(ctx)
	if IsSignInExpired(err) {
		return ErrSignInExpired
	}
	return err
}

// IsSignInExpired reports whether a refresh failed because the issuer refused
// the refresh token for good. Codex treats a 401, the codes it names and an
// invalid_grant as permanent and signs out; the same answers mean the saved
// copy can no longer sign Codex in. A timeout, a rate limit or a 5xx says
// nothing about the copy.
func IsSignInExpired(err error) bool {
	var h *httpError
	if !errors.As(err, &h) {
		return errors.Is(err, ErrSignInExpired)
	}
	return h.status == 401 || refusedGrant(h.status, h.body)
}

// refusedGrant reads the issuer's named refusal out of a token endpoint
// answer.
func refusedGrant(status int, body string) bool {
	var v object
	if json.Unmarshal([]byte(body), &v) != nil {
		return false
	}
	text := strings.ToLower(str(v["error_code"]) + " " + str(v["error"]) + " " + str(v["error_description"]))
	for _, code := range []string{"refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated"} {
		if strings.Contains(text, code) {
			return true
		}
	}
	return status == 400 && invalidGrant(body)
}

// lockAccount takes the query gate an account's refreshes share, so two of
// them never send one refresh token at the same time: the rotation the first
// answer brings would make the issuer refuse the second as a reuse. It
// returns the account's cache entry and key, and a release func. Cancellation
// is honored even while another query of the account holds the gate.
func lockAccount(ctx context.Context, a Account) (*entry, string, func(), error) {
	if a.source == "" {
		return nil, "", nil, errors.New("account must come from Discover")
	}
	key := quotaKey(a)
	registry.Lock()
	s := registry.m[key]
	if s == nil {
		s = &entry{gate: make(chan struct{}, 1)}
		if a.Provider == "claude" {
			restoreQuotaCache(a, key, s)
		}
		registry.m[key] = s
	}
	registry.Unlock()
	select {
	case s.gate <- struct{}{}:
	case <-ctx.Done():
		return nil, "", nil, ctx.Err()
	}
	return s, key, func() { <-s.gate }, nil
}
