package apps

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"reagent/common"
	"reagent/messenger"
	"reagent/messenger/topics"
	"reagent/store"
	"reagent/testutil/fakes"
	"reagent/testutil/mocks"
	"reagent/tunnel"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// Port syncs that overlap, with the real tunnel manager and a script in the
// place of frpc.

// exposeMessenger answers expose_port; with entered set it says when it was
// asked and answers when gate is closed.
type exposeMessenger struct {
	*fakes.Messenger
	entered chan struct{}
	gate    chan struct{}
}

func (m *exposeMessenger) Call(ctx context.Context, topic topics.Topic, args []interface{}, kwargs common.Dict, options common.Dict, progress func(messenger.Result)) (messenger.Result, error) {
	if topic != topics.ExposePort {
		return m.Messenger.Call(ctx, topic, args, kwargs, options, progress)
	}
	if m.entered != nil {
		select {
		case m.entered <- struct{}{}:
		default:
		}
		<-m.gate
	}
	return messenger.Result{Arguments: []interface{}{map[string]interface{}{"remote_port": uint64(30009)}}}, nil
}

func useRealTunnels(t *testing.T, am *AppManager, frpc string, slow bool) *exposeMessenger {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake frpc is a shell script")
	}
	cfg := am.StateMachine.Container.GetConfig()
	cfg.CommandLineArguments.AgentDir = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(cfg.CommandLineArguments.AgentDir, "frpc"), []byte(frpc), 0o755))

	msg := &exposeMessenger{Messenger: fakes.NewMessenger()}
	if slow {
		msg.entered, msg.gate = make(chan struct{}, 1), make(chan struct{})
	}
	manager, err := tunnel.NewFrpTunnelManager(msg, cfg)
	require.NoError(t, err)
	am.tunnelManager = manager
	return msg
}

func tunnelNames(t *testing.T, am *AppManager) []string {
	t.Helper()
	configs, err := am.tunnelManager.GetTunnelConfig()
	require.NoError(t, err)
	names := make([]string, 0, len(configs))
	for _, cfg := range configs {
		names = append(names, cfg.Name)
	}
	return names
}

// Several apps change the kind of a port at the same moment, as after an update
// or a reconnect. All syncs return, each app has its new tunnel only, and a later
// sync of another app works.
func TestSyncPortStateOfSeveralAppsAtOnce(t *testing.T) {
	am, _, _, appStore, _, cfg := amHarness(t)
	useRealTunnels(t, am, "#!/bin/sh\nexit 0\n", false)
	dk := cfg.ReswarmConfig.DeviceKey
	const count = 8

	tcp := common.PortForwardRule{Port: 8080, Protocol: "tcp", Active: true}
	http := common.PortForwardRule{Port: 8080, Protocol: "http", Active: true}

	apps := make([]*common.App, count)
	want := make([]string, count)
	for i := range apps {
		key, name := uint64(100+i), fmt.Sprintf("app%d", i)
		apps[i] = amSeed(t, appStore, key, name, common.RUNNING, common.PROD)
		apps[i].RequestedState = common.RUNNING
		_, err := am.hostPorts.RecoverOrReserve(hostPortKey{Stage: common.PROD, AppKey: key, Protocol: "tcp", Port: 8080}, 49100+uint64(i))
		require.NoError(t, err)
		want[i] = fmt.Sprintf("%d-%s-8080-http", dk, name)
	}

	syncAll := func(rule common.PortForwardRule) {
		t.Helper()
		var wg sync.WaitGroup
		for _, app := range apps {
			payload := portRulesPayload(t, app.AppKey, app.AppName, common.PROD, rule)
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("a sync panicked: %v", r)
					}
				}()
				assert.NoError(t, am.syncPortState(payload, app))
			}()
		}
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(time.Minute):
			t.Fatal("a sync never returned")
		}
	}

	for range 5 {
		syncAll(tcp)
		syncAll(http)
		assert.ElementsMatch(t, want, tunnelNames(t, am))
	}
}

