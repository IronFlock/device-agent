package logging

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"reagent/common"
	"reagent/config"
	"reagent/messenger"
	"reagent/messenger/topics"
	"reagent/redact"
	"reagent/testutil/fakes"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Every line that reaches a log passes through the package redact. These tests
// follow a line with a credential along each way into a log, and out of one.

// remembered has a made-up password known to the package redact, as a sign-in
// at a registry does. Each is a new one: what is known stays known, also to
// the tests that follow.
func remembered(password string) string {
	redact.Remember("someone", password)
	return password
}

// madeUpToken has the form of a signed token; its signature signs nothing.
const madeUpToken = "eyJ" + "hbGciOiJSUzI1NiJ9" + "." + "eyJjYWxsZXIiOiJub2JvZHkifQ" + "." + "bm90LWEtc2lnbmF0dXJl"

// errorWithToken is an error text that contains a credential.
const errorWithToken = `failed to load "x": Get "https://files.test/part?key=` + madeUpToken + `&number=1": EOF`

const errorAsLogged = `failed to load "x": Get "https://files.test/part?key=` + redact.Mark + `&number=1": EOF`

// dockerError is the message a pull or push ends with when it failed.
func dockerError(text string) string {
	return fmt.Sprintf(`{"errorDetail":{"message":%q},"error":%q}`, text, text)
}

// watchLive has the router answer that someone follows the logs live.
func watchLive(msg *fakes.Messenger) {
	msg.SetCallResponse(string(topics.MetaProcMatchSubscription), messenger.Result{
		Arguments: []interface{}{[]interface{}{uint64(1)}},
	}, nil)
}

// liveLines returns what someone who follows the logs was sent: the lines of a
// stream, several to a message, and each {"type":"build","chunk":...} line.
func liveLines(msg *fakes.Messenger) []string {
	var lines []string
	for _, call := range msg.GetPublishCalls() {
		if len(call.Args) == 0 {
			continue
		}
		switch payload := call.Args[0].(type) {
		case string:
			lines = append(lines, strings.Split(payload, "\n")...)
		case common.Dict:
			if chunk, ok := payload["chunk"].(string); ok {
				lines = append(lines, chunk)
			}
		}
	}
	return lines
}

func TestStreamBlockingRemovesCredentials(t *testing.T) {
	for _, logType := range []common.LogType{common.PUSH, common.PULL} {
		t.Run(string(logType), func(t *testing.T) {
			lm, _, msg, db := newTestManager(t)
			watchLive(msg)
			addApp(t, db, 1, "myapp", common.PROD)

			progress := `{"status":"1.0.0: digest: sha256:0a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f9 size: 1573"}`
			err := lm.StreamBlocking("prod_1_myapp", logType,
				nopReadCloser(progress+"\n"+dockerError(errorWithToken)+"\n"))

			require.Error(t, err)
			assert.Equal(t, errorAsLogged, err.Error())

			want := []string{progress, dockerError(errorAsLogged)}
			assert.Equal(t, want, liveLines(msg), "live")

			stored, err := db.GetAppLogHistory("myapp", 1, common.PROD)
			require.NoError(t, err)
			assert.Equal(t, want, stored, "stored")

			history, err := lm.GetLogHistory("prod_1_myapp")
			require.NoError(t, err)
			assert.Equal(t, want, history, "read back")
		})
	}
}

// Docker passes the output of a build step on in the pieces it was written in.
func TestStreamBlockingRemovesACredentialThatTwoMessagesShare(t *testing.T) {
	lm, _, msg, db := newTestManager(t)
	watchLive(msg)
	addApp(t, db, 1, "myapp", common.PROD)

	half := len(madeUpToken) / 2
	require.NoError(t, lm.StreamBlocking("prod_1_myapp", common.BUILD, nopReadCloser(strings.Join([]string{
		`{"stream":"Step 1/2 : FROM alpine:3"}`,
		`{"stream":"\n"}`,
		`{"stream":"token=` + madeUpToken[:half] + `"}`,
		`{"stream":"` + madeUpToken[half:] + ` ok\n"}`,
		`{"stream":"Successfully built 0a1b2c3d4e5f\n"}`,
	}, "\n")+"\n")))

	want := []string{
		`{"stream":"Step 1/2 : FROM alpine:3"}`,
		`{"stream":"\n"}`,
		`{"stream":"token=` + redact.Mark + ` ok\n"}`,
		`{"stream":"Successfully built 0a1b2c3d4e5f\n"}`,
	}
	assert.Equal(t, want, liveLines(msg))

	stored, err := db.GetAppLogHistory("myapp", 1, common.PROD)
	require.NoError(t, err)
	assert.Equal(t, want, stored)
}

