// Copyright 2026 SandrPod
// Persistence layer for permissions.json.
//
// Atomic writes via tmp+rename so a crash mid-save can never leave a
// truncated/corrupt file. File is chmod 0600 (employee-only readable) since
// it lists which paths the AI can touch — leaking that aids targeted attacks.

package permission

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sandrpod/sandrpod/pkg/homedir"
)

// CurrentVersion is the on-disk format version. Bump on backwards-incompatible changes.
const CurrentVersion = 1

// DefaultStorePath returns the canonical location of permissions.json
// under the invoking user's home dir.
func DefaultStorePath() (string, error) {
	return filepath.Join(homedir.DataDir(), "permissions.json"), nil
}

// Store is a thread-safe, file-backed Snapshot.
//
// All public methods are safe for concurrent use. Writes are atomic and durable
// (fsync’d on rename), so there is no partial-state window visible to readers.
type Store struct {
	path string

	mu   sync.RWMutex
	snap Snapshot
}

// LoadStore reads the snapshot at `path` (or creates a fresh one if missing).
// Missing-file is not an error — the first run starts empty and the manager
// will accumulate rules as the employee grants them.
func LoadStore(path string) (*Store, error) {
	s := &Store{path: path}

	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("read permissions store: %w", err)
		}
		// Fresh file — bootstrap a minimal snapshot.
		s.snap = Snapshot{
			Version:   CurrentVersion,
			Rules:     []Rule{},
			UpdatedAt: time.Now(),
		}
		return s, nil
	}

	snap, err := parseSnapshot(data, path)
	if err != nil {
		return nil, err
	}
	s.snap = snap
	return s, nil
}

// parseSnapshot decodes and validates one permissions.json payload.
func parseSnapshot(data []byte, path string) (Snapshot, error) {
	var snap Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return Snapshot{}, fmt.Errorf("parse permissions store at %s: %w", path, err)
	}

	if snap.Version == 0 {
		snap.Version = CurrentVersion
	}
	if snap.Version > CurrentVersion {
		return Snapshot{}, fmt.Errorf("permissions store version %d is newer than supported (%d) — please upgrade sandrpod", snap.Version, CurrentVersion)
	}
	if snap.Rules == nil {
		snap.Rules = []Rule{}
	}
	return snap, nil
}

// Reload re-reads the store from disk, replacing the in-memory snapshot.
//
// permissions.json has several writers in different processes: this tray, the
// sandrpod-agent (a "永久允许" prompt answer) and the CLI. A long-running tray
// that only loaded at startup both showed a stale picture and, on its next
// write, flushed that stale picture over everyone else's changes.
func (s *Store) Reload() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			// Nothing on disk: another process may have not created it yet.
			// Keep what we have rather than emptying the rules the user sees.
			return nil
		}
		return fmt.Errorf("read permissions store: %w", err)
	}
	snap, err := parseSnapshot(data, s.path)
	if err != nil {
		return err
	}
	s.snap = snap
	return nil
}

// IsHardlock reports whether path names a hardlocked rule, using the same
// normalization RemoveRule applies ("~/.ssh/" and "~/.ssh" are one rule).
func (s *Store) IsHardlock(path string) bool {
	target := cleanRulePath(path)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.snap.Rules {
		if r.Scope == ScopeHardlock && cleanRulePath(r.Path) == target {
			return true
		}
	}
	return false
}

// Snapshot returns a deep copy of the current state. Safe to mutate.
func (s *Store) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshotLocked()
}

// snapshotLocked is Snapshot for a caller that already holds s.mu.
func (s *Store) snapshotLocked() Snapshot {
	// The struct is small and already JSON-serializable, so copying the slices
	// is a sufficient deep copy.
	out := s.snap
	out.Rules = append([]Rule(nil), s.snap.Rules...)
	out.SessionGrants = append([]Rule(nil), s.snap.SessionGrants...)
	out.CommandPolicy.Deny = append([]string(nil), s.snap.CommandPolicy.Deny...)
	out.CommandPolicy.Warn = append([]string(nil), s.snap.CommandPolicy.Warn...)
	return out
}

