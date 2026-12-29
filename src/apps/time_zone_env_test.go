package apps

import (
	"os"
	"path/filepath"
	"testing"

	"reagent/common"
	"reagent/config"
	containerpkg "reagent/container"

	dockercontainer "github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// setDeviceTimeZone makes the device name zone as its own ("" for none).
func setDeviceTimeZone(t *testing.T, zone string) {
	t.Helper()
	before := deviceTimeZone
	deviceTimeZone = func() string { return zone }
	t.Cleanup(func() { deviceTimeZone = before })
}

// Every app gets the zone: single container and compose, released and
// development, in the environment and in the mirror. It is read at each start,
// and a device that knows none anymore leaves neither.
func TestAppsGetTheDeviceTimeZone(t *testing.T) {
	mirrored := func(t *testing.T, cfg *config.Config, stage common.Stage, appName string) string {
		t.Helper()
		value, err := os.ReadFile(filepath.Join(appEnvFilesHostDir(cfg, stage, appName), "DEVICE_TIME_ZONE.txt"))
		if err != nil {
			require.True(t, os.IsNotExist(err))
			return ""
		}
		return string(value)
	}

	for _, stage := range []common.Stage{common.PROD, common.DEV} {
		t.Run("single container "+string(stage), func(t *testing.T) {
			am, mc, _, _, _, cfg := amHarness(t)
			payload := amPayload(31, "zoned", common.RUNNING, stage)
			app := &common.App{AppKey: 31, AppName: "zoned", Stage: stage, Version: "1.0.0"}
			mc.EXPECT().GetImage(mock.Anything, mock.Anything, mock.Anything).Return(containerpkg.ImageResult{ID: "sha256:local"}, nil).Maybe()

			for _, zone := range []string{"Etc/UTC", "Europe/Berlin", ""} {
				setDeviceTimeZone(t, zone)
				containerConfig, _, err := am.StateMachine.computeContainerConfigs(payload, app)
				require.NoError(t, err)

				got, found := envMap(containerConfig.Env)["DEVICE_TIME_ZONE"]
				assert.Equal(t, zone, got)
				assert.Equal(t, zone != "", found, "an unknown zone is left out, not empty")
				assert.Equal(t, zone, mirrored(t, cfg, stage, "zoned"))
			}
		})

		t.Run("compose "+string(stage), func(t *testing.T) {
			am, mc, _, _, _, cfg := amHarness(t)
			mc.EXPECT().GetComposePublishedPorts(mock.Anything, mock.Anything).Return(map[string]uint64{}, nil).Maybe()
			payload := amPayload(32, "zonedstack", common.RUNNING, stage)
			payload.DockerCompose = map[string]interface{}{"services": map[string]interface{}{
				"web": map[string]interface{}{"image": "registry.test/web:1"},
			}}
			app := &common.App{AppKey: 32, AppName: "zonedstack", Stage: stage}

			for _, zone := range []string{"Etc/UTC", "Europe/Berlin", ""} {
				setDeviceTimeZone(t, zone)
				composePath, err := am.StateMachine.SetupComposeFiles(payload, app, false)
				require.NoError(t, err)

				dotEnv, err := os.ReadFile(filepath.Join(filepath.Dir(composePath), DotEnvFileName))
				require.NoError(t, err)
				if zone == "" {
					assert.NotContains(t, string(dotEnv), "DEVICE_TIME_ZONE")
				} else {
					assert.Contains(t, string(dotEnv), "DEVICE_TIME_ZONE="+zone+"\n")
				}
				assert.Equal(t, zone, mirrored(t, cfg, stage, "zonedstack"))
			}
		})
	}
}

// A changed zone is no reason to recreate a container that is there: the
// strict mock fails on a removal or a creation.
func TestAChangedTimeZoneRecreatesNoContainer(t *testing.T) {
	am, mc, _, _, _, _ := amHarness(t)
	payload := amPayload(33, "zonedkeep", common.RUNNING, common.PROD)
	app := &common.App{AppKey: 33, AppName: "zonedkeep", Stage: common.PROD}

	existing := dockercontainer.Summary{ID: "cid-kept"}
	existing.HostConfig.NetworkMode = "bridge"
	mc.EXPECT().GetContainer(mock.Anything, payload.ContainerName.Prod).Return(existing, nil).Once()
	mc.EXPECT().GetContainerPrivileged(mock.Anything, payload.ContainerName.Prod).Return(false, nil).Once()

	id, err := am.StateMachine.createContainer(payload, app,
		&dockercontainer.Config{Env: []string{"DEVICE_TIME_ZONE=Europe/Berlin"}},
		&dockercontainer.HostConfig{NetworkMode: "bridge"})
	require.NoError(t, err)
	assert.Equal(t, "cid-kept", id)
}

// The default of an app's own TIME_ZONE is not dropped because the name of the
// device's variable ends with it.
func TestDeviceTimeZoneKeepsAnAppsOwnDefault(t *testing.T) {
	setDeviceTimeZone(t, "Etc/UTC")
	am, mc, _, _, _, cfg := amHarness(t)
	mc.EXPECT().GetImage(mock.Anything, mock.Anything, mock.Anything).Return(containerpkg.ImageResult{ID: "sha256:local"}, nil).Maybe()

	payload := amPayload(34, "ownzone", common.RUNNING, common.PROD)
	payload.EnvironmentTemplate = map[string]interface{}{
		"TIME_ZONE": map[string]interface{}{"defaultValue": "Europe/Vienna"},
		"LEVEL":     map[string]interface{}{"defaultValue": "info"},
	}
	payload.EnvironmentVariables = map[string]interface{}{"LEVEL": map[string]interface{}{"value": "debug"}}
	app := &common.App{AppKey: 34, AppName: "ownzone", Stage: common.PROD, Version: "1.0.0"}

	containerConfig, _, err := am.StateMachine.computeContainerConfigs(payload, app)
	require.NoError(t, err)
	envs := envMap(containerConfig.Env)
	assert.Equal(t, "Europe/Vienna", envs["TIME_ZONE"])
	assert.Equal(t, "Etc/UTC", envs["DEVICE_TIME_ZONE"])
	assert.Equal(t, "debug", envs["LEVEL"], "a set value wins over the default")
	assert.NotContains(t, containerConfig.Env, "LEVEL=info")

	contents, _, err := am.StateMachine.generateDotEnvContents(cfg, payload, app, nil)
	require.NoError(t, err)
	assert.Contains(t, "\n"+contents+"\n", "\nTIME_ZONE=Europe/Vienna\n")
	assert.NotContains(t, contents, "LEVEL=info")
}

// The zone set in Studio wins over the one the system has: the system may not
// have it yet, or cannot take it.
func TestAppsGetTheTimeZoneSetInStudio(t *testing.T) {
	for _, system := range []string{"Etc/UTC", ""} {
		setDeviceTimeZone(t, system)
		am, mc, _, _, _, cfg := amHarness(t)
		mc.EXPECT().GetImage(mock.Anything, mock.Anything, mock.Anything).Return(containerpkg.ImageResult{ID: "sha256:local"}, nil).Maybe()
		cfg.ReswarmConfig.TimeZone = "Europe/Berlin"
		payload := amPayload(35, "chosenzone", common.RUNNING, common.PROD)
		app := &common.App{AppKey: 35, AppName: "chosenzone", Stage: common.PROD, Version: "1.0.0"}

		containerConfig, _, err := am.StateMachine.computeContainerConfigs(payload, app)
		require.NoError(t, err)
		assert.Equal(t, "Europe/Berlin", envMap(containerConfig.Env)["DEVICE_TIME_ZONE"])
	}
}
