package quota

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Signing out in a client leaves a store with nothing in it. Only that says
// ErrSignedOut: a store that cannot be read may still hold a login, and a
// switch must not write over it as if it were empty.
func TestOnlyAnEmptyStoreSaysSignedOut(t *testing.T) {
	fixtureHome(t)
	const (
		login     = "read as a login"
		signedOut = "say it is signed out"
		refuses   = "fail without saying so"
	)
	workBuddy := func(p string) (object, error) { return readWorkBuddyAccount("workbuddy", p) }
	trae := func(p string) (object, error) { return readTraeAccount("traecn", p) }
	cases := []struct {
		name string
		body string // the store's contents, "" for no file
		// marker is the client's logout marker beside the store.
		marker bool
		read   func(path string) (object, error)
		want   string
	}{
		{"WorkBuddy behind its logout marker", `{"accessToken":"a1"}`, true, workBuddy, signedOut},
		{"WorkBuddy with no login file", "", false, workBuddy, signedOut},
		{"WorkBuddy with a login", `{"accessToken":"a1"}`, false, workBuddy, login},
		{"WorkBuddy with an unreadable login", `{not json`, false, workBuddy, refuses},
		{"Trae with no storage file", "", false, trae, signedOut},
		{"Trae with empty storage", `{}`, false, trae, signedOut},
		{"Trae storage holding a refresh token and no access token", `{"iCubeAuthInfo://icube.cloudide":"{\"refreshToken\":\"r1\"}"}`, false, trae, refuses},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "store")
			if c.body != "" {
				if err := os.WriteFile(path, []byte(c.body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if c.marker {
				if err := os.WriteFile(workBuddyLogoutMarker(path), []byte("logged out"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := c.read(path)
			got := refuses
			switch {
			case err == nil:
				got = login
			case errors.Is(err, ErrSignedOut):
				got = signedOut
			}
			if got != c.want {
				t.Fatalf("the store %s, want it to %s (%v)", got, c.want, err)
			}
		})
	}
}

// The store a signed-out client keeps is what a switch writes to, once the
// client has been launched here. A provider with no such store offers none.
func TestClientStoreAccountNamesTheSignedOutStore(t *testing.T) {
	fixtureHome(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ClientStoreAccount("workbuddy"); ok {
		t.Fatal("WorkBuddy was never launched here, yet named a store")
	}
	if _, ok := ClientStoreAccount("claude"); ok {
		t.Fatal("a provider without a client store named one")
	}

	// Signed out: the login is gone, the client's markers are not.
	own := filepath.Join(home, ".workbuddy", "auth", "workbuddy-desktop.info")
	if err := os.MkdirAll(filepath.Dir(own), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{own + ".migrated", workBuddyLogoutMarker(own)} {
		if err := os.WriteFile(name, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	store, ok := ClientStoreAccount("workbuddy")
	if !ok || store.source != own || !store.Writable() {
		t.Fatalf("ClientStoreAccount(workbuddy) = %+v, %v; want the signed-out store, writable", store, ok)
	}
	if _, err := store.CredentialDoc(); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("the signed-out store reads as %v", err)
	}

	if _, ok := ClientStoreAccount("traecn"); ok {
		t.Fatal("Trae CN was never launched here, yet named a store")
	}
	if err := os.MkdirAll(TraeDataDir("traecn"), 0700); err != nil {
		t.Fatal(err)
	}
	store, ok = ClientStoreAccount("traecn")
	if !ok || store.source != traeStoragePath("traecn") || !store.Writable() {
		t.Fatalf("ClientStoreAccount(traecn) = %+v, %v; want its storage, writable", store, ok)
	}
	if _, err := store.CredentialDoc(); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("Trae CN without a storage file reads as %v", err)
	}
}
