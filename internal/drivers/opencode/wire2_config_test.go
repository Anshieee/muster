package opencode

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

// These exercise the 2.x configuration/catalog/tool-server seam against a
// stand-in 2.x server (the same reasoning wire2_exchange_test.go uses): the
// driver's call sites ask in their 1.x shapes, the seam translates on the way out
// and back, and the answer the caller decodes is the 1.x one. No real binary is
// needed. muster #701.

// newWire2ConfigDriver is a 2.x stand-in that records every request URI (path
// AND query), so a test can assert where the directory query moved to, and whose
// reply is chosen by path.
func newWire2ConfigDriver(t *testing.T, reply func(w http.ResponseWriter, path string)) (*Driver, *server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.RequestURI())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		reply(w, r.URL.Path)
	}))
	t.Cleanup(httpSrv.Close)
	d, err := New(context.Background(), "test-machine",
		WithBaseURL(httpSrv.URL),
		WithCredential("opencode", "pw"),
		withSharedWire2(),
		withStatusTTL(0, 0),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(d.stopFeeds)
	if d.shared.wire != wire2 {
		t.Fatalf("the shared server is not on the 2.x wire: %v", d.shared.wire)
	}
	return d, d.shared, &seen
}

func catalogIDs(t *testing.T, d *Driver, srv *server) (modelCatalog, catalogRead) {
	t.Helper()
	ans, read, err := d.fetchCatalog(context.Background(), srv)
	if err != nil {
		t.Fatalf("fetchCatalog: %v", err)
	}
	return ans.ids, read
}

