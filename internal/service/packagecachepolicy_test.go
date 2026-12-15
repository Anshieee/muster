package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #499: the operator's default package cache at a create — who is given a
// private copy of the seed without asking, and who is not.

// cachingDriver confines and can start a session from a package cache.
type cachingDriver struct{ confinedDriver }

func (d *cachingDriver) Capabilities() fleet.DriverCapabilities {
	c := d.confinedDriver.Capabilities()
	c.Sandbox.PackageCache = []fleet.PackageCacheMode{fleet.PackageCacheShared, fleet.PackageCachePrivate}
	c.Sandbox.PackageManagers = fleet.PackageManagers()
	return c
}

// goOnlyDriver can point only Go at a cache.
type goOnlyDriver struct{ cachingDriver }

func (d *goOnlyDriver) Capabilities() fleet.DriverCapabilities {
	c := d.cachingDriver.Capabilities()
	c.Sandbox.PackageManagers = []fleet.PackageManager{fleet.PackageManagerGo}
	return c
}

type cacheRig struct {
	svc     *Service
	caching *cachingDriver
	goOnly  *goOnlyDriver
	plain   *observedPlainDriver
	confine *confinedDriver
	srv     *httptest.Server
	n       int
}

func newCacheRig(t *testing.T, policy createpolicy.Policy) *cacheRig {
	t.Helper()
	svc := New("testbox")
	base := func() carryDriverImpl { return carryDriverImpl{Driver: stub.Driver{DeadlineMs: 1000}} }
	r := &cacheRig{svc: svc,
		caching: &cachingDriver{confinedDriver{base()}},
		goOnly:  &goOnlyDriver{cachingDriver{confinedDriver{base()}}},
		plain:   &observedPlainDriver{base()},
		confine: &confinedDriver{base()},
	}
	for id, d := range map[fleet.RuntimeId]driver.Driver{"caching": r.caching, "goonly": r.goOnly, "plain": r.plain, "confined": r.confine} {
		if err := svc.RegisterLocalDriver(id, d); err != nil {
			t.Fatal(err)
		}
	}
	if policy != nil {
		if err := svc.SetCreatePolicy(policy); err != nil {
			t.Fatal(err)
		}
	}
	r.srv = httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: true}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *cacheRig) create(t *testing.T, runtime, extra string) {
	t.Helper()
	r.n++
	body := `{"runtime":"` + runtime + `","cwd":"/w"`
	if extra != "" {
		body += "," + extra
	}
	body += "}"
	if code, _, raw := carryCreate(t, r.srv, testToken, "pc-"+runtime+"-"+string(rune('a'+r.n)), body); code != http.StatusCreated {
		t.Fatalf("create %s: status %d: %s", extra, code, raw)
	}
}

func cacheRule(scope sessionenv.Scope, managers ...fleet.PackageManager) createpolicy.Rule {
	return createpolicy.Rule{AppliesTo: scope, PackageCache: &createpolicy.PackageCacheRule{Seed: "/srv/seed", Managers: managers}}
}

func TestPackageCachePolicy_AConfinedCreateThatNamesNoCacheIsGivenAPrivateCopy(t *testing.T) {
	r := newCacheRig(t, createpolicy.Policy{cacheRule(sessionenv.Scope{}, fleet.PackageManagerGo, fleet.PackageManagerNpm)})
	r.create(t, "caching", `"sandbox":{"readPaths":["/srv/data"]}`)
	sb := r.caching.last().Sandbox
	if sb == nil || sb.PackageCache == nil {
		t.Fatalf("the driver was handed %+v, want the default seed", sb)
	}
	pc := sb.PackageCache
	if pc.Path != "/srv/seed" || pc.Mode != fleet.PackageCachePrivate || len(pc.Managers) != 2 || pc.AllowFullCopy {
		t.Errorf("package cache = %+v, want a private seed serving go and npm", pc)
	}
	if len(sb.ReadPaths) != 1 || sb.ReadPaths[0] != "/srv/data" {
		t.Errorf("the create's own grants were disturbed: %+v", sb)
	}
	// A copy: what the driver was handed never reaches the policy.
	pc.Managers[0] = fleet.PackageManagerCargo
	if got, _ := r.svc.createPolicySnapshot().PackageCacheFor("caching", fleet.SessionSpec{}); got.Managers[0] != fleet.PackageManagerGo {
		t.Errorf("the policy's own list was reached through a create's copy: %v", got.Managers)
	}
}

func TestPackageCachePolicy_AllowFullCopyIsTheOperatorsWord(t *testing.T) {
	rule := cacheRule(sessionenv.Scope{}, fleet.PackageManagerGo)
	rule.PackageCache.AllowFullCopy = true
	r := newCacheRig(t, createpolicy.Policy{rule})
	r.create(t, "caching", `"sandbox":{}`)
	if pc := r.caching.last().Sandbox.PackageCache; pc == nil || !pc.AllowFullCopy {
		t.Fatalf("package cache = %+v, want allowFullCopy carried", pc)
	}
}