// The new list arrives while the sync of the old one still waits for a remote
// port. Neither the tunnel being added nor the one the old list has after it is
// left standing.
func TestSyncPortStateNewListWhileAdding(t *testing.T) {
	for name, newRules := range map[string][]common.PortForwardRule{
		"other protocol": {{Port: 8080, Protocol: "http", Active: true}, {Port: 9000, Protocol: "http", Active: true}},
		"switched off":   {{Port: 8080, Protocol: "tcp"}, {Port: 9000, Protocol: "tcp"}},
		"no longer declared": {
			{Port: 8080, Protocol: "tcp", Active: true},
		},
	} {
		t.Run(name, func(t *testing.T) {
			am, _, _, appStore, _, cfg := amHarness(t)
			msg := useRealTunnels(t, am, "#!/bin/sh\nexit 0\n", true)
			retries := amCapturePortSyncRetries(t)

			app := amSeed(t, appStore, 90, "sw", common.RUNNING, common.PROD)
			app.RequestedState = common.RUNNING
			reserveTCPHostPort(t, am, common.PROD, 90, 8080)
			reserveTCPHostPort(t, am, common.PROD, 90, 9000)

			oldList := portRulesPayload(t, 90, "sw", common.PROD,
				common.PortForwardRule{Port: 8080, Protocol: "tcp", Active: true},
				common.PortForwardRule{Port: 9000, Protocol: "tcp", Active: true})
			require.NoError(t, appStore.UpdateLocalRequestedState(oldList))
			oldSync := make(chan error, 1)
			go func() { oldSync <- am.syncPortState(oldList, app) }()
			<-msg.entered

			// Stored first, then synced, as CreateOrUpdateApp and RequestAppState do.
			newList := portRulesPayload(t, 90, "sw", common.PROD, newRules...)
			require.NoError(t, appStore.UpdateLocalRequestedState(newList))
			newSync := make(chan error, 1)
			go func() { newSync <- am.syncPortState(newList, app) }()
			select {
			case err := <-newSync:
				newSync <- err
			case <-time.After(200 * time.Millisecond): // it waits for a remote port itself
			}

			close(msg.gate)
			require.NoError(t, <-oldSync)
			require.NoError(t, <-newSync)

			want := []string{}
			for _, rule := range newRules {
				if rule.Active {
					want = append(want, fmt.Sprintf("%d-sw-%d-%s", cfg.ReswarmConfig.DeviceKey, rule.Port, rule.Protocol))
				}
			}
			// The old sync ends last or finds its list outdated: it has the
			// stored list gone through once more.
			scheduled := retries.all()
			require.NotEmpty(t, scheduled)
			scheduled[len(scheduled)-1].fire()
			assert.ElementsMatch(t, want, tunnelNames(t, am))
		})
	}
}

// The new list arrives and is synced between two tunnels of the old one. The
// tunnel the old sync still opens is not in the new list: that sync reports
// nothing and has the stored list gone through at once.
func TestSyncPortStateNewListBetweenAdds(t *testing.T) {
	am, _, mockTunnel, appStore, _, cfg := amHarness(t)
	retries := amCapturePortSyncRetries(t)
	tunnels := newStandingTunnels(mockTunnel)
	mockTunnel.EXPECT().GetState().Return([]tunnel.TunnelState{}, nil).Maybe()

	app := amSeed(t, appStore, 91, "sw", common.RUNNING, common.PROD)
	app.RequestedState = common.RUNNING
	reserveTCPHostPort(t, am, common.PROD, 91, 8080)
	reserveTCPHostPort(t, am, common.PROD, 91, 9000)

	web := common.PortForwardRule{Port: 8080, Protocol: "http", Active: true}
	oldList := portRulesPayload(t, 91, "sw", common.PROD, web, common.PortForwardRule{Port: 9000, Protocol: "tcp", Active: true})
	newList := portRulesPayload(t, 91, "sw", common.PROD, web, common.PortForwardRule{Port: 9000, Protocol: "tcp"})
	require.NoError(t, appStore.UpdateLocalRequestedState(oldList))

	webID := fmt.Sprintf("%d-sw-8080-http", cfg.ReswarmConfig.DeviceKey)
	tunnels.onAdd = func(id string) {
		if id == webID {
			require.NoError(t, appStore.UpdateLocalRequestedState(newList))
			require.NoError(t, am.syncPortState(newList, app))
		}
	}
	require.NoError(t, am.syncPortState(oldList, app))

	scheduled := retries.all()
	require.Len(t, scheduled, 1)
	assert.Zero(t, scheduled[0].after)
	scheduled[0].fire()
	assert.Equal(t, []string{webID}, tunnels.ids())
	assert.Len(t, retries.all(), 1, "the stored list is not outdated")
}

