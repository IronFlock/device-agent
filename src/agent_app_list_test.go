package main

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"reagent/api"
	"reagent/apps"
	"reagent/common"
	"reagent/container"
	"reagent/logging"
	"reagent/messenger"
	"reagent/messenger/topics"
	"reagent/persistence"
	"reagent/store"
	"reagent/system"
	"reagent/testutil/builders"
	"reagent/testutil/fakes"
	"reagent/testutil/mocks"

	dockercontainer "github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// statusMessenger records the device statuses the connect reports.
type statusMessenger struct {
	*fakes.Messenger
	statuses []messenger.DeviceStatus
}

func (m *statusMessenger) UpdateRemoteDeviceStatus(status messenger.DeviceStatus) error {
	m.statuses = append(m.statuses, status)
	return nil
}

// startTestAgent is one start of the agent on the database file, up to the
// connect. Docker holds the given containers, or without any the one of the app
// "historian"; removed collects the IDs of the containers the agent removes.
func startTestAgent(t *testing.T, databaseFile string, containers ...dockercontainer.Summary) (agent *Agent, msg *statusMessenger, removed *[]string) {
	t.Helper()

	cfg := builders.DefaultTestConfig()
	cfg.CommandLineArguments.DatabaseFileName = databaseFile
	cfg.CommandLineArguments.AppsDirectory = t.TempDir()
	db, err := persistence.NewSQLiteDb(cfg)
	require.NoError(t, err)
	require.NoError(t, db.Init())
	// Background work of the connect may still read it.
	t.Cleanup(func() { time.Sleep(150 * time.Millisecond); _ = db.Close() })

	msg = &statusMessenger{Messenger: fakes.NewMessengerWithConfig(cfg)}
	msg.SetCallError(string(topics.GetDeviceMetadata), errors.New("not part of this test"))
	msg.SetCallError(string(topics.GetAppCredKey), errors.New("not part of this test"))

	appStore := store.NewAppStore(db, msg)

	// The app's container is there until it is removed by its ID.
	containerName := common.BuildContainerName(common.PROD, 7, "historian")
	if len(containers) == 0 {
		containers = []dockercontainer.Summary{{ID: "historian-id", Names: []string{"/" + containerName}}}
	}
	docker := mocks.NewContainer(t)
	docker.EXPECT().GetConfig().Return(cfg).Maybe()
	docker.EXPECT().Compose().Return(&container.Compose{}).Maybe()
	docker.EXPECT().GetImages(mock.Anything, mock.Anything).Return(nil, errors.New("not part of this test")).Maybe()
	docker.EXPECT().GetContainer(mock.Anything, containerName).Return(dockercontainer.Summary{ID: "historian-id"}, nil).Maybe()
	docker.EXPECT().GetContainer(mock.Anything, mock.Anything).Return(dockercontainer.Summary{}, errors.New("no such container")).Maybe()
	docker.EXPECT().GetContainers(mock.Anything).Return(containers, nil).Maybe()
	docker.EXPECT().Logs(mock.Anything, mock.Anything, mock.Anything).Return(nil, errors.New("not part of this test")).Maybe()
	docker.EXPECT().ListenForContainerEvents(mock.Anything).Return(nil, nil).Maybe() // no event ever comes
	removed = &[]string{}
	docker.EXPECT().RemoveContainerByID(mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, id string, _ map[string]any) { *removed = append(*removed, id) }).Return(nil).Maybe()

	tunnels := mocks.NewTunnelManager(t)
	tunnels.EXPECT().GetTunnelConfig().Return(nil, nil).Maybe()
	tunnels.EXPECT().TunnelCapable().Return(false).Maybe()

	observer := apps.NewObserver(docker, &appStore, nil)
	logManager := logging.NewLogManager(docker, msg, db, appStore)
	stateMachine := apps.NewStateMachine(docker, &logManager, &observer, nil)
	appManager := apps.NewAppManager(&stateMachine, &appStore, &observer, tunnels)
	sys := system.New(cfg, msg)
	ready := make(chan struct{})
	close(ready)
	return &Agent{
		Config: cfg, Messenger: msg, Container: docker, Database: db, System: &sys,
		External:   &api.External{Config: cfg, Messenger: msg, Container: docker, AppManager: appManager},
		LogManager: &logManager, TunnelManager: tunnels, AppManager: appManager,
		StateObserver: &observer, StateMachine: &stateMachine, daemonReady: ready,
	}, msg, removed
}