func TestPackageCachePolicy_ACreatesOwnCacheWins(t *testing.T) {
	r := newCacheRig(t, createpolicy.Policy{cacheRule(sessionenv.Scope{}, fleet.PackageManagerGo)})
	r.create(t, "caching", `"sandbox":{"packageCache":{"path":"/srv/mine","mode":"shared","managers":["npm"]}}`)
	pc := r.caching.last().Sandbox.PackageCache
	if pc == nil || pc.Path != "/srv/mine" || pc.Mode != fleet.PackageCacheShared || len(pc.Managers) != 1 || pc.Managers[0] != fleet.PackageManagerNpm {
		t.Fatalf("package cache = %+v, want the create's own", pc)
	}
	r.create(t, "caching", `"posture":{"packageCache":{"seed":"/srv/posture","managers":["cargo"]}}`)
	pc = r.caching.last().Sandbox.PackageCache
	if pc == nil || pc.Path != "/srv/posture" || pc.Mode != fleet.PackageCachePrivate {
		t.Fatalf("package cache = %+v, want the posture's own seed", pc)
	}
}

func TestPackageCachePolicy_ACreateMaySayNone(t *testing.T) {
	r := newCacheRig(t, createpolicy.Policy{cacheRule(sessionenv.Scope{}, fleet.PackageManagerGo)})
	r.create(t, "caching", `"sandbox":{"noPackageCache":true}`)
	if sb := r.caching.last().Sandbox; sb == nil || sb.PackageCache != nil {
		t.Fatalf("sandbox = %+v, want no cache for a create that said none", sb)
	}
	// A posture that confines says none through its own spelling.
	r.create(t, "caching", `"posture":{"files":{},"packageCache":{"none":true}}`)
	if sb := r.caching.last().Sandbox; sb == nil || sb.PackageCache != nil {
		t.Fatalf("sandbox = %+v, want no cache for a posture that said none", sb)
	}
}

func TestPackageCachePolicy_APostureThatSaysNoneKeepsItWhenThePolicyGivesTheSandbox(t *testing.T) {
	// The posture does not confine, so it leaves no sandbox to carry "none"; the
	// machine's sandbox default gives one afterwards and the cache must stay off.
	r := newCacheRig(t, createpolicy.Policy{
		sandboxRule(createpolicy.SandboxDefault, sessionenv.Scope{}, workProfile),
		cacheRule(sessionenv.Scope{}, fleet.PackageManagerGo),
	})
	r.create(t, "caching", `"posture":{"packageCache":{"none":true}}`)
	sb := r.caching.last().Sandbox
	if sb == nil || len(sb.WritePaths) != 1 {
		t.Fatalf("sandbox = %+v, want the policy's profile", sb)
	}
	if sb.PackageCache != nil {
		t.Fatalf("package cache = %+v, want none: the posture said so", sb.PackageCache)
	}
}

func TestPackageCachePolicy_ItNeverConfinesACreate(t *testing.T) {
	r := newCacheRig(t, createpolicy.Policy{cacheRule(sessionenv.Scope{}, fleet.PackageManagerGo)})
	r.create(t, "caching", "")
	if sb := r.caching.last().Sandbox; sb != nil {
		t.Fatalf("sandbox = %+v: a default cache confined a create that asked for no sandbox", sb)
	}
}

func TestPackageCachePolicy_ASandboxTheMachineGivesCountsAsTheCreatesOwn(t *testing.T) {
	r := newCacheRig(t, createpolicy.Policy{
		sandboxRule(createpolicy.SandboxRequired, sessionenv.Scope{}, workProfile),
		cacheRule(sessionenv.Scope{}, fleet.PackageManagerGo),
	})
	r.create(t, "caching", "")
	sb := r.caching.last().Sandbox
	if sb == nil || sb.PackageCache == nil || sb.PackageCache.Path != "/srv/seed" {
		t.Fatalf("sandbox = %+v, want the profile and the seed", sb)
	}
	// The operator's seed is not held to the profile's paths: it is not under
	// /srv/data or /srv/work, and the create is not refused for it.
	r.create(t, "caching", `"sandbox":{"readPaths":["/srv/data"],"network":"closed"}`)
}

func TestPackageCachePolicy_ItIsNotAppliedWhereTheRuntimeCannotStartFromIt(t *testing.T) {
	scope := sessionenv.Scope{}
	r := newCacheRig(t, createpolicy.Policy{cacheRule(scope, fleet.PackageManagerGo, fleet.PackageManagerNpm)})
	// confined has no package-cache mode at all; goonly cannot point npm at one;
	// neither is refused for it.
	r.create(t, "confined", `"sandbox":{}`)
	if sb := r.confine.last().Sandbox; sb == nil || sb.PackageCache != nil {
		t.Errorf("confined: sandbox = %+v, want it untouched", sb)
	}
	r.create(t, "goonly", `"sandbox":{}`)
	if sb := r.goOnly.last().Sandbox; sb == nil || sb.PackageCache != nil {
		t.Errorf("goonly: sandbox = %+v, want it untouched", sb)
	}
	r.create(t, "plain", "")
}