// The same for a pass that only closes tunnels: the new list has one of them
// switched on again, and the old pass closes it after the new one looked.
func TestSyncPortStateNewListBetweenRemovals(t *testing.T) {
	am, _, mockTunnel, appStore, _, cfg := amHarness(t)
	retries := amCapturePortSyncRetries(t)
	dk := cfg.ReswarmConfig.DeviceKey
	raw := readBackConfig(t, dk, "sw", 9000, "tcp", common.PROD)
	web := readBackConfig(t, dk, "sw", 8080, "http", common.PROD)
	tunnels := newStandingTunnels(mockTunnel, raw, web)
	mockTunnel.EXPECT().GetState().Return([]tunnel.TunnelState{}, nil).Maybe()

	app := amSeed(t, appStore, 92, "sw", common.RUNNING, common.PROD)
	app.RequestedState = common.RUNNING
	reserveTCPHostPort(t, am, common.PROD, 92, 8080)
	reserveTCPHostPort(t, am, common.PROD, 92, 9000)

	oldList := portRulesPayload(t, 92, "sw", common.PROD,
		common.PortForwardRule{Port: 9000, Protocol: "tcp"}, common.PortForwardRule{Port: 8080, Protocol: "http"})
	newList := portRulesPayload(t, 92, "sw", common.PROD,
		common.PortForwardRule{Port: 9000, Protocol: "tcp"}, common.PortForwardRule{Port: 8080, Protocol: "http", Active: true})
	require.NoError(t, appStore.UpdateLocalRequestedState(oldList))

	tunnels.onRemove = func(id string) {
		if id == raw.Name {
			require.NoError(t, appStore.UpdateLocalRequestedState(newList))
			require.NoError(t, am.syncPortState(newList, app))
		}
	}
	require.NoError(t, am.syncPortState(oldList, app))
	assert.NotContains(t, tunnels.ids(), web.Name, "the old pass closed it")

	scheduled := retries.all()
	require.NotEmpty(t, scheduled)
	last := scheduled[len(scheduled)-1]
	assert.Zero(t, last.after)
	last.fire()
	assert.Equal(t, []string{web.Name}, tunnels.ids())
}

// A pass that closed a raw port and then finds its list outdated is the only one
// that knows of the port: its file goes with it.
func TestSyncPortStateOutdatedPassRemovesPortFile(t *testing.T) {
	am, _, mockTunnel, appStore, _, cfg := amHarness(t)
	retries := amCapturePortSyncRetries(t)
	tunnels := newStandingTunnels(mockTunnel, readBackConfig(t, cfg.ReswarmConfig.DeviceKey, "sw", 1883, "tcp", common.PROD))
	mockTunnel.EXPECT().GetState().Return([]tunnel.TunnelState{}, nil).Maybe()

	app := amSeed(t, appStore, 93, "sw", common.RUNNING, common.PROD)
	app.RequestedState = common.RUNNING
	reserveTCPHostPort(t, am, common.PROD, 93, 8080)
	writePortFiles(t, cfg, common.PROD, "sw", "REMOTE_PORT_FOR_1883", "REMOTE_PORT_FOR_1883_CLOUD")

	off := common.PortForwardRule{Port: 8080, Protocol: "http"}
	require.NoError(t, appStore.UpdateLocalRequestedState(portRulesPayload(t, 93, "sw", common.PROD, off, common.PortForwardRule{Port: 9000, Protocol: "http"})))
	require.NoError(t, am.syncPortState(portRulesPayload(t, 93, "sw", common.PROD, off), app))

	assert.Empty(t, tunnels.ids())
	require.Len(t, retries.all(), 1)
	assert.False(t, portFileExists(cfg, common.PROD, "sw", "REMOTE_PORT_FOR_1883"))
	assert.False(t, portFileExists(cfg, common.PROD, "sw", "REMOTE_PORT_FOR_1883_CLOUD"))
}

