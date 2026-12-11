package panel

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"abr/internal/storage"
)

// Dir is the panel's private directory inside abr's state directory.
func Dir(stateDir string) string { return filepath.Join(stateDir, "panel") }

// ensureDir creates a private directory for the panel's state.
func ensureDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	return os.Chmod(path, 0700)
}

// readJSON decodes a private state file; a missing file returns os.ErrNotExist.
func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("corrupt %s: %w", filepath.Base(path), err)
	}
	return nil
}

// writeJSON replaces a private state file atomically, readable only by root.
func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := ensureDir(filepath.Dir(path)); err != nil {
		return err
	}
	return storage.AtomicWriteMode(path, append(data, '\n'), 0600)
}

// token returns n random bytes as unpadded base64url text.
func token(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported systems.
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
