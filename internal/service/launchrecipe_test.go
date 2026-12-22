package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/sessionenv"
	"github.com/futurelastic/muster/internal/state"
)

// muster #713: the launch recipe a create records — the caller's environment by
// name (never its values), the model and effort, and the sandbox the create
// ended up with, with the machine-policy flag that says the sandbox may not be
// the caller's own.

// A create's environment is remembered by NAME, and never by value — the same
// rule a driver's own record follows (#282) — so a recipe is safe to persist and
// to hand to a peer. The stored document is read back to prove the values did
// not reach it.
func TestLaunchRecipe_KeepsEnvNamesNeverValues(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewWithState("testbox", st)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterLocalDriver("confined", &confinedDriver{carryDriverImpl{Driver: stub.Driver{DeadlineMs: 1000}}}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: true}))
	t.Cleanup(srv.Close)

	body := fmt.Sprintf(`{"runtime":"confined","cwd":"/w","conversationId":%q,"env":{"ZED":"sekret-value-xyz","ALPHA":"another-secret"}}`, convBypass)
	if code, _, raw := carryCreate(t, srv, testToken, "k1", body); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, raw)
	}

	rec, ok := svc.history.launchFor("confined", convBypass)
	if !ok || rec.Recipe == nil {
		t.Fatalf("launchFor = %+v %v, want a recipe", rec, ok)
	}
	if got := rec.Recipe.EnvNames; !slices.Equal(got, []string{"ALPHA", "ZED"}) {
		t.Errorf("EnvNames = %v, want the two names sorted", got)
	}

	doc, err := os.ReadFile(filepath.Join(dir, "session-history.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), "ALPHA") || !strings.Contains(string(doc), "ZED") {
		t.Errorf("the stored document does not name the variables: %s", doc)
	}
	if strings.Contains(string(doc), "sekret-value-xyz") || strings.Contains(string(doc), "another-secret") {
		t.Errorf("a value reached the stored document: %s", doc)
	}
}

// The model and effort a create asked for are kept beside the environment, so a
// session view (#611) reads them from one place rather than storing them again.
func TestLaunchRecipe_KeepsModelAndEffort(t *testing.T) {
	r := newPolicyRig(t, nil)
	if code, _, raw := r.create(t, "confined", `"conversationId":"`+convAuto+`","model":"opus-ish","effort":"high"`); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, raw)
	}
	rec, ok := r.svc.history.launchFor("confined", convAuto)
	if !ok || rec.Recipe == nil || rec.Recipe.Model != "opus-ish" || rec.Recipe.Effort != "high" {
		t.Fatalf("launchFor = %+v %v, want model and effort kept", rec, ok)
	}
	// The same recipe sits on the seen record, the half a listing teaches.
	seen := r.svc.history.seen[labelKey{"confined", "created-1"}]
	if seen == nil || seen.Launch == nil || seen.Launch.Recipe == nil || seen.Launch.Recipe.Model != "opus-ish" {
		t.Errorf("the seen record does not carry the recipe: %+v", seen)
	}
}

// A create that asks for nothing memorable records no recipe at all, rather than
// an empty one every reader would have to treat as a real launch.
func TestLaunchRecipe_APlainCreateRecordsNothing(t *testing.T) {
	svc, _, srv := carryServer(t, nil)
	if code, _, raw := carryCreate(t, srv, testToken, "k1", `{"runtime":"stub","cwd":"/w"}`); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, raw)
	}
	seen := svc.history.seen[labelKey{"stub", "created-1"}]
	if seen == nil || seen.Launch == nil {
		t.Fatalf("the create was not recorded: %+v", seen)
	}
	if seen.Launch.Recipe != nil {
		t.Errorf("a plain create recorded a recipe: %+v", seen.Launch.Recipe)
	}
}