// A build that breaks off within a line still logs what came of the line.
func TestStreamBlockingLogsTheUnfinishedLastLine(t *testing.T) {
	lm, _, msg, _ := newTestManager(t)
	watchLive(msg)

	require.NoError(t, lm.StreamBlocking("prod_1_myapp", common.BUILD,
		nopReadCloser(`{"stream":"fetching https://example.com"}`+"\n")))

	assert.Equal(t, []string{`{"stream":"fetching https://example.com"}`}, liveLines(msg))
}

// recorded is the history a stream leaves, which is stored when it ends. The
// two tests below name no app, so that nothing is stored: that happens after
// the stream returned, and would log into the next test.
func recorded(entry *LogProccess) []string {
	entry.subscriptionStateMutex.Lock()
	defer entry.subscriptionStateMutex.Unlock()
	return logEntriesToString(entry.logHistory)
}

// The logs of a running container, followed.
func TestFollowedLogsHoldNoCredentials(t *testing.T) {
	lm, _, msg, _ := newTestManager(t)

	followed := &LogProccess{
		ContainerName: "app-output",
		Publish:       true,
		Stream:        nopReadCloser("ready\n" + errorWithToken + "\n"),
	}
	require.NoError(t, lm.emitStream(followed))

	want := []string{"ready", errorAsLogged}
	assert.Equal(t, want, liveLines(msg), "live")
	assert.Equal(t, want, recorded(followed), "to be stored")
}

// The output of a Compose command.
func TestChannelLogsHoldNoCredentials(t *testing.T) {
	lm, _, msg, _ := newTestManager(t)

	lines := make(chan string, 2)
	lines <- " web Pushing"
	lines <- " web Error " + errorWithToken
	close(lines)
	entry := &LogProccess{ContainerName: "compose-output", Publish: true, ChannelStream: lines}
	require.NoError(t, lm.emitChannelStream(entry))

	want := []string{" web Pushing", " web Error " + errorAsLogged}
	assert.Equal(t, want, liveLines(msg), "live")
	assert.Equal(t, want, recorded(entry), "to be stored")
}

func TestWriteAndPublishRemoveCredentials(t *testing.T) {
	lm, _, msg, _ := newTestManager(t)
	active := &LogProccess{ContainerName: "prod_1_myapp"}
	lm.activeLogs["prod_1_myapp"] = active

	require.NoError(t, lm.Write("prod_1_myapp", errorWithToken))
	require.NoError(t, lm.Publish("prod_1_myapp", errorWithToken))

	assert.Equal(t, []string{errorAsLogged, errorAsLogged}, liveLines(msg))
	assert.Equal(t, []string{errorAsLogged}, logEntriesToString(active.logHistory))
}

// Stored lines pass through the package as well.
func TestGetLogHistoryRemovesCredentialsFromStoredLines(t *testing.T) {
	lm, _, _, db := newTestManager(t)
	addApp(t, db, 1, "myapp", common.PROD)
	require.NoError(t, db.UpsertLogHistory("myapp", 1, common.PROD, []string{"ok", errorWithToken}))

	history, err := lm.GetLogHistory("prod_1_myapp")
	require.NoError(t, err)
	assert.Equal(t, []string{"ok", errorAsLogged}, history)
}

