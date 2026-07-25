package shell

import (
	"os"
	"strconv"
	"time"
)

// Tunables, all read from the environment (the systemd unit is their source of truth) so a
// deployment can size them without a rebuild. Every one of them has a safe default, so an
// unset environment behaves sensibly.
//
//	REMSHEL_MAX_SESSIONS      persistent (tab) sessions a user may keep open   (default 8)
//	REMSHEL_MAX_EPHEMERAL     concurrent provider sessions per user, e.g. DevLab (default 4)
//	REMSHEL_SESSION_TTL       how long a DETACHED session stays alive          (default 30m)
//	REMSHEL_SCROLLBACK_BYTES  replay buffer per session, in bytes              (default 256 KiB)
//	REMSHEL_MAX_RECORD_BYTES  transcript cap per session, in bytes             (default 64 MiB)

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return def
}

func envBytes(key string, def int64) int64 {
	if v, err := strconv.ParseInt(os.Getenv(key), 10, 64); err == nil && v > 0 {
		return v
	}
	return def
}

// envDuration accepts any Go duration ("45m", "2h"). A value of 0 or less is invalid and
// falls back to the default: a session that never expires is not an option we offer.
func envDuration(key string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return def
}