// The four rows of the sandbox table: whether the create named its own sandbox,
// and whether a machine rule had one for it. The stored sandbox is what the
// create ended up with, and SandboxByPolicy says when that may be the machine's
// rather than the caller's.
func TestLaunchRecipe_RecordsTheSandboxAndThePolicyFlag(t *testing.T) {
	defaultWork := createpolicy.Policy{sandboxRule(createpolicy.SandboxDefault, sessionenv.Scope{}, workProfile)}
	cases := []struct {
		name       string
		policy     createpolicy.Policy
		runtime    string
		extra      string
		wantBox    bool
		wantNet    fleet.SandboxNetwork
		wantPaths  []fleet.AbsolutePath
		wantPolicy bool
	}{
		{
			name: "no policy, none named", runtime: "confined",
		},
		{
			name: "no policy, own named", runtime: "confined",
			extra:   `"sandbox":{"readPaths":["/elsewhere"],"network":"open"}`,
			wantBox: true, wantNet: fleet.SandboxNetworkOpen, wantPaths: []fleet.AbsolutePath{"/elsewhere"},
		},
		{
			name: "policy default, none named", policy: defaultWork, runtime: "confined",
			wantBox: true, wantNet: fleet.SandboxNetworkClosed, wantPaths: []fleet.AbsolutePath{"/srv/data"}, wantPolicy: true,
		},
		{
			name: "policy default, own named", policy: defaultWork, runtime: "confined",
			extra:   `"sandbox":{"network":"open"}`,
			wantBox: true, wantNet: fleet.SandboxNetworkOpen, wantPolicy: true,
		},
		{
			name: "policy default, runtime cannot enforce", policy: defaultWork, runtime: "plain",
			wantPolicy: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newPolicyRig(t, tc.policy)
			extra := `"conversationId":"` + convBypass + `","env":{"K":"v"}`
			if tc.extra != "" {
				extra += "," + tc.extra
			}
			if code, _, raw := r.create(t, tc.runtime, extra); code != http.StatusCreated {
				t.Fatalf("create = %d %s", code, raw)
			}
			rec, ok := r.svc.history.launchFor(fleet.RuntimeId(tc.runtime), convBypass)
			if !ok || rec.Recipe == nil {
				t.Fatalf("launchFor = %+v %v, want a recipe", rec, ok)
			}
			if rec.Recipe.SandboxByPolicy != tc.wantPolicy {
				t.Errorf("SandboxByPolicy = %v, want %v", rec.Recipe.SandboxByPolicy, tc.wantPolicy)
			}
			sb := rec.Recipe.Sandbox
			switch {
			case !tc.wantBox && sb != nil:
				t.Errorf("sandbox = %+v, want none", sb)
			case tc.wantBox && sb == nil:
				t.Errorf("sandbox = nil, want one with network %q", tc.wantNet)
			case tc.wantBox:
				if sb.EffectiveNetwork() != tc.wantNet {
					t.Errorf("network = %q, want %q", sb.EffectiveNetwork(), tc.wantNet)
				}
				if !slices.Equal(sb.ReadPaths, tc.wantPaths) {
					t.Errorf("readPaths = %v, want %v", sb.ReadPaths, tc.wantPaths)
				}
			}
		})
	}
}

// The recipe outlives the session and survives a restart: it is the whole reason
// the record is persisted rather than held in memory.
func TestLaunchRecipe_SurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewWithState("testbox", st)
	if err != nil {
		t.Fatal(err)
	}
	recipe := &launchRecipe{
		EnvNames: []string{"ALPHA", "ZED"},
		Model:    "opus-ish", Effort: "high",
		Sandbox:         &fleet.SandboxSpec{Network: fleet.SandboxNetworkClosed},
		SandboxByPolicy: true,
	}
	svc.history.created("stub", fleet.Session{SessionRef: fleet.SessionRef{ID: "s1"}}, &launchFacts{
		Conversation: convBypass, Recipe: recipe})
	// Closing the session ends the seen record, never the launch record.
	svc.history.closedByRequest("stub", "s1")

	st2, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc2, err := NewWithState("testbox", st2)
	if err != nil {
		t.Fatal(err)
	}
	rec, ok := svc2.history.launchFor("stub", convBypass)
	if !ok || !recipeEqual(rec.Recipe, recipe) {
		t.Fatalf("after restart recipe = %+v %v, want %+v", rec.Recipe, ok, recipe)
	}
}

// A launch that changes the recipe is written, and a later sighting of a session
// this service did NOT launch leaves it standing — a listing teaches no recipe,
// so it must not erase the one a create gave.
func TestLaunchRecipe_AChangedRecipeIsWrittenAndNotErasedByASighting(t *testing.T) {
	r := newPolicyRig(t, nil)
	launch := func(name string) string {
		return `"conversationId":"` + convBypass + `","env":{"` + name + `":"v"}`
	}
	if code, _, raw := r.create(t, "confined", launch("FIRST")); code != http.StatusCreated {
		t.Fatalf("first create = %d %s", code, raw)
	}
	rec, _ := r.svc.history.launchFor("confined", convBypass)
	if rec.Recipe == nil || !slices.Equal(rec.Recipe.EnvNames, []string{"FIRST"}) {
		t.Fatalf("recipe = %+v, want FIRST", rec.Recipe)
	}

	if code, _, raw := r.create(t, "confined", launch("SECOND")); code != http.StatusCreated {
		t.Fatalf("second create = %d %s", code, raw)
	}
	rec, _ = r.svc.history.launchFor("confined", convBypass)
	if rec.Recipe == nil || !slices.Equal(rec.Recipe.EnvNames, []string{"SECOND"}) {
		t.Fatalf("recipe = %+v, want SECOND: a changed launch must be written", rec.Recipe)
	}

	// A session in the same conversation this service did not launch: it carries
	// no recipe, so it must leave the conversation's launch record alone.
	r.svc.history.observe("confined", []fleet.Session{{
		SessionRef: fleet.SessionRef{Machine: "testbox", ID: "outside"},
		Conversation: &fleet.ConversationRef{Known: true, ID: convBypass,
			Source: fleet.ConversationCaptured, Evidence: "test fixture"},
	}}, false, time.Now(), nil)
	rec, _ = r.svc.history.launchFor("confined", convBypass)
	if rec.Recipe == nil || !slices.Equal(rec.Recipe.EnvNames, []string{"SECOND"}) {
		t.Errorf("recipe = %+v, want SECOND: a sighting erased the recipe", rec.Recipe)
	}
}
