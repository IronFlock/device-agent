package apps

import (
	"errors"
	"fmt"
	"testing"

	"reagent/common"
	"reagent/testutil/mocks"

	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// noContainers is a Docker engine without any app container or image.
func noContainers(mc *mocks.Container) {
	mc.EXPECT().GetContainer(mock.Anything, mock.Anything).Return(container.Summary{}, notFoundErr()).Maybe()
	mc.EXPECT().ListContainers(mock.Anything, mock.Anything).Return(nil, nil).Maybe()
	mc.EXPECT().ListImages(mock.Anything, mock.Anything).Return(nil, nil).Maybe()
}

func hostPortHeld(am *AppManager, stage common.Stage, key uint64, port uint64) bool {
	_, held := am.hostPorts.GetByPort(stage, key, "tcp", port)
	return held
}

// An app the platform no longer lists takes its tunnels with it, and only then
// its host port is free for another app. The other stage's install and an app
// whose name only begins the same keep theirs.
func TestCleanupOfOrphanedAppRemovesItsTunnels(t *testing.T) {
	am, mc, mockTunnel, st, _, cfg := amHarness(t)
	noContainers(mc)
	dk := cfg.ReswarmConfig.DeviceKey
	tunnels := newStandingTunnels(mockTunnel,
		readBackConfig(t, dk, "gone", 8080, "tcp", common.PROD),
		readBackConfig(t, dk, "gone", 9000, "http", common.PROD),
		readBackConfig(t, dk, "gone", 8080, "tcp", common.DEV),
		readBackConfig(t, dk, "gone-two", 8080, "tcp", common.PROD),
	)
	tunnels.onRemove = func(id string) {
		assert.True(t, hostPortHeld(am, common.PROD, 5, 8080), "the host port is held until %s is gone", id)
		_, err := st.GetRequestedState(5, common.PROD)
		assert.Error(t, err, "a port sync that still runs finds the app gone")
	}
	amSeed(t, st, 5, "Gone", common.RUNNING, common.PROD)
	amSeed(t, st, 5, "Gone", common.RUNNING, common.DEV)
	amSeed(t, st, 6, "gone-two", common.RUNNING, common.PROD)
	reserveTCPHostPort(t, am, common.PROD, 5, 8080)
	reserveTCPHostPort(t, am, common.DEV, 5, 8081)
	reserveTCPHostPort(t, am, common.PROD, 6, 8082)

	require.NoError(t, am.CleanupOrphanedAppsFromDatabase([]common.TransitionPayload{
		amPayload(5, "Gone", common.RUNNING, common.DEV),
		amPayload(6, "gone-two", common.RUNNING, common.PROD),
	}))

	assert.ElementsMatch(t, []string{fmt.Sprintf("%d-gone-8080-dev-tcp", dk), fmt.Sprintf("%d-gone-two-8080-tcp", dk)}, tunnels.ids())
	assert.False(t, hostPortHeld(am, common.PROD, 5, 8080))
	assert.True(t, hostPortHeld(am, common.DEV, 5, 8081))
	assert.True(t, hostPortHeld(am, common.PROD, 6, 8082))
}

// Tunnels carry the app's name, not its key: those of a listed app stay when
// another key with the same name and stage is removed. So does the removed app's
// host port, which such a tunnel may still lead to: no other app gets it.
func TestCleanupOfOrphanedAppKeepsTunnelsOfListedAppWithItsName(t *testing.T) {
	am, mc, mockTunnel, st, _, cfg := amHarness(t)
	noContainers(mc)
	dk := cfg.ReswarmConfig.DeviceKey
	tunnels := newStandingTunnels(mockTunnel,
		readBackConfig(t, dk, "twice", 8080, "tcp", common.PROD),
		readBackConfig(t, dk, "twice", 8080, "tcp", common.DEV),
	)
	amSeed(t, st, 5, "twice", common.PRESENT, common.PROD)
	amSeed(t, st, 5, "twice", common.PRESENT, common.DEV)
	amSeed(t, st, 6, "Twice", common.RUNNING, common.PROD)
	reserveTCPHostPort(t, am, common.PROD, 5, 8080)
	reserveTCPHostPort(t, am, common.PROD, 6, 8090)

	require.NoError(t, am.CleanupOrphanedAppsFromDatabase([]common.TransitionPayload{amPayload(6, "Twice", common.RUNNING, common.PROD)}))

	assert.Equal(t, []string{fmt.Sprintf("%d-twice-8080-tcp", dk)}, tunnels.ids(), "the listed app is a PROD install; the development run's tunnel goes")
	assert.True(t, hostPortHeld(am, common.PROD, 5, 8080))
	assert.True(t, hostPortHeld(am, common.PROD, 6, 8090))
	apps, err := st.GetAllApps()
	require.NoError(t, err)
	require.Len(t, apps, 1)
	assert.Equal(t, uint64(6), apps[0].AppKey)
}

// The listed app of that name is installed but does not run, so nothing corrects
// the tunnel yet: the next app's web port must not be the one it leads to.
func TestCleanupOfOrphanedAppKeepsTheHostPortOfAStandingTunnel(t *testing.T) {
	am, mc, _, st, _, cfg := amHarness(t)
	noContainers(mc)
	useRealTunnels(t, am, loggingFrpc, false)
	am.hostPorts.probeFree = func(string, uint64) bool { return true }

	rule := common.PortForwardRule{Port: 8080, Protocol: "tcp", Active: true}
	orphan := amSeed(t, st, 5, "twice", common.RUNNING, common.PROD)
	orphan.RequestedState = common.RUNNING
	orphanPort, err := am.hostPorts.RecoverOrReserve(hostPortKey{Stage: common.PROD, AppKey: 5, Protocol: "tcp", Port: 8080}, 0)
	require.NoError(t, err)
	require.NoError(t, am.syncPortState(portRulesPayload(t, 5, "twice", common.PROD, rule), orphan))
	amSeed(t, st, 6, "twice", common.PRESENT, common.PROD)

	listed := portRulesPayload(t, 6, "twice", common.PROD, rule)
	require.NoError(t, am.CleanupOrphanedAppsFromDatabase([]common.TransitionPayload{listed}))

	configs, err := am.tunnelManager.GetTunnelConfig()
	require.NoError(t, err)
	require.Len(t, configs, 1)
	assert.Equal(t, fmt.Sprintf("%d-twice-8080", cfg.ReswarmConfig.DeviceKey), configs[0].Subdomain)
	assert.Equal(t, orphanPort, configs[0].LocalPort)

	next, err := am.hostPorts.RecoverOrReserve(hostPortKey{Stage: common.PROD, AppKey: 7, Protocol: "tcp", Port: 80}, 0)
	require.NoError(t, err)
	assert.NotEqual(t, orphanPort, next)
}

// A tunnel that cannot be removed, or a config that cannot be read, does not
// hold up the removal of the apps after it.
func TestCleanupOfOrphanedAppsGoesOnWhenATunnelRemovalFails(t *testing.T) {
	for _, name := range []string{"removal fails", "config not readable"} {
		t.Run(name, func(t *testing.T) {
			am, mc, mockTunnel, st, _, cfg := amHarness(t)
			noContainers(mc)
			dk := cfg.ReswarmConfig.DeviceKey
			var tunnels *standingTunnels
			if name == "removal fails" {
				tunnels = newStandingTunnels(mockTunnel,
					readBackConfig(t, dk, "first", 8080, "tcp", common.PROD),
					readBackConfig(t, dk, "first", 8081, "tcp", common.PROD),
					readBackConfig(t, dk, "second", 8080, "tcp", common.PROD),
				)
				tunnels.removeErr = errors.New("the client did not reload")
			} else {
				mockTunnel.EXPECT().GetTunnelConfig().Return(nil, errors.New("not readable")).Times(2)
			}
			for key, app := range map[uint64]string{5: "first", 6: "second"} {
				amSeed(t, st, key, app, common.RUNNING, common.PROD)
				reserveTCPHostPort(t, am, common.PROD, key, 8080+key)
			}

			require.NoError(t, am.CleanupOrphanedAppsFromDatabase(nil))

			if tunnels != nil {
				assert.Len(t, tunnels.removed, 3, "every tunnel is tried")
			}
			apps, err := st.GetAllApps()
			require.NoError(t, err)
			assert.Empty(t, apps)
			for _, key := range []uint64{5, 6} {
				_, err := st.GetRequestedState(key, common.PROD)
				assert.Error(t, err)
				assert.False(t, hostPortHeld(am, common.PROD, key, 8080+key))
			}
		})
	}
}

// The same with the real tunnel config: the raw tunnel is gone from it.
func TestCleanupOfOrphanedAppRemovesItsTunnelFromTheConfig(t *testing.T) {
	am, mc, _, st, _, cfg := amHarness(t)
	noContainers(mc)
	useRealTunnels(t, am, loggingFrpc, false)
	for i, app := range []string{"gone", "stays"} {
		key := uint64(96 + i)
		payload := portRulesPayload(t, key, app, common.PROD, common.PortForwardRule{Port: 9000, Protocol: "tcp", Active: true})
		seeded := amSeed(t, st, key, app, common.RUNNING, common.PROD)
		seeded.RequestedState = common.RUNNING
		reserveTCPHostPort(t, am, common.PROD, key, 9000)
		require.NoError(t, am.syncPortState(payload, seeded))
	}
	require.Len(t, tunnelNames(t, am), 2)

	require.NoError(t, am.CleanupOrphanedAppsFromDatabase([]common.TransitionPayload{amPayload(97, "stays", common.RUNNING, common.PROD)}))

	assert.Equal(t, []string{fmt.Sprintf("%d-stays-9000-tcp", cfg.ReswarmConfig.DeviceKey)}, tunnelNames(t, am))
	assert.False(t, hostPortHeld(am, common.PROD, 96, 9000))
	assert.True(t, hostPortHeld(am, common.PROD, 97, 9000))
}
