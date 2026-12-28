package apps

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"reagent/common"
	"reagent/config"
	"reagent/testutil/mocks"
	"reagent/tunnel"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// A tunnel is identified by port and protocol. An update to a release that
// declares a port with another protocol, or not at all, leaves a tunnel that no
// rule in the list names; a sync pass removes it.

// standingTunnels backs the tunnel manager mock with a list of tunnels, as
// frpc.yaml holds them, so a test can look at what stands after a pass.
type standingTunnels struct {
	configs []tunnel.TunnelConfig
	added   []string
	removed []string
	// removeErr is what every removal returns.
	removeErr error
	// onAdd, when set, is called after a tunnel was added.
	onAdd func(id string)
	// onRemove, when set, is called after a tunnel was removed.
	onRemove func(id string)
}

func (s *standingTunnels) ids() []string {
	ids := make([]string, 0, len(s.configs))
	for _, cfg := range s.configs {
		ids = append(ids, cfg.Name)
	}
	return ids
}

func newStandingTunnels(m *mocks.TunnelManager, configs ...tunnel.TunnelConfig) *standingTunnels {
	s := &standingTunnels{configs: configs}
	idOf := func(cfg tunnel.TunnelConfig) string {
		return tunnel.CreateTunnelID(cfg.Subdomain, string(cfg.Protocol))
	}

	m.EXPECT().TunnelCapable().Return(true).Maybe()
	m.EXPECT().GetTunnelConfig().RunAndReturn(func() ([]tunnel.TunnelConfig, error) {
		return append([]tunnel.TunnelConfig(nil), s.configs...), nil
	}).Maybe()
	m.EXPECT().Get(mock.Anything).RunAndReturn(func(id string) *tunnel.Tunnel {
		for _, cfg := range s.configs {
			if idOf(cfg) == id {
				return &tunnel.Tunnel{Config: cfg}
			}
		}
		return nil
	}).Maybe()
	m.EXPECT().Status(mock.Anything).RunAndReturn(func(id string) (tunnel.TunnelStatus, error) {
		return tunnel.TunnelStatus{Name: id, Status: "running"}, nil
	}).Maybe()
	m.EXPECT().AddTunnel(mock.Anything).RunAndReturn(func(cfg tunnel.TunnelConfig) (tunnel.TunnelConfig, error) {
		cfg.Name = idOf(cfg)
		s.added = append(s.added, cfg.Name)
		s.configs = append(s.configs, cfg)
		if s.onAdd != nil {
			s.onAdd(cfg.Name)
		}
		return cfg, nil
	}).Maybe()
	m.EXPECT().RemoveTunnel(mock.Anything).RunAndReturn(func(cfg tunnel.TunnelConfig) error {
		id := idOf(cfg)
		s.removed = append(s.removed, id)
		kept := make([]tunnel.TunnelConfig, 0, len(s.configs))
		for _, c := range s.configs {
			if idOf(c) != id {
				kept = append(kept, c)
			}
		}
		s.configs = kept
		if s.onRemove != nil {
			s.onRemove(id)
		}
		return s.removeErr
	}).Maybe()
	m.EXPECT().SaveRemotePorts(mock.Anything).Return(nil).Maybe()
	return s
}

func portRulesPayload(t *testing.T, key uint64, name string, stage common.Stage, rules ...common.PortForwardRule) common.TransitionPayload {
	t.Helper()
	payload := amPayload(key, name, common.RUNNING, stage)
	ports, err := tunnel.PortForwardRuleToInterface(rules)
	require.NoError(t, err)
	payload.Ports = ports
	return payload
}

// reserveTCPHostPort is the launch path publishing a declared port on the host
// port readBackConfig's tunnels dial.
func reserveTCPHostPort(t *testing.T, am *AppManager, stage common.Stage, key uint64, port uint64) {
	t.Helper()
	_, err := am.hostPorts.RecoverOrReserve(hostPortKey{Stage: stage, AppKey: key, Protocol: "tcp", Port: port}, 41000+port)
	require.NoError(t, err)
}

func writePortFiles(t *testing.T, cfg *config.Config, stage common.Stage, app string, names ...string) {
	t.Helper()
	dir := appEnvFilesHostDir(cfg, stage, app)
	require.NoError(t, ensureEnvDir(dir))
	for _, name := range names {
		require.NoError(t, writeEnvValue(dir, name, "30009"))
	}
}