// What an app prints itself: read from Docker, live and on request.
func TestAppLogsAreReadWithoutCredentials(t *testing.T) {
	stamped := "2026-08-04T09:00:00.000000000Z " + errorWithToken + "\n"

	t.Run("history", func(t *testing.T) {
		lm, cont, _, db := newTestManager(t)
		addApp(t, db, 1, "myapp", common.PROD)
		cont.EXPECT().Logs(mock.Anything, "prod_1_myapp", mock.Anything).
			Return(nopReadCloser(errorWithToken+"\n"), nil).Once()

		history, err := lm.GetLogHistory("prod_1_myapp")
		require.NoError(t, err)
		assert.Equal(t, []string{errorAsLogged}, history)
	})

	t.Run("query", func(t *testing.T) {
		lm, cont := newAppManager(t)
		alwaysReturn(cont, "prod_1_logapp", stamped)

		result, err := lm.QueryLogs(context.Background(), LogQueryRequest{ContainerName: "prod_1_logapp"})
		require.NoError(t, err)
		require.Len(t, result.Lines, 1)
		assert.True(t, strings.HasSuffix(result.Lines[0], errorAsLogged), result.Lines[0])
	})

	t.Run("journal", func(t *testing.T) {
		password := remembered(strconv.FormatInt(time.Now().UnixNano(), 10))
		stubJournal(t, `2026-08-04T09:00:00+0000 host agent[2]: {"sent":"`+password+`","device_key":`+password+"}\n"+
			"2026-08-04T09:00:01+0000 host dockerd[1]: "+errorWithToken+"\n")

		lines, err := readJournal(context.Background(), PlatformLogRequest{}, 10)
		require.NoError(t, err)
		assert.Equal(t, []string{
			`2026-08-04T09:00:00+0000 host agent[2]: {"sent":"[redacted]","device_key":` + password + "}",
			"2026-08-04T09:00:01+0000 host dockerd[1]: " + errorAsLogged,
		}, lines, "each line on its own")
	})
}

// A search looks through the lines as they are answered, so it finds only what
// they show.
func TestASearchFindsNoCredential(t *testing.T) {
	password := remembered("made-up-" + rand.Text())
	written := "sent " + password + " and " + madeUpToken

	for _, source := range []string{PlatformSourceHost, "backend"} {
		t.Run(source, func(t *testing.T) {
			lm, cont, _, _ := newTestManager(t)
			expectPlatform(cont, platformContainer("id-backend", "backend"))
			if source == PlatformSourceHost {
				stubJournal(t, "2026-08-04T09:00:00+0000 host dockerd[1]: "+written+"\n")
			} else {
				alwaysReturn(cont, "id-backend", "2026-08-04T09:00:00.000000000Z "+written+"\n")
			}
			for search, want := range map[string]int{
				"sent":                          1,
				redact.Mark:                     1,
				password:                        0,
				password[:12]:                   0,
				strings.ToLower(password[8:20]): 0,
				madeUpToken[:20]:                0,
			} {
				result, err := lm.QueryPlatformLogs(context.Background(), PlatformLogRequest{Source: source, Search: search})
				require.NoError(t, err)
				assert.Len(t, result.Lines, want, search)
				assert.NotContains(t, strings.Join(result.Lines, "\n"), password)
			}
		})
	}
}

func TestAgentLogHoldsNoCredentials(t *testing.T) {
	prevLogger, prevLevel := log.Logger, zerolog.GlobalLevel()
	t.Cleanup(func() {
		log.Logger = prevLogger
		zerolog.SetGlobalLevel(prevLevel)
	})

	path := filepath.Join(t.TempDir(), "device-agent.log")
	SetupLogger(&config.CommandLineArguments{LogFileLocation: path})
	log.Error().Err(fmt.Errorf("failed to load: %s", errorWithToken)).Msgf("load failed: %s", errorWithToken)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "load failed")
	assert.Equal(t, 2, strings.Count(string(data), "key="+redact.Mark), string(data))
	assert.NotContains(t, string(data), madeUpToken)
}

