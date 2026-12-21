//go:build unix

package opencode

import (
	"context"
	"testing"
	"time"
)

// The driver's own rig against a REAL 2.x server (muster #696). The probe
// harness (v2probe_integration_test.go) already starts a real server with a stub
// model on loopback and a password; this points a driver at that server on the
// 2.x wire and reads a session back through the translation seam, which is the
// part of #696 a stand-in cannot prove end to end.
//
// It is opt-in and skips cleanly, exactly as the probe does:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)
//
// The service's own create path is NOT exercised here: a full 2.x create also
// reads the model catalog (GET /config/providers), which the plan on #575 places
// in a separate part (#696 is the start/gate/adopt/read-back part). This rig
// proves the start's readiness route, the 2.x user name, and that a session
// created on the real 2.x server is read back through the driver's 1.x shapes.
func TestWire2Rig_DriverReadsAReal2xServerBackThroughTheSeam(t *testing.T) {
	bin := requireV2Probe(t)
	stub := newV2Stub(t)
	r := startV2(t, stub, v2Opts{bin: bin})
	if _, ok := r.ready(60 * time.Second); !ok {
		t.Fatalf("the real 2.x server did not become ready; log:\n%s", readLog(r.log))
	}

	// A session made on the real server, in the 2.x shape, then read back
	// through the driver, which asked in the 1.x shape and must decode the 1.x
	// one. muster #696.
	created := r.must("POST", "/api/session", map[string]any{
		"title":    "wire2-rig",
		"location": map[string]any{"directory": r.work},
	})
	id, _ := jsonGet(created, "data", "id").(string)
	if id == "" {
		t.Fatalf("the real server did not return a session id: %s", truncate(created, 300))
	}

	d, err := New(context.Background(), "test-machine",
		WithBaseURL(r.base),
		WithCredential(v2User, v2Password),
		withSharedWire2(),
		withStatusTTL(0, 0),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(d.stopFeeds)

	var got wireSession
	if err := d.do(context.Background(), d.shared, "GET", "/session/"+id, nil, &got); err != nil {
		t.Fatalf("read back %s through the seam: %v", id, err)
	}
	if got.ID != id {
		t.Errorf("read back %+v, want id %s", got, id)
	}
	if got.Directory != r.work {
		t.Errorf("directory = %q, want %q (location.directory was not flattened)", got.Directory, r.work)
	}

	// The status read: the driver asks its 1.x path, the seam asks the real
	// server's /api/session/active. It must not error on the real wire.
	var st statusMap
	if err := d.do(context.Background(), d.shared, "GET", "/session/status", nil, &st); err != nil {
		t.Fatalf("status read through the seam: %v", err)
	}
}
