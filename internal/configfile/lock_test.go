package configfile

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

const lockHelperEnv = "AUM_CONFIG_LOCK_TEST_HELPER"

func TestConfigLockHelperProcess(t *testing.T) {
	if os.Getenv(lockHelperEnv) != "1" {
		return
	}
	path := filepath.Join(os.Getenv("AUM_CONFIG_LOCK_TEST_DIR"), "config.toml")
	if err := WithLock(path, func() error {
		if err := os.WriteFile(path+".ready", []byte("locked"), 0600); err != nil {
			return err
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			if _, err := os.Stat(path + ".release"); err == nil {
				return nil
			}
			if time.Now().After(deadline) {
				return errors.New("release fixture did not arrive")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWithLockSerializesProcesses(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	cmd := exec.Command(os.Args[0], "-test.run=^TestConfigLockHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), lockHelperEnv+"=1", "AUM_CONFIG_LOCK_TEST_DIR="+dir)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path + ".ready"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child did not acquire the lock: %s", output.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	done := make(chan error, 1)
	go func() { done <- WithLock(path, func() error { return nil }) }()
	select {
	case err := <-done:
		t.Fatalf("lock was acquired while held by another process: %v", err)
	case <-time.After(75 * time.Millisecond):
	}
	if err := os.WriteFile(path+".release", []byte("release"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("lock helper failed: %v: %s", err, output.String())
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