// Every line of the agent's log is JSON of its own, and QueryAgentLog reads it
// as such. With -prettyLogging the entry goes to a console first, which refuses
// anything else, and would then be missing in the file.
func TestAgentLogStaysStructured(t *testing.T) {
	prevLogger, prevLevel, prevStdout := log.Logger, zerolog.GlobalLevel(), os.Stdout
	t.Cleanup(func() {
		log.Logger = prevLogger
		zerolog.SetGlobalLevel(prevLevel)
		os.Stdout = prevStdout
	})

	for name, password := range map[string]string{
		"digits":     strconv.FormatInt(time.Now().UnixNano(), 10),
		"quotes":     `"made","up":` + rand.Text(),
		"backslash":  rand.Text() + `\`,
		"line break": rand.Text() + "\n" + rand.Text(),
	} {
		for _, pretty := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, pretty %t", name, pretty), func(t *testing.T) {
				remembered(password)
				dir := t.TempDir()
				console, err := os.Create(filepath.Join(dir, "console"))
				require.NoError(t, err)
				defer console.Close()
				os.Stdout = console

				path := filepath.Join(dir, "device-agent.log")
				SetupLogger(&config.CommandLineArguments{LogFileLocation: path, PrettyLogging: pretty})
				entry := log.Error().Str("sent", password).
					Interface("fields", map[string]any{"in": []string{password}})
				if number, err := strconv.ParseUint(password, 10, 64); err == nil {
					entry.Uint64("device_key", number)
				}
				entry.Err(fmt.Errorf("sent %q", password)).Msgf("sent %s, refused", password)

				data, err := os.ReadFile(path)
				require.NoError(t, err)
				lines := strings.Split(strings.TrimSpace(string(data)), "\n")
				require.Len(t, lines, 2, "the line of the start and this one")
				var line map[string]any
				require.NoError(t, json.Unmarshal([]byte(lines[1]), &line), lines[1])
				assert.Equal(t, "sent [redacted], refused", line["message"])
				assert.Equal(t, redact.Mark, line["sent"])
				assert.Equal(t, map[string]any{"in": []any{redact.Mark}}, line["fields"])
				assert.NotContains(t, line["error"], password)

				shown, err := os.ReadFile(console.Name())
				require.NoError(t, err)
				assert.Equal(t, pretty, strings.Contains(string(shown), "sent [redacted], refused"), string(shown))
			})
		}
	}
}

// The lines of the file pass through the package as well, those that are kept.
func TestQueryAgentLogRemovesCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device-agent.log")
	line := fmt.Sprintf(`{"level":"error","time":%q,"message":%q}`, time.Now().UTC().Format(time.RFC3339), errorWithToken)
	require.NoError(t, os.WriteFile(path, []byte(line+"\n"), 0o600))

	result, err := QueryAgentLog(AgentLogQuery{Path: path})
	require.NoError(t, err)
	require.Len(t, result.Lines, 1)
	assert.Contains(t, result.Lines[0], "key="+redact.Mark)
	assert.NotContains(t, result.Lines[0], madeUpToken)
}

func TestQueryAgentLogRedactsEveryLineItKeeps(t *testing.T) {
	password := remembered("made-up-" + rand.Text())
	path := filepath.Join(t.TempDir(), "device-agent.log")
	var file strings.Builder
	at := time.Now().UTC().Add(-time.Hour)
	for i := range 20 {
		fmt.Fprintf(&file, `{"level":"info","time":%q,"message":"line %d sent %s"}`+"\n",
			at.Add(time.Duration(i)*time.Second).Format(time.RFC3339), i, password)
	}
	file.WriteString("a line that is no JSON, " + madeUpToken + "\n")
	require.NoError(t, os.WriteFile(path, []byte(file.String()), 0o600))

	result, err := QueryAgentLog(AgentLogQuery{Path: path, Tail: 3})
	require.NoError(t, err)
	assert.True(t, result.Truncated)
	require.Len(t, result.Lines, 3)
	assert.Contains(t, result.Lines[0], "line 18 sent [redacted]")
	assert.Contains(t, result.Lines[1], "line 19 sent [redacted]")
	assert.Equal(t, "a line that is no JSON, [redacted]", result.Lines[2])
}