// storeHistorian stores the app "historian" as the platform's push does.
func storeHistorian(t *testing.T, appStore *store.AppStore) {
	t.Helper()

	payload := builders.BuildTransitionPayload("historian", common.FAILED, common.PROD)
	payload.AppKey, payload.CurrentState = 7, common.FAILED
	payload.DockerCompose, payload.Ports = nil, nil
	_, err := appStore.AddApp(payload)
	require.NoError(t, err)
	require.NoError(t, appStore.UpdateLocalRequestedState(payload))
}

// A connect removes the apps the platform no longer lists. An answer that is no
// usable list removes none, and the connect goes on to its end.
func TestConnectRemovesAppsOnlyByAUsableList(t *testing.T) {
	row := func(key any) map[string]any {
		return map[string]any{"app_key": key, "app_name": "historian", "stage": "PROD", "current_state": "FAILED", "target_state": "FAILED"}
	}
	withoutKey := row(nil)
	delete(withoutKey, "app_key")

	for name, tc := range map[string]struct {
		answer  any
		removed bool
	}{
		"null":                     {answer: nil},
		"an object":                {answer: row(7)},
		"an entry with a text key": {answer: []any{row("7")}},
		"an entry without a key":   {answer: []any{withoutKey}},
		"the app is listed":        {answer: []any{row(7)}},
		"an empty list":            {answer: []any{}, removed: true},
	} {
		t.Run(name, func(t *testing.T) {
			agent, msg, removed := startTestAgent(t, filepath.Join(t.TempDir(), "reagent.db"))
			msg.SetCallResponse(string(topics.GetRequestedAppStates), messenger.Result{Arguments: []any{tc.answer}}, nil)
			appStore := agent.AppManager.AppStore
			storeHistorian(t, appStore)

			require.NoError(t, agent.OnConnect(true))

			assert.Equal(t, []messenger.DeviceStatus{messenger.CONFIGURING, messenger.CONNECTED}, msg.statuses)
			stored, err := appStore.GetAllApps()
			require.NoError(t, err)
			_, requestedErr := appStore.GetRequestedState(7, common.PROD)
			if tc.removed {
				assert.Empty(t, stored)
				assert.Error(t, requestedErr)
				assert.Contains(t, *removed, "historian-id")
				return
			}
			assert.Len(t, stored, 1)
			assert.NoError(t, requestedErr)
			assert.Empty(t, *removed)
		})
	}
}

// The start removes the containers the database does not know. Until a list of
// apps was stored, the database knows too little for that, at every start.
func TestRestartBeforeTheFirstAppListKeepsTheContainers(t *testing.T) {
	list := string(topics.GetRequestedAppStates)
	for name, noList := range map[string]func(msg *statusMessenger){
		"the fetch fails": func(msg *statusMessenger) { msg.SetCallError(list, errors.New("no answer")) },
		"the answer is refused": func(msg *statusMessenger) {
			msg.SetCallResponse(list, messenger.Result{Arguments: []any{nil}}, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			databaseFile := filepath.Join(t.TempDir(), "reagent.db")

			agent, msg, removed := startTestAgent(t, databaseFile)
			noList(msg)
			require.NoError(t, agent.AppManager.CleanupOrphanedContainers())
			require.NoError(t, agent.OnConnect(true))
			assert.Empty(t, *removed)

			// One app the platform pushed does not make the list complete.
			pushed := builders.BuildTransitionPayload("pushed", common.FAILED, common.PROD)
			pushed.AppKey = 8
			_, err := agent.AppManager.AppStore.AddApp(pushed)
			require.NoError(t, err)

			// The second start keeps the container, and connects.
			agent, msg, removed = startTestAgent(t, databaseFile)
			require.NoError(t, agent.AppManager.CleanupOrphanedContainers())
			assert.Empty(t, *removed)

			// Its list does not name the container's app: now it is an orphan.
			msg.SetCallResponse(list, messenger.Result{Arguments: []any{[]any{}}}, nil)
			require.NoError(t, agent.OnConnect(true))
			assert.Equal(t, []string{"historian-id"}, *removed)

			// And the third start removes orphans before it connects.
			agent, _, removed = startTestAgent(t, databaseFile)
			require.NoError(t, agent.AppManager.CleanupOrphanedContainers())
			assert.Equal(t, []string{"historian-id"}, *removed)
		})
	}
}

