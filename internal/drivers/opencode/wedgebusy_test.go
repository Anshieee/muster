package opencode

import (
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #596: a runtime that answers nothing and writes nothing but is using CPU is
// busy, not stuck. These tests move the driver's clock and the runtime's CPU time
// together, so "a share of a core over the silence" is exactly what they say it is.

// cpuMeter is a process's CPU time, set by the test.
type cpuMeter struct {
	mu  sync.Mutex
	cpu time.Duration
}

func (m *cpuMeter) set(d time.Duration) { m.mu.Lock(); m.cpu = d; m.mu.Unlock() }
func (m *cpuMeter) read(int) (time.Duration, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cpu, true
}

// silentRound moves the clock by step, sets the runtime's CPU time, and has one read
// run out of time.
func silentRound(t *testing.T, d *Driver, clock *parkClock, m *cpuMeter, ref fleet.SessionRef, step, cpu time.Duration) {
	t.Helper()
	clock.advance(step)
	m.set(cpu)
	timedOutRead(t, d, ref)
}

func busyWedgeDriver(t *testing.T) (*Driver, *parkClock, *parkLog, *cpuMeter) {
	t.Helper()
	m := &cpuMeter{}
	d, clock, sink, _ := newWedgeDriver(t, withCPU(m.read))
	shortWedge(d)
	d.wedgeBusySpan = 60 * time.Second
	return d, clock, sink, m
}

func TestWedgeBusy_ASilentRuntimeUsingAFullCoreIsLeftAloneUntilTheBusySpan(t *testing.T) {
	d, clock, sink, m := busyWedgeDriver(t)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)
	old := known.srv
	hangServer(t, known.cwd, old)

	// Silent for 55 s of the driver's clock while using one core: past the span that
	// decided before (10 s here), short of the busy span (60 s).
	m.set(0)
	timedOutRead(t, d, sess.SessionRef)
	var spent time.Duration
	for i := 0; i < 5; i++ {
		spent += 11 * time.Second
		silentRound(t, d, clock, m, sess.SessionRef, 11*time.Second, spent)
	}
	neverReplaced(t, d, sess.ID, old)
	if !sink.has("answers nothing") || !sink.has("but is busy") {
		t.Errorf("the log never said a silent runtime was left alone for being busy: %q", sink.lines)
	}

	// Past the busy span it is stopped however busy: a runaway loop is silent too.
	spent += 11 * time.Second
	silentRound(t, d, clock, m, sess.SessionRef, 11*time.Second, spent)
	replacedBy(t, d, sess.ID, old)
	waitForLine(t, sink, "replaced the runtime of session "+sess.ID)
	if !sink.has("cpu 100% over the last") {
		t.Errorf("the cause does not carry the CPU over the silence: %q", sink.lines)
	}
}

func TestWedgeBusy_ASilentRuntimeUsingNoCPUIsReplacedAtTheOldThreshold(t *testing.T) {
	d, clock, _, m := busyWedgeDriver(t)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)
	old := known.srv
	hangServer(t, known.cwd, old)

	// A process that has used hours of CPU over its life and none since: the figure a
	// lifetime average would have dressed up as a few percent says nothing here.
	m.set(3 * time.Hour)
	timedOutRead(t, d, sess.SessionRef)
	silentRound(t, d, clock, m, sess.SessionRef, 11*time.Second, 3*time.Hour)
	replacedBy(t, d, sess.ID, old)
}

func TestWedgeBusy_ARuntimeThatWasBusyAndWentQuietIsReplacedOnceTheWindowShowsIt(t *testing.T) {
	d, clock, _, m := busyWedgeDriver(t)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)
	old := known.srv
	hangServer(t, known.cwd, old)

	m.set(0)
	timedOutRead(t, d, sess.SessionRef)
	// One core for the first 22 s, then nothing at all.
	silentRound(t, d, clock, m, sess.SessionRef, 11*time.Second, 11*time.Second)
	silentRound(t, d, clock, m, sess.SessionRef, 11*time.Second, 22*time.Second)
	silentRound(t, d, clock, m, sess.SessionRef, 11*time.Second, 22*time.Second) // t=33: window 0..33 still busy
	neverReplaced(t, d, sess.ID, old)
	silentRound(t, d, clock, m, sess.SessionRef, 11*time.Second, 22*time.Second) // t=44: window 11..44 still busy
	neverReplaced(t, d, sess.ID, old)
	silentRound(t, d, clock, m, sess.SessionRef, 11*time.Second, 22*time.Second) // t=55: window 22..55 used nothing
	replacedBy(t, d, sess.ID, old)
}