func portFileExists(cfg *config.Config, stage common.Stage, app, name string) bool {
	_, err := os.Stat(filepath.Join(appEnvFilesHostDir(cfg, stage, app), name+".txt"))
	return err == nil
}

// 8080 was declared tcp and 9000 http; the new release has them the other way
// round. The tunnels of the old protocols go, on the first pass.
func TestSyncPortStateRemovesTunnelOfOldProtocol(t *testing.T) {
	am, _, mockTunnel, appStore, _, cfg := amHarness(t)
	dk := cfg.ReswarmConfig.DeviceKey

	oldTCP := readBackConfig(t, dk, "switchapp", 8080, "tcp", common.PROD)
	oldTCP.RemotePort = 30009
	tunnels := newStandingTunnels(mockTunnel, oldTCP, readBackConfig(t, dk, "switchapp", 9000, "http", common.PROD))
	mockTunnel.EXPECT().GetState().Return([]tunnel.TunnelState{}, nil).Once()

	app := amSeed(t, appStore, 80, "switchapp", common.RUNNING, common.PROD)
	app.RequestedState = common.RUNNING
	reserveTCPHostPort(t, am, common.PROD, 80, 8080)
	reserveTCPHostPort(t, am, common.PROD, 80, 9000)

	// What an earlier failure of the old tunnel left behind goes with it.
	am.noteTunnelAdd(oldTCP.Name, false, true)

	writePortFiles(t, cfg, common.PROD, "switchapp",
		"REMOTE_PORT_FOR_8080", "REMOTE_PORT_FOR_8080_CLOUD", "WEB_PORT", "WEB_PORT_CLOUD", "REMOTE_PORT_FOR_7000")

	// The http rule still carries the remote port of its tcp time.
	payload := portRulesPayload(t, 80, "switchapp", common.PROD,
		common.PortForwardRule{RuleName: "web", Port: 8080, Protocol: "http", Active: true, RemotePort: 30009, RemotePortEnvironment: "WEB_PORT"},
		common.PortForwardRule{RuleName: "raw", Port: 9000, Protocol: "tcp", Active: false},
	)
	require.NoError(t, am.syncPortState(payload, app))

	newHTTP := readBackConfig(t, dk, "switchapp", 8080, "http", common.PROD)
	assert.Equal(t, []string{newHTTP.Name}, tunnels.ids())
	require.Len(t, tunnels.configs, 1)
	assert.Zero(t, tunnels.configs[0].RemotePort, "an http tunnel has no remote port")

	_, paced := spsPacing(am, oldTCP.Name)
	assert.False(t, paced)

	for _, name := range []string{"REMOTE_PORT_FOR_8080", "REMOTE_PORT_FOR_8080_CLOUD", "WEB_PORT", "WEB_PORT_CLOUD"} {
		assert.False(t, portFileExists(cfg, common.PROD, "switchapp", name), "%s announces a tunnel that is gone", name)
	}
	assert.True(t, portFileExists(cfg, common.PROD, "switchapp", "REMOTE_PORT_FOR_7000"), "not a port of a removed tunnel")
}

// A port the list no longer names loses its tunnel; the tunnel of a port it
// still names stays as it is.
func TestSyncPortStateRemovesTunnelOfDroppedPort(t *testing.T) {
	for _, stage := range []common.Stage{common.PROD, common.DEV} {
		t.Run(string(stage), func(t *testing.T) {
			am, _, mockTunnel, appStore, _, cfg := amHarness(t)
			dk := cfg.ReswarmConfig.DeviceKey

			kept := readBackConfig(t, dk, "dropapp", 8080, "http", stage)
			dropped := readBackConfig(t, dk, "dropapp", 1883, "tcp", stage)
			dropped.RemotePort = 30009
			tunnels := newStandingTunnels(mockTunnel, kept, dropped)
			mockTunnel.EXPECT().GetState().Return([]tunnel.TunnelState{}, nil).Once()

			app := amSeed(t, appStore, 81, "dropapp", common.RUNNING, stage)
			app.RequestedState = common.RUNNING
			reserveTCPHostPort(t, am, stage, 81, 8080)
			writePortFiles(t, cfg, stage, "dropapp", "REMOTE_PORT_FOR_1883", "REMOTE_PORT_FOR_1883_CLOUD")

			payload := portRulesPayload(t, 81, "dropapp", stage,
				common.PortForwardRule{RuleName: "web", Port: 8080, Protocol: "http", Active: true})
			require.NoError(t, am.syncPortState(payload, app))

			assert.Equal(t, []string{kept.Name}, tunnels.ids())
			assert.Equal(t, []string{dropped.Name}, tunnels.removed, "the kept tunnel is not rebuilt")
			assert.Empty(t, tunnels.added)
			assert.False(t, portFileExists(cfg, stage, "dropapp", "REMOTE_PORT_FOR_1883"))
			assert.False(t, portFileExists(cfg, stage, "dropapp", "REMOTE_PORT_FOR_1883_CLOUD"))
		})
	}
}