// A list that could not be stored leaves the database unsynced. The next
// connect of the same agent process stores it, and the container stays.
func TestAppListThatCannotBeStoredKeepsTheContainers(t *testing.T) {
	databaseFile := filepath.Join(t.TempDir(), "reagent.db")
	agent, msg, removed := startTestAgent(t, databaseFile)
	msg.SetCallResponse(string(topics.GetRequestedAppStates), messenger.Result{Arguments: []any{[]any{
		map[string]any{"app_key": 7, "app_name": "historian", "stage": "PROD", "current_state": "FAILED", "target_state": "FAILED"},
	}}}, nil)

	allow := refuseApps(t, databaseFile)
	require.NoError(t, agent.OnConnect(true))
	assert.Empty(t, *removed)
	assert.True(t, agent.Database.Unsynced())

	allow()
	require.NoError(t, agent.OnConnect(true))
	assert.Empty(t, *removed)
	assert.False(t, agent.Database.Unsynced())
	stored, err := agent.AppManager.AppStore.GetAllApps()
	require.NoError(t, err)
	assert.Len(t, stored, 1)
}

// The container of a listed app stays: after the list, at the next start, and
// after a Docker outage, which clean up without a new list. A DEV app is not
// stored by the list, so the database does not know it.
func TestContainersOfListedAppsStay(t *testing.T) {
	single := func(stage common.Stage) dockercontainer.Summary {
		return dockercontainer.Summary{ID: "historian-id", Names: []string{"/" + common.BuildContainerName(stage, 7, "historian")}}
	}
	// Compose drops the dot from the name of the app.
	const project = "dev_7_historiandata_compose"

	for name, tc := range map[string]struct {
		stage     common.Stage
		app       string
		container dockercontainer.Summary
	}{
		"PROD": {common.PROD, "historian", single(common.PROD)},
		"DEV":  {common.DEV, "historian", single(common.DEV)},
		"DEV compose": {common.DEV, "historian.data", dockercontainer.Summary{
			ID: "historian-id", Names: []string{"/" + project + "-web-1"},
			Labels: map[string]string{"com.docker.compose.project": project},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			databaseFile := filepath.Join(t.TempDir(), "reagent.db")
			answer := func(msg *statusMessenger, state string) {
				list := []any{}
				if state != "" {
					list = append(list, map[string]any{"app_key": 7, "app_name": tc.app, "stage": string(tc.stage), "current_state": state, "target_state": state})
				}
				msg.SetCallResponse(string(topics.GetRequestedAppStates), messenger.Result{Arguments: []any{list}}, nil)
			}

			// The first start creates the database, the second finds it.
			for range 2 {
				agent, msg, removed := startTestAgent(t, databaseFile, tc.container)
				require.NoError(t, agent.AppManager.CleanupOrphanedContainers()) // at the start
				answer(msg, "FAILED")
				require.NoError(t, agent.OnConnect(true))
				require.False(t, agent.Database.Unsynced())
				require.NoError(t, agent.AppManager.CleanupOrphanedContainers()) // after a Docker outage
				assert.Empty(t, *removed)
			}

			// No longer listed: the connect removes it.
			agent, msg, removed := startTestAgent(t, databaseFile, tc.container)
			require.NoError(t, agent.AppManager.CleanupOrphanedContainers())
			assert.Empty(t, *removed)
			answer(msg, "")
			require.NoError(t, agent.OnConnect(true))
			assert.Contains(t, *removed, "historian-id")

			if tc.stage != common.DEV {
				return
			}
			// A stop and a removal take the container away, a build does not.
			for state, want := range map[string][]string{
				"PRESENT": {"historian-id"}, "REMOVED": {"historian-id"}, "UNINSTALLED": {"historian-id"},
				"BUILT": {}, "PUBLISHED": {},
			} {
				agent, msg, removed = startTestAgent(t, databaseFile, tc.container)
				answer(msg, state)
				require.NoError(t, agent.OnConnect(true))
				assert.Equal(t, want, *removed, state)
			}
		})
	}
}

