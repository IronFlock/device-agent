// Package testlog lets a test read what is logged through the global logger.
//
// Assigning log.Logger inside a test races with goroutines an earlier test left
// behind (a crash loop sleeping out its backoff, say) that log at that moment.
// So the logger is set once, before the tests run, and a test switches only
// where its lines go.
package testlog

import (
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

type output struct {
	mu      sync.Mutex
	console zerolog.ConsoleWriter
	capture *strings.Builder
}

func (o *output) Write(line []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.capture != nil {
		return o.capture.Write(line)
	}
	return o.console.Write(line)
}

var out = &output{console: zerolog.ConsoleWriter{Out: os.Stdout, TimeFormat: "2006-01-02 15:04:05"}}

// Install points the global logger here. Call it from TestMain.
func Install() {
	log.Logger = log.Output(out)
}

// Capture collects the lines logged from now to the end of the test, as JSON,
// and returns a function that reads them.
func Capture(t *testing.T) func() string {
	t.Helper()
	lines := &strings.Builder{}
	set := func(capture *strings.Builder) {
		out.mu.Lock()
		defer out.mu.Unlock()
		out.capture = capture
	}
	set(lines)
	t.Cleanup(func() { set(nil) })

	return func() string {
		out.mu.Lock()
		defer out.mu.Unlock()
		return lines.String()
	}
}
