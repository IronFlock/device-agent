package main

import (
	"context"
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
			cfg := builders.DefaultTestConfig()
			cfg.CommandLineArguments.DatabaseFileName = filepath.Join(t.TempDir(), "reagent.db")
			cfg.CommandLineArguments.AppsDirectory = t.TempDir()
			db, err := persistence.NewSQLiteDb(cfg)
			require.NoError(t, err)
			require.NoError(t, db.Init())
			// Background work of the connect may still read it.
			t.Cleanup(func() { time.Sleep(150 * time.Millisecond); _ = db.Close() })

			msg := &statusMessenger{Messenger: fakes.NewMessengerWithConfig(cfg)}
			msg.SetCallError(string(topics.GetDeviceMetadata), errors.New("not part of this test"))
			msg.SetCallError(string(topics.GetAppCredKey), errors.New("not part of this test"))
			msg.SetCallResponse(string(topics.GetRequestedAppStates), messenger.Result{Arguments: []any{tc.answer}}, nil)

			appStore := store.NewAppStore(db, msg)
			payload := builders.BuildTransitionPayload("historian", common.FAILED, common.PROD)
			payload.AppKey, payload.CurrentState = 7, common.FAILED
			payload.DockerCompose, payload.Ports = nil, nil
			_, err = appStore.AddApp(payload)
			require.NoError(t, err)
			require.NoError(t, appStore.UpdateLocalRequestedState(payload))

			// The app's container is there until it is removed by its ID.
			containerName := common.BuildContainerName(common.PROD, 7, "historian")
			docker := mocks.NewContainer(t)
			docker.EXPECT().GetConfig().Return(cfg).Maybe()
			docker.EXPECT().Compose().Return(&container.Compose{}).Maybe()
			docker.EXPECT().GetImages(mock.Anything, mock.Anything).Return(nil, errors.New("not part of this test")).Maybe()
			docker.EXPECT().GetContainer(mock.Anything, containerName).Return(dockercontainer.Summary{ID: "historian-id"}, nil).Maybe()
			docker.EXPECT().GetContainer(mock.Anything, mock.Anything).Return(dockercontainer.Summary{}, errors.New("no such container")).Maybe()
			docker.EXPECT().GetContainers(mock.Anything).Return([]dockercontainer.Summary{{ID: "historian-id", Names: []string{"/" + containerName}}}, nil).Maybe()
			docker.EXPECT().Logs(mock.Anything, mock.Anything, mock.Anything).Return(nil, errors.New("not part of this test")).Maybe()
			docker.EXPECT().ListenForContainerEvents(mock.Anything).Return(nil, nil).Maybe() // no event ever comes
			var removed []string
			docker.EXPECT().RemoveContainerByID(mock.Anything, mock.Anything, mock.Anything).
				Run(func(_ context.Context, id string, _ map[string]any) { removed = append(removed, id) }).Return(nil).Maybe()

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
			agent := &Agent{
				Config: cfg, Messenger: msg, Container: docker, Database: db, System: &sys,
				External:   &api.External{Config: cfg, Messenger: msg, Container: docker, AppManager: appManager},
				LogManager: &logManager, TunnelManager: tunnels, AppManager: appManager,
				StateObserver: &observer, StateMachine: &stateMachine, daemonReady: ready,
			}

			require.NoError(t, agent.OnConnect(true))

			assert.Equal(t, []messenger.DeviceStatus{messenger.CONFIGURING, messenger.CONNECTED}, msg.statuses)
			stored, err := appStore.GetAllApps()
			require.NoError(t, err)
			_, requestedErr := appStore.GetRequestedState(7, common.PROD)
			if tc.removed {
				assert.Empty(t, stored)
				assert.Error(t, requestedErr)
				assert.Contains(t, removed, "historian-id")
				return
			}
			assert.Len(t, stored, 1)
			assert.NoError(t, requestedErr)
			assert.Empty(t, removed)
		})
	}
}