// refuseApps lets the database refuse to store an app, and only that.
func refuseApps(t *testing.T, databaseFile string) (allow func()) {
	t.Helper()

	other, err := sql.Open("sqlite", databaseFile+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = other.Close() })
	_, err = other.Exec("CREATE TRIGGER refuse BEFORE INSERT ON AppStates BEGIN SELECT RAISE(ABORT, 'disk full'); END")
	require.NoError(t, err)
	return func() {
		_, err := other.Exec("DROP TRIGGER refuse")
		require.NoError(t, err)
	}
}

// On a synced database, too, the container of a listed app stays when the app
// cannot be stored. One the list does not name is removed as before.
func TestSyncedDatabaseKeepsTheContainerOfAListedAppItCannotStore(t *testing.T) {
	databaseFile := filepath.Join(t.TempDir(), "reagent.db")
	agent, msg, removed := startTestAgent(t, databaseFile,
		dockercontainer.Summary{ID: "historian-id", Names: []string{"/" + common.BuildContainerName(common.PROD, 7, "historian")}},
		dockercontainer.Summary{ID: "unlisted-id", Names: []string{"/" + common.BuildContainerName(common.PROD, 8, "unlisted")}},
	)
	require.NoError(t, agent.Database.MarkSynced())
	refuseApps(t, databaseFile)
	msg.SetCallResponse(string(topics.GetRequestedAppStates), messenger.Result{Arguments: []any{[]any{
		map[string]any{"app_key": 7, "app_name": "historian", "stage": "PROD", "current_state": "FAILED", "target_state": "FAILED"},
	}}}, nil)

	require.NoError(t, agent.OnConnect(true))
	stored, err := agent.AppManager.AppStore.GetAllApps()
	require.NoError(t, err)
	require.Empty(t, stored)
	assert.Equal(t, []string{"unlisted-id"}, *removed)
}

// prodContainer is the single container of a PROD app; its ID is the app's name.
func prodContainer(key uint64, app string) dockercontainer.Summary {
	return dockercontainer.Summary{ID: app, Names: []string{"/" + common.BuildContainerName(common.PROD, key, app)}}
}

// One app that cannot be stored does not hold up the others, nor the cleanup of
// an app that is no longer listed. The database does not count as synced.
func TestAppThatCannotBeStoredLeavesTheDatabaseUnsynced(t *testing.T) {
	databaseFile := filepath.Join(t.TempDir(), "reagent.db")
	app := func(key int, name, state string) map[string]any {
		return map[string]any{"app_key": key, "app_name": name, "stage": "PROD", "current_state": state, "target_state": "FAILED"}
	}

	// At every start again: the list never gets stored as a whole.
	for range 2 {
		agent, msg, removed := startTestAgent(t, databaseFile,
			prodContainer(5, "refused"), prodContainer(6, "second"), prodContainer(8, "third"), prodContainer(99, "gone"))
		msg.SetCallResponse(string(topics.GetRequestedAppStates), messenger.Result{Arguments: []any{[]any{
			app(5, "refused", "UNKNOWN"), app(6, "second", "FAILED"), app(8, "third", "FAILED"),
		}}}, nil)
		require.NoError(t, agent.AppManager.CleanupOrphanedContainers())
		assert.Empty(t, *removed, "no list yet")

		require.NoError(t, agent.OnConnect(true))
		stored, err := agent.AppManager.AppStore.GetAllApps()
		require.NoError(t, err)
		assert.Len(t, stored, 2)
		assert.True(t, agent.Database.Unsynced())
		assert.Equal(t, []string{"gone"}, *removed)
	}
}

