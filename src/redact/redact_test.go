package redact

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Made up, of the form of a signed token.
const (
	header    = "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9"
	payload   = "eyJjYWxsZXJfYXV0aGlkIjo3LCJpYXQiOjEsImV4cCI6Mn0"
	signature = "c2lnbmF0dXJl-c2lnbmF0dXJl_c2lnbmF0dXJl"
	token     = header + "." + payload + "." + signature
)

func forget(t *testing.T) {
	t.Helper()
	reset := func() {
		secretsMutex.Lock()
		defer secretsMutex.Unlock()
		secrets = nil
		needles.Store(nil)
	}
	reset()
	t.Cleanup(reset)
}

func TestStringRemovesCredentialsByTheirForm(t *testing.T) {
	forget(t)

	for name, tc := range map[string]struct{ in, want string }{
		"token in the query of an address": {
			`Get "https://files.example.com/part?key=` + token + `&path=a%2Fb&number=1": EOF`,
			`Get "https://files.example.com/part?key=[redacted]&path=a%2Fb&number=1": EOF`,
		},
		"twice in a JSON message": {
			`{"errorDetail":{"message":"Get \"https://files.example.com/part?key=` + token + `\u0026number=1\": EOF"},"error":"Get \"https://files.example.com/part?key=` + token + `\u0026number=1\": EOF"}`,
			`{"errorDetail":{"message":"Get \"https://files.example.com/part?key=[redacted]\u0026number=1\": EOF"},"error":"Get \"https://files.example.com/part?key=[redacted]\u0026number=1\": EOF"}`,
		},
		"token at the end of a sentence":     {"sent " + token + ".", "sent [redacted]."},
		"token cut off in its payload":       {"a=" + header + "." + payload[:20] + "…", "a=[redacted]…"},
		"user and password":                  {"cloning https://bob:s3cret@git.example.com/x.git", "cloning https://[redacted]@git.example.com/x.git"},
		"password with an @":                 {"https://bob:s3@cret@git.example.com/x", "https://[redacted]@git.example.com/x"},
		"password escaped as JSON":           {`"https://bob:s3\u0026cret@git.example.com/x"`, `"https://[redacted]@git.example.com/x"`},
		"password without a user":            {"redis://:s3cret@cache:6379/0", "redis://[redacted]@cache:6379/0"},
		"token as the user name":             {"https://abcdefghij0123456789abcd@git.example.com/x", "https://[redacted]@git.example.com/x"},
		"two addresses":                      {"amqp://a:b@one,amqp://c:d@two", "amqp://[redacted]@one,amqp://[redacted]@two"},
		"redacted already stays as it is":    {"https://[redacted]@git.example.com/x?a=[redacted]", "https://[redacted]@git.example.com/x?a=[redacted]"},
		"token of a user with an empty name": {"https://:" + token + "@git.example.com/x", "https://[redacted]@git.example.com/x"},
	} {
		t.Run(name, func(t *testing.T) {
			got := String(tc.in)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, got, String(got), "a second time changes nothing")
		})
	}
}

