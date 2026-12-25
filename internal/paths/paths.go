// Package paths resolves mailbox's on-disk locations.
package paths

import (
	"os"
	"path/filepath"
)

// CacheDir returns MAILBOX_CACHE_DIR if set, else <user cache dir>/mailbox.
// It does not create the directory.
func CacheDir() (string, error) {
	if dir := os.Getenv("MAILBOX_CACHE_DIR"); dir != "" {
		return dir, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "mailbox"), nil
}

// StateDir returns MAILBOX_STATE_DIR if set, else $XDG_STATE_HOME/mailbox,
// else ~/.local/state/mailbox. It does not create the directory.
func StateDir() (string, error) {
	if dir := os.Getenv("MAILBOX_STATE_DIR"); dir != "" {
		return dir, nil
	}
	if base := os.Getenv("XDG_STATE_HOME"); base != "" {
		return filepath.Join(base, "mailbox"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "mailbox"), nil
}
