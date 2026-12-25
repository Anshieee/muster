package opencode

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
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

// The 1.x directory query moves to the 2.x `location[directory]`, and the
// document entry's `info` is what readConfiguredModel decodes for its `model`.
// The measured 2.x `model` is an object `{providerID, model}`; the seam turns it
// into the `provider/model` string the 1.x shape carries.
func TestWire2Config_ReadConfiguredModelMovesTheDirectoryToLocation(t *testing.T) {
	d, srv, seen := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[{"type":"document","info":{"model":{"providerID":"acme","model":"big-one"}}}]}`))
	})

	model, known, err := d.readConfiguredModel(context.Background(), srv, "/work/x")
	if err != nil {
		t.Fatalf("readConfiguredModel: %v", err)
	}
	if !known || model != "acme/big-one" {
		t.Errorf("model, known = %q, %v; want acme/big-one, true", model, known)
	}
	if len(*seen) != 1 || !strings.HasPrefix((*seen)[0], "/api/config?") || !strings.Contains((*seen)[0], wire2WantDirectory(fleet.AbsolutePath("/work/x"))) {
		t.Errorf("the server was asked %v, want /api/config with the directory moved to location[directory]", *seen)
	}
}

// readConfiguredModel still reads a `model` the document already names as a
// string (the 1.x spelling): the seam only rewrites the object form.
func TestWire2Config_ReadConfiguredModelKeepsAStringModel(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[{"type":"document","info":{"model":"acme/big-one"}}]}`))
	})

	model, known, err := d.readConfiguredModel(context.Background(), srv, "/work/x")
	if err != nil {
		t.Fatalf("readConfiguredModel: %v", err)
	}
	if !known || model != "acme/big-one" {
		t.Errorf("model, known = %q, %v; want acme/big-one, true", model, known)
	}
}

// A 2.x /api/config holds SEVERAL documents in precedence order — the service's
// own file, the project's, the inline configuration (measured on 2.6.6). Every
// document is merged: providers are unioned, and the later document's model wins.
func TestWire2Config_MergesEveryDocumentInPrecedenceOrder(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[` +
			`{"type":"directory","path":"/w"},` +
			`{"type":"document","info":{"providers":{"opencode":{"models":{"base":{}}}},"model":{"providerID":"opencode","model":"base"}}},` +
			`{"type":"document","info":{"providers":{"acme":{"models":{"inline":{}}}},"model":{"providerID":"acme","model":"inline"}}}` +
			`]}`))
	})

	// The catalog sees both providers, from the union of documents.
	ids, read := catalogIDs(t, d, srv)
	if read != catalogListed {
		t.Fatalf("read = %v, want catalogListed (ids %v)", read, ids)
	}
	sort.Strings(ids)
	if strings.Join(ids, ",") != "acme/inline,opencode/base" {
		t.Errorf("ids = %v, want the union of every document's providers", ids)
	}

	// The configured model is the last document's, not the first's.
	model, known, err := d.readConfiguredModel(context.Background(), srv, "/work/x")
	if err != nil {
		t.Fatalf("readConfiguredModel: %v", err)
	}
	if !known || model != "acme/inline" {
		t.Errorf("model, known = %q, %v; want acme/inline (the last document), true", model, known)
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
	// The check's 1.x `?directory=` moves to 2.x's `?location[directory]=` (ADR 575),
	// over the directory the seam resolves it to (muster #704 finding 4).
	if len(*seen) == 0 || !strings.HasPrefix((*seen)[0], "/api/mcp?") || !strings.Contains((*seen)[0], wire2WantDirectory(fleet.AbsolutePath("/work/x"))) {
		t.Errorf("the tool-server check asked %v, want /api/mcp with the directory moved to location[directory]", *seen)
	}
}

// The 2.x runtime loads a folder's configuration on its first use (ADR 575), so
// right after the start the session's configured tool server may not be listed
// yet. That is the runtime not having got to it, not a refusal, so the check asks
// again within the start's own budget rather than refusing at once: a relaunch on
// a slow machine must not fail on a server that is still arriving.
func TestWire2Config_AToolServerTheRuntimeListsLateIsWaitedFor(t *testing.T) {
	var mu sync.Mutex
	reads := 0
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		if !strings.HasPrefix(path, "/api/mcp") {
			t.Errorf("the tool-server check was asked %q", path)
		}
		mu.Lock()
		reads++
		n := reads
		mu.Unlock()
		// The first two reads list nothing — the folder has not been loaded — and
		// the third lists the server connected.
		if n < 3 {
			w.Write([]byte(`{"data":[]}`))
			return
		}
		w.Write([]byte(`{"data":[{"name":"ctx7","status":{"status":"connected"}}]}`))
	})
	srv.toolServers = []string{"ctx7"}

	if err := d.checkToolServers(context.Background(), srv, "/work/x"); err != nil {
		t.Fatalf("a server the runtime listed late was refused instead of waited for: %v", err)
	}
	mu.Lock()
	got := reads
	mu.Unlock()
	if got < 3 {
		t.Errorf("the check made %d reads, want it to ask again until the server was listed", got)
	}
}

// A 2.x server the runtime never lists is refused once the wait is over, naming
// the server and the runtime's word: the check is waited out, never skipped.
func TestWire2Config_AToolServerNeverListedOn2xIsRefusedAfterTheWait(t *testing.T) {
	old := readyTimeout
	readyTimeout = 700 * time.Millisecond
	t.Cleanup(func() { readyTimeout = old })

	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[]}`))
	})
	srv.toolServers = []string{"ctx7"}

	err := d.checkToolServers(context.Background(), srv, "/work/x")
	if !isToolServerTimeout(err) || !strings.Contains(err.Error(), `"ctx7"`) || !strings.Contains(err.Error(), "not listed") {
		t.Fatalf("checkToolServers = %v, want a retryable time-out naming ctx7 as not listed after the wait", err)
	}
}