// A user and a password, or Docker's JSON object with both, as base64.
func TestStringRemovesASignInWrittenAsBase64(t *testing.T) {
	forget(t)

	pair := base64.StdEncoding.EncodeToString([]byte("bob:pass"))
	padded := base64.StdEncoding.EncodeToString([]byte("robert:pass"))
	require.True(t, strings.HasSuffix(padded, "="), padded)
	withToken := base64.StdEncoding.EncodeToString([]byte(token + ":x"))
	docker := base64.URLEncoding.EncodeToString([]byte(`{"username":"bob","password":"p?>~","serveraddress":"registry.example.com"}`))

	for name, tc := range map[string]struct{ in, want string }{
		"a header":                      {"> Authorization: Basic " + pair, "> Authorization: Basic [redacted]"},
		"in lower case, padded":         {"authorization: basic " + padded + "\r", "authorization: basic [redacted]\r"},
		"in capitals":                   {"HTTP_AUTHORIZATION: Basic " + pair, "HTTP_AUTHORIZATION: Basic [redacted]"},
		"all in capitals":               {"AUTHORIZATION: BASIC " + padded, "AUTHORIZATION: BASIC [redacted]"},
		"of a proxy":                    {"Proxy-Authorization: Basic " + padded + ", retried", "Proxy-Authorization: Basic [redacted], retried"},
		"a token as the user":           {"Authorization: Basic " + withToken, "Authorization: Basic [redacted]"},
		"cut off":                       {"Authorization: Basic " + padded[:len(padded)-4] + "…", "Authorization: Basic [redacted]…"},
		"without a password":            {"Authorization: Basic " + base64.RawStdEncoding.EncodeToString([]byte("bob:")), "Authorization: Basic [redacted]"},
		"a header in JSON":              {`{"Authorization":"Basic ` + padded + `","a":1}`, `{"Authorization":"Basic [redacted]","a":1}`},
		"a header in JSON, as a list":   {`{"Authorization": ["Basic ` + pair + `"]}`, `{"Authorization": ["Basic [redacted]"]}`},
		"a header in JSON in a string":  {`{"message":"{\"Authorization\":\"Basic ` + padded + `\"}"}`, `{"message":"{\"Authorization\":\"Basic [redacted]\"}"}`},
		"a header as Go prints it":      {"map[Accept:[*/*] Authorization:[Basic " + pair + "]]", "map[Accept:[*/*] Authorization:[Basic [redacted]]]"},
		"a header given to a command":   {"curl -H 'Authorization: Basic " + pair + "' https://a", "curl -H 'Authorization: Basic [redacted]' https://a"},
		"Docker's header":               {"X-Registry-Auth: " + docker, "X-Registry-Auth: [redacted]"},
		"Docker's header, cut off":      {"x-registry-auth: " + docker[:50], "x-registry-auth: [redacted]"},
		"Docker's header in JSON":       {`{"X-Registry-Auth":["` + docker + `"]}`, `{"X-Registry-Auth":["[redacted]"]}`},
		"Docker's config.json":          {`{"auths":{"r.example.com":{"auth":"` + pair + `"}}}`, `{"auths":{"r.example.com":{"auth":"[redacted]"}}}`},
		"Docker's config.json, a line":  {"\t\t\"auth\": \"" + padded + `"`, "\t\t\"auth\": \"[redacted]\""},
		"Docker's config.json, escaped": {`{"message":"{\"auth\": \"` + padded + `\"}"}`, `{"message":"{\"auth\": \"[redacted]\"}"}`},
		"as Python prints it":           {"{'auth': '" + pair + "'}", "{'auth': '[redacted]'}"},
	} {
		t.Run(name, func(t *testing.T) {
			got := String(tc.in)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, got, String(got), "a second time changes nothing")
		})
	}
}

