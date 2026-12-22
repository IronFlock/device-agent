package system

import (
	"path/filepath"
	"strings"
	"testing"

	"reagent/common"
	"reagent/config"
	"reagent/messenger/topics"
	"reagent/testutil/builders"
	"reagent/testutil/fakes"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetEnv(t *testing.T) {
	const key = "REAGENT_TEST_ENV_VAR_XYZ"

	t.Run("returns value when set", func(t *testing.T) {
		t.Setenv(key, "hello")
		assert.Equal(t, "hello", GetEnv(key))
		assert.Equal(t, "hello", GetEnv(key, "fallback"))
	})

	t.Run("returns default when unset", func(t *testing.T) {
		// Ensure unset for this subtest.
		t.Setenv(key, "")
		assert.Equal(t, "fallback", GetEnv(key, "fallback"))
	})

	t.Run("returns empty string when unset and no default", func(t *testing.T) {
		t.Setenv(key, "")
		assert.Equal(t, "", GetEnv(key))
	})

	t.Run("uses first default only", func(t *testing.T) {
		t.Setenv(key, "")
		assert.Equal(t, "first", GetEnv(key, "first", "second"))
	})

	t.Run("set value wins over default", func(t *testing.T) {
		t.Setenv(key, "actual")
		assert.Equal(t, "actual", GetEnv(key, "fallback"))
	})
}

func TestGetEnvironment(t *testing.T) {
	newCfg := func(env, endpoint string) *config.Config {
		return &config.Config{
			ReswarmConfig: &config.ReswarmConfig{
				Environment:       env,
				DeviceEndpointURL: endpoint,
			},
		}
	}

	tests := []struct {
		name     string
		env      string
		endpoint string
		want     string
	}{
		{
			name:     "explicit environment wins over endpoint",
			env:      "production",
			endpoint: "wss://cbw.datapods.example/ws",
			want:     "production",
		},
		{
			name:     "explicit environment is returned verbatim",
			env:      "staging",
			endpoint: "",
			want:     "staging",
		},
		{
			name:     "datapods endpoint maps to test",
			env:      "",
			endpoint: "wss://cbw.datapods.io/ws-re-dev",
			want:     "test",
		},
		{
			name:     "record-evolution endpoint maps to production",
			env:      "",
			endpoint: "wss://cbw.record-evolution.com/ws-re-dev",
			want:     "production",
		},
		{
			name:     "unknown endpoint falls back to local",
			env:      "",
			endpoint: "ws://localhost:8080/ws",
			want:     "local",
		},
		{
			name:     "empty env and empty endpoint falls back to local",
			env:      "",
			endpoint: "",
			want:     "local",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GetEnvironment(newCfg(tt.env, tt.endpoint))
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCompareVersion(t *testing.T) {
	// compareVersion does not read any System fields; a zero value is enough.
	sys := &System{}

	tests := []struct {
		name       string
		current    string
		latest     string
		wantUpdate bool
		wantErr    bool
	}{
		{
			name:       "newer patch should update",
			current:    "1.2.3",
			latest:     "1.2.4",
			wantUpdate: true,
		},
		{
			name:       "newer minor should update",
			current:    "1.2.3",
			latest:     "1.3.0",
			wantUpdate: true,
		},
		{
			name:       "equal version should not update",
			current:    "1.2.3",
			latest:     "1.2.3",
			wantUpdate: false,
		},
		{
			name:       "older version should not update",
			current:    "1.2.3",
			latest:     "1.2.2",
			wantUpdate: false,
		},
		{
			name:    "invalid current version errors",
			current: "not-a-version",
			latest:  "1.0.0",
			wantErr: true,
		},
		{
			name:    "invalid latest version errors",
			current: "1.0.0",
			latest:  "not-a-version",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shouldUpdate, _, err := sys.compareVersion(tt.current, tt.latest)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantUpdate, shouldUpdate)
		})
	}
}

func TestUpdateDeviceConfig(t *testing.T) {
	base := func() *DeviceConfig {
		return &DeviceConfig{
			BootConfig:        "boot",
			Cmdline:           "cmd",
			NetworkInterfaces: "net",
		}
	}

	t.Run("the log says which files differ, not what is in them", func(t *testing.T) {
		prevLogger, prevLevel := log.Logger, zerolog.GlobalLevel()
		t.Cleanup(func() {
			log.Logger = prevLogger
			zerolog.SetGlobalLevel(prevLevel)
		})
		var out strings.Builder
		log.Logger = zerolog.New(&out)
		zerolog.SetGlobalLevel(zerolog.DebugLevel)

		newConf := base()
		newConf.NetworkInterfaces = "wpa-psk made-up"
		_, err := UpdateDeviceConfig(base(), newConf)
		require.NoError(t, err)
		assert.Contains(t, out.String(), `"boot_config":false,"cmdline":false,"network_interfaces":true`)
		assert.NotContains(t, out.String(), "made-up")
	})

	t.Run("identical config reports no update", func(t *testing.T) {
		updated, err := UpdateDeviceConfig(base(), base())
		require.NoError(t, err)
		assert.False(t, updated)
	})

	t.Run("changed boot config reports update", func(t *testing.T) {
		newConf := base()
		newConf.BootConfig = "boot-changed"
		updated, err := UpdateDeviceConfig(base(), newConf)
		require.NoError(t, err)
		assert.True(t, updated)
	})

	t.Run("changed cmdline reports update", func(t *testing.T) {
		newConf := base()
		newConf.Cmdline = "cmd-changed"
		updated, err := UpdateDeviceConfig(base(), newConf)
		require.NoError(t, err)
		assert.True(t, updated)
	})

	t.Run("changed network interfaces reports update", func(t *testing.T) {
		newConf := base()
		newConf.NetworkInterfaces = "net-changed"
		updated, err := UpdateDeviceConfig(base(), newConf)
		require.NoError(t, err)
		assert.True(t, updated)
	})
}

func TestBuildDeviceConfigFromPayload(t *testing.T) {
	validPayload := func() *common.Result {
		return &common.Result{
			Arguments: []interface{}{
				[]interface{}{
					map[string]interface{}{
						"boot_config":        "the-boot-config",
						"cmdline":            "the-cmdline",
						"network_interfaces": "the-network-interfaces",
					},
				},
			},
		}
	}

	t.Run("parses a well-formed payload", func(t *testing.T) {
		conf, err := buildDeviceConfigFromPayload(validPayload())
		require.NoError(t, err)
		assert.Equal(t, "the-boot-config", conf.BootConfig)
		assert.Equal(t, "the-cmdline", conf.Cmdline)
		assert.Equal(t, "the-network-interfaces", conf.NetworkInterfaces)
	})

	t.Run("errors when outer argument is not an array", func(t *testing.T) {
		res := &common.Result{Arguments: []interface{}{"not-an-array"}}
		_, err := buildDeviceConfigFromPayload(res)
		require.Error(t, err)
	})

	t.Run("errors when inner element is not a map", func(t *testing.T) {
		res := &common.Result{Arguments: []interface{}{[]interface{}{"not-a-map"}}}
		_, err := buildDeviceConfigFromPayload(res)
		require.Error(t, err)
	})

	t.Run("errors when boot_config missing", func(t *testing.T) {
		res := validPayload()
		inner := res.Arguments[0].([]interface{})[0].(map[string]interface{})
		delete(inner, "boot_config")
		_, err := buildDeviceConfigFromPayload(res)
		require.Error(t, err)
	})

	t.Run("errors when cmdline has wrong type", func(t *testing.T) {
		res := validPayload()
		inner := res.Arguments[0].([]interface{})[0].(map[string]interface{})
		inner["cmdline"] = 123
		_, err := buildDeviceConfigFromPayload(res)
		require.Error(t, err)
	})

	t.Run("errors when network_interfaces missing", func(t *testing.T) {
		res := validPayload()
		inner := res.Arguments[0].([]interface{})[0].(map[string]interface{})
		delete(inner, "network_interfaces")
		_, err := buildDeviceConfigFromPayload(res)
		require.Error(t, err)
	})
}

// buildBinaryDownloadURL is the single source of truth for the OTA path
// layout. The frpc sub-bucket ("re-agent/frpc") must resolve under the same
// re-agent route the appliance registry-proxy already forwards.
func TestBuildBinaryDownloadURL(t *testing.T) {
	base := "https://storage.googleapis.com"

	// agent binary, linux
	got := buildBinaryDownloadURL(base, "re-agent", "linux", "amd64", "0.18.20", "reagent")
	if want := base + "/re-agent/linux/amd64/0.18.20/reagent"; got != want {
		t.Fatalf("agent linux URL = %q, want %q", got, want)
	}

	// agent binary, windows (.exe appended)
	got = buildBinaryDownloadURL(base, "re-agent", "windows", "amd64", "0.18.20", "reagent")
	if want := base + "/re-agent/windows/amd64/0.18.20/reagent.exe"; got != want {
		t.Fatalf("agent windows URL = %q, want %q", got, want)
	}

	// frpc rides the re-agent bucket via the /frpc sub-path so the appliance
	// /dl/re-agent/* proxy covers it with no route change.
	got = buildBinaryDownloadURL(base, "re-agent/frpc", "windows", "amd64", "0.70.0", "frpc")
	if want := base + "/re-agent/frpc/windows/amd64/0.70.0/frpc.exe"; got != want {
		t.Fatalf("frpc windows URL = %q, want %q", got, want)
	}
}

// A device moved to another project must pick the new swarm_key up on its very
// first metadata refresh and report the change, because its WAMP authid
// ("<swarm_key>-<device_key>") is negotiated per connection and every
// device-scoped backend write is keyed on swarm_key. Missing the change strands
// the device: it keeps addressing the project it just left.
func TestUpdateDeviceMetadataDetectsProjectTransfer(t *testing.T) {
	metadata := func(swarmKey interface{}) common.Result {
		return common.Result{Arguments: []interface{}{map[string]interface{}{
			"device_key":  uint64(1),
			"swarm_key":   swarmKey,
			"device_name": "test-device",
			"swarm_name":  "new-project",
			"ownername":   "someone",
		}}}
	}

	newSystem := func(t *testing.T, res common.Result) (*System, *fakes.Messenger, *config.Config) {
		t.Helper()
		cfg := builders.NewTestConfigBuilder().WithSwarmKey(7).WithDeviceKey(1).Build()
		// Persisting is part of the refresh; point it at a throwaway file.
		cfg.CommandLineArguments.ConfigFileLocation = filepath.Join(t.TempDir(), "device.flock")

		msg := fakes.NewMessengerWithConfig(cfg)
		msg.SetCallResponse(string(topics.GetDeviceMetadata), res, nil)

		sys := New(cfg, msg)
		return &sys, msg, cfg
	}

	t.Run("reports the change and persists the new project", func(t *testing.T) {
		sys, _, cfg := newSystem(t, metadata(uint64(42)))

		changed, err := sys.UpdateDeviceMetadata()
		require.NoError(t, err)
		assert.True(t, changed, "a different swarm_key must be reported so the caller reconnects")
		assert.Equal(t, 42, cfg.ReswarmConfig.SwarmKey)
		assert.Equal(t, "new-project", cfg.ReswarmConfig.SwarmName)

		reloaded, err := config.LoadReswarmConfig(cfg.CommandLineArguments.ConfigFileLocation)
		require.NoError(t, err)
		assert.Equal(t, 42, reloaded.SwarmKey, "the new project must survive an agent restart")
	})

	t.Run("unchanged project does not force a reconnect", func(t *testing.T) {
		sys, _, cfg := newSystem(t, metadata(uint64(7)))

		changed, err := sys.UpdateDeviceMetadata()
		require.NoError(t, err)
		assert.False(t, changed)
		assert.Equal(t, 7, cfg.ReswarmConfig.SwarmKey)
	})

	// Which numeric type a swarm_key arrives as depends on the negotiated
	// serializer. Asserting one concrete type silently skipped the transfer.
	for _, tc := range []struct {
		name     string
		swarmKey interface{}
	}{
		{"uint64", uint64(42)},
		{"int64", int64(42)},
		{"float64", float64(42)},
		{"int", 42},
	} {
		t.Run("accepts swarm_key as "+tc.name, func(t *testing.T) {
			sys, _, cfg := newSystem(t, metadata(tc.swarmKey))

			changed, err := sys.UpdateDeviceMetadata()
			require.NoError(t, err)
			assert.True(t, changed)
			assert.Equal(t, 42, cfg.ReswarmConfig.SwarmKey)
		})
	}

	t.Run("rejects a non-numeric swarm_key without touching the config", func(t *testing.T) {
		sys, _, cfg := newSystem(t, metadata("not-a-number-at-all"))

		changed, err := sys.UpdateDeviceMetadata()
		require.Error(t, err)
		assert.False(t, changed)
		assert.Equal(t, 7, cfg.ReswarmConfig.SwarmKey)
	})
}
