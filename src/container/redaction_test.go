package container

import (
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"reagent/common"
	"reagent/redact"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// madeUpToken has the form of a signed token; its signature signs nothing.
const madeUpToken = "eyJ" + "hbGciOiJSUzI1NiJ9" + "." + "eyJjYWxsZXIiOiJub2JvZHkifQ" + "." + "bm90LWEtc2lnbmF0dXJl"

// What Compose prints goes to the app's log and, shortened, into the error of
// a failed command. A credential is removed from both, also where the
// shortened line would have ended within it.
func TestComposeOutputHoldsNoCredentials(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the compose CLI stub is a POSIX shell script")
	}

	for name, padding := range map[string]int{
		"a short line": 0,
		"a line that is cut within the credential": composeLineMaxBytes - len("Error Get https://files.test/part?key=") - 30,
	} {
		t.Run(name, func(t *testing.T) {
			line := strings.Repeat("x", padding) + "Error Get https://files.test/part?key=" + madeUpToken + "&number=1: EOF"
			c := newFakeComposeCompose(t, "echo '"+line+"'; exit 1")

			output, cmd, err := c.Push("/tmp/does-not-matter.yml")
			require.NoError(t, err)
			var lines []string
			for text := range output {
				lines = append(lines, text)
			}
			assert.Equal(t, []string{strings.ReplaceAll(line, madeUpToken, redact.Mark)}, lines)

			err = cmd.Wait()
			var composeErr *ComposeError
			require.ErrorAs(t, err, &composeErr)
			assert.Contains(t, err.Error(), "key="+redact.Mark)
			assert.NotContains(t, err.Error(), "eyJ")
		})
	}
}

// A password has no form it could be found by, so what is given to Docker to
// sign in with is known to the log from then on.
func TestCredentialsGivenToDockerAreRemovedFromLogs(t *testing.T) {
	engine := func(t *testing.T) *Docker {
		return fakeEngine(t, `{"Version":"28.5.2","Os":"linux","Arch":"arm64"}`, `{}`,
			func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPost {
					return false
				}
				_, _ = io.WriteString(w, `{"status":"done"}`+"\n")
				return true
			})
	}

	for name, use := range map[string]func(t *testing.T, password string){
		"login": func(t *testing.T, password string) {
			fakeDockerLogin(t, "unauthorized")
			t.Setenv("DOCKER_CONFIG", t.TempDir())
			err := (&Docker{}).HandleRegistryLogins(map[string]common.DockerCredential{
				"registry.test": {Username: "someone", Password: password},
			})
			require.Error(t, err)
		},
		"pull": func(t *testing.T, password string) {
			stream, err := engine(t).Pull(context.Background(), "registry.test/apps/x:1",
				PullOptions{AuthConfig: AuthConfig{Username: "someone", Password: password}})
			require.NoError(t, err)
			require.NoError(t, stream.Close())
		},
		"push": func(t *testing.T, password string) {
			stream, err := engine(t).Push(context.Background(), "registry.test/apps/x:1",
				PushOptions{AuthConfig: AuthConfig{Username: "someone", Password: password}})
			require.NoError(t, err)
			require.NoError(t, stream.Close())
		},
	} {
		t.Run(name, func(t *testing.T) {
			password := "made-up-" + rand.Text() // new in each run: it stays remembered
			line := "sign-in of someone with " + password + " refused"
			require.Equal(t, line, redact.String(line), "not known before")

			use(t, password)

			assert.Equal(t, "sign-in of someone with "+redact.Mark+" refused", redact.String(line))
		})
	}
}