// Only the app and stage of the list are looked at, whether the app runs or not.
func TestSyncPortStateLeavesOtherTunnels(t *testing.T) {
	am, _, mockTunnel, appStore, _, cfg := amHarness(t)
	dk := cfg.ReswarmConfig.DeviceKey

	mine := readBackConfig(t, dk, "MyApp", 8080, "tcp", common.PROD)
	others := []tunnel.TunnelConfig{
		readBackConfig(t, dk, "myapp", 8080, "tcp", common.DEV),
		readBackConfig(t, dk, "myapp-two", 8080, "tcp", common.PROD),
		readBackConfig(t, dk, "my", 8080, "tcp", common.PROD),
		// A proxy whose name is not the label of an app's port: read back
		// without an app name and stage.
		{Name: "console-tcp", Subdomain: "console", Protocol: tunnel.TCP, LocalPort: 22, DeclaredPort: 22},
	}
	tunnels := newStandingTunnels(mockTunnel, append([]tunnel.TunnelConfig{mine}, others...)...)
	mockTunnel.EXPECT().GetState().Return([]tunnel.TunnelState{}, nil).Once()

	app := amSeed(t, appStore, 82, "MyApp", common.PRESENT, common.PROD)
	app.RequestedState = common.PRESENT
	reserveTCPHostPort(t, am, common.PROD, 82, 8080)

	payload := portRulesPayload(t, 82, "MyApp", common.PROD,
		common.PortForwardRule{RuleName: "web", Port: 8080, Protocol: "http", Active: true})
	require.NoError(t, am.syncPortState(payload, app))

	assert.Equal(t, []string{mine.Name}, tunnels.removed)
	assert.Equal(t, others, tunnels.configs)
}

// A pass runs on every transition request: with nothing to remove it must not
// rewrite the frpc config or reload frpc, both of which RemoveTunnel does.
func TestSyncPortStateNothingToRemove(t *testing.T) {
	am, _, mockTunnel, appStore, _, cfg := amHarness(t)
	dk := cfg.ReswarmConfig.DeviceKey

	raw := readBackConfig(t, dk, "steady", 1883, "tcp", common.PROD)
	raw.RemotePort = 30009
	tunnels := newStandingTunnels(mockTunnel, readBackConfig(t, dk, "steady", 8080, "http", common.PROD), raw)
	mockTunnel.EXPECT().GetState().Return([]tunnel.TunnelState{}, nil).Times(3)

	app := amSeed(t, appStore, 83, "steady", common.RUNNING, common.PROD)
	app.RequestedState = common.RUNNING
	reserveTCPHostPort(t, am, common.PROD, 83, 8080)
	reserveTCPHostPort(t, am, common.PROD, 83, 1883)
	reserveTCPHostPort(t, am, common.PROD, 83, 9000)

	payload := portRulesPayload(t, 83, "steady", common.PROD,
		common.PortForwardRule{RuleName: "web", Port: 8080, Protocol: "http", Active: true},
		common.PortForwardRule{RuleName: "mqtt", Port: 1883, Protocol: "tcp", Active: true, RemotePort: 30009},
		common.PortForwardRule{RuleName: "off", Port: 9000, Protocol: "tcp", Active: false})
	for i := 0; i < 3; i++ {
		require.NoError(t, am.syncPortState(payload, app))
	}

	assert.Empty(t, tunnels.removed)
	assert.Empty(t, tunnels.added)
	assert.True(t, portFileExists(cfg, common.PROD, "steady", "REMOTE_PORT_FOR_1883"))
}

