//go:build !linux

package system

import "context"

// setTimeZone changes nothing: Windows names its zones differently, and a Mac
// is a developer's machine.
func setTimeZone(context.Context, string) error {
	return errTimeZoneUnsupported
}