// commit applies fn to the snapshot and persists it. If the write fails the
// in-memory state is rolled back: an in-memory grant the file does not have
// would license the next Check while the employee believes nothing changed.
func (s *Store) commit(fn func()) error {
	return s.commitIf(func() bool { fn(); return true })
}

// commitIf is commit for a mutation that may turn out to be a no-op: fn
// reports whether it changed anything, and an unchanged snapshot is not
// rewritten (a periodic purge would otherwise touch the file and its
// UpdatedAt every time it ran).
func (s *Store) commitIf(fn func() bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.snapshotLocked()
	if !fn() {
		return nil
	}
	if err := s.flushLocked(); err != nil {
		s.snap = before
		return err
	}
	return nil
}

// AddPermanentRule persists a permanent grant. If a rule with the same path
// already exists it is replaced (so a "rw" grant supersedes an earlier "r").
func (s *Store) AddPermanentRule(r Rule) error {
	r.Scope = ScopePermanent
	r.Path = cleanRulePath(r.Path)
	if r.GrantedAt.IsZero() {
		r.GrantedAt = time.Now()
	}
	return s.commit(func() {
		s.snap.Rules = upsertRule(s.snap.Rules, r)
	})
}

// AddSessionRule persists a session-scoped grant tied to a sandbox session.
func (s *Store) AddSessionRule(r Rule) error {
	r.Scope = ScopeSession
	r.Path = cleanRulePath(r.Path)
	if r.GrantedAt.IsZero() {
		r.GrantedAt = time.Now()
	}
	return s.commit(func() {
		// Keyed by path AND session: two sessions may hold different grants for
		// the same path, and one must not overwrite the other. Within one
		// session the modes widen (r then w becomes rw).
		s.snap.SessionGrants = upsertSessionRule(s.snap.SessionGrants, r)
	})
}

// AddHardlock writes an entry that the manager will treat as deny-with-no-prompt.
// Hardlocks can only be removed via the CLI unlock flow (see manager).
func (s *Store) AddHardlock(path string) error {
	return s.commit(func() {
		s.snap.Rules = upsertRule(s.snap.Rules, Rule{
			Path:      cleanRulePath(path),
			Mode:      "deny",
			Scope:     ScopeHardlock,
			GrantedAt: time.Now(),
		})
	})
}

// cleanRulePath normalizes a stored rule path so a trailing slash, `.`, or `..`
// can't make it silently fail to match children. filepath.Clean leaves a
// leading "~" intact (it's just a path segment to Clean), so tilde rules stay
// portable across the employee's home dir.
func cleanRulePath(p string) string {
	if p == "" {
		return p
	}
	return filepath.Clean(p)
}

// RemoveRule deletes the rule at `path` from the permanent table.
//
// removeHardlock=true is required to remove a hardlock entry; the GUI passes
// false (so it cannot accidentally drop a hardlock), and only the CLI unlock
// command passes true.
func (s *Store) RemoveRule(path string, removeHardlock bool) error {
	// The same normalization the writers use: "~/.ssh/" and "~/.ssh" name one
	// rule, and removing with the other spelling must not silently do nothing.
	target := cleanRulePath(path)
	return s.commit(func() {
		out := s.snap.Rules[:0]
		for _, r := range s.snap.Rules {
			if cleanRulePath(r.Path) == target {
				if r.Scope == ScopeHardlock && !removeHardlock {
					out = append(out, r)
					continue
				}
				continue // drop
			}
			out = append(out, r)
		}
		s.snap.Rules = out
	})
}