// The configuration document is where 2.x names a provider the configuration
// defines (ADR 575): the catalog must read /api/config for it, since
// /api/provider and /api/model list nothing for it.
func TestWire2Config_CatalogReadsTheConfiguredDocument(t *testing.T) {
	d, srv, seen := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(`{"data":[{"type":"directory","path":"/w"},` +
				`{"type":"document","info":{"providers":{"acme":{"models":{"big-one":{},"big-two":{}}}}}}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	ids, read := catalogIDs(t, d, srv)
	if read != catalogListed {
		t.Fatalf("read = %v, want catalogListed (ids %v)", read, ids)
	}
	sort.Strings(ids)
	if strings.Join(ids, ",") != "acme/big-one,acme/big-two" {
		t.Errorf("ids = %v, want the configured provider's models", ids)
	}
	if len(*seen) == 0 || (*seen)[0] != "/api/config" {
		t.Errorf("the catalog did not read /api/config first: %v", *seen)
	}
}

// The provider and model routes carry the providers the runtime itself lists,
// and every source is merged: a provider only /api/provider names must appear
// beside one only the configuration names.
func TestWire2Config_CatalogMergesAllThreeSources(t *testing.T) {
	d, srv, seen := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(`{"data":[{"type":"document","info":{"providers":{"acme":{"models":{"big-one":{}}}}}}]}`))
		case "/api/provider":
			w.Write([]byte(`{"data":[{"id":"anthropic","models":{"claude-1":{}}}]}`))
		case "/api/model":
			w.Write([]byte(`{"data":[{"providerID":"google","id":"gemini-1"}]}`))
		default:
			t.Errorf("the catalog read an unexpected path %q", path)
			w.Write([]byte(`{}`))
		}
	})

	ids, read := catalogIDs(t, d, srv)
	if read != catalogListed {
		t.Fatalf("read = %v, want catalogListed", read)
	}
	sort.Strings(ids)
	if strings.Join(ids, ",") != "acme/big-one,anthropic/claude-1,google/gemini-1" {
		t.Errorf("ids = %v, want the union of all three sources", ids)
	}
	// The two raw routes keep their own 2.x path (identity request), never the
	// /api/api/... a no-body move would have produced.
	for _, p := range []string{"/api/config", "/api/provider", "/api/model"} {
		if !wire2Has(*seen, p) {
			t.Errorf("the catalog never read %q; it read %v", p, *seen)
		}
	}
}

// Every source answered and none listed a model: a positive "no provider here is
// usable", which refuses a create (muster #293).
func TestWire2Config_AllSourcesEmptyIsCatalogEmpty(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		if path == "/api/config" {
			w.Write([]byte(`{"data":[{"type":"document","info":{}}]}`))
			return
		}
		w.Write([]byte(`{"data":[]}`))
	})

	ids, read := catalogIDs(t, d, srv)
	if read != catalogEmpty {
		t.Fatalf("read = %v, want catalogEmpty (ids %v)", read, ids)
	}
	if len(ids) != 0 {
		t.Errorf("ids = %v, want none", ids)
	}
}

// One source could not be read is "could not tell", never "none": a create must
// proceed exactly as it did before the check existed (§5.7).
func TestWire2Config_UnreadableSourceIsUnknownNot(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		if path == "/api/model" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if path == "/api/config" {
			w.Write([]byte(`{"data":[{"type":"document","info":{}}]}`))
			return
		}
		w.Write([]byte(`{"data":[]}`))
	})

	ids, read := catalogIDs(t, d, srv)
	if read != catalogUnknown {
		t.Fatalf("read = %v, want catalogUnknown (ids %v)", read, ids)
	}
}

// A source whose body is not the shape this driver reads is unknown too, so it
// can never turn a listing into a false "empty".
func TestWire2Config_MisshapedBodyIsUnknown(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/model":
			w.Write([]byte(`{"data":"not a list"}`))
		case "/api/config":
			w.Write([]byte(`{"data":[{"type":"document","info":{}}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	if _, read := catalogIDs(t, d, srv); read != catalogUnknown {
		t.Fatalf("read = %v, want catalogUnknown", read)
	}
}

// The 1.x directory query moves to the 2.x `location`, and the document entry's
// `info` is what readConfiguredModel decodes for its `model`.
func TestWire2Config_ReadConfiguredModelMovesTheDirectoryToLocation(t *testing.T) {
	d, srv, seen := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[{"type":"document","info":{"model":"acme/big-one"}}]}`))
	})

	model, known, err := d.readConfiguredModel(context.Background(), srv, "/work/x")
	if err != nil {
		t.Fatalf("readConfiguredModel: %v", err)
	}
	if !known || model != "acme/big-one" {
		t.Errorf("model, known = %q, %v; want acme/big-one, true", model, known)
	}
	if len(*seen) != 1 || !strings.HasPrefix((*seen)[0], "/api/config?") || !strings.Contains((*seen)[0], "location=%2Fwork%2Fx") {
		t.Errorf("the server was asked %v, want /api/config with the directory moved to location", *seen)
	}
}

// The 2.x tool-server answer (an array of {name, status}) is reshaped to the 1.x
// map checkToolServers decodes, so a connected server passes the check.
func TestWire2Config_MCPArrayBecomesTheStatusMap(t *testing.T) {
	d, srv, seen := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		if !strings.HasPrefix(path, "/api/mcp") {
			t.Errorf("the tool-server check was asked %q", path)
		}
		w.Write([]byte(`{"data":[{"name":"ctx7","status":{"status":"connected"}}]}`))
	})
	srv.toolServers = []string{"ctx7"}

	if err := d.checkToolServers(context.Background(), srv, "/work/x"); err != nil {
		t.Fatalf("a connected server was refused: %v", err)
	}
	// The check's 1.x `?directory=` moves to 2.x's `?location=` (ADR 575).
	if len(*seen) == 0 || !strings.HasPrefix((*seen)[0], "/api/mcp?") || !strings.Contains((*seen)[0], "location=%2Fwork%2Fx") {
		t.Errorf("the tool-server check asked %v, want /api/mcp with the directory moved to location", *seen)
	}
}

func wire2Has(hay []string, needle string) bool {
	for _, s := range hay {
		if s == needle {
			return true
		}
	}
	return false
}
