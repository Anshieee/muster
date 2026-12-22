package opencode

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #400: the driver reports the models a create would accept, from the
// last catalog read, through the same filter the create-time check uses.

// createAgain is createWithModel under a key of its own, so a second create is a
// second create and not the first one replayed from the idempotency record.
func createAgain(t *testing.T, d *Driver, key, model string) (fleet.Session, error) {
	t.Helper()
	return d.Create(context.Background(), fleet.RequestFrom(fleet.Caller{}), key,
		fleet.SessionSpec{Cwd: "/work/x", Model: model})
}

func idsOf(m fleet.RuntimeModels) map[string]bool {
	out := map[string]bool{}
	for _, id := range m.IDs {
		out[id] = true
	}
	return out
}

// Nothing has been read before the first create, and that is "none" — not an
// empty list the runtime vouched for.
func TestModels_NoneBeforeAnyCatalogRead(t *testing.T) {
	f := newFakeServer(t)
	f.catalog = map[string][]string{"deepseek": {"deepseek-flash"}}
	d := newTestDriver(t, f)

	got := d.Models()
	if got.Source != fleet.ModelsNone || got.ReadAt != nil || got.Default != nil || len(got.IDs) != 0 || got.IDs == nil {
		t.Errorf("before any create: %+v, want none, no readAt, no default, an empty (non-null) list", got)
	}
	if n := len(f.requestsSnapshot()); n != 0 {
		// Models() builds the answer from memory; it must never be what reads the catalog.
		for _, r := range f.requestsSnapshot() {
			if r.path == "/config/providers" {
				t.Errorf("Models() asked the runtime for its catalog (%d requests)", n)
			}
		}
	}
}

// The invariant #400 states: the ids listed are exactly what a create accepts.
// One catalog, one policy, and every id in the raw catalog either appears in the
// list and creates, or appears in neither.
func TestModels_ListIsExactlyWhatACreateAccepts(t *testing.T) {
	catalog := map[string][]string{
		"deepseek": {"deepseek-flash", "deepseek-v4-pro"},
		"opencode": {"paid-x", "big-free"},
		"other":    {"model-y"},
	}
	// The default policy leaves the built-in provider off; a policy naming
	// providers leaves only those.
	for name, opts := range map[string][]Option{
		"default policy":   nil,
		"named providers":  {WithProviders([]string{"deepseek", "opencode"})},
		"one named, alone": {WithProviders([]string{"deepseek"})},
		// Model rules (muster #401): the exact-model allowlist, and a deny glob.
		"exact models": {WithProviders([]string{"deepseek", "opencode/paid-x"})},
		"deny glob":    {WithProviders([]string{"deepseek", "opencode", "!opencode/*-free"})},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeServer(t)
			f.catalog = catalog
			d, err := newDriverWithOptions(t, f, opts...)
			if err != nil {
				t.Fatal(err)
			}
			// One create reads the catalog and fills the list. It pins a model every
			// policy above allows, so it does not depend on how a create that pins
			// none is judged.
			if _, err := createWithModel(t, d, "deepseek/deepseek-flash"); err != nil {
				t.Fatalf("the filling create: %v", err)
			}
			got := d.Models()
			if got.Source != fleet.ModelsFromRuntime || got.ReadAt == nil {
				t.Fatalf("after a create: %+v, want a runtime list with a readAt", got)
			}
			listed := idsOf(got)
			for provider, models := range catalog {
				for _, m := range models {
					id := provider + "/" + m
					_, err := createWithModel(t, d, id)
					if accepted := err == nil; accepted != listed[id] {
						t.Errorf("%s: a create accepts it = %v (err %v), the list has it = %v — the list must be exactly what a create accepts",
							id, accepted, err, listed[id])
					}
				}
			}
		})
	}
}