// The app is uninstalled between two tunnels of a sync: its stored state and its
// tunnels are gone, and the one the sync still opens goes as well. Another app's
// tunnel stays, and a new install that came meanwhile gets what it wants.
func TestSyncPortStateAppRemovedBetweenAdds(t *testing.T) {
	for _, reinstalled := range []bool{false, true} {
		t.Run(fmt.Sprintf("reinstalled %v", reinstalled), func(t *testing.T) {
			am, _, mockTunnel, appStore, _, cfg := amHarness(t)
			retries := amCapturePortSyncRetries(t)
			dk := cfg.ReswarmConfig.DeviceKey
			other := readBackConfig(t, dk, "other", 9000, "tcp", common.PROD)
			tunnels := newStandingTunnels(mockTunnel, other)
			mockTunnel.EXPECT().GetState().Return([]tunnel.TunnelState{}, nil).Maybe()

			app := amSeed(t, appStore, 94, "sw", common.RUNNING, common.PROD)
			app.RequestedState = common.RUNNING
			reserveTCPHostPort(t, am, common.PROD, 94, 8080)
			reserveTCPHostPort(t, am, common.PROD, 94, 9000)
			web := common.PortForwardRule{Port: 8080, Protocol: "http", Active: true}
			list := portRulesPayload(t, 94, "sw", common.PROD, web, common.PortForwardRule{Port: 9000, Protocol: "tcp", Active: true})
			require.NoError(t, appStore.UpdateLocalRequestedState(list))

			webID := fmt.Sprintf("%d-sw-8080-http", dk)
			tunnels.onAdd = func(id string) {
				if id == webID {
					tunnels.onAdd = nil
					require.NoError(t, appStore.DeleteRequestedState(94, common.PROD))
					am.RemoveAppTunnels("sw", common.PROD)
				}
			}
			require.NoError(t, am.syncPortState(list, app))
			assert.Equal(t, []string{other.Name}, tunnels.ids())

			want := []string{other.Name}
			if reinstalled {
				require.NoError(t, appStore.UpdateLocalRequestedState(portRulesPayload(t, 94, "sw", common.PROD, web)))
				want = append(want, webID)
			}
			scheduled := retries.all()
			require.Len(t, scheduled, 1)
			scheduled[0].fire()
			assert.Equal(t, want, tunnels.ids())
		})
	}
}

// Stored rules that cannot be read say nothing about the tunnels: they stand,
// and are looked at again.
func TestSyncPortStateStoredRulesNotReadable(t *testing.T) {
	am, _, mockTunnel, appStore, _, cfg := amHarness(t)
	retries := amCapturePortSyncRetries(t)
	tunnels := newStandingTunnels(mockTunnel)
	mockTunnel.EXPECT().GetState().Return([]tunnel.TunnelState{}, nil).Maybe()

	app := amSeed(t, appStore, 95, "sw", common.RUNNING, common.PROD)
	app.RequestedState = common.RUNNING
	reserveTCPHostPort(t, am, common.PROD, 95, 9000)
	list := portRulesPayload(t, 95, "sw", common.PROD, common.PortForwardRule{Port: 9000, Protocol: "tcp", Active: true})

	db := mocks.NewDatabase(t)
	db.EXPECT().GetRequestedState(uint64(95), common.PROD).Return(common.TransitionPayload{}, errors.New("disk I/O error"))
	real := am.AppStore
	broken := store.NewAppStore(db, fakes.NewMessenger())
	am.AppStore = &broken
	t.Cleanup(func() { am.AppStore = real })

	require.NoError(t, am.syncPortState(list, app))
	assert.Equal(t, []string{fmt.Sprintf("%d-sw-9000-tcp", cfg.ReswarmConfig.DeviceKey)}, tunnels.ids())
	assert.Empty(t, tunnels.removed)
	scheduled := retries.all()
	require.Len(t, scheduled, 1)
	assert.Equal(t, rebuildBackoffBase, scheduled[0].after)

	// Still not readable when looked at again: once more, later.
	db.EXPECT().GetAppState(uint64(95), common.PROD).Return(app, nil).Maybe()
	scheduled[0].fire()
	assert.Len(t, tunnels.ids(), 1)
	scheduled = retries.all()
	require.Len(t, scheduled, 2)
	assert.Equal(t, rebuildBackoffMax, scheduled[1].after)
}

