package accounts

// Healing pass for Devin accounts imported before the UserStatus identity
// read existed: their documents hold a session token but no email, so they
// display as the raw org|account key. One GetCurrentUser exchange per
// profile repairs them; the stable key does not change, so nothing else
// about the account moves.

import (
	"context"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/credentialid"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
	"github.com/meimingqi222/devin-usage-metrics/internal/syncdiag"
)

// devinSessionIdentityOf is the test hook for the network lookup.
var devinSessionIdentityOf = devinSessionIdentity

// HealDevinIdentities backfills the display identity of Devin profiles whose
// document has a session token but no email. Best effort per profile: a
// token Devin rejects is left for the next pass. Returns how many profiles
// were updated.
func (s *Store) HealDevinIdentities(ctx context.Context) int {
	s.mu.Lock()
	s.loadLocked()
	type target struct {
		id    string
		token string
	}
	var targets []target
	for _, p := range s.data.Profiles {
		if p.Provider != "devin" || p.Hidden {
			continue
		}
		doc, err := s.readCredential(p)
		if err != nil {
			continue
		}
		// Missing identity needs healing, and so does the corruption a
		// wrong proto field read once stamped: synthetic key material in
		// the email slot is not an identity.
		if email := str(doc["email"]); email != "" && devinEmailPlausible(email) {
			continue
		}
		if token := quota.DevinAPIKey(doc); token != "" {
			targets = append(targets, target{p.ID, token})
		}
	}
	s.mu.Unlock()

	healed := 0
	for _, t := range targets {
		if ctx.Err() != nil {
			break
		}
		lookup, cancel := context.WithTimeout(ctx, 15*time.Second)
		name, email, err := devinSessionIdentityOf(lookup, t.token)
		cancel()
		if err != nil || (name == "" && email == "") {
			syncdiag.Log(ctx, "devin_identity_heal_failed", "profile", diagnosticRef(t.id), "error", syncdiag.ErrorCode(err))
			continue
		}
		if s.stampDevinIdentity(t.id, name, email) {
			healed++
			syncdiag.Log(ctx, "devin_identity_healed", "profile", diagnosticRef(t.id))
		}
	}
	return healed
}

// stampDevinIdentity writes the resolved display identity into the profile's
// document. Token and org fields are never touched.
func (s *Store) stampDevinIdentity(id, name, email string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	for i, p := range s.data.Profiles {
		if p.Provider != "devin" || p.ID != id {
			continue
		}
		doc, err := s.readCredential(p)
		if err != nil {
			return false
		}
		changed := false
		if email != "" && str(doc["email"]) != email {
			doc["email"] = email
			changed = true
		}
		if name != "" && str(doc["name"]) != name {
			doc["name"] = name
			changed = true
		}
		if !changed {
			return false
		}
		if err := s.writeCredential(p, doc); err != nil {
			return false
		}
		if email != "" && !devinEmailPlausible(p.Email) {
			p.Email = email
		}
		// A label is republished unless the user renamed the account: the
		// raw stable key and any corrupted read are both machine text, not
		// a person's choice.
		if p.Name == "" {
			p.Label = profileLabel("devin", credentialid.Of("devin", doc), p.ID)
		}
		p.ModifiedAt = time.Now().UnixNano()
		s.data.Profiles[i] = p
		_ = s.saveLocked()
		return true
	}
	return false
}
