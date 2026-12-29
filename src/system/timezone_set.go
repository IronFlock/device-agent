package system

import (
	"context"
	"errors"
	"fmt"
	"reagent/safe"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// setTimeZoneTimeout bounds one attempt to set the system's time zone.
const setTimeZoneTimeout = 20 * time.Second

// setTimeZoneRetry is how long a zone the system did not take is left alone
// before the next attempt: the platform names it at every heartbeat.
const setTimeZoneRetry = time.Hour

// errTimeZoneUnsupported is returned where the agent cannot set the system's
// time zone: on Windows and macOS, and without timedatectl (the agent's
// container image).
var errTimeZoneUnsupported = errors.New("the agent cannot set the time zone of this system")

// TimeZoneSetter sets the system to the time zone chosen in Studio.
type TimeZoneSetter struct {
	current func() string
	set     func(ctx context.Context, zone string) error
	now     func() time.Time

	mu      sync.Mutex
	running bool
	// refused is the zone the last attempt could not set, retryAt when it is
	// tried again.
	refused string
	retryAt time.Time
}

// NewTimeZoneSetter returns the setter of this device.
func NewTimeZoneSetter() *TimeZoneSetter {
	return &TimeZoneSetter{current: TimeZone, set: setTimeZone, now: time.Now}
}

// Want sets the system to zone unless it is set to it already. It returns at
// once: the work runs in the background, one attempt at a time, because the
// heartbeat calls it and the connection must not wait for the system. A
// failure costs only the setting. It is logged and tried again later.
func (s *TimeZoneSetter) Want(zone string) {
	current := s.current()

	s.mu.Lock()
	defer s.mu.Unlock()
	if zone == current || s.running || (zone == s.refused && s.now().Before(s.retryAt)) {
		return
	}
	s.running = true

	safe.Go(func() {
		err := errors.New("setting the time zone did not finish")
		// Deferred: a panic must not leave the setter running forever.
		defer func() { s.finished(zone, err) }()

		ctx, cancel := context.WithTimeout(context.Background(), setTimeZoneTimeout)
		defer cancel()
		err = s.set(ctx, zone)
		if got := s.current(); err == nil && got != zone {
			err = fmt.Errorf("the system says %q afterwards", got)
		}
	})
}

func (s *TimeZoneSetter) finished(zone string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = false

	if err == nil {
		s.refused = ""
		log.Info().Msgf("Set the time zone of the system to %s", zone)
		return
	}
	if s.refused != zone {
		if errors.Is(err, errTimeZoneUnsupported) {
			log.Info().Msgf("Apps get the time zone %s, the system keeps its own: %s", zone, err)
		} else {
			log.Warn().Err(err).Msgf("Failed to set the time zone of the system to %s", zone)
		}
	}
	s.refused = zone
	s.retryAt = s.now().Add(setTimeZoneRetry)
}
