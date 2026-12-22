package devinide

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A fresh empty Devin database must not win over a Windsurf database that
// carries a login and installation ID: the IDE reads the latter.
func TestStateDBPrefersDatabaseWithInstallationID(t *testing.T) {
	devinRoot := t.TempDir()
	windsurfRoot := t.TempDir()
	// Devin first (the default candidate), holding only an empty database.
	devinDB, _ := stateDBFixtureAt(t, devinRoot)
	_ = devinDB
	windsurfDB, _ := stateDBFixtureAt(t, windsurfRoot)
	writeItem(t, windsurfDB, extensionStateKey, `{"codeium.installationId":"stable-1","apiServerUrl":"https://server.codeium.com"}`)
	writeItem(t, windsurfDB, authStatusKey, `{"status":"SignedIn"}`)

	old := userDataDirs
	userDataDirs = func() ([]string, error) { return []string{devinRoot, windsurfRoot}, nil }
	defer func() { userDataDirs = old }()

	got, err := StateDB()
	if err != nil {
		t.Fatal(err)
	}
	if got != windsurfDB {
		t.Fatalf("StateDB = %s, want the Windsurf database with the login", got)
	}
}

// A database with only a login outranks an empty one, but an installation
// ID outranks a login.
func TestStateDBScoresLoginBelowInstallationID(t *testing.T) {
	emptyRoot := t.TempDir()
	loginRoot := t.TempDir()
	instRoot := t.TempDir()
	stateDBFixtureAt(t, emptyRoot)
	loginDB, _ := stateDBFixtureAt(t, loginRoot)
	writeItem(t, loginDB, authStatusKey, `{"status":"SignedIn"}`)
	instDB, _ := stateDBFixtureAt(t, instRoot)
	writeItem(t, instDB, extensionStateKey, `{"codeium.installationId":"stable-1"}`)

	old := userDataDirs
	userDataDirs = func() ([]string, error) { return []string{emptyRoot, loginRoot, instRoot}, nil }
	defer func() { userDataDirs = old }()

	got, err := StateDB()
	if err != nil {
		t.Fatal(err)
	}
	if got != instDB {
		t.Fatalf("StateDB = %s, want %s", got, instDB)
	}
}

func stateDBFixtureAt(t *testing.T, root string) (string, string) {
	t.Helper()
	dir := filepath.Join(root, "User", "globalStorage")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "state.vscdb")
	ctx := context.Background()
	db, err := openStateDB(ctx, dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Execute(ctx, "CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	return dbPath, root
}

func writeItem(t *testing.T, dbPath, key, value string) {
	t.Helper()
	ctx := context.Background()
	db, err := openStateDB(ctx, dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := upsertItem(ctx, db, key, value); err != nil {
		t.Fatal(err)
	}
}