func TestStringKeepsOrdinaryOutput(t *testing.T) {
	forget(t)
	Remember("bob", "a-remembered-password")

	for _, line := range []string{
		"",
		"v2: digest: sha256:80c585d17acc3443423a5d19df72b5e72723b6f5c2dc16ff65b932accc86ba7d size: 1234",
		`{"status":"Pushing","progressDetail":{"current":512,"total":2048},"progress":"[=>  ]","id":"6770298d5957"}`,
		`{"aux":{"Tag":"1.0.0","Digest":"sha256:80c585d17acc3443423a5d19df72b5e72723b6f5c2dc16ff65b932accc86ba7d","Size":1234}}`,
		"#5 [internal] load metadata for docker-image://alpine:3@sha256:80c585d17acc3443423a5d19df72b5e72723b6f5c2dc16ff65b932accc86ba7d",
		"FROM registry.example.com:5000/apps/prod_amd64_7_x:1.0@sha256:80c585d17acc3443423a5d19df72b5e72723b6f5c2dc16ff65b932accc86ba7d",
		"HEAD is now at 3a4509c1f0e2b7d6a5c4b3a2918070605040302f Fix the build",
		"added ssh://git@git.example.com/x.git for bob@example.com",
		"Listening on http://0.0.0.0:8080, questions to bob@example.com",
		"npm notice integrity sha512-eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9kQ==",
		"unauthorized: authentication required",
		// base64, a digest and a commit in other places
		"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk",
		`{"data":"` + base64.StdEncoding.EncodeToString([]byte("key: value")) + `","author":"bob"}`,
		"config " + base64.StdEncoding.EncodeToString([]byte(`{"a":"b","c":{"d":[1,2,3]}}`)),
		"eyJ is how a token begins, " + header + " is only its header",
		"integrity sha256-" + base64.StdEncoding.EncodeToString([]byte("0123456789:bcdef0123456789abcdef")),
		"auth: 3a4509c1f0e2b7d6a5c4b3a2918070605040302f, Authorization: 80c585d17acc3443423a5d19df72b5e7",
		// the words of a sign-in, without one
		`WWW-Authenticate: Basic realm="registry"`,
		"Authorization: Basic realm, Authorization: Basic authentication is required",
		"Authorization: Bearer or Basic",
		`{"auth":"required"} {"auth":"optional"} {"auth":"password"} {"auth":"scram-sha-256"} {"auth":"disabled"} {"auth":true}`,
		"X-Registry-Auth: missing",
		"Login Succeeded for bob",
	} {
		assert.Equal(t, line, String(line))
	}
}

