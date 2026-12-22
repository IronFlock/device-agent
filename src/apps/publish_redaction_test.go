package apps

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"reagent/common"
	containerpkg "reagent/container"
	"reagent/messenger"
	"reagent/messenger/topics"
	"reagent/redact"
	"reagent/testutil/fakes"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// These tests publish an app, have a step fail with an error text that contains
// a credential, and look at everything that is logged and sent.

// madeUpToken has the form of a signed token; its signature signs nothing.
const madeUpToken = "eyJ" + "hbGciOiJSUzI1NiJ9" + "." + "eyJjYWxsZXIiOiJub2JvZHkifQ" + "." + "bm90LWEtc2lnbmF0dXJl"

const errorWithToken = `Get "https://files.test/part?key=` + madeUpToken + `&number=1": EOF`

const errorAsLogged = `Get "https://files.test/part?key=` + redact.Mark + `&number=1": EOF`

// watchLogsLive has the router answer that someone follows the logs live.
func watchLogsLive(msg *fakes.Messenger) {
	msg.SetCallResponse(string(topics.MetaProcMatchSubscription), messenger.Result{
		Arguments: []interface{}{[]interface{}{uint64(1)}},
	}, nil)
}

// sentByAgent is all that was published and called, as text.
func sentByAgent(msg *fakes.Messenger) string {
	var sent strings.Builder
	for _, call := range msg.GetPublishCalls() {
		fmt.Fprintln(&sent, call.Topic, call.Args, call.Kwargs)
	}
	for _, call := range msg.GetCallCalls() {
		fmt.Fprintln(&sent, call.Topic, call.Args, call.Kwargs)
	}
	return sent.String()
}

func assertNoToken(t *testing.T, where, text string) {
	t.Helper()
	for _, part := range strings.Split(madeUpToken, ".") {
		assert.NotContains(t, text, part, where)
	}
}

func TestPublishAppLogsAFailedPushWithoutCredentials(t *testing.T) {
	sm, mc, st, msg, _ := wiredRunBuildSM(t)
	watchLogsLive(msg)

	app := seedApp(t, st, "failed", common.REMOVED, common.DEV)
	payload := execPayload("failed", common.PUBLISHED, common.DEV)
	payload.PublishContainerName = "pub_1_failed"

	mc.EXPECT().Build(mock.Anything, mock.Anything, mock.Anything).
		Return(fwdDockerStream(`{"stream":"Successfully built abc\n"}`), nil).Once()
	mc.EXPECT().Tag(mock.Anything, payload.RegistryImageName.Dev, mock.Anything).Return(nil).Once()
	mc.EXPECT().HandleRegistryLogins(mock.Anything).Return(nil).Once()
	mc.EXPECT().Push(mock.Anything, mock.Anything, mock.Anything).
		Return(fwdErrorStream(strings.ReplaceAll(errorWithToken, `"`, `\"`)), nil).Once()
	fwdAllowLogs(mc)

	err := sm.publishApp(payload, app)
	require.Error(t, err)
	assert.Equal(t, errorAsLogged, err.Error())

	history, err := sm.LogManager.GetLogHistory(payload.PublishContainerName)
	require.NoError(t, err)
	stored := strings.Join(history, "\n")
	assert.Contains(t, stored, "key="+redact.Mark, "the error itself is logged")
	assertNoToken(t, "stored", stored)

	sent := sentByAgent(msg)
	assert.Contains(t, sent, "key="+redact.Mark, "the error itself is sent")
	assertNoToken(t, "sent", sent)
}

