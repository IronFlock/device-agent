package apps

import (
	"context"
	"testing"

	dockercontainer "github.com/docker/docker/api/types/container"

	"reagent/common"
	containerpkg "reagent/container"
	"reagent/tunnel"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// An update takes minutes, and its payload holds the port rules it began with.
// A list pushed meanwhile is written to the requested-state row at once, but its
// sync is dropped, so the row is where the newest list is when the update ends.
// The closing write of the update must leave it there for the next sync.

// runUpdateWithPush updates a running app and runs the sync after it. pushDuring,
// unless empty, is the moment another list arrives: "pull" (the image downloads)
// or "after the report" (the platform has been told of the new version, the
// update has not ended). It returns the stored rules and the standing tunnels.
func runUpdateWithPush(t *testing.T, began, pushed []common.PortForwardRule, pushDuring string) ([]common.PortForwardRule, *standingTunnels) {
	t.Helper()
	am, mc, mockTunnel, appStore, _, cfg := amHarness(t)
	dk := cfg.ReswarmConfig.DeviceKey

	app := amSeed(t, appStore, 90, "switched", common.RUNNING, common.PROD)
	app.StateLock.Lock()
	app.Version = "1.0.0"
	app.StateLock.Unlock()
	for _, port := range []uint64{8080, 1883, 9000} {
		reserveTCPHostPort(t, am, common.PROD, 90, port)
	}

	tunnels := newStandingTunnels(mockTunnel,
		readBackConfig(t, dk, "switched", 8080, "http", common.PROD),
		readBackConfig(t, dk, "switched", 1883, "tcp", common.PROD))
	mockTunnel.EXPECT().GetState().Return([]tunnel.TunnelState{}, nil).Maybe()

	request := func(rules []common.PortForwardRule) common.TransitionPayload {
		p := portRulesPayload(t, 90, "switched", common.PROD, rules...)
		p.RequestUpdate = true
		p.PresentVersion = "1.0.0"
		p.NewestVersion = "2.0.0"
		p.NewReleaseKey = 202
		return p
	}

	pushes := 0
	at := func(moment string) {
		if moment != pushDuring {
			return
		}
		pushes++
		payload := request(pushed)
		if moment == "after the report" {
			payload.RequestUpdate = false
			payload.PresentVersion = "2.0.0"
		}
		// What the request_app_state handler does with a push.
		assert.NoError(t, am.CreateOrUpdateApp(payload))
		assert.NoError(t, am.RequestAppState(payload), "dropped: the update holds the app")
	}

	mc.EXPECT().HandleRegistryLogins(mock.Anything).Return(nil).Once()
	mc.EXPECT().Pull(mock.Anything, mock.Anything, mock.Anything).
		Run(func(context.Context, string, containerpkg.PullOptions) { at("pull") }).
		Return(fwdDockerStream(), nil).Once()
	mc.EXPECT().GetContainer(mock.Anything, mock.Anything).Return(dockercontainer.Summary{}, notFoundErr()).Once()
	mc.EXPECT().RemoveImage(mock.Anything, mock.Anything, mock.Anything).
		Run(func(context.Context, string, map[string]interface{}) { at("after the report") }).
		Return(nil).Once()
	fwdAllowLogs(mc)

	payload := request(began)
	require.NoError(t, am.CreateOrUpdateApp(payload))
	require.False(t, app.SecureTransition(), "the update holds the transition lock")
	require.NoError(t, am.StateMachine.updateApp(payload, app))
	app.UnlockTransition()
	if pushDuring != "" {
		require.Equal(t, 1, pushes)
	}

	stored, err := appStore.GetRequestedState(90, common.PROD)
	require.NoError(t, err)
	assert.Equal(t, "2.0.0", stored.PresentVersion, "the update is recorded as before")
	assert.Equal(t, "2.0.0", stored.NewestVersion)

	// Every sync after the update works from the stored row.
	am.retryPortSync(90, common.PROD)
	return spsRules(t, stored.Ports), tunnels
}

// While the update runs, a person switches the tcp port off and another port on.
func TestUpdateKeepsPortRulesPushedMeanwhile(t *testing.T) {
	began := []common.PortForwardRule{
		{RuleName: "web", Port: 8080, Protocol: "http", Active: true},
		{RuleName: "mqtt", Port: 1883, Protocol: "tcp", Active: true},
	}
	pushed := []common.PortForwardRule{
		{RuleName: "web", Port: 8080, Protocol: "http", Active: true},
		{RuleName: "mqtt", Port: 1883, Protocol: "tcp", Active: false},
		{RuleName: "admin", Port: 9000, Protocol: "http", Active: true},
	}
	for _, moment := range []string{"pull", "after the report"} {
		t.Run(moment, func(t *testing.T) {
			stored, tunnels := runUpdateWithPush(t, began, pushed, moment)
			assert.Equal(t, pushed, stored)
			assert.Equal(t, []string{"1-switched-8080-http", "1-switched-9000-http"}, tunnels.ids())
		})
	}

	// An empty list is a list: the app has no ports any more.
	t.Run("an empty list", func(t *testing.T) {
		stored, tunnels := runUpdateWithPush(t, began, nil, "pull")
		assert.Empty(t, stored)
		assert.Empty(t, tunnels.ids())
	})
}

// Without a push the row holds the list the update began with, and keeps it.
func TestUpdateWithoutPushKeepsItsPortRules(t *testing.T) {
	began := []common.PortForwardRule{
		{RuleName: "web", Port: 8080, Protocol: "http", Active: true},
		{RuleName: "mqtt", Port: 1883, Protocol: "tcp", Active: true},
	}
	stored, tunnels := runUpdateWithPush(t, began, nil, "")
	assert.Equal(t, began, stored)
	assert.Equal(t, []string{"1-switched-8080-http", "1-switched-1883-tcp"}, tunnels.ids())
	assert.Empty(t, tunnels.removed)
	assert.Empty(t, tunnels.added)
}