// A new database that cannot store any app of the list: the list alone keeps
// the containers of its apps, single ones and compose projects of both stages.
func TestListThatCannotBeStoredAtAllKeepsTheContainersOfItsApps(t *testing.T) {
	databaseFile := filepath.Join(t.TempDir(), "reagent.db")
	compose := func(project string) dockercontainer.Summary {
		return dockercontainer.Summary{
			ID: project, Names: []string{"/" + project + "-web-1"},
			Labels: map[string]string{"com.docker.compose.project": project},
		}
	}
	containers := []dockercontainer.Summary{
		prodContainer(1, "running"), prodContainer(2, "failed"), prodContainer(3, "built"),
		compose("prod_4_stack_compose"), compose("dev_5_stack_compose"),
		{ID: "dev", Names: []string{"/dev_6_app"}},
		prodContainer(99, "gone"),
	}
	list := []any{}
	for _, app := range []struct {
		key                 int
		name, stage, target string
	}{
		{1, "running", "PROD", "RUNNING"}, {2, "failed", "PROD", "FAILED"}, {3, "built", "PROD", "BUILT"},
		{4, "stack", "PROD", "RUNNING"}, {5, "stack", "DEV", "RUNNING"}, {6, "app", "DEV", "RUNNING"},
	} {
		list = append(list, map[string]any{"app_key": app.key, "app_name": app.name, "stage": app.stage, "current_state": "RUNNING", "target_state": app.target})
	}

	agent, msg, removed := startTestAgent(t, databaseFile, containers...)
	refuseApps(t, databaseFile)
	msg.SetCallResponse(string(topics.GetRequestedAppStates), messenger.Result{Arguments: []any{list}}, nil)
	for range 2 {
		require.NoError(t, agent.OnConnect(true))
		stored, err := agent.AppManager.AppStore.GetAllApps()
		require.NoError(t, err)
		require.Empty(t, stored)
		assert.True(t, agent.Database.Unsynced())
		assert.Equal(t, []string{"gone"}, *removed)
		*removed = nil
	}

	// The next start has no list yet: it removes nothing.
	agent, _, removed = startTestAgent(t, databaseFile, containers...)
	require.NoError(t, agent.AppManager.CleanupOrphanedContainers())
	assert.Empty(t, *removed)
}

// The database of an older agent without any app may never have been synced.
// The first list ends that, even an empty one, and for the next starts too.
func TestEmptyListSyncsTheDatabaseOfAnOlderAgent(t *testing.T) {
	databaseFile := filepath.Join(t.TempDir(), "reagent.db")
	agent, _, _ := startTestAgent(t, databaseFile)
	require.NoError(t, agent.Database.Close())
	older, err := sql.Open("sqlite", databaseFile)
	require.NoError(t, err)
	_, err = older.Exec("PRAGMA user_version = 0")
	require.NoError(t, err)
	require.NoError(t, older.Close())

	agent, msg, removed := startTestAgent(t, databaseFile)
	require.NoError(t, agent.AppManager.CleanupOrphanedContainers())
	assert.Empty(t, *removed)
	msg.SetCallResponse(string(topics.GetRequestedAppStates), messenger.Result{Arguments: []any{[]any{}}}, nil)
	require.NoError(t, agent.OnConnect(true))
	assert.Equal(t, []string{"historian-id"}, *removed)
	assert.False(t, agent.Database.Unsynced())

	agent, _, _ = startTestAgent(t, databaseFile)
	assert.False(t, agent.Database.Unsynced())
}
