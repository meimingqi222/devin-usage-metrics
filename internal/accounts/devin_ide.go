package accounts

// Devin desktop IDE switching. The CLI write and the IDE injection are
// independent stores of the same logical account: the CLI reads
// credentials.toml, the IDE reads its safeStorage-encrypted state.vscdb.
// Both are written on every switch. auth1 accounts refresh first so the IDE
// gets a fresh session token; accounts that only carry a saved session token
// are injected directly, as cockpit-tools does.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/devinide"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
	"github.com/meimingqi222/devin-usage-metrics/internal/syncdiag"
)

// devinAPIServer is the API server a Devin (auth1) login must use. Plain
// Windsurf API keys keep the server.codeium.com default in the injector;
// only a session-token login gets this one, as cockpit-tools does.
const devinAPIServer = "https://server.self-serve.windsurf.com"

var (
	// Test hooks: never touch a real IDE or the real service.
	devinStateDB = devinide.StateDB
	devinFind    = devinide.Find
	devinClose   = devinide.Close
	devinInject  = devinide.Inject
	devinLaunch  = func(ctx context.Context, p devinide.IDEProcess, dir string) error {
		return devinide.Launch(ctx, p, dir)
	}
	devinRefresh = RefreshDevinIDE
)

// devinIDEAvailable reports whether an IDE install exists to switch. The
// state database is the witness: no database means the IDE never ran here.
func devinIDEAvailable(dbPath string) bool {
	if dbPath == "" {
		return false
	}
	_, err := os.Stat(dbPath)
	return err == nil
}

// switchDevinApp switches one logical account in both places Devin keeps a
// login: the CLI's credentials.toml/config.json and the desktop IDE's
// state.vscdb. Neither store is required to hold a login first. With auth1,
// the refresh mints the machine-bound ide_token the IDE authenticates with
// and the session token the CLI uses; without auth1, a saved session token
// is injected directly, as cockpit-tools does for authorization-code
// accounts.
func (s *Store) switchDevinApp(ctx context.Context, id string, live quota.Account) error {
	targetDoc, docErr := s.ProfileCredential("devin", id)
	if docErr != nil {
		return docErr
	}
	// The Devin CLI half writes the same files whether or not they exist,
	// so fall back to the CLI's known location instead of relying on
	// discovery having found a live CLI login.
	if live.Provider != "devin" || live.CredentialKind() != "devin-cli" {
		live = quota.DevinCLIStoreAccount()
	}
	auth1 := str(targetDoc["auth1_token"])
	dbPath, _ := devinStateDB()
	wantIDE := devinIDEAvailable(dbPath)

	var refresh DevinIDERefresh
	var haveRefresh bool
	var refreshErr error
	if auth1 != "" {
		// A refresh is also the CLI's token renewal: run it before touching
		// anything, and fall back to the saved session token when the chain
		// is unavailable, as cockpit-tools does.
		r, err := devinRefresh(ctx, auth1)
		if err != nil {
			refreshErr = err
			syncdiag.Log(ctx, "devin_switch_refresh_failed", "reason", "using_saved_session_token")
		} else {
			refresh, haveRefresh = r, true
			// Fill in anything the saved copy lacks before the CLI write.
			s.updateDevinCopy(id, refresh)
			if doc, err := s.ProfileCredential("devin", id); err == nil {
				targetDoc = doc
			}
		}
	}

	session := quota.DevinAPIKey(targetDoc)
	if haveRefresh && refresh.SessionToken != "" {
		session = refresh.SessionToken
	}
	if session == "" {
		if refreshErr != nil {
			return fmt.Errorf("refresh the Devin session token: %w", refreshErr)
		}
		return errors.New("this account has no saved session token; sign in again")
	}

	if err := s.Switch("devin", id, live); err != nil {
		return err
	}
	if !wantIDE {
		syncdiag.Log(ctx, "devin_ide_switch_skip", "reason", "not_installed")
		return nil
	}

	procs := devinFind(ctx)
	apiServer := firstNonEmpty(str(targetDoc["api_server_url"]), str(targetDoc["windsurf_api_server_url"]))
	if apiServer == "" && strings.HasPrefix(session, "devin-session-token$") {
		// An auth1 login with no saved server is a Devin account, and
		// cockpit-tools writes the self-serve domain for those.
		apiServer = devinAPIServer
	}
	signIn := devinide.SignIn{
		Token:     session,
		IDEToken:  refresh.IDEToken,
		Name:      firstNonEmpty(str(targetDoc["name"]), refresh.Name),
		Email:     firstNonEmpty(str(targetDoc["email"]), refresh.Email),
		APIServer: apiServer,
		AccountID: firstNonEmpty(refresh.AccountID, str(targetDoc["account_id"])),
		OrgID:     firstNonEmpty(refresh.OrgID, str(targetDoc["org_id"])),
		ProtoB64:  firstNonEmpty(refresh.UserStatusB64, str(targetDoc["devin_user_status_proto_b64"])),
	}
	if signIn.Name == "" {
		signIn.Name = str(targetDoc["account_id"])
	}
	if err := devinClose(ctx, procs); err != nil {
		return fmt.Errorf("the CLI was switched; the IDE sign-in was not: %w", err)
	}
	injectCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err := devinInject(injectCtx, dbPath, signIn)
	cancel()
	if err != nil {
		return fmt.Errorf("the CLI was switched; writing the IDE sign-in failed: %w", err)
	}
	syncdiag.Log(ctx, "devin_ide_switch_injected")
	// Restart only what was running: launching an IDE the user did not have
	// open would be surprising, and they can always reopen it themselves.
	if procs.Running {
		_ = devinLaunch(ctx, procs, devinide.UserDataRoot(dbPath))
	}

	// Persist the refreshed identity back into the saved copy so the next
	// switch starts from what the issuer just confirmed. Best effort: the
	// switch itself already succeeded.
	if haveRefresh {
		s.updateDevinCopy(id, refresh)
	}
	return nil
}

// updateDevinCopy folds the refreshed auth1 and session tokens back into the
// saved credential before the CLI write, so both stores receive the token the
// issuer just confirmed. Identity fields are only filled when absent.
func (s *Store) updateDevinCopy(id string, refresh DevinIDERefresh) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	for i, p := range s.data.Profiles {
		if p.Provider != "devin" || p.ID != id {
			continue
		}
		doc, err := s.readCredential(p)
		if err != nil {
			return
		}
		changed := false
		if refresh.Auth1Token != "" && str(doc["auth1_token"]) != refresh.Auth1Token {
			doc["auth1_token"] = refresh.Auth1Token
			changed = true
		}
		if refresh.SessionToken != "" && str(doc["windsurf_api_key"]) != refresh.SessionToken {
			doc["windsurf_api_key"] = refresh.SessionToken
			changed = true
		}
		if refresh.AccountID != "" && str(doc["account_id"]) == "" {
			doc["account_id"] = refresh.AccountID
			changed = true
		}
		if refresh.UserStatusB64 != "" && str(doc["devin_user_status_proto_b64"]) == "" {
			doc["devin_user_status_proto_b64"] = refresh.UserStatusB64
			changed = true
		}
		if !changed {
			return
		}
		if err := s.writeCredential(p, doc); err != nil {
			return
		}
		p.ModifiedAt = time.Now().UnixNano()
		s.data.Profiles[i] = p
		_ = s.saveLocked()
		return
	}
}
