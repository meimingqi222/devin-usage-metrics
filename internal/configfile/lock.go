// Package configfile serializes edits to shared configuration files.
// A lock covers a complete read/modify/write transaction, not just persistence.
// Writers outside this application still need their own synchronization.
package configfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

type pathLock struct {
	mu   sync.Mutex
	refs int
}

var locks sync.Map // canonical absolute path -> *pathLock

// WithLock runs a read/modify/write transaction without overlapping another
// edit to the same file, including one from another copy of this application.
// Keep reads inside f as well as writes. The persistent sidecar avoids lock
// identity changing when config.toml itself is atomically replaced.
func WithLock(path string, f func() error) (err error) {
	if absolute, absErr := filepath.Abs(path); absErr == nil {
		path = absolute
	}
	if evaluated, evalErr := filepath.EvalSymlinks(path); evalErr == nil {
		path = evaluated
	}
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	entry, _ := locks.LoadOrStore(path, &pathLock{})
	lock := entry.(*pathLock)
	lock.mu.Lock()
	lock.refs++
	defer func() {
		lock.refs--
		if lock.refs == 0 {
			locks.CompareAndDelete(path, lock)
		}
		lock.mu.Unlock()
	}()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create config lock directory: %w", err)
	}
	file, err := os.OpenFile(path+".aum-lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open config lock: %w", err)
	}
	if err := lockFile(file); err != nil {
		_ = file.Close()
		return fmt.Errorf("acquire config lock: %w", err)
	}
	defer func() {
		err = errors.Join(err, unlockFile(file), file.Close())
	}()
	return f()
}
