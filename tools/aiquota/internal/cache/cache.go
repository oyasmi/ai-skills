// Package cache throttles upstream provider queries. aiquota is invoked as a
// fresh process on every run (often several times a minute from an agent
// loop), so an in-memory cache would not help: the throttle has to survive
// across process invocations. Each provider gets its own small JSON file
// under the cache dir, guarded by an flock so concurrent aiquota processes
// share one query per provider per MinInterval instead of each hitting the
// upstream API.
package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/quota"
)

// MinInterval is the shortest gap allowed between two upstream queries for
// the same provider. Anything faster reuses the cached snapshot: repeated
// tool calls (e.g. from an agent re-checking quota every few seconds) must
// not translate 1:1 into upstream requests, or the server may flag it as abuse.
const MinInterval = 10 * time.Second

// Cache stores one entry per provider key under Dir.
type Cache struct {
	dir string
}

// New returns a Cache rooted at dir. An empty dir falls back to DefaultDir.
func New(dir string) *Cache {
	if dir == "" {
		dir = DefaultDir()
	}
	return &Cache{dir: dir}
}

// DefaultDir is $XDG_CACHE_HOME/aiquota (or the OS equivalent), overridable
// via AIQUOTA_CACHE_DIR for tests and unusual setups.
func DefaultDir() string {
	if env := os.Getenv("AIQUOTA_CACHE_DIR"); env != "" {
		return env
	}
	if d, err := os.UserCacheDir(); err == nil {
		return filepath.Join(d, "aiquota")
	}
	return filepath.Join(os.TempDir(), "aiquota-cache")
}

type entry struct {
	FetchedAt     time.Time      `json:"fetched_at"`
	CooldownUntil *time.Time     `json:"cooldown_until,omitempty"`
	Snapshot      quota.Snapshot `json:"snapshot"`
}

// Fetch returns key's snapshot, calling `fresh` only when:
//   - No active server-imposed 429 cooldown (`CooldownUntil`) is in effect
//     (cooldowns are respected even when `force` is true, matching QuotaList);
//   - And either `force` is set, the cached entry is missing/expired past
//     MinInterval, or any cached window has crossed its ResetAt timestamp.
//
// The read-decide-write cycle holds an exclusive flock on the cache file, so
// concurrent aiquota processes racing for the same provider are serialized.
//
// A non-cooldown StateError snapshot is never written to the cache: a transient
// upstream hiccup (network blip, 5xx) must not pin every caller to the same
// failure for the rest of MinInterval.
func (c *Cache) Fetch(key string, force bool, fresh func() quota.Snapshot) quota.Snapshot {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return fresh()
	}

	f, err := os.OpenFile(c.path(key), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fresh()
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fresh()
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)

	now := time.Now()
	var e entry
	if data, err := io.ReadAll(f); err == nil && len(data) > 0 {
		_ = json.Unmarshal(data, &e)
	}

	// Respect server-imposed 429 Retry-After cooldown even on --refresh.
	if e.CooldownUntil != nil && e.CooldownUntil.After(now) {
		return e.Snapshot
	}

	if !force && !e.FetchedAt.IsZero() && now.Sub(e.FetchedAt) < MinInterval && !crossedReset(e.Snapshot, now) {
		return e.Snapshot
	}

	snap := fresh()
	if snap.State == quota.StateError {
		if snap.RetryAfter != nil && snap.RetryAfter.After(now) {
			until := *snap.RetryAfter
			writeEntry(f, entry{FetchedAt: now, CooldownUntil: &until, Snapshot: snap})
		}
		return snap
	}
	writeEntry(f, entry{FetchedAt: now, Snapshot: snap})
	return snap
}

func crossedReset(snap quota.Snapshot, now time.Time) bool {
	for _, w := range snap.Windows {
		if w.ResetAt != nil && !w.ResetAt.After(now) {
			return true
		}
	}
	return false
}

func writeEntry(f *os.File, e entry) {
	data, err := json.Marshal(e)
	if err != nil {
		return
	}
	if _, err := f.Seek(0, 0); err != nil {
		return
	}
	if err := f.Truncate(0); err != nil {
		return
	}
	_, _ = f.Write(data)
}

func (c *Cache) path(id string) string {
	return filepath.Join(c.dir, safeName(id)+".json")
}

// safeName replaces path separators in provider IDs like "custom:my-id" so
// they can't escape the cache dir or collide with it as a literal name. Very
// long composite keys are hashed to keep filenames short and safe.
func safeName(id string) string {
	if len(id) > 96 {
		sum := sha256.Sum256([]byte(id))
		return "k_" + hex.EncodeToString(sum[:16])
	}
	out := make([]rune, 0, len(id))
	for _, r := range id {
		switch r {
		case '/', '\\', ':', '|', ' ':
			out = append(out, '_')
		default:
			out = append(out, r)
		}
	}
	return string(out)
}