func TestModels_DefaultIsOnlyWhatTheRuntimeSaysWithCertainty(t *testing.T) {
	cases := map[string]struct {
		catalog  map[string][]string
		defaults map[string]string
		opts     []Option
		want     string
	}{
		"one provider with a default": {
			catalog:  map[string][]string{"deepseek": {"deepseek-flash", "deepseek-v4-pro"}},
			defaults: map[string]string{"deepseek": "deepseek-flash"},
			want:     "deepseek/deepseek-flash",
		},
		"one provider, no default named": {
			catalog: map[string][]string{"deepseek": {"deepseek-flash"}},
			want:    "",
		},
		"two providers: the runtime's pick depends on an order not visible here": {
			catalog:  map[string][]string{"deepseek": {"deepseek-flash"}, "other": {"model-y"}},
			defaults: map[string]string{"deepseek": "deepseek-flash", "other": "model-y"},
			opts:     []Option{WithProviders([]string{"deepseek", "other"})},
			want:     "",
		},
		"a default that is not in the list": {
			catalog:  map[string][]string{"deepseek": {"deepseek-flash"}},
			defaults: map[string]string{"deepseek": "deepseek-gone"},
			want:     "",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeServer(t)
			f.catalog, f.catalogDefaults = tc.catalog, tc.defaults
			d, err := newDriverWithOptions(t, f, tc.opts...)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := createWithModel(t, d, ""); err != nil {
				t.Fatalf("create: %v", err)
			}
			got := d.Models()
			switch {
			case tc.want == "" && got.Default != nil:
				t.Errorf("default = %q, want null", *got.Default)
			case tc.want != "" && (got.Default == nil || *got.Default != tc.want):
				t.Errorf("default = %v, want %q", got.Default, tc.want)
			}
			if got.Default != nil && !idsOf(got)[*got.Default] {
				t.Errorf("default %q is not among the listed ids %v", *got.Default, got.IDs)
			}
		})
	}
}

// A read that gave no usable answer leaves the list as it was: "could not tell"
// is not a reason to forget what the runtime last said.
func TestModels_AnUnusableReadKeepsTheLastAnswer(t *testing.T) {
	f := newFakeServer(t)
	f.catalog = map[string][]string{"deepseek": {"deepseek-flash"}}
	d := newTestDriver(t, f)
	if _, err := createWithModel(t, d, ""); err != nil {
		t.Fatal(err)
	}
	first := d.Models()

	f.mu.Lock()
	f.catalogStatus = 500
	f.mu.Unlock()
	if _, err := createAgain(t, d, "second", ""); err != nil {
		t.Fatalf("an unusable catalog proceeds as it did before the check: %v", err)
	}

	again := d.Models()
	if again.Source != fleet.ModelsFromRuntime || len(again.IDs) != 1 || !again.ReadAt.Equal(*first.ReadAt) {
		t.Errorf("after an unusable read: %+v, want the first answer unchanged (%+v)", again, first)
	}
}

// The list is the LATEST answer, never a union: a settle-window re-read that
// no longer lists a model must drop it, because a create now refuses it.
func TestModels_IsTheLatestAnswerNotAUnion(t *testing.T) {
	f := newFakeServer(t)
	f.catalog = map[string][]string{"deepseek": {"old-model"}}
	d := newTestDriver(t, f)
	if _, err := createWithModel(t, d, ""); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.catalog = map[string][]string{"deepseek": {"new-model"}}
	f.mu.Unlock()
	time.Sleep(2 * time.Millisecond) // the clock moves between reads
	if _, err := createAgain(t, d, "second", ""); err != nil {
		t.Fatal(err)
	}
	got := idsOf(d.Models())
	if got["deepseek/old-model"] || !got["deepseek/new-model"] {
		t.Errorf("list = %v, want only the latest answer's ids", d.Models().IDs)
	}
}

// An answer that listed nothing is a real answer: the runtime vouched that no
// provider here has a usable model, so the list is empty and says "runtime".
func TestModels_AnEmptyAnswerIsAnEmptyRuntimeList(t *testing.T) {
	f := newFakeServer(t)
	f.catalog = map[string][]string{}
	d := newTestDriver(t, f)
	_, _ = createWithModel(t, d, "") // refused, but it read the catalog
	got := d.Models()
	if got.Source != fleet.ModelsFromRuntime || len(got.IDs) != 0 || got.IDs == nil || got.ReadAt == nil {
		t.Errorf("after an empty answer: %+v, want a runtime list that is empty", got)
	}
}

