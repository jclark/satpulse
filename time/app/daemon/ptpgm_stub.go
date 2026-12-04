//go:build !linux

package daemon

import (
	"context"
	"errors"
	"log/slog"
)

// runPTPServer fails: PTP server mode needs Linux hardware packet timestamping.
func runPTPServer(ctx context.Context, lg *slog.Logger, cfg *Config) error {
	return errors.New("PTP server mode is not supported on this platform")
}