func TestRemember(t *testing.T) {
	t.Run("in every form a line can hold it", func(t *testing.T) {
		forget(t)
		password := `p&ss "w<rd/12`
		Remember("bob", password)

		inJSON, err := json.Marshal(password)
		require.NoError(t, err)
		for _, written := range []string{password, "p%26ss+%22w%3Crd%2F12", "p&ss%20%22w%3Crd%2F12", strings.Trim(string(inJSON), `"`), `p&ss \"w<rd/12`} {
			assert.Equal(t, "bob: [redacted]!", String("bob: "+written+"!"), written)
		}
	})

	t.Run("a password that contains another", func(t *testing.T) {
		forget(t)
		Remember("", "password-no-1")
		Remember("", "password-no-1-longer")
		Remember("", "password-no-1")
		assert.Equal(t, "[redacted] [redacted]", String("password-no-1-longer password-no-1"))
	})

	t.Run("a user name only where it is as long as a token", func(t *testing.T) {
		forget(t)
		opaque := strings.Repeat("t0ken", 10)
		Remember(opaque, "")
		Remember("name-of-the-team", "")
		assert.Equal(t, "[redacted] name-of-the-team", String(opaque+" name-of-the-team"))
	})

	t.Run("a short password is a word of other lines", func(t *testing.T) {
		for _, password := range []string{"nginx", "postgres", "registry", "container", "12345678", "ironflock-1"} {
			forget(t)
			Remember("bob", password)
			line := `{"device_key":12345678,"caller":"container/docker.go:1","message":"pulling registry.example.com/ironflock-1/postgres:17, nginx"}`
			assert.Equal(t, line, String(line), password)

			// Where its place says what it is, it is removed all the same.
			assert.Equal(t, "https://[redacted]@r.example.com/", String("https://bob:"+password+"@r.example.com/"))
			assert.Equal(t, "Authorization: Basic [redacted]",
				String("Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte("bob:"+password))))
		}
	})

	t.Run("only as a word of its own", func(t *testing.T) {
		forget(t)
		Remember("bob", "registry-proxy")
		Remember("bob", "wörterbuch-ä")
		for in, want := range map[string]string{
			"registry-proxy":                  "[redacted]",
			"password=registry-proxy, ok":     "password=[redacted], ok",
			"PASSWORD_registry-proxy.":        "PASSWORD_[redacted].",
			"registry-proxy registry-proxy":   "[redacted] [redacted]",
			"xregistry-proxy registry-proxy":  "xregistry-proxy [redacted]",
			"registry-proxy2 registry-proxys": "registry-proxy2 registry-proxys",
			"2registry-proxy éregistry-proxy": "2registry-proxy éregistry-proxy",
			"registry-proxyé":                 "registry-proxyé",
			"das wörterbuch-ä, wörterbuch-äs": "das [redacted], wörterbuch-äs",
			// The last letter of an escape is no letter of the text.
			`failed: "sent\nregistry-proxy"`:     `failed: "sent\n[redacted]"`,
			`a=1\u0026b=\u003dregistry-proxy`:    `a=1\u0026b=\u003d[redacted]`,
			"password%3Dregistry-proxy%26a":      "password%3D[redacted]%26a",
			"\x1b[31mregistry-proxy\x1b[0m":      "\x1b[31m[redacted]\x1b[0m",
			`"\u001b[1;31mregistry-proxy\u001b[`: `"\u001b[1;31m[redacted]\u001b[`,
		} {
			assert.Equal(t, want, String(in), in)
		}
	})

	t.Run("bounded, and tokens do not push passwords out", func(t *testing.T) {
		forget(t)
		Remember("", "the-first-password")
		for i := range 10 * maxSecrets {
			Remember(fmt.Sprintf("%s.%s.signature%d", header, payload, i), "another-password")
		}
		assert.Len(t, secrets, 2)
		for i := range 2 * maxSecrets {
			Remember("", fmt.Sprintf("password-%06d", i))
		}
		assert.Len(t, secrets, maxSecrets)
		assert.Equal(t, Mark, String(fmt.Sprintf("password-%06d", 2*maxSecrets-1)))
	})

	t.Run("while other goroutines redact", func(t *testing.T) {
		forget(t)
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(2)
			go func() {
				defer wg.Done()
				Remember("", fmt.Sprintf("password-of-%d", i))
			}()
			go func() {
				defer wg.Done()
				for range 100 {
					String("a line of " + token)
				}
			}()
		}
		wg.Wait()
		assert.Equal(t, "[redacted] [redacted]", String("password-of-0 password-of-7"))
	})
}

// Whatever a credential looks like, a structured line stays one: a reader that
// cannot parse it loses the whole line.
func TestStringKeepsAStructuredLineValid(t *testing.T) {
	for name, tc := range map[string]struct{ password, in, want string }{
		"digits, as a number and as a string": {
			"123456789012",
			`{"level":"info","device_key":123456789012,"message":"key 123456789012"}`,
			`{"level":"info","device_key":123456789012,"message":"key [redacted]"}`,
		},
		"quotes, a comma and a colon": {
			`x","message":"y`,
			`{"level":"x","message":"y","error":"sent x\",\"message\":\"y"}`,
			`{"level":"x","message":"y","error":"sent [redacted]"}`,
		},
		"a backslash at its end": {
			`ends-with-one\`,
			`{"message":"sent ends-with-one\\"}`,
			`{"message":"sent [redacted]"}`,
		},
		"at the start of a line in a string": {
			"registry-proxy",
			`{"stream":"\nregistry-proxy\tregistry-proxy\r\n"}`,
			`{"stream":"\n[redacted]\t[redacted]\r\n"}`,
		},
		"as a key": {
			"registry-proxy",
			`{"registry-proxy":{"a":[1,"registry-proxy"]}}`,
			`{"[redacted]":{"a":[1,"[redacted]"]}}`,
		},
		"behind a time and a name": {
			"123456789012",
			`2026-08-04T09:00:00Z web-1 | 123456789012 {"pid":123456789012,"a":"123456789012"}`,
			`2026-08-04T09:00:00Z web-1 | [redacted] {"pid":123456789012,"a":"[redacted]"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			forget(t)
			Remember("bob", tc.password)
			got := String(tc.in)
			assert.Equal(t, tc.want, got)
			assert.True(t, json.Valid([]byte(got[strings.IndexByte(got, '{'):])), got)
			assert.Equal(t, got, String(got), "a second time changes nothing")
		})
	}

	t.Run("a line that only looks like one", func(t *testing.T) {
		forget(t)
		Remember("bob", "123456789012")
		assert.Equal(t, `{"a": [redacted], ...`, String(`{"a": 123456789012, ...`))
		assert.Equal(t, "[redacted]", String("123456789012"))
	})
}

func TestWriter(t *testing.T) {
	forget(t)
	var out bytes.Buffer
	line := `{"level":"error","error":"Get \"https://a/part?key=` + token + `\": EOF"}` + "\n"

	n, err := Writer(&out).Write([]byte(line))

	require.NoError(t, err)
	assert.Equal(t, len(line), n, "the writer has taken the whole entry")
	assert.Equal(t, `{"level":"error","error":"Get \"https://a/part?key=[redacted]\": EOF"}`+"\n", out.String())
}

// streamed is text as the messages of a build, cut at the given places.
func streamed(t *testing.T, text string, cuts ...int) []string {
	t.Helper()
	var messages []string
	start := 0
	for _, cut := range append(cuts, len(text)) {
		if cut == start {
			continue
		}
		message, err := json.Marshal(map[string]string{"stream": text[start:cut]})
		require.NoError(t, err)
		messages = append(messages, string(message))
		start = cut
	}
	return messages
}

func logged(t *testing.T, messages []string) (lines []string, text string) {
	t.Helper()
	var output Output
	for _, message := range messages {
		lines = append(lines, output.Next(message)...)
	}
	lines = append(lines, output.Rest()...)
	for _, line := range lines {
		var message struct{ Stream string }
		require.NoError(t, json.Unmarshal([]byte(line), &message), line)
		text += message.Stream
	}
	return lines, text
}

// Wherever a build's output is cut into messages, no part of a credential is
// logged, and nothing else is lost.
func TestOutputAcrossMessages(t *testing.T) {
	forget(t)
	Remember("bob", "a-remembered-password")

	for _, secret := range []string{
		token,
		"a-remembered-password",
		"https://bob:s3cret@git.example.com/x",
		"https://bob:s3@cret@git.example.com",
		"Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("robert:s3cret")),
		"HTTP_AUTHORIZATION: Basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cret")),
		`{"Proxy-Authorization": ["basic ` + base64.StdEncoding.EncodeToString([]byte("bob:s3cret")) + `"]}`,
		"X-Registry-Auth: " + base64.URLEncoding.EncodeToString([]byte(`{"username":"bob","password":"s3cret"}`)),
		`{"auths":{"r.example.com":{"auth": "` + base64.StdEncoding.EncodeToString([]byte("robert:s3cret")) + `"}}}`,
	} {
		text := "Step 3/4 : RUN x\nusing " + secret + " now\ndone\n"
		want := String(text)
		require.NotEqual(t, text, want)
		for first := range len(text) {
			lines, got := logged(t, streamed(t, text, first))
			require.Equal(t, want, got, "cut at %d: %q", first, lines)
			_, got = logged(t, streamed(t, text, first, min(first+3, len(text))))
			require.Equal(t, want, got, "cut at %d and three later", first)
		}
	}
}

