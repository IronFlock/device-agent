package persistence

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"reagent/testutil/builders"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"
)

// openTestDB opens the database file without Init.
func openTestDB(t *testing.T, path string) *AppStateDatabase {
	t.Helper()

	cfg := builders.DefaultTestConfig()
	cfg.CommandLineArguments.DatabaseFileName = path
	db, err := NewSQLiteDb(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// startTestDB opens the database file as a start of the agent does.
func startTestDB(t *testing.T, path string) *AppStateDatabase {
	t.Helper()

	db := openTestDB(t, path)
	require.NoError(t, db.Init())
	return db
}

func TestNewDatabaseStaysUnsyncedUntilMarkedSynced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")

	db := startTestDB(t, path)
	assert.True(t, db.Unsynced())
	require.NoError(t, db.Close())

	db = startTestDB(t, path)
	assert.True(t, db.Unsynced(), "a restart does not end it")
	require.NoError(t, db.MarkSynced())
	assert.False(t, db.Unsynced())
	require.NoError(t, db.Close())

	assert.False(t, startTestDB(t, path).Unsynced())
}

// The database of an agent from before the mark existed: it is synced when it
// holds an app, or held one before.
func TestDatabaseWithoutTheMark(t *testing.T) {
	const appRow = "INSERT INTO AppStates(app_name, app_key, version, release_key, stage, state, timestamp) VALUES ('a', 1, '1', 1, 'PROD', 'RUNNING', '0')"
	for name, tc := range map[string]struct {
		change   string
		unsynced bool
	}{
		"no app":             {unsynced: true},
		"an app":             {change: appRow},
		"a requested app":    {change: "INSERT INTO RequestedAppStates(app_name, app_key, stage, release_key, new_release_key, request_update, current_state, manually_requested_state, requestor_account_key, timestamp) VALUES ('a', 1, 'PROD', 1, 1, 0, 'RUNNING', 'RUNNING', 1, '0')"},
		"an app in the past": {change: "INSERT INTO AppStateHistory(app_name, app_key, release_key, version, stage, state, timestamp) VALUES ('a', 1, 1, '1', 'PROD', 'RUNNING', '0')"},
		"a table is missing": {change: appRow + "; DROP TABLE AppStateHistory", unsynced: true}, // cannot be read
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			db := openTestDB(t, path)
			require.NoError(t, db.execute(scriptsDir+"/init-script.sql"))
			if tc.change != "" {
				_, err := db.db.Exec(tc.change)
				require.NoError(t, err)
			}
			require.NoError(t, db.Close())

			// The start goes on in every case, and the answer lasts.
			for range 2 {
				db = startTestDB(t, path)
				assert.Equal(t, tc.unsynced, db.Unsynced())
				require.NoError(t, db.Close())
			}

			// An app that is stored before the first list does not end it.
			db = startTestDB(t, path)
			_, err := db.db.Exec("INSERT INTO AppStates(app_name, app_key, version, release_key, stage, state, timestamp) VALUES ('pushed', 2, '1', 1, 'PROD', 'RUNNING', '0')")
			require.NoError(t, err)
			require.NoError(t, db.Close())
			db = startTestDB(t, path)
			assert.Equal(t, tc.unsynced, db.Unsynced())
			require.NoError(t, db.MarkSynced())
			require.NoError(t, db.Close())
			assert.False(t, startTestDB(t, path).Unsynced())
		})
	}
}

func TestDatabaseOfAnInterruptedFirstStartIsUnsynced(t *testing.T) {
	for name, interrupted := range map[string]func(t *testing.T, path string){
		"the file is empty": func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, nil, 0o600))
		},
		"the mark is set, no table exists": func(t *testing.T, path string) {
			db := openTestDB(t, path)
			require.NoError(t, db.loadUnsynced())
			require.NoError(t, db.Close())
		},
		// Room for the mark and the first table only: Init stops half way.
		"some tables exist": func(t *testing.T, path string) {
			db := openTestDB(t, path)
			_, err := db.db.Exec("PRAGMA max_page_count = 2")
			require.NoError(t, err)
			require.Error(t, db.Init())
			var tables int
			require.NoError(t, db.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type = 'table'").Scan(&tables))
			require.Equal(t, 1, tables)
			require.NoError(t, db.Close())
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			interrupted(t, path)
			assert.True(t, startTestDB(t, path).Unsynced())
		})
	}
}

func TestDatabaseStaysUnsyncedWhenTheMarkCannotBeWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openTestDB(t, path)
	readOnly := func(value string) {
		_, err := db.db.Exec("PRAGMA query_only = " + value)
		require.NoError(t, err)
	}

	readOnly("ON")
	require.Error(t, db.loadUnsynced())
	assert.True(t, db.Unsynced(), "the mark cannot be set")

	readOnly("OFF")
	require.NoError(t, db.Init())
	readOnly("ON")
	require.Error(t, db.MarkSynced())
	assert.True(t, db.Unsynced(), "the mark cannot be removed")

	// The next sync tries again.
	readOnly("OFF")
	require.NoError(t, db.MarkSynced())
	assert.False(t, db.Unsynced())
}

// The first write of a start fails, the later ones succeed: the tables exist,
// so the next start needs the mark.
func TestTheMarkIsSetAgainAfterAFailedWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := openTestDB(t, path)

	commits := 0
	conn, err := db.db.Conn(context.Background())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(driverConn any) error {
		driverConn.(sqlite.HookRegisterer).RegisterCommitHook(func() int32 {
			commits++
			if commits == 1 {
				return 1 // refuses the commit
			}
			return 0
		})
		return nil
	}))
	require.NoError(t, conn.Close()) // back to the pool, which holds only this one

	require.NoError(t, db.Init())
	require.Greater(t, commits, 1)
	assert.True(t, db.Unsynced())
	// With an app in it, a database without the mark counts as synced.
	_, err = db.db.Exec("INSERT INTO AppStates(app_name, app_key, version, release_key, stage, state, timestamp) VALUES ('pushed', 1, '1', 1, 'PROD', 'RUNNING', '0')")
	require.NoError(t, err)
	require.NoError(t, db.Close())

	assert.True(t, startTestDB(t, path).Unsynced())
}