// muster #657: the list carries each model's reasoning-effort values, so a client
// can offer a level per model. A model the runtime listed with no variants is
// present with an empty list (it takes none); a model absent from the map is "not
// known" and is never confused with "takes none".
func TestModels_EffortsAreTheValuesEachModelTakes(t *testing.T) {
	f := newFakeServer(t)
	f.catalog = map[string][]string{"deepseek": {"deepseek-v4-pro", "deepseek-flash"}}
	f.catalogVariants = map[string]map[string][]string{"deepseek": {"deepseek-v4-pro": {"high", "low", "max"}}}
	d := newTestDriver(t, f)
	if _, err := createWithModel(t, d, "deepseek/deepseek-flash"); err != nil {
		t.Fatal(err)
	}

	got := d.Models()
	if got.Source != fleet.ModelsFromRuntime {
		t.Fatalf("source = %v, want runtime", got.Source)
	}
	pro, ok := got.Efforts["deepseek/deepseek-v4-pro"]
	if !ok {
		t.Fatalf("efforts = %v, want an entry for deepseek/deepseek-v4-pro", got.Efforts)
	}
	if len(pro) != 3 || pro[0] != "high" || pro[1] != "low" || pro[2] != "max" {
		t.Errorf("deepseek/deepseek-v4-pro efforts = %v, want [high low max] sorted", pro)
	}
	flash, ok := got.Efforts["deepseek/deepseek-flash"]
	if !ok || len(flash) != 0 {
		t.Errorf("deepseek/deepseek-flash efforts = %v (present %v), want present and empty — it takes none", flash, ok)
	}
}

// muster #665: the list carries each model's input modalities, so a client can
// tell a model that takes images from one that does not. The runtime reports
// them as a `capabilities.input` object of booleans (measured on the real 1.x
// server); the driver lists the kinds set true. A model the runtime named no
// modalities for is absent from the map, which is "not known" and is never
// confused with "takes no image".
func TestModels_InputModalitiesAreWhatEachModelTakes(t *testing.T) {
	f := newFakeServer(t)
	f.catalog = map[string][]string{"deepseek": {"deepseek-v4-pro", "deepseek-flash"}}
	f.catalogInputs = map[string]map[string]map[string]bool{
		"deepseek": {"deepseek-v4-pro": {"text": true, "image": true, "audio": false, "video": false, "pdf": false}},
	}
	d := newTestDriver(t, f)
	if _, err := createWithModel(t, d, "deepseek/deepseek-flash"); err != nil {
		t.Fatal(err)
	}

	got := d.Models()
	if got.Source != fleet.ModelsFromRuntime {
		t.Fatalf("source = %v, want runtime", got.Source)
	}
	pro, ok := got.Input["deepseek/deepseek-v4-pro"]
	if !ok {
		t.Fatalf("input = %v, want an entry for deepseek/deepseek-v4-pro", got.Input)
	}
	if len(pro) != 2 || pro[0] != "text" || pro[1] != "image" {
		t.Errorf("deepseek/deepseek-v4-pro input = %v, want [text image]", pro)
	}
	if flash, ok := got.Input["deepseek/deepseek-flash"]; ok {
		t.Errorf("deepseek/deepseek-flash input = %v present, want absent — the runtime named none, which is 'not known'", flash)
	}
}

// muster #665: the modalities come out in a fixed order — the common kinds
// first, then any other kind set true, sorted — not the runtime's wire order,
// which a JSON object does not preserve. Two reads of the same entry name the
// kinds the same way.
func TestModels_InputModalitiesComeOutInAFixedOrder(t *testing.T) {
	f := newFakeServer(t)
	f.catalog = map[string][]string{"deepseek": {"m"}}
	// A wire order the driver must not echo back: pdf before image before text.
	f.catalogInputs = map[string]map[string]map[string]bool{
		"deepseek": {"m": {"pdf": true, "video": false, "image": true, "text": true, "audio": false}},
	}
	d := newTestDriver(t, f)
	if _, err := createWithModel(t, d, "deepseek/m"); err != nil {
		t.Fatal(err)
	}

	got := d.Models().Input["deepseek/m"]
	if len(got) != 3 || got[0] != "text" || got[1] != "image" || got[2] != "pdf" {
		t.Errorf("input = %v, want [text image pdf] in the fixed order", got)
	}
}

