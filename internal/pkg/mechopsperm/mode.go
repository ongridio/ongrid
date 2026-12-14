package mechopsperm

import (
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// Mode is the RBAC rollout stage (design §2.3 / §12.2).
//
// The three stages exist so that "close the wildcard hole" can be shipped
// without a flag day:
//
//	off     — the legacy decision path (casbin Enforce + roleFallback). This is
//	          the rollback stage: one env change, no code and no data movement.
//	shadow  — both paths are computed, the legacy answer is returned. Used for
//	          the two days before enforce to find out whose backfill was missed.
//	enforce — the new path is the only answer.
type Mode string

const (
	// ModeOff is the legacy decision path (and the rollback stage).
	ModeOff Mode = "off"
	// ModeShadow computes both paths, returns the old answer, logs the diff.
	ModeShadow Mode = "shadow"
	// ModeEnforce uses only the per-centre decision.
	ModeEnforce Mode = "enforce"
)

// EnvMode is the environment variable that selects the stage.
const EnvMode = "ONGRID_MECHOPS_RBAC_V2"

// modeTTL is how long a read of EnvMode is trusted. Five seconds matches the
// project's other hot-read settings: the point of the flag is that flipping it
// does not need a process restart, and five seconds is far below the time it
// takes an operator to notice the difference.
const modeTTL = 5 * time.Second

// ParseMode normalizes a raw env value. Anything unrecognised degrades to
// ModeOff — deliberately fail-safe: a typo in the flag must not silently open
// the new (stricter) path in production.
func ParseMode(raw string) Mode {
	switch Mode(strings.ToLower(strings.TrimSpace(raw))) {
	case ModeShadow:
		return ModeShadow
	case ModeEnforce:
		return ModeEnforce
	default:
		return ModeOff
	}
}

type modeEntry struct {
	at   time.Time
	mode Mode
}

var modeCache atomic.Pointer[modeEntry]

// CurrentMode resolves the stage from the environment, caching for modeTTL.
func CurrentMode() Mode {
	now := time.Now()
	if e := modeCache.Load(); e != nil && now.Sub(e.at) < modeTTL {
		return e.mode
	}
	m := ParseMode(os.Getenv(EnvMode))
	modeCache.Store(&modeEntry{at: now, mode: m})
	return m
}

// SetMode overrides the cached stage without touching the environment. It
// exists for tests and for a future settings hot-reload; production reads the
// environment through CurrentMode.
func SetMode(m Mode) {
	modeCache.Store(&modeEntry{at: time.Now(), mode: m})
}

// ResetModeCache drops the cached stage so the next CurrentMode re-reads the
// environment. Tests call it after os.Setenv.
func ResetModeCache() {
	modeCache.Store(nil)
}