func TestOutputHoldsBackOnlyWhatMayBeACredential(t *testing.T) {
	forget(t)

	t.Run("a progress without line breaks is logged as it comes", func(t *testing.T) {
		var output Output
		for _, message := range []string{`{"stream":"....."}`, `{"stream":" 10%"}`, `{"stream":" done"}`, `{"stream":" ["}`, `{"stream":"\n"}`, `{"aux":{"ID":"sha256:80c5"}}`} {
			assert.Equal(t, []string{message}, output.Next(message))
		}
		assert.Empty(t, output.Rest())
	})

	t.Run("an address the build ends with is not lost", func(t *testing.T) {
		var output Output
		assert.Empty(t, output.Next(`{"stream":"see https://example.com"}`))
		assert.Equal(t, []string{`{"stream":"see https://example.com"}`}, output.Rest())
		assert.Empty(t, output.Rest())
	})

	t.Run("a held line comes before the error that follows", func(t *testing.T) {
		var output Output
		assert.Equal(t, []string{`{"stream":"one\n"}`}, output.Next(`{"stream":"one\nsee https://example.com"}`))
		assert.Equal(t, []string{`{"stream":"see https://example.com"}`, `{"error":"x"}`}, output.Next(`{"error":"x"}`))
	})

	t.Run("a progress behind an address is logged as it comes", func(t *testing.T) {
		var output Output
		for _, message := range []string{
			`{"stream":"Downloading https://example.com/file.bin"}`,
			`{"stream":"loading docker.io/library/alpine:3@sha256:80c5"}`,
			`{"stream":"Authorization: none, "}`,
		} {
			assert.Equal(t, []string{message}, output.Next(message))
			for range 1000 {
				require.Equal(t, []string{`{"stream":"."}`}, output.Next(`{"stream":"."}`))
			}
		}
		assert.Empty(t, output.Rest())
	})

	t.Run("an address is held until its host has ended", func(t *testing.T) {
		var output Output
		assert.Empty(t, output.Next(`{"stream":"GET https://"}`))
		assert.Empty(t, output.Next(`{"stream":"example.com:443"}`))
		assert.Equal(t, []string{`{"stream":"GET https://example.com:443/v1"}`}, output.Next(`{"stream":"/v1"}`))
		assert.Equal(t, []string{`{"stream":"."}`}, output.Next(`{"stream":"."}`))
	})

	t.Run("only the last message of a progress waits, as a password can begin like it", func(t *testing.T) {
		Remember("", ".secret-password")
		defer forget(t)
		var output Output
		assert.Empty(t, output.Next(`{"stream":"."}`))
		for range 1000 {
			require.Equal(t, []string{`{"stream":"."}`}, output.Next(`{"stream":"."}`))
		}
		assert.Equal(t, []string{`{"stream":". done"}`}, output.Next(`{"stream":" done"}`))
	})

	t.Run("a line without an end is not held forever", func(t *testing.T) {
		var output Output
		lines := output.Next(`{"stream":"https://` + strings.Repeat("a", maxHeldOutput) + `"}`)
		assert.Len(t, lines, 1)
		assert.Empty(t, output.held)
	})
}

