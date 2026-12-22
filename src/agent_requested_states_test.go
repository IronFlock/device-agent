package main

import (
	"bytes"
	"encoding/json"
	"reagent/common"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The log says which apps are asked for and in which state, not what is in
// them: the environment, the compose file and the sign-in at a registry are
// the app's own.
func TestRequestedAppStatesAreLoggedWithoutTheAppsContent(t *testing.T) {
	prevLogger, prevLevel := log.Logger, zerolog.GlobalLevel()
	t.Cleanup(func() {
		log.Logger = prevLogger
		zerolog.SetGlobalLevel(prevLevel)
	})
	// Not through SetupLogger: its file stays open, and Windows does not delete an open file.
	var logged bytes.Buffer
	log.Logger = zerolog.New(&logged)
	zerolog.SetGlobalLevel(zerolog.DebugLevel)

	compose := map[string]any{"services": map[string]any{"db": map[string]any{
		"image":       "postgres:17",
		"environment": map[string]any{"DB_PASSWORD": "made-up-in-compose"},
	}}}
	logRequestedAppStates([]common.TransitionPayload{
		{
			AppKey: 7, AppName: "historian", Stage: common.PROD, RequestedState: common.RUNNING,
			Version: "1.2.0", PresentVersion: "1.2.0",
			EnvironmentVariables: map[string]any{"MQTT_PASSWORD": "made-up-in-env"},
			EnvironmentTemplate:  map[string]any{"MQTT_PASSWORD": map[string]any{"defaultValue": "made-up-default"}},
			DockerCompose:        compose,
			NewDockerCompose:     compose,
			DockerCredentials:    map[string]common.DockerCredential{"registry.test": {Username: "made-up-user", Password: "made-up-in-sign-in"}},
			RegisteryToken:       "made-up-registry-access",
			Ports:                []any{map[string]any{"port": 8080}},
		},
		{AppKey: 8, AppName: "gateway", Stage: common.DEV, RequestedState: common.PRESENT},
	})

	assert.NotContains(t, logged.String(), "made-up")

	var line map[string]any
	require.NoError(t, json.Unmarshal(logged.Bytes(), &line))
	assert.Equal(t, "Backend returned requested app states", line["message"])
	assert.EqualValues(t, 2, line["count"])
	assert.Equal(t, []any{
		map[string]any{"app": "historian", "version": "1.2.0", "requested_state": "RUNNING", "stage": "PROD"},
		map[string]any{"app": "gateway", "version": "", "requested_state": "PRESENT", "stage": "DEV"},
	}, line["apps"])
}

func TestNoRequestedAppStatesAreLoggedAsNone(t *testing.T) {
	prevLogger := log.Logger
	t.Cleanup(func() { log.Logger = prevLogger })
	var out strings.Builder
	log.Logger = zerolog.New(&out)

	logRequestedAppStates(nil)

	assert.JSONEq(t, `{"level":"info","count":0,"apps":[],"message":"Backend returned requested app states"}`, out.String())
}