func TestWedgeBusy_AnUnreadableCPUFallsBackToTheOldThreshold(t *testing.T) {
	d, clock, _, _ := newWedgeDriver(t, withCPU(func(int) (time.Duration, bool) { return 0, false }))
	shortWedge(d)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)
	old := known.srv
	hangServer(t, known.cwd, old)
	timedOutRead(t, d, sess.SessionRef)
	clock.advance(11 * time.Second)
	timedOutRead(t, d, sess.SessionRef)
	replacedBy(t, d, sess.ID, old)
}

func TestWedgeBusy_AnAnswerEndsTheBusyRunToo(t *testing.T) {
	d, clock, _, m := busyWedgeDriver(t)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)
	hangServer(t, known.cwd, known.srv)
	m.set(0)
	timedOutRead(t, d, sess.SessionRef)
	silentRound(t, d, clock, m, sess.SessionRef, 11*time.Second, 11*time.Second)
	unhangServer(t, known.cwd, known.srv)
	parkState(t, d, sess.SessionRef) // it answers
	if n := len(known.srv.health.cpu); n != 0 {
		t.Errorf("an answer left %d CPU samples of the run behind", n)
	}
}

func TestWedgeBusy_EveryStopIsOnTheRecord(t *testing.T) {
	d, clock, _, _ := newWedgeDriver(t)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	wedgeAndWait(t, d, sess.SessionRef)
	rec := d.store.load(sess.ID)
	if rec == nil || rec.Wedge == nil || len(rec.Wedge.StopsMs) != 1 {
		t.Fatalf("a replaced runtime left no stop on its record: %+v", rec)
	}
	wedgeAndWait(t, d, sess.SessionRef)
	if rec := d.store.load(sess.ID); rec == nil || len(rec.Wedge.StopsMs) != 2 {
		t.Fatalf("a second stop was not added: %+v", rec)
	}
	// A day later the earlier ones are not kept.
	clock.advance(wedgeStopsKept + time.Hour)
	wedgeAndWait(t, d, sess.SessionRef)
	if rec := d.store.load(sess.ID); rec == nil || len(rec.Wedge.StopsMs) != 1 {
		t.Fatalf("stops older than %s are still kept: %+v", wedgeStopsKept, rec)
	}
}

func TestWedgeBusy_ACallerEnvStopIsOnTheRecordToo(t *testing.T) {
	d, _, _, _ := newWedgeDriver(t)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Env: map[string]string{"MODEL_KEY": reviveSecret}})
	wedgeAndWait(t, d, sess.SessionRef)
	waitFor(t, "the stop on the record", func() bool {
		rec := d.store.load(sess.ID)
		return rec != nil && rec.Wedge != nil && len(rec.Wedge.StopsMs) == 1 && len(rec.Wedge.RestartsMs) == 0
	})
}

func TestParsePsTime(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"0:00.05":     50 * time.Millisecond,
		"  12:34.56 ": 12*time.Minute + 34*time.Second + 560*time.Millisecond,
		"00:01:02":    time.Minute + 2*time.Second,
		"1:02:03.45":  time.Hour + 2*time.Minute + 3*time.Second + 450*time.Millisecond,
		"2-03:04:05":  48*time.Hour + 3*time.Hour + 4*time.Minute + 5*time.Second,
	} {
		got, ok := parsePsTime(in)
		if !ok || got != want {
			t.Errorf("parsePsTime(%q) = %v, %v; want %v", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "12", "a:b", "1:2:3:4", "x-1:00", "-1:00"} {
		if got, ok := parsePsTime(in); ok {
			t.Errorf("parsePsTime(%q) = %v, true; want it refused", in, got)
		}
	}
}