// muster #665: the driving proof — the real 1.x entry, read whole. The runtime
// serves each model's input modalities as `capabilities.input` booleans and its
// token budget under `limit` (measured on the real server). A test built from
// that exact entry must read input = [text image] and context = 983040 (the
// model's own input budget, not the 1048576 whole window).
func TestModels_TheRealWireEntryReadsInputAndContext(t *testing.T) {
	f := newFakeServer(t)
	f.catalog = map[string][]string{"deepseek": {"hy4-flash-free"}}
	f.catalogInputs = map[string]map[string]map[string]bool{
		"deepseek": {"hy4-flash-free": {"text": true, "audio": false, "image": true, "video": false, "pdf": false}},
	}
	f.catalogLimits = map[string]map[string]map[string]int{
		"deepseek": {"hy4-flash-free": {"context": 1048576, "input": 983040, "output": 65536}},
	}
	d := newTestDriver(t, f)
	if _, err := createWithModel(t, d, "deepseek/hy4-flash-free"); err != nil {
		t.Fatal(err)
	}

	got := d.Models()
	if in := got.Input["deepseek/hy4-flash-free"]; len(in) != 2 || in[0] != "text" || in[1] != "image" {
		t.Errorf("input = %v, want [text image]", in)
	}
	if n, ok := got.Context["deepseek/hy4-flash-free"]; !ok || n != 983040 {
		t.Errorf("context = %d (present %v), want 983040 — the model's input budget, not its 1048576 window", n, ok)
	}
}

// muster #665: the largest input in tokens (its context) is the model's own
// `limit.input` where the runtime reports a positive one — the budget a request
// actually gets — and `limit.context` only where it does not, so a caller sees
// the bound on what it may send, not the whole window shared with output. A
// model the runtime named no positive size for is absent, which is "not known"
// and is never confused with "unbounded".
func TestModels_ContextPrefersInputLimitThenFallsBackToContext(t *testing.T) {
	f := newFakeServer(t)
	f.catalog = map[string][]string{"deepseek": {"both", "window-only", "none"}}
	f.catalogLimits = map[string]map[string]map[string]int{
		"deepseek": {
			"both":        {"context": 200000, "input": 160000},
			"window-only": {"context": 200000},
		},
	}
	d := newTestDriver(t, f)
	if _, err := createWithModel(t, d, "deepseek/window-only"); err != nil {
		t.Fatal(err)
	}

	got := d.Models()
	if n, ok := got.Context["deepseek/both"]; !ok || n != 160000 {
		t.Errorf("deepseek/both context = %d (present %v), want 160000 — the input limit, not the 200000 window", n, ok)
	}
	if n, ok := got.Context["deepseek/window-only"]; !ok || n != 200000 {
		t.Errorf("deepseek/window-only context = %d (present %v), want 200000 — limit.context is all it named", n, ok)
	}
	if n, ok := got.Context["deepseek/none"]; ok {
		t.Errorf("deepseek/none context = %d present, want absent — the runtime named none, which is 'not known'", n)
	}
}

// muster #665: a read that named no input modalities or sizes leaves both fields
// off the wire entirely (nil, omitted), so a client that does not know them reads
// the same row it always did — never an empty map it could take for "takes none".
func TestModels_NoInputOrSizesLeavesBothFieldsOff(t *testing.T) {
	f := newFakeServer(t)
	f.catalog = map[string][]string{"deepseek": {"deepseek-v4-pro"}}
	d := newTestDriver(t, f)
	if _, err := createWithModel(t, d, "deepseek/deepseek-v4-pro"); err != nil {
		t.Fatal(err)
	}

	got := d.Models()
	if got.Input != nil {
		t.Errorf("input = %v, want nil (omitted) when the read named none", got.Input)
	}
	if got.Context != nil {
		t.Errorf("context = %v, want nil (omitted) when the read named none", got.Context)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"input"`) || strings.Contains(string(raw), `"context"`) {
		t.Errorf("the wire carries input/context when nothing was named: %s", raw)
	}
}
