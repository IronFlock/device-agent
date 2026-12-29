package messenger

import (
	"reagent/config"
	"regexp"
)

// timeZoneName is the shape of an IANA name. It becomes an argument of a
// command run as root and part of a path below zoneinfo, so nothing else is
// taken from the wire, whatever the backend checked. Whether the device knows
// the zone is for its system to say: Go cannot look one up on Windows.
var timeZoneName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9][A-Za-z0-9_+-]*){0,2}$`)

const maxTimeZoneName = 64

func isTimeZoneName(zone string) bool {
	return len(zone) <= maxTimeZoneName && timeZoneName.MatchString(zone)
}

// learnTimeZone applies the time zone a heartbeat reply names (`timeZone`) to
// cfg.TimeZone and reports whether that changed it. An answer without one
// (nobody set a zone, or a backend that knows none) changes nothing.
func learnTimeZone(cfg *config.ReswarmConfig, v any) bool {
	zone, ok := v.(string)
	if !ok || cfg == nil || !isTimeZoneName(zone) || cfg.TimeZone == zone {
		return false
	}
	cfg.TimeZone = zone
	return true
}