func BenchmarkString(b *testing.B) {
	Remember("bob", "a-remembered-password")
	Remember("eve", "another-remembered-password")
	for name, line := range map[string]string{
		"progress": `{"status":"Pushing","progressDetail":{"current":512,"total":2048},"progress":"[=>  ]","id":"6770298d5957"}`,
		"http":     "2026-12-22T10:00:00Z INFO GET http://10.0.0.4:8080/api/v1/values?tag=DB10 user=bob@example.com status=200 in 12ms",
		"address":  "#12 3.401 Get:7 http://deb.example.org/debian bookworm/main amd64 libc6 amd64 2.36-9 [2757 kB]",
		"token":    `Get "https://files.example.com/part?key=` + token + `&number=1": EOF`,
		"entry":    `{"level":"info","caller":"container/docker.go:690","time":"2026-12-22T10:00:00+01:00","message":"pulling registry.example.com/a:1"}`,
		"user":     "2026-12-22T10:00:00Z INFO GET http://10.0.0.4:8080/api/v1/values?tag=DB10 user authenticated status=200 in 12ms",
		"password": `{"level":"error","time":"2026-12-22T10:00:00+01:00","message":"sent a-remembered-password"}`,
		"1MiB":     strings.Repeat("a.b-c://d:e ", 1<<20/12),
	} {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(line)))
			b.ReportAllocs()
			for b.Loop() {
				String(line)
			}
		})
	}
}
