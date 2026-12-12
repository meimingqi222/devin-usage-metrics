package quota

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// WorkBuddy 5.13 copies the login out of the shared CodeBuddy directory into
// its own configuration root and leaves a .migrated marker beside the copy.
// From then on the client loads only the copy, so a switch written to the
// shared file changes nothing it will ever read.
func TestWorkBuddyAuthPathFollowsTheMigratedLoginFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	shared := filepath.Join(workBuddySharedAuthDir(), "workbuddy-desktop.info")
	own := filepath.Join(home, ".workbuddy", "auth", "workbuddy-desktop.info")

	touch := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"accessToken":"a1"}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	want := func(provider, path string) {
		t.Helper()
		if got := workBuddyAuthPath(provider); got != path {
			t.Fatalf("workBuddyAuthPath(%q) = %q, want %q", provider, got, path)
		}
	}

	// Never launched: the shared location is where the login will appear.
	want("workbuddy", shared)
	// A client that has not migrated yet still reads the shared file.
	touch(shared)
	want("workbuddy", shared)
	// Once the copy exists the client reads nothing else.
	touch(own)
	want("workbuddy", own)
	// Signed out, the copy is gone but the marker keeps the client on the new
	// location; a switch must land there, not in the abandoned shared file.
	if err := os.Remove(own); err != nil {
		t.Fatal(err)
	}
	touch(own + ".migrated")
	want("workbuddy", own)
	// The client also stays on that file while only its logout marker is
	// left, which is the state a user is in after signing out there.
	if err := os.Remove(own + ".migrated"); err != nil {
		t.Fatal(err)
	}
	touch(own + ".logged-out")
	want("workbuddy", own)

	// The AI build keeps a root of its own and its own file name.
	aiOwn := filepath.Join(home, ".workbuddy-ai", "auth", "workbuddy-desktop-ai.info")
	want("workbuddyai", filepath.Join(workBuddySharedAuthDir(), "workbuddy-desktop-ai.info"))
	touch(aiOwn + ".migrated")
	want("workbuddyai", aiOwn)
}

// Reading and writing go through the same resolved file: discovery names the
// copy as the live login, and a switch to it leaves the shared file alone.
func TestWorkBuddyDiscoveryUsesTheMigratedLoginFile(t *testing.T) {
	fixtureHome(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(home, ".workbuddy", "auth", "workbuddy-desktop.info")
	if err := os.MkdirAll(filepath.Dir(own), 0700); err != nil {
		t.Fatal(err)
	}
	// The abandoned shared file still names another account; nothing may
	// report it as the login in use.
	shared := filepath.Join(workBuddySharedAuthDir(), "workbuddy-desktop.info")
	for path, body := range map[string]string{
		own:    `{"accessToken":"a1","refreshToken":"r1","uid":"u-own","nickname":"own-nick"}`,
		shared: `{"accessToken":"a0","refreshToken":"r0","uid":"u-shared","nickname":"shared-nick"}`,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var live Account
	for _, a := range Discover(false) {
		if a.Provider == "workbuddy" {
			live = a
		}
	}
	if live.Provider == "" || live.source != own || live.Label != "own-nick" {
		t.Fatalf("live WorkBuddy account = %+v, want the migrated copy", live)
	}
	doc := object{"access_token": "a2", "refresh_token": "r2", "uid": "u-next", "nickname": "next", "expires_at": time.Now().Add(time.Hour).UnixMilli()}
	if err := live.WriteCredential(doc); err != nil {
		t.Fatal(err)
	}
	if got := str(mustReadJSON(t, own)["accessToken"]); got != "a2" {
		t.Fatalf("the switch did not land in the migrated copy: accessToken = %q", got)
	}
	if got := str(mustReadJSON(t, shared)["accessToken"]); got != "a0" {
		t.Fatalf("the shared file was rewritten: accessToken = %q", got)
	}
}

func mustReadJSON(t *testing.T, path string) object {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out object
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