// The error of the step before the push goes to the log by itself.
func TestPublishAppLogsAFailedLoginWithoutCredentials(t *testing.T) {
	sm, mc, st, msg, _ := wiredRunBuildSM(t)
	watchLogsLive(msg)

	app := seedApp(t, st, "failedlogin", common.REMOVED, common.DEV)
	payload := execPayload("failedlogin", common.PUBLISHED, common.DEV)
	payload.PublishContainerName = "pub_1_failedlogin"

	mc.EXPECT().Build(mock.Anything, mock.Anything, mock.Anything).
		Return(fwdDockerStream(`{"stream":"Successfully built abc\n"}`), nil).Once()
	mc.EXPECT().Tag(mock.Anything, payload.RegistryImageName.Dev, mock.Anything).Return(nil).Once()
	mc.EXPECT().HandleRegistryLogins(mock.Anything).Return(fmt.Errorf("Error response from daemon: %s", errorWithToken)).Once()
	fwdAllowLogs(mc)

	require.Error(t, sm.publishApp(payload, app))

	assert.Contains(t, consoleLines(msg, payload.PublishContainerName), "Error response from daemon: "+errorAsLogged)
	assertNoToken(t, "sent", sentByAgent(msg))
}

func TestPublishComposeAppLogsAFailedPushWithoutCredentials(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the compose CLI stub is a POSIX shell script")
	}

	am, mc, mockTunnel, st, msg, cfg := amHarness(t)
	sm := am.StateMachine
	mockTunnel.EXPECT().TunnelCapable().Return(false).Maybe()
	watchLogsLive(msg)

	app := seedApp(t, st, "failedcompose", common.REMOVED, common.DEV)
	payload := execPayload("failedcompose", common.PUBLISHED, common.DEV)
	payload.PublishContainerName = "pub_1_failedcompose"
	payload.DockerCompose = map[string]interface{}{"services": map[string]interface{}{
		"web": map[string]interface{}{"image": "registry.test/apps/x:1.0.0", "build": "."},
	}}
	writeComposeArchive(t, cfg.CommandLineArguments.AppsBuildDir, payload.AppName)

	// `docker compose push` names the service, then the daemon's answer.
	binPath := filepath.Join(t.TempDir(), "fake-docker")
	require.NoError(t, os.WriteFile(binPath, []byte(`#!/bin/sh
for a in "$@"; do
  if [ "$a" = "push" ]; then
    echo ' web Pushing'
    echo ' web Error `+errorWithToken+`'
    echo 'Error response from daemon: `+errorWithToken+`'
    exit 1
  fi
done
exit 0
`), 0o755))
	mc.EXPECT().Compose().Return(containerpkg.NewComposeWithBinary(cfg, binPath)).Maybe()
	mc.EXPECT().HandleRegistryLogins(mock.Anything).Return(nil).Maybe()
	mc.EXPECT().GetComposePublishedPorts(mock.Anything, mock.Anything).Return(map[string]uint64{}, nil).Maybe()
	mc.EXPECT().ListContainers(mock.Anything, mock.Anything).Return(nil, nil).Maybe()
	fwdAllowLogs(mc)

	err := sm.publishApp(payload, app)
	var composeErr *containerpkg.ComposeError
	require.ErrorAs(t, err, &composeErr)
	assert.Equal(t, "push", composeErr.Subcommand)
	assert.Contains(t, err.Error(), errorAsLogged)
	assertNoToken(t, "error", err.Error())

	require.Eventually(t, func() bool {
		return strings.Contains(sentByAgent(msg), "Error response from daemon")
	}, 2*time.Second, 10*time.Millisecond, "the error itself is sent")
	assertNoToken(t, "sent", sentByAgent(msg))

	history, err := sm.LogManager.GetLogHistory(payload.PublishContainerName)
	require.NoError(t, err)
	stored := strings.Join(history, "\n")
	assert.Contains(t, stored, " web Error "+errorAsLogged, "the error itself is logged")
	assertNoToken(t, "stored", stored)
}

// writeComposeArchive writes the app archive the transfer leaves in the build
// dir: a Compose app without anything else.
func writeComposeArchive(t *testing.T, buildDir, appName string) {
	t.Helper()

	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	body := "services:\n  web:\n    build: .\n"
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0755}))
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "./docker-compose.yml", Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(body))}))
	_, err := tw.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gzw.Close())

	require.NoError(t, os.MkdirAll(buildDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(buildDir, appName+".tgz"), buf.Bytes(), 0644))
}
