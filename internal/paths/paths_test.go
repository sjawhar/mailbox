package paths

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCacheDir(t *testing.T) {
	t.Run("env override wins", func(t *testing.T) {
		t.Setenv("MAILBOX_CACHE_DIR", "/tmp/mbx-test")
		got, err := CacheDir()
		if err != nil || got != "/tmp/mbx-test" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("default under user cache dir", func(t *testing.T) {
		t.Setenv("MAILBOX_CACHE_DIR", "")
		os.Unsetenv("MAILBOX_CACHE_DIR")
		base, _ := os.UserCacheDir()
		got, err := CacheDir()
		if err != nil || got != filepath.Join(base, "mailbox") {
			t.Fatalf("got %q, %v", got, err)
		}
	})
}

func TestStateDir(t *testing.T) {
	t.Run("env override wins", func(t *testing.T) {
		t.Setenv("MAILBOX_STATE_DIR", "/tmp/mbx-state")
		t.Setenv("XDG_STATE_HOME", "/tmp/xdg-state")
		got, err := StateDir()
		if err != nil || got != "/tmp/mbx-state" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("XDG_STATE_HOME second", func(t *testing.T) {
		t.Setenv("MAILBOX_STATE_DIR", "")
		t.Setenv("XDG_STATE_HOME", "/tmp/xdg-state")
		got, err := StateDir()
		if err != nil || got != filepath.Join("/tmp/xdg-state", "mailbox") {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("default under home", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("MAILBOX_STATE_DIR", "")
		t.Setenv("XDG_STATE_HOME", "")
		t.Setenv("HOME", home)
		got, err := StateDir()
		if err != nil || got != filepath.Join(home, ".local", "state", "mailbox") {
			t.Fatalf("got %q, %v", got, err)
		}
	})
}
