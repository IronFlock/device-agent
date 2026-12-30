package main

import (
	"path/filepath"
	"testing"

	"reagent/common"
	"reagent/config"
	"reagent/persistence"
	"reagent/store"
	"reagent/testutil/builders"
	"reagent/testutil/fakes"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The disk guard removes the volumes and images of apps the database does not
// list. A database that was never synced with the backend lists none, so it
// must not be read as "nothing is installed".
func TestDiskGuardKnowsNoAppsWhileTheDatabaseIsUnsynced(t *testing.T) {
	cfg := builders.DefaultTestConfig()
	cfg.CommandLineArguments.DatabaseFileName = filepath.Join(t.TempDir(), "reagent_test.db")
	db, err := persistence.NewSQLiteDb(cfg)
	require.NoError(t, err)
	require.NoError(t, db.Init())
	t.Cleanup(func() { _ = db.Close() })
	appStore := store.NewAppStore(db, fakes.NewMessenger())
	reswarmConfig := &config.ReswarmConfig{DockerRegistryURL: "localhost:15001/"}

	// A new, empty database.
	_, err = diskGuardInstalledAppNames(&appStore)
	require.ErrorIs(t, err, store.ErrDatabaseUnsynced)
	_, err = diskGuardWantedAppImages(&appStore, reswarmConfig)
	require.ErrorIs(t, err, store.ErrDatabaseUnsynced)

	// An app stored before the first list from the backend: still not the
	// whole set, the device may hold more.
	payload := builders.BuildTransitionPayload("Historian", common.RUNNING, common.PROD)
	payload.AppKey = 7
	payload.CurrentState = common.RUNNING
	require.NoError(t, appStore.UpdateLocalRequestedState(payload))
	_, err = diskGuardInstalledAppNames(&appStore)
	require.ErrorIs(t, err, store.ErrDatabaseUnsynced)
	_, err = diskGuardWantedAppImages(&appStore, reswarmConfig)
	require.ErrorIs(t, err, store.ErrDatabaseUnsynced)

	// With the backend's list stored, the database says what is installed.
	require.NoError(t, appStore.MarkDatabaseSynced())
	names, err := diskGuardInstalledAppNames(&appStore)
	require.NoError(t, err)
	assert.Equal(t, []string{"Historian"}, names)
	_, err = diskGuardWantedAppImages(&appStore, reswarmConfig)
	require.NoError(t, err)

	// A synced database without apps is a device without apps.
	require.NoError(t, appStore.DeleteRequestedState(7, common.PROD))
	names, err = diskGuardInstalledAppNames(&appStore)
	require.NoError(t, err)
	assert.Empty(t, names)
}
