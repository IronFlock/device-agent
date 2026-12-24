package system

import (
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// maxTimeZoneLinks bounds the links followed from /etc/localtime.
const maxTimeZoneLinks = 8

// maxTimeZoneFileSize bounds what is read of /etc/timezone, which holds one name.
const maxTimeZoneFileSize = 256

// TimeZone returns the IANA name of the device's time zone ("Europe/Berlin"),
// or "" when the device does not tell it: a zone file copied to /etc/localtime
// carries no name, and Windows names its zones differently. A device nobody
// set up usually says UTC.
//
// It reads the zone at every call, so a changed one is seen without a restart
// of the agent. An agent in a container sees the container's zone files, not
// the device's; the agent image has none.
func TimeZone() string {
	return timeZoneBelow("/")
}

// timeZoneBelow is TimeZone for the system files below root (tests pass a
// temporary directory).
func timeZoneBelow(root string) string {
	if name := localtimeZone(root); isTimeZoneName(name) {
		return name
	}
	if name := timezoneFileZone(root); isTimeZoneName(name) {
		return name
	}
	return ""
}

// timezoneFileZone returns the content of /etc/timezone, "" when there is none.
// Only a regular file is opened: opening a named pipe waits for a writer, and
// the start of the app would wait with it.
func timezoneFileZone(root string) string {
	file := filepath.Join(root, "/etc/timezone")
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(file)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	content, err := io.ReadAll(io.LimitReader(f, maxTimeZoneFileSize))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(content))
}

// localtimeZone returns the zone /etc/localtime links to, "" when it is no
// link into a zoneinfo directory. An image with a read-only root may link it
// to a writable place first, so the links are followed one by one. The first
// one into zoneinfo has the name the device was set to: a zone file can itself
// be a link to the zone it is an alias of.
func localtimeZone(root string) string {
	link := "/etc/localtime"
	for range maxTimeZoneLinks {
		target, err := os.Readlink(filepath.Join(root, link))
		if err != nil {
			return ""
		}
		if !path.IsAbs(target) {
			target = path.Join(path.Dir(link), target)
		}
		link = path.Clean(target)

		if _, name, found := strings.Cut(link, "/zoneinfo/"); found {
			// posix/ and right/ hold the same zones without and with leap
			// seconds.
			name = strings.TrimPrefix(name, "posix/")
			return strings.TrimPrefix(name, "right/")
		}
	}
	return ""
}

// isTimeZoneName reports whether name is a zone an app can look up. Go takes
// "" and "Local" for zones of its own, and zoneinfo directories have two files
// that name no zone.
func isTimeZoneName(name string) bool {
	switch name {
	case "", "Local", "localtime", "posixrules":
		return false
	}
	_, err := time.LoadLocation(name)
	return err == nil
}