// An empty list names no port: the app keeps no tunnel. No list at all is no
// information, and every tunnel stays. The stored requested state, which the
// agent's own re-syncs read, keeps the two apart.
func TestSyncPortStateEmptyListAndNoList(t *testing.T) {
	am, _, mockTunnel, appStore, _, cfg := amHarness(t)
	dk := cfg.ReswarmConfig.DeviceKey

	web := readBackConfig(t, dk, "portless", 8080, "http", common.PROD)
	raw := readBackConfig(t, dk, "portless", 1883, "tcp", common.PROD)
	other := readBackConfig(t, dk, "other", 8080, "http", common.PROD)
	tunnels := newStandingTunnels(mockTunnel, web, raw, other)

	app := amSeed(t, appStore, 84, "portless", common.RUNNING, common.PROD)
	app.RequestedState = common.RUNNING
	writePortFiles(t, cfg, common.PROD, "portless", "REMOTE_PORT_FOR_1883")

	payload := amPayload(84, "portless", common.RUNNING, common.PROD)
	payload.Ports = nil
	require.NoError(t, appStore.UpdateLocalRequestedState(payload))
	stored, err := appStore.GetRequestedState(84, common.PROD)
	require.NoError(t, err)
	require.Nil(t, stored.Ports)

	require.NoError(t, am.syncPortState(payload, app))
	am.SyncAllPortStates()
	assert.Empty(t, tunnels.removed, "no list says nothing about the tunnels")
	assert.True(t, portFileExists(cfg, common.PROD, "portless", "REMOTE_PORT_FOR_1883"))

	payload.Ports = []interface{}{}
	require.NoError(t, appStore.UpdateLocalRequestedState(payload))
	stored, err = appStore.GetRequestedState(84, common.PROD)
	require.NoError(t, err)
	require.NotNil(t, stored.Ports)
	require.Empty(t, stored.Ports)

	// The state is reported once, for the removal; a pass that finds nothing
	// has nothing to report for an app without ports.
	mockTunnel.EXPECT().GetState().Return([]tunnel.TunnelState{}, nil).Once()
	am.SyncAllPortStates()
	am.SyncAllPortStates()
	assert.Equal(t, []string{web.Name, raw.Name}, tunnels.removed)
	assert.Equal(t, []string{other.Name}, tunnels.ids())
	assert.False(t, portFileExists(cfg, common.PROD, "portless", "REMOTE_PORT_FOR_1883"))
}

// A removal that fails is logged; the rules are still gone through and the
// sync, and with it the app's start, goes on.
func TestSyncPortStateFailedRemovalDoesNotFailSync(t *testing.T) {
	am, _, mockTunnel, appStore, _, cfg := amHarness(t)
	dk := cfg.ReswarmConfig.DeviceKey

	tunnels := newStandingTunnels(mockTunnel,
		readBackConfig(t, dk, "stuckapp", 8080, "tcp", common.PROD),
		readBackConfig(t, dk, "stuckapp", 9000, "tcp", common.PROD))
	tunnels.removeErr = errors.New("frpc reload failed")
	mockTunnel.EXPECT().GetState().Return([]tunnel.TunnelState{}, nil).Once()

	app := amSeed(t, appStore, 85, "stuckapp", common.RUNNING, common.PROD)
	app.RequestedState = common.RUNNING
	reserveTCPHostPort(t, am, common.PROD, 85, 8080)

	payload := portRulesPayload(t, 85, "stuckapp", common.PROD,
		common.PortForwardRule{RuleName: "web", Port: 8080, Protocol: "http", Active: true})
	require.NoError(t, am.syncPortState(payload, app))

	assert.Len(t, tunnels.removed, 2, "one failure does not keep the next tunnel standing")
	assert.Equal(t, []string{readBackConfig(t, dk, "stuckapp", 8080, "http", common.PROD).Name}, tunnels.added)
}

// Neither a config that cannot be read nor a device that cannot tunnel holds a
// sync up, and neither removes anything (strict mock).
func TestSyncPortStateUnlistedTunnelsNotReadable(t *testing.T) {
	for name, expect := range map[string]func(m *mocks.TunnelManager){
		"config not readable": func(m *mocks.TunnelManager) {
			m.EXPECT().TunnelCapable().Return(true).Once()
			m.EXPECT().GetTunnelConfig().Return(nil, errors.New("no config")).Once()
		},
		"tunnels unavailable": func(m *mocks.TunnelManager) {
			m.EXPECT().TunnelCapable().Return(false).Once()
		},
	} {
		t.Run(name, func(t *testing.T) {
			am, _, mockTunnel, appStore, _, _ := amHarness(t)
			expect(mockTunnel)
			app := amSeed(t, appStore, 86, "blindapp", common.RUNNING, common.PROD)
			payload := amPayload(86, "blindapp", common.RUNNING, common.PROD)
			payload.Ports = []interface{}{}
			require.NoError(t, am.syncPortState(payload, app))
		})
	}
}