func TestPackageCachePolicy_ASelectorMatchesOnlyWhatItNames(t *testing.T) {
	r := newCacheRig(t, createpolicy.Policy{
		cacheRule(sessionenv.Scope{Agents: []string{"builder"}}, fleet.PackageManagerCargo),
		cacheRule(sessionenv.Scope{Runtimes: []string{"caching"}}, fleet.PackageManagerNpm),
	})
	r.create(t, "caching", `"agent":"builder","sandbox":{}`)
	if pc := r.caching.last().Sandbox.PackageCache; pc == nil || pc.Managers[0] != fleet.PackageManagerCargo {
		t.Errorf("builder: %+v, want the first matching rule", pc)
	}
	r.create(t, "caching", `"sandbox":{}`)
	if pc := r.caching.last().Sandbox.PackageCache; pc == nil || pc.Managers[0] != fleet.PackageManagerNpm {
		t.Errorf("other: %+v, want the runtime rule", pc)
	}
	r.create(t, "goonly", `"sandbox":{}`)
	if pc := r.goOnly.last().Sandbox.PackageCache; pc != nil {
		t.Errorf("goonly: %+v, want no cache: the runtime rule names another runtime", pc)
	}
}

func TestPackageCachePolicy_NoRuleLeavesACreateAsItWas(t *testing.T) {
	r := newCacheRig(t, nil)
	r.create(t, "caching", `"sandbox":{}`)
	if sb := r.caching.last().Sandbox; sb == nil || sb.PackageCache != nil {
		t.Fatalf("sandbox = %+v, want no cache with no rule", sb)
	}
}

func TestPackageCachePolicy_TheNoneSpellingsExcludeACache(t *testing.T) {
	r := newCacheRig(t, nil)
	for name, body := range map[string]string{
		"sandbox": `"sandbox":{"noPackageCache":true,"packageCache":{"path":"/srv/x"}}`,
		"posture": `"posture":{"packageCache":{"none":true,"seed":"/srv/x"}}`,
	} {
		r.n++
		code, _, raw := carryCreate(t, r.srv, testToken, "pc-none-"+name, `{"runtime":"caching","cwd":"/w",`+body+`}`)
		if code != http.StatusBadRequest || !strings.Contains(raw, "none") && !strings.Contains(raw, "noPackageCache") {
			t.Errorf("%s: status %d: %s, want a 400 naming the clash", name, code, raw)
		}
	}
}

func TestRuntimes_ReportTheDefaultPackageCacheThatReachesEachRuntime(t *testing.T) {
	r := newCacheRig(t, createpolicy.Policy{
		cacheRule(sessionenv.Scope{Runtimes: []string{"caching", "goonly"}, Agents: []string{"builder"}}, fleet.PackageManagerGo, fleet.PackageManagerNpm),
		cacheRule(sessionenv.Scope{Runtimes: []string{"caching"}}, fleet.PackageManagerCargo),
	})
	resp, err := http.DefaultClient.Do(authedRequest(t, http.MethodGet, r.srv.URL+"/v1/runtimes", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var rows fleet.Collection[fleet.RuntimeInfo]
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		t.Fatal(err)
	}
	byRuntime := map[fleet.RuntimeId]fleet.RuntimeInfo{}
	for _, row := range rows.Items() {
		byRuntime[row.Runtime] = row
	}
	c := byRuntime["caching"].PackageCachePolicy
	if len(c) != 2 || c[0].Seed != "/srv/seed" || len(c[0].Managers) != 2 || c[0].AppliesTo == nil || c[0].AppliesTo.Agents[0] != "builder" || !c[0].Enforceable {
		t.Errorf("caching = %+v, want both rules in the order tried, the first scoped to the builder", c)
	}
	if len(c) == 2 && (c[1].AppliesTo != nil || !c[1].Enforceable) {
		t.Errorf("caching rule 1 = %+v, want unscoped and enforceable", c[1])
	}
	g := byRuntime["goonly"].PackageCachePolicy
	if len(g) != 1 || g[0].Enforceable {
		t.Errorf("goonly = %+v, want the one rule that reaches it, not enforceable (npm cannot be pointed at a cache there)", g)
	}
	if got := byRuntime["plain"].PackageCachePolicy; len(got) != 0 {
		t.Errorf("plain = %+v: no rule names it", got)
	}
}

func TestRuntimes_ANoPackageCachePolicyIsAnAbsentField(t *testing.T) {
	r := newCacheRig(t, createpolicy.Policy{sandboxRule(createpolicy.SandboxDefault, sessionenv.Scope{}, workProfile)})
	resp, err := http.DefaultClient.Do(authedRequest(t, http.MethodGet, r.srv.URL+"/v1/runtimes", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw["items"]), "packageCachePolicy") {
		t.Errorf("a machine with no packageCache rule reports one: %s", raw["items"])
	}
}
