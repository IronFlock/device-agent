package system

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// fakeZone is a system whose zone can be set.
type fakeZone struct {
	mu    sync.Mutex
	zone  string
	calls []string
	err   error
	deaf  bool // takes the call and stays as it is
	clock time.Time
	hold  chan struct{} // when set, set waits for it
	panic bool
}

func (f *fakeZone) setter() *TimeZoneSetter {
	return &TimeZoneSetter{
		current: func() string {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.zone
		},
		set: func(_ context.Context, zone string) error {
			if f.hold != nil {
				<-f.hold
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			f.calls = append(f.calls, zone)
			if f.panic {
				panic("no dbus")
			}
			if f.err == nil && !f.deaf {
				f.zone = zone
			}
			return f.err
		},
		now: func() time.Time {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.clock
		},
	}
}

func (f *fakeZone) attempts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (s *TimeZoneSetter) idle(t *testing.T) {
	t.Helper()
	assert.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.running
	}, 5*time.Second, time.Millisecond)
}

func TestTimeZoneSetter(t *testing.T) {
	want := func(t *testing.T, s *TimeZoneSetter, zone string) {
		t.Helper()
		s.Want(zone)
		s.idle(t)
	}

	t.Run("sets a zone the system does not have, once", func(t *testing.T) {
		f := &fakeZone{zone: "Etc/UTC"}
		s := f.setter()
		want(t, s, "Europe/Berlin")
		want(t, s, "Europe/Berlin")
		assert.Equal(t, []string{"Europe/Berlin"}, f.attempts())
	})

	t.Run("sets it again when the system lost it", func(t *testing.T) {
		f := &fakeZone{zone: "Etc/UTC"}
		s := f.setter()
		want(t, s, "Europe/Berlin")
		f.mu.Lock()
		f.zone = "Etc/UTC"
		f.mu.Unlock()
		want(t, s, "Europe/Berlin")
		assert.Len(t, f.attempts(), 2)
	})

	for name, f := range map[string]*fakeZone{
		"refused":           {zone: "Etc/UTC", err: errors.New("no such zone")},
		"without an effect": {zone: "Etc/UTC", deaf: true},
		"in a panic":        {zone: "Etc/UTC", panic: true},
	} {
		t.Run("an attempt that ends "+name+" waits an hour, another zone does not", func(t *testing.T) {
			s := f.setter()
			want(t, s, "Europe/Kyiv")
			want(t, s, "Europe/Kyiv")
			assert.Equal(t, []string{"Europe/Kyiv"}, f.attempts())

			want(t, s, "Europe/Kiev")
			assert.Equal(t, []string{"Europe/Kyiv", "Europe/Kiev"}, f.attempts())

			f.mu.Lock()
			f.clock = f.clock.Add(setTimeZoneRetry)
			f.mu.Unlock()
			want(t, s, "Europe/Kiev")
			assert.Len(t, f.attempts(), 3)
		})
	}

	t.Run("a system that hangs holds up nobody and is asked once", func(t *testing.T) {
		f := &fakeZone{zone: "Etc/UTC", hold: make(chan struct{})}
		s := f.setter()
		returned := make(chan struct{})
		go func() {
			for range 5 {
				s.Want("Europe/Berlin")
			}
			close(returned)
		}()
		select {
		case <-returned:
		case <-time.After(5 * time.Second):
			t.Fatal("Want waited for the system")
		}
		close(f.hold)
		s.idle(t)
		assert.Equal(t, []string{"Europe/Berlin"}, f.attempts())
	})
}