// useRealTunnelsWithAdminAPI is useRealTunnels for a script that runs as the
// client: the test answers the admin API in its place. Without an answer the
// agent takes the client for broken and starts it again and again.
func useRealTunnelsWithAdminAPI(t *testing.T, am *AppManager, frpc string) *tunnel.FrpTunnelManager {
	t.Helper()
	for range 10 {
		useRealTunnels(t, am, frpc, false)
		data, err := os.ReadFile(filepath.Join(am.StateMachine.Container.GetConfig().CommandLineArguments.AgentDir, "frpc.yaml"))
		require.NoError(t, err)
		var written tunnel.FrpcYamlConfig
		require.NoError(t, yaml.Unmarshal(data, &written))

		listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", written.WebServer.Port))
		if err != nil {
			continue // taken since the manager picked it: the next one picks another
		}
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("{}")) // no proxy to report
		}))
		_ = server.Listener.Close()
		server.Listener = listener
		server.Start()
		t.Cleanup(server.Close)
		return am.tunnelManager.(*tunnel.FrpTunnelManager)
	}
	t.Fatal("no free port for the admin API")
	return nil
}

// loggingFrpc is a client that logs in, stays, and writes down how it was called.
const loggingFrpc = `#!/bin/sh
if [ "$1" = reload ]; then echo reload >> "$(dirname "$0")/calls"; exit 0; fi
echo start >> "$(dirname "$0")/calls"
echo "login to server success"
exec sleep 30
`

// An app is uninstalled while the tunnel server is away. Its tunnels go from the
// config, so they do not come back with the server; the other app's stay. A
// running client is told, and none is started where there is none.
func TestRemoveAppTunnelsWithoutTunnelServer(t *testing.T) {
	for name, client := range map[string]bool{"client running": true, "no client": false} {
		t.Run(name, func(t *testing.T) {
			am, _, _, appStore, _, cfg := amHarness(t)
			manager := useRealTunnelsWithAdminAPI(t, am, loggingFrpc)
			calls := filepath.Join(cfg.CommandLineArguments.AgentDir, "calls")

			for i, app := range []string{"gone", "stays"} {
				payload := portRulesPayload(t, uint64(96+i), app, common.PROD, common.PortForwardRule{Port: 9000, Protocol: "tcp", Active: true})
				seeded := amSeed(t, appStore, payload.AppKey, app, common.RUNNING, common.PROD)
				seeded.RequestedState = common.RUNNING
				_, err := am.hostPorts.RecoverOrReserve(hostPortKey{Stage: common.PROD, AppKey: payload.AppKey, Protocol: "tcp", Port: 9000}, 49200+uint64(i))
				require.NoError(t, err)
				require.NoError(t, am.syncPortState(payload, seeded))
			}
			if client {
				require.NoError(t, manager.Start())
				t.Cleanup(func() { _ = manager.Stop() })
			}
			manager.MarkUnavailable("the tunnel server is away")
			require.False(t, manager.TunnelCapable())
			before, _ := os.ReadFile(calls)

			am.RemoveAppTunnels("gone", common.PROD)

			assert.Equal(t, []string{fmt.Sprintf("%d-stays-9000-tcp", cfg.ReswarmConfig.DeviceKey)}, tunnelNames(t, am))
			want := string(before)
			if client {
				want += "reload\n"
			}
			called := func() string {
				data, _ := os.ReadFile(calls)
				return string(data)
			}
			assert.Equal(t, want, called())
			assert.Never(t, func() bool { return called() != want }, 200*time.Millisecond, 10*time.Millisecond, "no client is started in the background")
		})
	}
}
