package system

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// setTimeZone sets the system's time zone through systemd, which changes
// /etc/localtime (and /etc/timezone on Debian) and tells the running services.
func setTimeZone(ctx context.Context, zone string) error {
	timedatectl, err := exec.LookPath("timedatectl")
	if errors.Is(err, exec.ErrNotFound) {
		return errTimeZoneUnsupported
	}
	if err != nil {
		return err
	}

	cmd := exec.CommandContext(ctx, timedatectl, "--no-ask-password", "set-timezone", zone) //nolint:gosec // G204: fixed command; zone has the shape of an IANA name (messenger.isTimeZoneName)
	cmd.WaitDelay = time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("timedatectl: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