// On the 1.x wire the configuration is loaded before readiness, so a server the
// runtime does not list is one it will never connect: refused at once, not waited
// for. The 2.x wait must not have touched that.
func TestWire2Config_A1xServerNotListedIsRefusedAtOnce(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	d, _ := toolServerDriver(t, `{"cards":{"type":"local","command":[`+jsonString(executable(t))+`]}}`)
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, ".fake-mcp-status.json"), []byte(`{"cards":"connected"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Prompt: "go", Cwd: fleet.AbsolutePath(cwd)})
	known := mustSeen(t, d, sess.ID)
	// The session's runtime lists `cards`, but the driver now looks for a server
	// the runtime never lists.
	known.srv.toolServers = []string{"ghost"}

	start := time.Now()
	err := d.checkToolServers(context.Background(), known.srv, known.cwd)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("the 1.x check waited %v for a server that is not listed; it must refuse at once", elapsed)
	}
	if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), `"ghost"`) || !strings.Contains(err.Error(), "not listed") {
		t.Fatalf("checkToolServers = %v, want an unsupported refusal naming ghost as not listed", err)
	}
}

// The measured model object carries fields this driver does not read (a variant,
// say); an unknown field must not make the model unreadable. A model object that
// names no model at all is dropped, which is the readable "none named".
func TestWire2Config_ModelObjectUnknownAndMissingFields(t *testing.T) {
	for _, tc := range []struct {
		name  string
		model string
		want  string
		known bool
	}{
		{"unknown field ignored", `{"providerID":"acme","model":"big","variant":"fast"}`, "acme/big", true},
		{"missing model is dropped", `{"providerID":"acme"}`, "", true},
		{"not an object or string", `123`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
				w.Write([]byte(`{"data":[{"type":"document","info":{"model":` + tc.model + `}}]}`))
			})
			model, known, err := d.readConfiguredModel(context.Background(), srv, "/work/x")
			if err != nil {
				t.Fatalf("readConfiguredModel: %v", err)
			}
			if known != tc.known || model != tc.want {
				t.Errorf("model, known = %q, %v; want %q, %v", model, known, tc.want, tc.known)
			}
		})
	}
}

// The measured /api/provider entry carries `id` and no `models`. That is a
// provider this driver knows with no model ids, not an unreadable source: it must
// not turn the catalog read into "could not tell".
func TestWire2Config_ProviderWithoutModelsIsNotUnknown(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/provider":
			w.Write([]byte(`{"data":[{"id":"opencode"}]}`))
		case "/api/config":
			w.Write([]byte(`{"data":[{"type":"document","info":{"providers":{"acme":{"models":{"big":{}}}}}}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	ids, read := catalogIDs(t, d, srv)
	if read != catalogListed {
		t.Fatalf("read = %v, want catalogListed (ids %v)", read, ids)
	}
	sort.Strings(ids)
	if strings.Join(ids, ",") != "acme/big" {
		t.Errorf("ids = %v, want only the configured provider's model", ids)
	}
}

// ---- muster #710: the catalog carries each model's declared reasoning efforts --

// catalogAnswerFor is fetchCatalog with the whole answer, for the effort tests.
func catalogAnswerFor(t *testing.T, d *Driver, srv *server) catalogAnswer {
	t.Helper()
	ans, _, err := d.fetchCatalog(context.Background(), srv)
	if err != nil {
		t.Fatalf("fetchCatalog: %v", err)
	}
	return ans
}

// The configuration document is where 2.x carries a model's DECLARED reasoning
// efforts (`variants`), measured on 2.6.6 as an array of `{id, settings}`. The
// catalog must surface those ids, so a create can judge a pinned effort against
// the set the runtime will accept — and refuse one it will not, at create time
// rather than as an opaque failed turn (muster #710).
func TestWire2Config_CatalogCarriesDeclaredEfforts(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(`{"data":[{"type":"document","info":{"providers":{"stub":{"name":"stub",` +
				`"models":{"m":{"name":"m",` +
				`"variants":[{"id":"high","settings":{"reasoningEffort":"high"}},{"id":"low","settings":{"reasoningEffort":"low"}}],` +
				`"limit":{"context":100000,"output":4000}}}}}}}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	ans := catalogAnswerFor(t, d, srv)
	if got := strings.Join(ans.efforts["stub/m"], ","); got != "high,low" {
		t.Fatalf("efforts[stub/m] = %q, want the declared high,low (all: %v)", got, ans.efforts)
	}
	// A declared effort is accepted; an undeclared one is refused, at create time.
	if checked, err := d.checkEffort("stub/m", "high", ans.efforts); err != nil || !checked {
		t.Errorf("a declared effort was not accepted: checked=%v err=%v", checked, err)
	}
	checked, err := d.checkEffort("stub/m", "turbo", ans.efforts)
	var fe *fleet.Error
	if !checked || !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("an undeclared effort was not refused unsupported: checked=%v err=%v", checked, err)
	}
	if !strings.Contains(fe.Message, "does not take reasoning effort") || !strings.Contains(fe.Message, "high") {
		t.Errorf("the refusal does not name the accepted efforts: %s", fe.Message)
	}
}

// A model the document lists with NO `variants` key is one the source did not
// say anything about: the runtime auto-generates a set at run time (measured on
// 2.6.6), so absence is "could not tell", never "takes none". The create carries
// the effort rather than refuse it (§5.7).
func TestWire2Config_NoDeclaredVariantsIsUnknownNotNone(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(`{"data":[{"type":"document","info":{"providers":{"stub":{"models":{"m":{"name":"m"}}}}}}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	ans := catalogAnswerFor(t, d, srv)
	if _, ok := ans.efforts["stub/m"]; ok {
		t.Fatalf("a model with no declared variants carried an efforts entry %v; want none (unknown)", ans.efforts["stub/m"])
	}
	if checked, err := d.checkEffort("stub/m", "high", ans.efforts); err != nil || checked {
		t.Errorf("an effort on a model with no declared variants was judged: checked=%v err=%v; want carry", checked, err)
	}
}

// The `/api/model` route names a model's full accepted set (measured on 2.6.6 as
// the same array-of-`{id, settings}` shape, filled on a driver-started server
// before the caller sends any prompt). The catalog must carry those ids too.
func TestWire2Config_ModelRouteCarriesEfforts(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(`{"data":[{"type":"document","info":{}}]}`))
		case "/api/model":
			w.Write([]byte(`{"data":[{"providerID":"stub","id":"m",` +
				`"variants":[{"id":"low","settings":{"reasoningEffort":"low"}},` +
				`{"id":"medium","settings":{"reasoningEffort":"medium"}},` +
				`{"id":"high","settings":{"reasoningEffort":"high"}}]}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	ans := catalogAnswerFor(t, d, srv)
	if got := strings.Join(ans.efforts["stub/m"], ","); got != "high,low,medium" {
		t.Fatalf("efforts[stub/m] = %q, want the /api/model set high,low,medium (all: %v)", got, ans.efforts)
	}
}

// muster #710: a variant whose `settings` is present and EMPTY applies nothing —
// measured on 2.6.6, a create pinning such a variant is accepted and sends no
// reasoning effort at all. The catalog must drop it from the set the model
// takes, so the create refuses the pin instead of reporting one the provider
// never received.
func TestWire2Config_EmptySettingsVariantIsRefused(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(`{"data":[{"type":"document","info":{"providers":{"stub":{"models":{"m":` +
				`{"variants":[{"id":"turbo","settings":{}}]}}}}}}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	ans := catalogAnswerFor(t, d, srv)
	vals, ok := ans.efforts["stub/m"]
	if !ok || len(vals) != 0 {
		t.Fatalf("efforts[stub/m] = %v (present %v), want a present empty list (the only variant applies nothing)", vals, ok)
	}
	checked, err := d.checkEffort("stub/m", "turbo", ans.efforts)
	var fe *fleet.Error
	if !checked || !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("an effort on a variant with empty settings was not refused: checked=%v err=%v", checked, err)
	}
	if !strings.Contains(fe.Message, "takes no reasoning effort") {
		t.Errorf("the refusal does not say the model takes none: %s", fe.Message)
	}
}

// muster #710: beside a variant that applies something, an empty-settings
// variant is dropped and the refusal names the variant that works.
func TestWire2Config_EmptySettingsVariantDroppedBesideASetOne(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(`{"data":[{"type":"document","info":{"providers":{"stub":{"models":{"m":` +
				`{"variants":[{"id":"high","settings":{"reasoningEffort":"high"}},{"id":"turbo","settings":{}}]}}}}}}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	ans := catalogAnswerFor(t, d, srv)
	if got := strings.Join(ans.efforts["stub/m"], ","); got != "high" {
		t.Fatalf("efforts[stub/m] = %q, want just high (turbo applies nothing)", got)
	}
	if checked, err := d.checkEffort("stub/m", "high", ans.efforts); err != nil || !checked {
		t.Errorf("the set variant was not accepted: checked=%v err=%v", checked, err)
	}
	checked, err := d.checkEffort("stub/m", "turbo", ans.efforts)
	var fe *fleet.Error
	if !checked || !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("the empty-settings variant was not refused: checked=%v err=%v", checked, err)
	}
	if !strings.Contains(fe.Message, "high") {
		t.Errorf("the refusal does not name the variant that works: %s", fe.Message)
	}
}

// muster #710: the key inside `settings` is never read — another provider may
// spell its effort differently — so any non-empty settings counts as a variant
// that applies something.
func TestWire2Config_SettingsKeyNameIsNotRead(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(`{"data":[{"type":"document","info":{"providers":{"stub":{"models":{"m":` +
				`{"variants":[{"id":"high","settings":{"thinkingBudget":"high"}}]}}}}}}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	ans := catalogAnswerFor(t, d, srv)
	if got := strings.Join(ans.efforts["stub/m"], ","); got != "high" {
		t.Fatalf("efforts[stub/m] = %q, want high (any non-empty settings counts)", got)
	}
}

// muster #710: if two sources disagree about one variant — one knows its
// settings are empty, another names it with settings — the known-empty answer
// wins. The union must not undo it, or the create would accept an effort one
// source knows never reaches the provider.
func TestWire2Config_KnownEmptySettingsWinsOverTheUnion(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(`{"data":[{"type":"document","info":{"providers":{"stub":{"models":{"m":` +
				`{"variants":[{"id":"turbo","settings":{}}]}}}}}}]}`))
		case "/api/model":
			w.Write([]byte(`{"data":[{"providerID":"stub","id":"m",` +
				`"variants":[{"id":"turbo","settings":{"reasoningEffort":"turbo"}}]}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	ans := catalogAnswerFor(t, d, srv)
	if got := strings.Join(ans.efforts["stub/m"], ","); got != "" {
		t.Fatalf("efforts[stub/m] = %q, want empty: the known-empty source must win the union", got)
	}
	checked, err := d.checkEffort("stub/m", "turbo", ans.efforts)
	var fe *fleet.Error
	if !checked || !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("a known-empty variant was accepted after the union: checked=%v err=%v", checked, err)
	}
}

// When both sources name a model, the declared document's efforts and the
// model route's are unioned: a value one source named is not erased by the other.
func TestWire2Config_EffortsUnionAcrossSources(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(`{"data":[{"type":"document","info":{"providers":{"stub":{"models":{"m":` +
				`{"variants":[{"id":"high"},{"id":"low"}]}}}}}}]}`))
		case "/api/model":
			w.Write([]byte(`{"data":[{"providerID":"stub","id":"m","variants":[{"id":"low"},{"id":"medium"}]}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	ans := catalogAnswerFor(t, d, srv)
	if got := strings.Join(ans.efforts["stub/m"], ","); got != "high,low,medium" {
		t.Fatalf("efforts[stub/m] = %q, want the union high,low,medium", got)
	}
}

// A model the source names with an EMPTY variants array is a positive "takes no
// effort" (the source named variants and there are none), which refuses a pinned
// effort rather than silently dropping it (§2.1).
func TestWire2Config_EmptyVariantsTakesNone(t *testing.T) {
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(`{"data":[{"type":"document","info":{"providers":{"stub":{"models":{"m":` +
				`{"variants":[]}}}}}}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	ans := catalogAnswerFor(t, d, srv)
	vals, ok := ans.efforts["stub/m"]
	if !ok || len(vals) != 0 {
		t.Fatalf("efforts[stub/m] = %v (present %v), want a present empty list", vals, ok)
	}
	checked, err := d.checkEffort("stub/m", "high", ans.efforts)
	var fe *fleet.Error
	if !checked || !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("an effort on a model that names no variants was not refused: checked=%v err=%v", checked, err)
	}
	if !strings.Contains(fe.Message, "takes no reasoning effort") {
		t.Errorf("the refusal does not say the model takes none: %s", fe.Message)
	}
}

// A driver-started 2.6.6 server answers /api/provider and /api/model from the
// model list built into the binary right after readiness, before this start's
// configuration is loaded into them (muster #710): a first read taken then names
// none of the configured provider's models, or names them with no variants, so a
// create would judge a pinned effort against a half-built catalog. The catalog
// read must settle until the routes name the configured provider (muster #384).
func TestWire2Config_SettlesUntilTheRoutesCarryTheConfiguredProvider(t *testing.T) {
	configDoc := `{"data":[{"type":"document","info":{"providers":{"stub":{"models":{"m":` +
		`{"variants":[{"id":"high","settings":{"reasoningEffort":"high"}}]}}}}}}]}`

	var mu sync.Mutex
	providerReads := 0
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(configDoc))
		case "/api/provider":
			mu.Lock()
			providerReads++
			warm := providerReads == 1
			mu.Unlock()
			if warm {
				// The list built into the binary: only the runtime's own provider.
				w.Write([]byte(`{"data":[{"id":"opencode"}]}`))
				return
			}
			w.Write([]byte(`{"data":[{"id":"stub"}]}`))
		case "/api/model":
			mu.Lock()
			warm := providerReads == 1
			mu.Unlock()
			if warm {
				w.Write([]byte(`{"data":[{"providerID":"opencode","id":"big-pickle"}]}`))
				return
			}
			w.Write([]byte(`{"data":[{"providerID":"stub","id":"m","variants":[{"id":"high","settings":{"reasoningEffort":"high"}}]}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	ans := catalogAnswerFor(t, d, srv)
	if got := strings.Join(ans.efforts["stub/m"], ","); got != "high" {
		t.Fatalf("efforts[stub/m] = %q, want the settled high; the read did not wait out the warm-up", got)
	}
	mu.Lock()
	reads := providerReads
	mu.Unlock()
	if reads < 2 {
		t.Errorf("the provider route was read %d time(s), want the read repeated until it named the configured provider", reads)
	}
}

// A provider the configuration names but the runtime never lists cannot warm up:
// the read must still return at the window (the last answer, which still carries
// the configuration document's models) rather than hang or fail.
func TestWire2Config_GivesUpWarmingAtTheWindow(t *testing.T) {
	old := wire2WarmupSettle
	wire2WarmupSettle = 20 * time.Millisecond
	t.Cleanup(func() { wire2WarmupSettle = old })

	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(`{"data":[{"type":"document","info":{"providers":{"stub":{"models":{"m":{}}}}}}]}`))
		default:
			w.Write([]byte(`{"data":[{"id":"opencode"}]}`))
		}
	})

	ans := catalogAnswerFor(t, d, srv)
	if !wire2Has(ans.ids, "stub/m") {
		t.Fatalf("ids = %v, want the configuration document's stub/m even though the routes never named it", ans.ids)
	}
}

// muster #710: a configured provider the configuration's own `policies` deny is
// never listed by a route on 2.6.6, so waiting for it would always run to the
// window — every create, with or without an effort pinned. A direct `deny` of
// the provider is a decision not to wait: the read must return at once.
func TestWire2Config_DeniedProviderIsNotWaitedFor(t *testing.T) {
	old := wire2WarmupSettle
	wire2WarmupSettle = 300 * time.Millisecond
	t.Cleanup(func() { wire2WarmupSettle = old })

	var mu sync.Mutex
	providerReads := 0
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			// The service's own file first (highest precedence), then the inline
			// configuration that defines the provider.
			w.Write([]byte(`{"data":[` +
				`{"type":"document","info":{"policies":[{"action":"provider.use","effect":"deny","resource":"stub"}]}},` +
				`{"type":"document","info":{"providers":{"stub":{"models":{"m":{}}}}}}]}`))
		case "/api/provider":
			mu.Lock()
			providerReads++
			mu.Unlock()
			w.Write([]byte(`{"data":[{"id":"opencode"}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	start := time.Now()
	ans := catalogAnswerFor(t, d, srv)
	elapsed := time.Since(start)
	if !wire2Has(ans.ids, "stub/m") {
		t.Fatalf("ids = %v, want the configured stub/m from the document", ans.ids)
	}
	if elapsed >= wire2WarmupSettle {
		t.Errorf("the read took %s, want no wait for a denied provider (window %s)", elapsed, wire2WarmupSettle)
	}
	mu.Lock()
	reads := providerReads
	mu.Unlock()
	if reads != 1 {
		t.Errorf("the provider route was read %d time(s), want 1: a denied provider is never listed, so nothing waits", reads)
	}
}

// muster #710: an allow list is written as "deny everything, then allow these",
// so a provider the configuration defines but does not allow is denied by the
// `deny *` and must not be waited for either.
func TestWire2Config_DeniedByWildcardIsNotWaitedFor(t *testing.T) {
	old := wire2WarmupSettle
	wire2WarmupSettle = 300 * time.Millisecond
	t.Cleanup(func() { wire2WarmupSettle = old })

	var mu sync.Mutex
	providerReads := 0
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(`{"data":[` +
				`{"type":"document","info":{"policies":[{"action":"provider.use","effect":"deny","resource":"*"},{"action":"provider.use","effect":"allow","resource":"other"}]}},` +
				`{"type":"document","info":{"providers":{"stub":{"models":{"m":{}}}}}}]}`))
		case "/api/provider":
			mu.Lock()
			providerReads++
			mu.Unlock()
			w.Write([]byte(`{"data":[{"id":"opencode"}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	start := time.Now()
	_ = catalogAnswerFor(t, d, srv)
	elapsed := time.Since(start)
	if elapsed >= wire2WarmupSettle {
		t.Errorf("the read took %s, want no wait for a provider denied by `*` (window %s)", elapsed, wire2WarmupSettle)
	}
	mu.Lock()
	reads := providerReads
	mu.Unlock()
	if reads != 1 {
		t.Errorf("the provider route was read %d time(s), want 1: `deny *` denies stub, so nothing waits", reads)
	}
}

// muster #748: a 2.x rule's `resource` is a pattern. Each row is what a real
// 2.6.6 did with `disabled_providers: [pattern]`: deny the provider, or leave it
// listed.
func TestWire2ResourceMatches(t *testing.T) {
	for _, c := range []struct {
		pattern, provider string
		want              bool
	}{
		{"oth*", "oth", true},
		{"oth*", "other", true},
		{"oth*", "stub", false},
		{"*the*", "Other", true},
		{"**", "bs/x", true},
		{"oth?r", "other", true},
		{"oth?", "oth", false},
		{"oth?", "other", false},
		{"o?h", "oah", true},
		{"o.h", "o.h", true},
		{"o.h", "oah", false},
		{"OTH*", "other", false},
		{"[os]ther", "other", false},
		{"q[r]", "q[r]", true},
		{"q[r]", "qr", false},
		{"{oth,stub}", "stub", false},
		{"a *", "a", true},
		{"a *", "a b", true},
		{`bs\x`, "bs/x", true},
		{`ot\*`, "oth", false},
	} {
		if got := wire2ResourceMatches(c.pattern, c.provider); got != c.want {
			t.Errorf("wire2ResourceMatches(%q, %q) = %v, want %v", c.pattern, c.provider, got, c.want)
		}
	}
}

// muster #748: a pattern denies the providers it matches and no other, and the
// last matching rule still wins whether it names a pattern or an id.
func TestWire2ProviderDeniedByPattern(t *testing.T) {
	deny := wire2PolicyEntry{Action: "provider.use", Effect: "deny", Resource: "oth*"}
	allow := wire2PolicyEntry{Action: "provider.use", Effect: "allow", Resource: "other"}
	for _, c := range []struct {
		name     string
		policies []wire2PolicyEntry
		provider string
		want     bool
	}{
		{"a matching pattern denies", []wire2PolicyEntry{deny}, "other", true},
		{"a pattern that does not match denies nothing", []wire2PolicyEntry{deny}, "stub", false},
		{"a later allow of the id wins", []wire2PolicyEntry{deny, allow}, "other", false},
		{"a later pattern deny wins", []wire2PolicyEntry{allow, deny}, "other", true},
	} {
		if got := wire2ProviderDenied(c.policies, c.provider); got != c.want {
			t.Errorf("%s: wire2ProviderDenied(%q) = %v, want %v", c.name, c.provider, got, c.want)
		}
	}
}

// muster #710: an ALLOWED provider that is merely late is still waited for —
// that is what fixed the unstable "none declared" rows. The policy allows it and
// the routes name it on the second read, so the settled set must be read.
func TestWire2Config_AllowedLateProviderIsStillWaitedFor(t *testing.T) {
	old := wire2WarmupSettle
	wire2WarmupSettle = time.Second
	t.Cleanup(func() { wire2WarmupSettle = old })

	var mu sync.Mutex
	providerReads := 0
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(`{"data":[` +
				`{"type":"document","info":{"policies":[{"action":"provider.use","effect":"deny","resource":"*"},{"action":"provider.use","effect":"allow","resource":"stub"}]}},` +
				`{"type":"document","info":{"providers":{"stub":{"models":{"m":{"variants":[{"id":"high","settings":{"reasoningEffort":"high"}}]}}}}}}]}`))
		case "/api/provider":
			mu.Lock()
			providerReads++
			warm := providerReads == 1
			mu.Unlock()
			if warm {
				w.Write([]byte(`{"data":[{"id":"opencode"}]}`))
				return
			}
			w.Write([]byte(`{"data":[{"id":"stub"}]}`))
		case "/api/model":
			mu.Lock()
			warm := providerReads == 1
			mu.Unlock()
			if warm {
				w.Write([]byte(`{"data":[{"providerID":"opencode","id":"big-pickle"}]}`))
				return
			}
			w.Write([]byte(`{"data":[{"providerID":"stub","id":"m","variants":[{"id":"high","settings":{"reasoningEffort":"high"}}]}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	ans := catalogAnswerFor(t, d, srv)
	if got := strings.Join(ans.efforts["stub/m"], ","); got != "high" {
		t.Fatalf("efforts[stub/m] = %q, want the settled high; the allowed provider was not waited for", got)
	}
	mu.Lock()
	reads := providerReads
	mu.Unlock()
	if reads < 2 {
		t.Errorf("the provider route was read %d time(s), want the read repeated until it named the allowed provider", reads)
	}
}

// muster #710: a policy entry the driver cannot read denies nothing, so such a
// provider can leave the routes permanently short and the read waits the window
// out. That wait is paid at most once per server: a second read on a server
// whose window is spent returns after one read, not another 3 s.
func TestWire2Config_SecondReadAfterTheWindowDoesNotWait(t *testing.T) {
	old := wire2WarmupSettle
	wire2WarmupSettle = 200 * time.Millisecond
	t.Cleanup(func() { wire2WarmupSettle = old })

	var mu sync.Mutex
	providerReads := 0
	d, srv, _ := newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			// An effect this driver does not know denies nothing.
			w.Write([]byte(`{"data":[` +
				`{"type":"document","info":{"policies":[{"action":"provider.use","effect":"maybe","resource":"stub"}]}},` +
				`{"type":"document","info":{"providers":{"stub":{"models":{"m":{}}}}}}]}`))
		case "/api/provider":
			mu.Lock()
			providerReads++
			mu.Unlock()
			w.Write([]byte(`{"data":[{"id":"opencode"}]}`))
		default:
			w.Write([]byte(`{"data":[]}`))
		}
	})

	// The first read waits the window out, because the rule denies nothing.
	start := time.Now()
	_ = catalogAnswerFor(t, d, srv)
	if elapsed := time.Since(start); elapsed < wire2WarmupSettle {
		t.Fatalf("the first read returned in %s, want it to wait the window (%s)", elapsed, wire2WarmupSettle)
	}

	// The second read does not wait again.
	mu.Lock()
	before := providerReads
	mu.Unlock()
	start = time.Now()
	_ = catalogAnswerFor(t, d, srv)
	elapsed := time.Since(start)
	mu.Lock()
	during := providerReads - before
	mu.Unlock()
	if elapsed >= wire2WarmupSettle {
		t.Errorf("the second read took %s, want no wait once the window is spent (window %s)", elapsed, wire2WarmupSettle)
	}
	if during != 1 {
		t.Errorf("the second read read the provider route %d time(s), want 1", during)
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

// toolServerScript is a 2.x stand-in whose tool server `ctx7` answers the word
// script(n) gives for the n-th status read ("" is not listed), with the driver's
// clock advanced by each pause instead of slept, so a test walks through seconds
// of waiting at once. waited is how much of that clock the check used.
func toolServerScript(t *testing.T, script func(n int) string) (d *Driver, srv *server, reads func() int, waited func() time.Duration) {
	t.Helper()
	var mu sync.Mutex
	n := 0
	d, srv, _ = newWire2ConfigDriver(t, func(w http.ResponseWriter, path string) {
		mu.Lock()
		n++
		word := script(n)
		mu.Unlock()
		if word == "" {
			w.Write([]byte(`{"data":[]}`))
			return
		}
		fmt.Fprintf(w, `{"data":[{"name":"ctx7","status":{"status":%q}}]}`, word)
	})
	srv.toolServers = []string{"ctx7"}
	start := time.Now()
	clock := start
	d.now = func() time.Time { return clock }
	d.settlePause = func(wait time.Duration) <-chan time.Time {
		clock = clock.Add(wait)
		if clock.Sub(start) > 10*time.Minute {
			t.Fatal("the check is still waiting after ten minutes of its own clock")
		}
		due := make(chan time.Time, 1)
		due <- clock
		return due
	}
	reads = func() int { mu.Lock(); defer mu.Unlock(); return n }
	waited = func() time.Duration { return clock.Sub(start) }
	return d, srv, reads, waited
}

// Muster #704: 2.6.6 answers `pending` while a tool server is still starting,
// where 1.19.6 holds its answer until it has connected. The wait for it is bounded
// by time, not by the number of reads.
func TestWire2Config_AToolServerPendingPastThreeSecondsIsWaitedFor(t *testing.T) {
	d, srv, reads, waited := toolServerScript(t, func(n int) string {
		if n <= 20 {
			return "pending"
		}
		return "connected"
	})
	if err := d.checkToolServers(context.Background(), srv, "/work/x"); err != nil {
		t.Fatalf("a server still starting after %s was refused: %v", waited(), err)
	}
	if reads() != 21 || waited() <= 3*time.Second {
		t.Errorf("reads = %d, waited = %s; want 21 reads over more than 3s", reads(), waited())
	}
}

// Reads spent on a server that was not listed yet do not use up anything the
// `pending` that follows needs.
func TestWire2Config_AToolServerUnlistedThenPendingThenConnectedIsWaitedFor(t *testing.T) {
	d, srv, reads, _ := toolServerScript(t, func(n int) string {
		switch {
		case n <= 12:
			return ""
		case n <= 15:
			return "pending"
		}
		return "connected"
	})
	if err := d.checkToolServers(context.Background(), srv, "/work/x"); err != nil {
		t.Fatalf("a server listed late and then starting was refused after %d reads: %v", reads(), err)
	}
}

// A server that never leaves `pending` is refused once the one window is over,
// whether or not part of that window went on it not being listed: the two states
// share the bound, so it is never twice as long. The refusal is for a time-out,
// so it does not claim that a retry cannot help.
func TestWire2Config_AToolServerPendingForEverIsRefusedAtTheWindow(t *testing.T) {
	for _, unlistedReads := range []int{0, 8, 30} {
		d, srv, _, waited := toolServerScript(t, func(n int) string {
			if n <= unlistedReads {
				return ""
			}
			return "pending"
		})
		err := d.checkToolServers(context.Background(), srv, "/work/x")
		if !isToolServerTimeout(err) {
			t.Fatalf("unlisted for %d reads: checkToolServers = %v, want a retryable time-out", unlistedReads, err)
		}
		if got, want := waited(), readyBudget(context.Background()); got < want || got > want+toolServerSettleWait {
			t.Errorf("unlisted for %d reads: waited %s, want the window %s", unlistedReads, got, want)
		}
		msg := err.Error()
		if !strings.Contains(msg, `"ctx7"`) || !strings.Contains(msg, "pending") || !strings.Contains(msg, "after waiting 10s") {
			t.Errorf("the refusal does not name the server, the word and the wait: %s", msg)
		}
		if strings.Contains(msg, "will not help") {
			t.Errorf("a time-out is told apart from a definition that cannot work: %s", msg)
		}
	}
}

// The 1.x line connects its tool servers before it answers, so `pending` there
// keeps the cap it had: ten reads, whatever the clock says. A server still
// pending at the cap is a wait that ran out too, so it is answered as one (muster
// #764).
func TestWire2Config_A1xServerPendingKeepsTheReadCap(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	d, _ := toolServerDriver(t, `{"cards":{"type":"local","command":[`+jsonString(executable(t))+`]}}`)
	cwd := t.TempDir()
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Prompt: "go", Cwd: fleet.AbsolutePath(cwd)})
	known := mustSeen(t, d, sess.ID)
	if err := os.WriteFile(filepath.Join(cwd, ".fake-mcp-status.json"), []byte(`{"cards":"pending"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	pauses := 0
	d.settlePause = func(time.Duration) <-chan time.Time {
		pauses++
		due := make(chan time.Time, 1)
		due <- time.Now()
		return due
	}
	err := d.checkToolServers(context.Background(), known.srv, known.cwd)
	if !isToolServerTimeout(err) || !strings.Contains(err.Error(), "still reports it pending after waiting") {
		t.Fatalf("checkToolServers = %v, want a retryable time-out naming the server as pending", err)
	}
	if pauses != toolServerSettleAttempts-1 {
		t.Errorf("pauses = %d, want %d", pauses, toolServerSettleAttempts-1)
	}
}

// A 2.x start does not return before the runtime lists the session's tool
// servers: the agents can hold this start's configuration before the list does
// (muster #704). Only listing is waited for here; whether each one connected is
// checkToolServers' question.
func TestWire2Config_AStartIsHeldUntilItsToolServersAreListed(t *testing.T) {
	d, srv, reads, _ := toolServerScript(t, func(n int) string {
		if n <= 5 {
			return ""
		}
		return "pending"
	})
	old := wire2StartHook
	wire2StartHook = nil
	t.Cleanup(func() { wire2StartHook = old })

	if err := d.afterStart(context.Background(), srv, "", ""); err != nil {
		t.Fatalf("afterStart: %v", err)
	}
	if reads() != 6 {
		t.Errorf("the start returned after %d reads of the list, want 6: the first that lists the server", reads())
	}
}

// A server that is never listed stops the start once the window is over, by name.
func TestWire2Config_AStartWhoseToolServerIsNeverListedIsRefused(t *testing.T) {
	d, srv, _, waited := toolServerScript(t, func(int) string { return "" })
	old := wire2StartHook
	wire2StartHook = nil
	t.Cleanup(func() { wire2StartHook = old })

	err := d.afterStart(context.Background(), srv, "", "")
	if !isToolServerTimeout(err) || !strings.Contains(err.Error(), `"ctx7"`) || !strings.Contains(err.Error(), "not listed") {
		t.Fatalf("afterStart = %v, want a retryable time-out naming ctx7 as not listed", err)
	}
	if got, want := waited(), readyBudget(context.Background()); got < want || got > want+toolServerSettleWait {
		t.Errorf("waited %s, want the window %s", got, want)
	}
}

// isToolServerTimeout reports whether err is the answer for a wait on a tool
// server that ran out (muster #764): unreachable and retryable, so a caller that
// follows the kind asks again.
func isToolServerTimeout(err error) bool {
	var fe *fleet.Error
	return errors.As(err, &fe) && fe.Kind == fleet.ErrorUnreachable && fe.Retryable
}

// Muster #764: a server the runtime has settled on is not a slow one. Failed,
// disabled and signed out stay a refusal an operator has to act on, at once and
// with no retry.
func TestWire2Config_AToolServerThatSettledAsNotConnectedStaysFinal(t *testing.T) {
	for _, word := range []string{"failed", "needs_auth", "disabled"} {
		t.Run(word, func(t *testing.T) {
			d, srv, reads, _ := toolServerScript(t, func(int) string { return word })
			err := d.checkToolServers(context.Background(), srv, "/work/x")
			var fe *fleet.Error
			if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported || fe.Retryable || !strings.Contains(err.Error(), word) {
				t.Fatalf("checkToolServers = %v, want an unsupported, non-retryable refusal naming %q", err, word)
			}
			if reads() != 1 {
				t.Errorf("reads = %d, want 1: a settled status is not waited on", reads())
			}
		})
	}
}

// Muster #764: a retryable kind must not make a restart try for ever. A session
// whose tool server never answers is given one relaunch attempt at each service
// start, as before, and is listed unknown. The attempt is counted by the pauses
// its wait makes: a second one would pause as often again.
func TestWire2Config_ARestartGivesUpOnAToolServerThatNeverAnswersAfterOneAttempt(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	state := t.TempDir()
	setting := mustParseToolServers(t, `{"cards":{"type":"local","command":[`+jsonString(executable(t))+`]}}`)
	d1 := newStateDriver(t, state, WithOperatorToolServers(setting))
	cwd := t.TempDir()
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Prompt: "go", Cwd: fleet.AbsolutePath(cwd)})
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, ".fake-mcp-status.json"), []byte(`{"cards":"pending"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	for restart := 1; restart <= 2; restart++ {
		var pauses atomic.Int32
		d := newStateDriver(t, state, WithOperatorToolServers(setting), func(d *Driver) {
			d.settlePause = func(time.Duration) <-chan time.Time {
				pauses.Add(1)
				due := make(chan time.Time, 1)
				due <- time.Now()
				return due
			}
		})
		known, ok := d.wasSeen(sess.ID)
		if !ok || known.srv != nil || known.recreate != recreateRelaunchFailed {
			t.Fatalf("restart %d: the session is %+v (known %v), want it listed with no runtime, its relaunch failed", restart, known, ok)
		}
		if !strings.Contains(known.unknown, `"cards"`) || !strings.Contains(known.unknown, "pending") {
			t.Errorf("restart %d: the reason is %q, want it to name the server and the word", restart, known.unknown)
		}
		listed(t, d) // a listing is not another attempt
		if got := pauses.Load(); got != toolServerSettleAttempts-1 {
			t.Errorf("restart %d: the check paused %d times, want %d: one attempt", restart, got, toolServerSettleAttempts-1)
		}
		if err := d.Shutdown(); err != nil {
			t.Fatal(err)
		}
	}
}
