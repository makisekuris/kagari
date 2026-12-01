package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kagari/internal/personal/sqlite"
)

func TestUnavailableBoxLiteDoesNotChangeFutureTraceMode(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("KAGARI_MODEL_API_KEY", "test-key")
	t.Setenv("KAGARI_TELEGRAM_TOKEN", "123:test")
	configText := `model:
  name: fixture
  base_url: http://127.0.0.1:1/v1
  context_window: 131072
telegram:
  allowed_user_ids: [123]
storage:
  path: store.db
sandbox:
  enabled: true
  binary: /absent/boxlite
  image: local/test@sha256:` + strings.Repeat("a", 64) + "\n"
	if err := os.WriteFile("config.yaml", []byte(configText), 0600); err != nil {
		t.Fatal(err)
	}
	args := os.Args
	t.Cleanup(func() { os.Args = args })
	os.Args = []string{"kagari", "run"}
	if err := run(); err == nil || !strings.Contains(err.Error(), "BoxLite executable unavailable") {
		t.Fatalf("startup error = %v", err)
	}
	store, err := sqlite.OpenExisting(t.Context(), "store.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if restricted, err := store.MetadataTrace(t.Context()); err != nil || restricted {
		t.Fatalf("persisted trace restriction = %t after startup failed, err = %v", restricted, err)
	}
}

func TestFactRootSeparationUsesFilesystemIdentity(t *testing.T) {
	parent := t.TempDir()
	data := filepath.Join(parent, "Service")
	notes := filepath.Join(parent, "Notes")
	alias := filepath.Join(parent, "alias")
	for _, p := range []string{data, notes} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(data, alias); err != nil {
		t.Fatal(err)
	}
	if err := separateFactRoot(notes, filepath.Join(data, "new", "db")); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{data, alias, parent} {
		if err := separateFactRoot(r, filepath.Join(data, "new", "db")); err == nil {
			t.Fatalf("overlap accepted: %s", r)
		}
	}
	lower := filepath.Join(parent, "service")
	if _, err := os.Stat(lower); err == nil {
		if err := separateFactRoot(lower, filepath.Join(data, "new", "db")); err == nil {
			t.Fatal("alternate spelling bypassed isolation")
		}
	}
}