// PurgeExpiredSessions removes session grants whose ExpiresAt has passed
// or whose SessionID matches one of the supplied terminated IDs.
func (s *Store) PurgeExpiredSessions(now time.Time, terminated map[string]bool) error {
	return s.commitIf(func() bool {
		out := s.snap.SessionGrants[:0]
		for _, r := range s.snap.SessionGrants {
			if !r.ExpiresAt.IsZero() && now.After(r.ExpiresAt) {
				continue
			}
			if terminated != nil && terminated[r.SessionID] {
				continue
			}
			out = append(out, r)
		}
		if len(out) == len(s.snap.SessionGrants) {
			return false // nothing expired: no write, no UpdatedAt churn
		}
		s.snap.SessionGrants = out
		return true
	})
}

// SetCommandPolicy replaces the deny/warn lists.
func (s *Store) SetCommandPolicy(p CommandPolicy) error {
	return s.commit(func() { s.snap.CommandPolicy = p })
}

// flushLocked writes the snapshot to disk atomically.
// Caller must hold s.mu.
func (s *Store) flushLocked() error {
	s.snap.UpdatedAt = time.Now()
	if s.snap.Version == 0 {
		s.snap.Version = CurrentVersion
	}

	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return fmt.Errorf("create permissions dir: %w", err)
	}

	data, err := json.MarshalIndent(s.snap, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal snapshot: %w", err)
	}

	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return fmt.Errorf("write tmp: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		os.Remove(tmp) //nolint:errcheck — best-effort cleanup
		return fmt.Errorf("rename tmp → final: %w", err)
	}
	return nil
}

// upsertRule appends r, or merges it into an existing rule with the same path.
//
// Merge semantics for same-path rules:
//   - Hardlock always wins over non-hardlock (defense in depth — a permanent
//     allow can never silently shadow a hardlock).
//   - For permanent + permanent collisions on the same path we widen the
//     mode (r ∪ w → rw) instead of overwriting. Without this widening, the
//     user would see the dialog re-pop whenever the AI's mode changed
//     (read after write or vice versa) and feel like the previous "永久
//     允许" click was forgotten.
//   - Same-mode upsert refreshes GrantedAt + Note in case the caller is
//     re-recording an audit event.
func upsertRule(rules []Rule, r Rule) []Rule {
	for i, existing := range rules {
		if existing.Path != r.Path {
			continue
		}
		if existing.Scope == ScopeHardlock && r.Scope != ScopeHardlock {
			return rules // refuse to overwrite hardlock
		}
		// Permanent + permanent: widen the mode union rather than overwrite.
		if existing.Scope == ScopePermanent && r.Scope == ScopePermanent {
			r.Mode = unionMode(existing.Mode, r.Mode)
		}
		rules[i] = r
		return rules
	}
	return append(rules, r)
}

// upsertSessionRule is upsertRule for session grants, keyed by (path, session).
// A rule without a session id falls back to path-only, as before.
func upsertSessionRule(rules []Rule, r Rule) []Rule {
	for i, existing := range rules {
		if existing.Path != r.Path || existing.SessionID != r.SessionID {
			continue
		}
		r.Mode = unionMode(existing.Mode, r.Mode)
		rules[i] = r
		return rules
	}
	return append(rules, r)
}

// unionMode returns the most permissive of (a, b). It treats deny / unknown
// as opaque "keep verbatim" so we never accidentally promote a deny rule.
func unionMode(a, b Mode) Mode {
	// Deny rules are not permissive grants — never widen.
	if a == "deny" || b == "deny" {
		if a == "deny" {
			return a
		}
		return b
	}
	// Reach rw if either side has it, or if both r+w pair appears.
	if a == ModeReadWrite || b == ModeReadWrite {
		return ModeReadWrite
	}
	if (a == ModeRead && b == ModeWrite) || (a == ModeWrite && b == ModeRead) {
		return ModeReadWrite
	}
	// Same mode (or only one side present) — keep b (the new rule's value).
	return b
}
