package messenger

import (
	"os"
	"path/filepath"
	"reagent/common"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateRemoteDeviceStatus_TimeZone(t *testing.T) {
	t.Run("saves the zone of the reply and applies it at every heartbeat", func(t *testing.T) {
		cfg := testConfig()
		flock := filepath.Join(t.TempDir(), "device.flock")
		cfg.CommandLineArguments.ConfigFileLocation = flock
		session, client := newHeartbeatSession(t, cfg)
		var applied []string
		session.SetTimeZoneFuncs(func() string { return "Etc/UTC" }, func(zone string) { applied = append(applied, zone) })
		client.SetCallResult(heartbeatResult(map[string]any{"timeZone": "Europe/Berlin"}))

		require.NoError(t, session.UpdateRemoteDeviceStatus(CONNECTED))
		assert.Equal(t, "Europe/Berlin", cfg.WantedTimeZone())
		assert.Equal(t, "Europe/Berlin", readFlock(t, flock).TimeZone)

		require.NoError(t, os.Remove(flock))
		require.NoError(t, session.UpdateRemoteDeviceStatus(CONNECTED))
		assert.Equal(t, []string{"Europe/Berlin", "Europe/Berlin"}, applied)
		assert.NoFileExists(t, flock, "an unchanged zone is not saved again")
	})

	t.Run("a reply without a zone leaves the device's alone", func(t *testing.T) {
		cfg := testConfig()
		cfg.ReswarmConfig.TimeZone = "Asia/Tokyo"
		session, client := newHeartbeatSession(t, cfg)
		session.SetTimeZoneFuncs(func() string { return "" }, func(zone string) { t.Errorf("applied %q", zone) })

		for _, reply := range []map[string]any{
			{},
			{"timeZone": nil},
			{"timeZone": ""},
			{"timeZone": 7},
			{"timeZone": "--help"},
			{"timeZone": "../../etc/passwd"},
			{"timeZone": "Europe/../../x"},
			{"timeZone": "Europe/Berlin\nx"},
			{"timeZone": "Europe/Berlin;reboot"},
			{"timeZone": strings.Repeat("a", 65)},
		} {
			client.SetCallResult(heartbeatResult(reply))
			require.NoError(t, session.UpdateRemoteDeviceStatus(CONNECTED))
			assert.Equal(t, "Asia/Tokyo", cfg.WantedTimeZone(), "%v", reply)
		}
	})

	t.Run("reports the zone the system has, inside stats", func(t *testing.T) {
		session, client := newHeartbeatSession(t, testConfig())
		stats := func() common.Dict {
			require.NoError(t, session.UpdateRemoteDeviceStatus(CONNECTED))
			payload, ok := client.LastCallArgs()[0].(common.Dict)
			require.True(t, ok)
			stats, ok := payload["stats"].(common.Dict)
			require.True(t, ok)
			return stats
		}

		assert.NotContains(t, stats(), "time_zone", "not wired")
		zone := "Europe/Berlin"
		session.SetTimeZoneFuncs(func() string { return zone }, func(string) {})
		assert.Equal(t, "Europe/Berlin", stats()["time_zone"])
		zone = ""
		assert.NotContains(t, stats(), "time_zone", "a system that does not tell")
	})
}

func TestIsTimeZoneName(t *testing.T) {
	for _, zone := range []string{"UTC", "Etc/GMT+3", "Etc/GMT-14", "Europe/Berlin", "America/Argentina/Buenos_Aires", "America/Port-au-Prince"} {
		assert.True(t, isTimeZoneName(zone), zone)
	}
}
