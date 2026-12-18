package internal

import (
	"path/filepath"
	"testing"
)

// setupTestApp creates an App backed by a fresh database file in a temp
// directory, with a test config. A file (rather than :memory:) matters: every
// pooled connection to :memory: gets its own empty database, so a test that
// happens to use a second connection would see no tables.
// This is shared across multiple test files.
func setupTestApp(t *testing.T) *App {
	t.Helper()
	config := Config{
		APIKey:     "456",
		Membership: []string{"TestStreamer"},
		KeyTTLDays: 30,
		Database: DatabaseConfig{
			JournalMode:   "WAL",
			Synchronous:   "OFF",
			TempStore:     "MEMORY",
			BusyTimeoutMS: 5000,
		},
	}

	db, err := InitDB(filepath.Join(t.TempDir(), "test.db"), config.Database)
	if err != nil {
		t.Fatalf("Failed to init DB: %v", err)
	}
	// Registered after t.TempDir, so it runs first: the file must be closed
	// before the directory can be removed (required on Windows).
	t.Cleanup(func() { db.Close() })

	return NewApp(db, config, "test", "0")
}
