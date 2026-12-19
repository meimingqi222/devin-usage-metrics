package accounts

// Codex reads its sign-in when a session starts and refreshes it from the
// refresh token. A saved copy whose tokens ran out cannot be handed over as
// it is: as cockpit-tools does before it commits a switch, the target copy is
// renewed first, and one whose refresh token the issuer no longer accepts is
// refused with the live sign-in untouched.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
	"github.com/meimingqi222/devin-usage-metrics/internal/syncdiag"
)

// errSignInExpired is what a switch reports for a saved copy the issuer
// refused: nothing was written, and the live sign-in is as it was.
var errSignInExpired = errors.New("this saved sign-in has expired; sign in again before switching to it")

// renewCodexCopy is the test hook for the issuer exchange; it rewrites the
// copy it is given and is the only step of a Codex switch that goes out to
// the network.
var renewCodexCopy = quota.PrepareCodexSwitch

// prepareCodex renews a saved Codex copy before it reaches the live store.
// Codex refreshes an expired or eight-day-old sign-in as soon as it loads one,
// so a due copy is refreshed here first and the rotated tokens go back into
// the copy. A copy the issuer refuses is remembered by the refresh token it
// held and the switch is refused: writing it would leave Codex signed in with
// tokens it cannot refresh, which reads as a switch that only changed this
// app's display. The issuer is asked without the store lock; the UI thread
// reads the store every frame.
func (s *Store) prepareCodex(ctx context.Context, provider, id string) error {
	if provider != "codex" {
		return nil
	}
	doc, err := s.ProfileCredential(provider, id)
	// Unknown or unreadable is for the switch's own checks to report; a copy
	// Codex would not refresh goes to the live store as it is.
	if err != nil || !quota.CodexSignInDue(doc, time.Now()) {
		return nil
	}
	// The issuer already refused the tokens this copy still holds. Asking
	// again would only repeat its answer; the record stays refused until the
	// copy changes.
	if s.grantRefused(provider, id, grantKey(provider, doc)) {
		return errSignInExpired
	}
	// A disabled store is refused there as well; there is nothing to ask.
	if !s.Enabled() {
		return nil
	}
	// The roster's key for the same copy: its quota refresh and this renewal
	// then share one gate, and one refresh token is never sent twice.
	saved := quota.ProfileAccount("profile-"+id, provider, "", s.credentialPath(provider, id))
	ctx = syncdiag.WithFields(ctx, "operation", "account_switch", "provider", provider, "target_profile", diagnosticRef(id))
	started := time.Now()
	err = renewCodexCopy(ctx, saved)
	syncdiag.Log(ctx, "account_switch_prepare", "elapsed_ms", time.Since(started).Milliseconds(), "error", quota.DiagnosticErrorCode(err))
	if err == nil {
		return nil
	}
	if errors.Is(err, quota.ErrSignInExpired) {
		if doc, readErr := s.ProfileCredential(provider, id); readErr == nil {
			s.mu.Lock()
			if s.expired == nil {
				s.expired = map[string]string{}
			}
			s.expired[provider+"/"+id] = grantKey(provider, doc)
			s.mu.Unlock()
		}
		return errSignInExpired
	}
	// Not the issuer's refusal: the copy may be fine and the network is not.
	// The copy is left as it is and nothing is flagged.
	return fmt.Errorf("renew this saved sign-in: %w", err)
}

// grantRefused is grantRefusedLocked for a caller holding a copy's document
// rather than the lock.
func (s *Store) grantRefused(provider, id, grant string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	return s.grantRefusedLocked(provider, id, grant)
}

// grantRefusedLocked reports whether a record's copy still holds the refresh
// token the issuer refused, and drops the flag when the copy has changed
// since: a new sign-in, or a renewal on another path, is judged anew.
func (s *Store) grantRefusedLocked(provider, id, grant string) bool {
	key := provider + "/" + id
	refused, flagged := s.expired[key]
	if !flagged {
		return false
	}
	if grant != refused {
		delete(s.expired, key)
		return false
	}
	return true
}

// signInExpiredLocked reports whether a record cannot sign Codex in: its
// saved copy still holds the refresh token the issuer refused. A copy that
// cannot be read keeps whatever verdict it had.
func (s *Store) signInExpiredLocked(p Profile) bool {
	doc, err := s.readCredential(p)
	if err != nil {
		_, flagged := s.expired[p.Provider+"/"+p.ID]
		return flagged
	}
	return s.grantRefusedLocked(p.Provider, p.ID, grantKey(p.Provider, doc))
}

// grantKey names the refresh token a copy holds, by hash: it is compared and
// kept in memory only, never logged.
func grantKey(provider string, doc map[string]any) string {
	_, refresh := tokenPair(provider, doc)
	sum := sha256.Sum256([]byte(refresh))
	return hex.EncodeToString(sum[:])
}
