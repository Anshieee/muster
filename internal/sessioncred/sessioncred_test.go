package sessioncred

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/state"
)

// newTestStore opens a store over a fresh state directory.
func newTestStore(t *testing.T) (*Store, *state.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	s, err := Open(st)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s, st, dir
}

// recordFor returns the record holding p's file. The tests are in-package so
// they can reach the fields the ownership rules turn on.
func recordFor(t *testing.T, s *Store, p *Pending) *record {
	t.Helper()
	for _, r := range s.recs {
		if r.File == p.file {
			return r
		}
	}
	t.Fatalf("no record for file %q", p.file)
	return nil
}

// settled mints a credential for id and forces the state a listing would find:
// settled, with the given start time and claim time. The pending is returned so
// the caller can quote its token and path.
func settled(t *testing.T, s *Store, rt fleet.RuntimeId, id string, started *fleet.Timestamp, claimed time.Time) *Pending {
	t.Helper()
	p, err := s.Mint(rt)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := p.Bind(id); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	r := recordFor(t, s, p)
	r.open = false
	r.StartedAt = started
	r.ClaimedAt = claimed
	r.UpdatedAt = claimed
	p.done = true
	return p
}

func mustLookup(t *testing.T, s *Store, token string) Identity {
	t.Helper()
	id, ok := s.Lookup(token)
	if !ok {
		t.Fatalf("token %q not found", token)
	}
	return id
}

func mustNotLookup(t *testing.T, s *Store, token string) {
	t.Helper()
	if id, ok := s.Lookup(token); ok {
		t.Fatalf("token %q found as %+v, want not found", token, id)
	}
}

func TestMintBindLookup(t *testing.T) {
	s, _, _ := newTestStore(t)

	p, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if !IsToken(p.token) {
		t.Fatalf("minted token %q does not carry the session prefix", p.token)
	}
	mustNotLookup(t, s, p.token)

	// The file is owner-only and holds the token, and nothing else.
	if got := privfs.Check(p.Path()).Verdict; got != privfs.OwnerOnly {
		t.Fatalf("token file verdict = %v, want owner-only", got)
	}
	data, err := os.ReadFile(p.Path())
	if err != nil {
		t.Fatalf("reading token file: %v", err)
	}
	if string(data) != p.token {
		t.Fatalf("token file holds %q, want the minted token", string(data))
	}

	if err := p.Bind("alpha"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	id := mustLookup(t, s, p.token)
	if id.Runtime != "tmux" || id.ID != "alpha" {
		t.Fatalf("Lookup = %+v, want {tmux alpha}", id)
	}
}

func TestStateNeverHoldsTheToken(t *testing.T) {
	s, _, dir := newTestStore(t)
	p, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := p.Bind("alpha"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	p.Keep()

	raw, err := os.ReadFile(filepath.Join(dir, stateName+".json"))
	if err != nil {
		t.Fatalf("reading state document: %v", err)
	}
	if strings.Contains(string(raw), p.token) {
		t.Fatalf("state document holds the token:\n%s", raw)
	}
	// The hash is there, so the test is not passing by the document being empty.
	if !strings.Contains(string(raw), hashToken(p.token)) {
		t.Fatalf("state document does not hold the hash:\n%s", raw)
	}
}

func TestReopenKeepsBoundAndRemovesOrphans(t *testing.T) {
	s, st, _ := newTestStore(t)
	bound, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := bound.Bind("alpha"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	orphan, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	s2, err := Open(st)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, ok := s2.Lookup(bound.token); !ok {
		t.Fatalf("bound token not found after reopen")
	}
	if _, err := os.Stat(orphan.Path()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("orphan file still present: %v", err)
	}
	// A reopened record is settled, so it is a candidate for a later listing.
	if got := s2.PathFor("tmux", "alpha"); got != bound.Path() {
		t.Fatalf("PathFor after reopen = %q, want %q", got, bound.Path())
	}
}

func TestEndRemovesTokenAndFile(t *testing.T) {
	s, _, _ := newTestStore(t)
	p, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := p.Bind("alpha"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	p.Keep()

	s.End("tmux", "alpha", time.Now().Add(time.Second))
	mustNotLookup(t, s, p.token)
	if _, err := os.Stat(p.Path()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("token file still present after End: %v", err)
	}
}

func TestEndRemovesEveryMatchAtAnID(t *testing.T) {
	s, _, _ := newTestStore(t)
	rt := fleet.RuntimeId("tmux")

	// Two settled records at the same id, adjacent in the slice. Removing one
	// while ranging over the slice shifts the other into the space just read,
	// so a loop that removes as it goes steps over the second and leaves it
	// holding a token for a session that is gone.
	first := settled(t, s, rt, "foo", nil, time.Now().Add(-2*time.Second))
	second := settled(t, s, rt, "foo", nil, time.Now().Add(-time.Second))
	other := settled(t, s, rt, "bar", nil, time.Now().Add(-time.Second))

	s.End(rt, "foo", time.Now())

	mustNotLookup(t, s, first.token)
	mustNotLookup(t, s, second.token)
	mustLookup(t, s, other.token)
}

func TestRenameEndsEveryOtherHolderAtTheDestination(t *testing.T) {
	s, _, _ := newTestStore(t)
	rt := fleet.RuntimeId("tmux")
	l := time.Now()

	// Moving foo to bar ends the earlier holders of bar. Two of them are
	// adjacent in the slice, and both must go.
	moved := settled(t, s, rt, "foo", nil, l.Add(-time.Minute))
	barA := settled(t, s, rt, "bar", nil, l.Add(-time.Minute))
	barB := settled(t, s, rt, "bar", nil, l.Add(-time.Minute))

	s.Rename(rt, "foo", "bar", l)

	if id := mustLookup(t, s, moved.token); id.ID != "bar" {
		t.Fatalf("moved Lookup = %+v, want bar", id)
	}
	mustNotLookup(t, s, barA.token)
	mustNotLookup(t, s, barB.token)
}

func TestBindReportsAFailedSave(t *testing.T) {
	s, _, dir := newTestStore(t)
	p, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	// Block the state document with a directory where the file goes: the
	// atomic rename cannot replace it, so the write fails.
	if err := os.Mkdir(filepath.Join(dir, stateName+".json"), 0o700); err != nil {
		t.Fatalf("blocking the state document: %v", err)
	}
	if err := p.Bind("alpha"); err == nil {
		t.Fatal("Bind returned nil for a write that could not land")
	}
	// The record must not survive in memory either: a credential this process
	// accepts but a restart forgets is worse than a failed create.
	mustNotLookup(t, s, p.token)
	// The file is still the caller's to clear, and Drop does that.
	p.Drop()
	if _, err := os.Stat(p.Path()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("token file still present after Drop: %v", err)
	}
}

func TestDropAfterKeepIsANoOp(t *testing.T) {
	s, _, _ := newTestStore(t)
	p, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := p.Bind("alpha"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	p.Keep()
	p.Drop()

	mustLookup(t, s, p.token)
	if _, err := os.Stat(p.Path()); err != nil {
		t.Fatalf("token file gone after Drop following Keep: %v", err)
	}
}

func TestBindReplacesThePreviousHolderOfAnId(t *testing.T) {
	s, _, _ := newTestStore(t)
	old, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := old.Bind("alpha"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	old.Keep()

	// A second Bind on the same id touches no other record: the old holder is
	// still live, because the multiplexer has not accepted the new name.
	fresh, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := fresh.Bind("alpha"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	mustLookup(t, s, old.token)
	mustLookup(t, s, fresh.token)

	// Keep settles the name for the new holder and ends the earlier one.
	fresh.Keep()
	mustNotLookup(t, s, old.token)
	mustLookup(t, s, fresh.token)
}

func TestDroppedBindLeavesTheEarlierHolder(t *testing.T) {
	for _, order := range []string{"keep-first", "drop-first"} {
		t.Run(order, func(t *testing.T) {
			s, _, _ := newTestStore(t)
			first, err := s.Mint("tmux")
			if err != nil {
				t.Fatalf("Mint: %v", err)
			}
			if err := first.Bind("alpha"); err != nil {
				t.Fatalf("Bind: %v", err)
			}
			if order == "keep-first" {
				first.Keep()
			}

			second, err := s.Mint("tmux")
			if err != nil {
				t.Fatalf("Mint: %v", err)
			}
			if err := second.Bind("alpha"); err != nil {
				t.Fatalf("Bind: %v", err)
			}
			second.Drop()

			if order == "drop-first" {
				first.Keep()
			}

			mustLookup(t, s, first.token)
			mustNotLookup(t, s, second.token)
		})
	}
}

func TestEndSparesARecordClaimedLater(t *testing.T) {
	s, _, _ := newTestStore(t)
	early, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := early.Bind("alpha"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	early.Keep()

	at := time.Now()
	time.Sleep(2 * time.Millisecond)

	late, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := late.Bind("alpha"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	late.Keep()

	s.End("tmux", "alpha", at)
	mustNotLookup(t, s, early.token)
	mustLookup(t, s, late.token)
}

func TestEndRenameAndRetainLeaveAnOpenRecordAlone(t *testing.T) {
	s, _, _ := newTestStore(t)
	p, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := p.Bind("alpha"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	// Not kept: the create is still running.

	far := time.Now().Add(time.Hour)
	s.End("tmux", "alpha", far)
	s.Rename("tmux", "alpha", "beta", far)
	s.Retain("tmux", nil, far)

	id := mustLookup(t, s, p.token)
	if id.ID != "alpha" {
		t.Fatalf("Lookup = %+v, want the open record untouched at alpha", id)
	}
}

func TestRenameKeepsTheTokenAndPath(t *testing.T) {
	s, _, _ := newTestStore(t)
	p, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := p.Bind("foo"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	p.Keep()

	s.Rename("tmux", "foo", "bar", time.Now().Add(time.Second))

	id := mustLookup(t, s, p.token)
	if id.ID != "bar" {
		t.Fatalf("Lookup = %+v, want id bar", id)
	}
	if got := s.PathFor("tmux", "bar"); got != p.Path() {
		t.Fatalf("PathFor(bar) = %q, want %q", got, p.Path())
	}
	if got := s.PathFor("tmux", "foo"); got != "" {
		t.Fatalf("PathFor(foo) = %q, want empty", got)
	}
}

func TestRenameSparesARecordClaimedDuringIt(t *testing.T) {
	s, _, _ := newTestStore(t)
	rt := fleet.RuntimeId("tmux")
	l := time.Now()

	// Two records at foo: one claimed before the rename's time, one after. Only
	// the first is the rename's business.
	early := settled(t, s, rt, "foo", nil, l.Add(-time.Minute))
	late := settled(t, s, rt, "foo", nil, l.Add(time.Minute))
	// A record already live at the destination is ended only when the rename
	// actually moved something; this one is claimed before l, so it ends.
	dest := settled(t, s, rt, "bar", nil, l.Add(-time.Minute))

	s.Rename(rt, "foo", "bar", l)

	if id := mustLookup(t, s, early.token); id.ID != "bar" {
		t.Fatalf("early Lookup = %+v, want moved to bar", id)
	}
	if id := mustLookup(t, s, late.token); id.ID != "foo" {
		t.Fatalf("late Lookup = %+v, want spared at foo", id)
	}
	mustNotLookup(t, s, dest.token)
}

func TestRetain(t *testing.T) {
	rt := fleet.RuntimeId("tmux")

	t.Run("gone", func(t *testing.T) {
		s, _, _ := newTestStore(t)
		l := time.Now()
		start := l.Add(-time.Hour)
		p := settled(t, s, rt, "a", &start, l.Add(-time.Second))
		s.Retain(rt, nil, l)
		mustNotLookup(t, s, p.token)
	})

	t.Run("recycled id", func(t *testing.T) {
		s, _, _ := newTestStore(t)
		l := time.Now()
		old := l.Add(-time.Hour)
		now := l.Add(-time.Minute)
		p := settled(t, s, rt, "a", &old, l.Add(-time.Second))
		s.Retain(rt, []fleet.Session{{SessionRef: fleet.SessionRef{ID: "a"}, StartedAt: &now}}, l)
		mustNotLookup(t, s, p.token)
	})

	t.Run("unique move", func(t *testing.T) {
		s, _, _ := newTestStore(t)
		l := time.Now()
		start := l.Add(-time.Hour)
		p := settled(t, s, rt, "a", &start, l.Add(-time.Second))
		s.Retain(rt, []fleet.Session{{SessionRef: fleet.SessionRef{ID: "b"}, StartedAt: &start}}, l)
		if id := mustLookup(t, s, p.token); id.ID != "b" {
			t.Fatalf("Lookup = %+v, want moved to b", id)
		}
	})

	t.Run("no move onto a row that holds a record", func(t *testing.T) {
		s, _, _ := newTestStore(t)
		l := time.Now()
		start := l.Add(-time.Hour)
		p := settled(t, s, rt, "a", &start, l.Add(-time.Second))
		held := settled(t, s, rt, "b", &start, l.Add(-time.Second))
		s.Retain(rt, []fleet.Session{{SessionRef: fleet.SessionRef{ID: "b"}, StartedAt: &start}}, l)
		if id := mustLookup(t, s, p.token); id.ID != "a" {
			t.Fatalf("Lookup = %+v, want left at a", id)
		}
		mustLookup(t, s, held.token)
	})

	t.Run("two orphans and one candidate", func(t *testing.T) {
		s, _, _ := newTestStore(t)
		l := time.Now()
		start := l.Add(-time.Hour)
		p1 := settled(t, s, rt, "a", &start, l.Add(-time.Second))
		p2 := settled(t, s, rt, "c", &start, l.Add(-time.Second))
		s.Retain(rt, []fleet.Session{{SessionRef: fleet.SessionRef{ID: "b"}, StartedAt: &start}}, l)
		if id := mustLookup(t, s, p1.token); id.ID != "a" {
			t.Fatalf("Lookup p1 = %+v, want left at a", id)
		}
		if id := mustLookup(t, s, p2.token); id.ID != "c" {
			t.Fatalf("Lookup p2 = %+v, want left at c", id)
		}
	})

	t.Run("start-time backfill", func(t *testing.T) {
		s, _, _ := newTestStore(t)
		l := time.Now()
		start := l.Add(-time.Hour)
		p := settled(t, s, rt, "a", nil, l.Add(-time.Second))
		s.Retain(rt, []fleet.Session{{SessionRef: fleet.SessionRef{ID: "a"}, StartedAt: &start}}, l)
		if r := recordFor(t, s, p); r.StartedAt == nil || !r.StartedAt.Equal(start) {
			t.Fatalf("StartedAt = %v, want backfilled to %v", r.StartedAt, start)
		}
	})

	t.Run("claimed after the listing", func(t *testing.T) {
		s, _, _ := newTestStore(t)
		l := time.Now()
		start := l.Add(-time.Hour)
		p := settled(t, s, rt, "a", &start, l.Add(time.Second))
		s.Retain(rt, nil, l)
		mustLookup(t, s, p.token)
	})

	t.Run("bound before the listing, kept after it started", func(t *testing.T) {
		s, _, _ := newTestStore(t)
		p, err := s.Mint(rt)
		if err != nil {
			t.Fatalf("Mint: %v", err)
		}
		if err := p.Bind("a"); err != nil {
			t.Fatalf("Bind: %v", err)
		}
		listedAt := time.Now()
		time.Sleep(2 * time.Millisecond)
		p.Keep()
		s.Retain(rt, nil, listedAt)
		mustLookup(t, s, p.token)
	})

	t.Run("renamed after the listing: stays", func(t *testing.T) {
		s, _, _ := newTestStore(t)
		listedAt := time.Now()
		start := listedAt.Add(-time.Hour)
		// The rename reads its time before the driver renames, so at predates
		// the listing's snapshot; the bookkeeping runs after the snapshot is
		// taken. A record stamped at the earlier at would look older than the
		// listing and be moved back to the old id.
		at := listedAt.Add(-time.Second)
		p := settled(t, s, rt, "a", &start, listedAt.Add(-time.Minute))
		s.Rename(rt, "a", "b", at)
		// The listing still names a: it read the runtime before the rename
		// landed.
		s.Retain(rt, []fleet.Session{{SessionRef: fleet.SessionRef{ID: "a"}, StartedAt: &start}}, listedAt)
		if id := mustLookup(t, s, p.token); id.ID != "b" {
			t.Fatalf("Lookup = %+v, want left at b", id)
		}
	})
}

func TestCheckCallerEnvRefusesTheReservedName(t *testing.T) {
	if err := CheckCallerEnv(map[string]string{"PATH": "/bin"}); err != nil {
		t.Fatalf("CheckCallerEnv on an ordinary env: %v", err)
	}
	for _, name := range []string{EnvName, strings.ToLower(EnvName), "muster_session_token_file"} {
		err := CheckCallerEnv(map[string]string{name: "/somewhere"})
		if err == nil {
			t.Fatalf("CheckCallerEnv accepted %q", name)
		}
		if !strings.Contains(err.Error(), EnvName) {
			t.Fatalf("error %q does not name the variable", err)
		}
	}
}

func TestPurgeDropsRecordsAndFiles(t *testing.T) {
	s, st, dir := newTestStore(t)
	p, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := p.Bind("alpha"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	p.Keep()

	if err := Purge(st); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, tokenDirName)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("token dir still present after Purge: %v", err)
	}
	s2, err := Open(st)
	if err != nil {
		t.Fatalf("reopen after purge: %v", err)
	}
	mustNotLookup(t, s2, p.token)
}

func TestNilStoreIsANoOp(t *testing.T) {
	var s *Store
	p, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint on nil store: %v", err)
	}
	if p != nil {
		t.Fatalf("Mint on nil store returned %+v", p)
	}
	p.Path()
	p.Bind("alpha")
	p.Keep()
	p.Leave()
	p.Drop()
	s.Lookup("mstr-sess-anything")
	s.PathFor("tmux", "alpha")
	s.End("tmux", "alpha", time.Now())
	s.Rename("tmux", "a", "b", time.Now())
	s.Retain("tmux", nil, time.Now())
}

func TestTokenFileIsNotWorldReadableOnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode bits are not meaningful here")
	}
	s, _, _ := newTestStore(t)
	p, err := s.Mint("tmux")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	info, err := os.Stat(p.Path())
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
}

// muster #639: a runtime that names its session only after its process is up
// reads the token before Bind has run, so the token is known as minted and
// unbound until Bind, Keep, Leave or Drop.
func TestUnbound(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(st)
	if err != nil {
		t.Fatal(err)
	}
	for name, end := range map[string]func(*Pending){
		"bind":  func(p *Pending) { _ = p.Bind("s1") },
		"keep":  (*Pending).Keep,
		"leave": (*Pending).Leave,
		"drop":  (*Pending).Drop,
	} {
		p, err := s.Mint("fake")
		if err != nil {
			t.Fatal(err)
		}
		token, err := os.ReadFile(p.Path())
		if err != nil {
			t.Fatal(err)
		}
		if !s.Unbound(string(token)) {
			t.Fatalf("%s: a minted token is not known as unbound", name)
		}
		if _, ok := s.Lookup(string(token)); ok {
			t.Fatalf("%s: an unbound token resolved to a session", name)
		}
		end(p)
		if s.Unbound(string(token)) {
			t.Errorf("%s: the token is still unbound", name)
		}
	}
	var none *Store
	if s.Unbound("something-else") || none.Unbound(tokenPrefix+"x") {
		t.Error("a token that was never minted is known")
	}
}
