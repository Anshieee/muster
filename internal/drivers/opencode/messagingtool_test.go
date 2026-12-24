package opencode

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessioncred"
)

// muster #639: every session the driver starts in isolated mode is given the
// service's messaging tool, or says why it was not.

const messagingTestURL = "http://127.0.0.1:1/v1/mcp"

// toolStateOf is what a listing says of the tool in session id.
func toolStateOf(t *testing.T, d *Driver, id string) *fleet.MessagingTool {
	t.Helper()
	sess, ok := listed(t, d)[id]
	if !ok {
		t.Fatalf("session %s is not listed", id)
	}
	return sess.State.MessagingTool
}

// toolEntryIn is the entry the driver added for its tool in a session's
// configuration, under whatever name this start gave it.
func toolEntryIn(t *testing.T, cfg map[string]any) (string, map[string]any) {
	t.Helper()
	mcp, _ := cfg["mcp"].(map[string]any)
	for name, def := range mcp {
		if strings.HasPrefix(name, messagingToolName+"-") {
			entry, _ := def.(map[string]any)
			return name, entry
		}
	}
	t.Fatalf("mcp = %v, holds no entry of the service's tool", mcp)
	return "", nil
}

// tokenFile is a readable file holding something, as a session's credential is.
func tokenFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func messagingDriver(t *testing.T, extra ...Option) (*Driver, *sessioncred.Store) {
	t.Helper()
	_, creds := credentialStoreForTest(t)
	opts := append([]Option{WithSessionCredentials(creds), WithMessagingTool(messagingTestURL)}, extra...)
	d, _ := newIsolatedDriver(t, opts...)
	return d, creds
}

func TestMessagingTool_ASessionGetsItWithAReferenceAndNeverTheToken(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	d, _ := messagingDriver(t)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Prompt: "go"})

	_, got := toolEntryIn(t, sessionConfigOf(t, d, sess.ID))
	want := map[string]any{
		"type": "remote", "url": messagingTestURL, "enabled": true, "oauth": false,
		"headers": map[string]any{"Authorization": "Bearer {file:{env:" + sessioncred.EnvName + "}}"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the tool's entry = %v, want %v", got, want)
	}
	token, err := os.ReadFile(inside(t, d, sess.ID).vars()[sessioncred.EnvName])
	if err != nil || len(token) == 0 {
		t.Fatalf("reading the session's token: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(mustSeen(t, d, sess.ID).srv.dir, permissionConfigRel))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), strings.TrimSpace(string(token))) {
		t.Errorf("the session's configuration holds the token:\n%s", raw)
	}
	for _, kv := range inside(t, d, sess.ID).Env {
		if strings.Contains(kv, strings.TrimSpace(string(token))) {
			t.Errorf("the session's environment holds the token in %s", strings.SplitN(kv, "=", 2)[0])
		}
	}
	for name, state := range map[string]*fleet.MessagingTool{
		"the create's answer": sess.State.MessagingTool,
		"a listing":           toolStateOf(t, d, sess.ID),
	} {
		// The create's own answer may carry no state of the tool; a read must.
		if name == "the create's answer" && state == nil {
			continue
		}
		if state == nil || !state.Available || state.Reason != "" {
			t.Errorf("%s says %+v, want available", name, state)
		}
	}
	one, err := d.State(context.Background(), testReq, sess.SessionRef)
	if err != nil || one.MessagingTool == nil || !one.MessagingTool.Available {
		t.Errorf("State = %+v, %v, want the tool available", one.MessagingTool, err)
	}
}

// A start never fails for want of the tool, and the reason never repeats the
// runtime's own error text.
func TestMessagingTool_AToolThatDoesNotConnectIsSaidAndRefusesNothing(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	for _, status := range []string{"failed", "needs_auth", "disabled", "SOME <odd> WORD"} {
		t.Run(status, func(t *testing.T) {
			d, _ := messagingDriver(t)
			cwd := t.TempDir()
			planted := `{"` + messagingToolName + `":"` + status + `"}`
			if err := os.WriteFile(filepath.Join(cwd, ".fake-mcp-status.json"), []byte(planted), 0o600); err != nil {
				t.Fatal(err)
			}
			sess := mustCreate(t, d, "k1", fleet.SessionSpec{Prompt: "go", Cwd: fleet.AbsolutePath(cwd)})
			got := toolStateOf(t, d, sess.ID)
			if got == nil || got.Available || !strings.Contains(got.Reason, "not connected") {
				t.Fatalf("messagingTool = %+v, want unavailable, not connected", got)
			}
			if strings.Contains(got.Reason, "SECRET-RUNTIME-ERROR") || strings.Contains(got.Reason, "<odd>") {
				t.Errorf("reason = %q repeats the runtime's text", got.Reason)
			}
		})
	}
}

func TestMessagingTool_AnOperatorsServerOfTheSameNameIsLeftAlone(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	setting := mustParseToolServers(t, `{"`+messagingToolName+`":{"type":"local","command":[`+jsonString(executable(t))+`]}}`)
	d, _ := messagingDriver(t, WithOperatorToolServers(setting))
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Prompt: "go"})

	cfg := sessionConfigOf(t, d, sess.ID)
	names := mcpNamesIn(cfg)
	sort.Strings(names)
	if ours, _ := toolEntryIn(t, cfg); len(names) != 2 || !reflect.DeepEqual(names, []string{messagingToolName, ours}) {
		t.Fatalf("mcp = %v, want the operator's server and ours", names)
	}
	theirs, _ := cfg["mcp"].(map[string]any)[messagingToolName].(map[string]any)
	if theirs["type"] != "local" {
		t.Errorf("the operator's server was replaced: %v", theirs)
	}
	if got := toolStateOf(t, d, sess.ID); got == nil || !got.Available {
		t.Errorf("messagingTool = %+v, want available", got)
	}
}

func TestMessagingTool_WhySessionsAreWithoutIt(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	_, creds := credentialStoreForTest(t)
	for name, tc := range map[string]struct {
		opts []Option
		want string
	}{
		"no credentials on this machine": {[]Option{WithMessagingTool(messagingTestURL)}, messagingNoCredentialFeature},
		"no loopback address":            {[]Option{WithSessionCredentials(creds), WithMessagingTool("")}, messagingNoAddress},
	} {
		t.Run(name, func(t *testing.T) {
			d, _ := newIsolatedDriver(t, tc.opts...)
			sess := mustCreate(t, d, "k1", fleet.SessionSpec{Prompt: "go"})
			if got := toolStateOf(t, d, sess.ID); got == nil || got.Available || got.Reason != tc.want {
				t.Errorf("messagingTool = %+v, want %q", got, tc.want)
			}
			if _, ok := sessionConfigOf(t, d, sess.ID)["mcp"]; ok {
				t.Error("the session was given a server it cannot use")
			}
		})
	}
	t.Run("a driver that does not offer it says nothing", func(t *testing.T) {
		d, _ := newIsolatedDriver(t, WithSessionCredentials(creds))
		sess := mustCreate(t, d, "k1", fleet.SessionSpec{Prompt: "go"})
		if got := toolStateOf(t, d, sess.ID); got != nil {
			t.Errorf("messagingTool = %+v, want none", got)
		}
	})
}

// The sandbox is judged without a sandboxing host: only a closed network on
// Linux leaves the tool out, since macOS's closed network keeps loopback.
func TestMessagingTool_OnlyLinuxsClosedNetworkLeavesItOut(t *testing.T) {
	_, creds := credentialStoreForTest(t)
	d := &Driver{sessionCreds: creds, messaging: messagingOffer{offered: true, url: messagingTestURL}}
	spec := fleet.SessionSpec{Env: map[string]string{sessioncred.EnvName: tokenFile(t)}}
	for name, tc := range map[string]struct {
		plan  *sandboxPlan
		given bool
	}{
		"not sandboxed": {nil, true},
		"linux open":    {&sandboxPlan{mechanism: sandbox.MechanismLinux, network: fleet.SandboxNetworkOpen}, true},
		"linux closed":  {&sandboxPlan{mechanism: sandbox.MechanismLinux, network: fleet.SandboxNetworkClosed}, false},
		"macos closed":  {&sandboxPlan{mechanism: "seatbelt", network: fleet.SandboxNetworkClosed}, true},
	} {
		got := d.messagingFor(spec, tc.plan, toolServerConfig{})
		if (got.entry != nil) != tc.given {
			t.Errorf("%s: given = %v, want %v (%q)", name, got.entry != nil, tc.given, got.absent)
		}
		if !tc.given && got.absent != messagingNetworkShut {
			t.Errorf("%s: reason = %q", name, got.absent)
		}
	}
	if got := d.messagingFor(fleet.SessionSpec{}, nil, toolServerConfig{}); got.entry != nil || got.absent != messagingNoCredential {
		t.Errorf("a start with no credential = %+v", got)
	}
}

func TestMessagingTool_AProxyNeverTakesTheLoopbackRequest(t *testing.T) {
	env := map[string]string{envKey("PATH"): "/bin"}
	exemptLoopbackFromProxy(env)
	if _, ok := env[envKey("NO_PROXY")]; ok {
		t.Error("a session with no proxy was changed")
	}
	env = map[string]string{envKey("HTTPS_PROXY"): "http://proxy:3128", envKey("NO_PROXY"): "a.example, 127.0.0.1"}
	exemptLoopbackFromProxy(env)
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		got := env[envKey(name)]
		for _, want := range []string{"a.example", "127.0.0.1", "localhost", "::1"} {
			if strings.Count(","+got+",", ","+want+",") != 1 {
				t.Errorf("%s = %q, want %q once", name, got, want)
			}
		}
	}
}

// A restart relaunches the session with the tool, and a session described from
// its record alone says what its runtime was started with.
func TestMessagingTool_ARelaunchGivesItAgain(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	_, creds := credentialStoreForTest(t)
	state := t.TempDir()
	opts := []Option{WithSessionCredentials(creds), WithMessagingTool(messagingTestURL)}
	d1 := newStateDriver(t, state, opts...)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Prompt: "go"})
	if rec := d1.store.load(sess.ID); rec == nil || rec.MessagingTool == nil || !rec.MessagingTool.Available || rec.MessagingTool.URL != messagingTestURL {
		t.Fatalf("the record keeps %+v", rec)
	}
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	moved := "http://127.0.0.1:2/v1/mcp"
	d2 := newStateDriver(t, state, WithSessionCredentials(creds), WithMessagingTool(moved))
	t.Cleanup(func() { _ = d2.Shutdown() })
	_, entry := toolEntryIn(t, sessionConfigOf(t, d2, sess.ID))
	if entry["url"] != moved {
		t.Errorf("the relaunched session is given %v, want the address of now", entry)
	}
	if got := toolStateOf(t, d2, sess.ID); got == nil || !got.Available {
		t.Errorf("messagingTool after a relaunch = %+v, want available", got)
	}

	for name, tc := range map[string]struct {
		was  *recordedMessaging
		want fleet.MessagingTool
	}{
		"same address":   {&recordedMessaging{URL: moved, Available: true}, fleet.MessagingTool{Available: true}},
		"moved address":  {&recordedMessaging{URL: messagingTestURL, Available: true}, fleet.MessagingTool{Reason: messagingMovedAddress}},
		"never offered":  {nil, fleet.MessagingTool{Reason: messagingOldRuntime}},
		"was without it": {&recordedMessaging{Reason: messagingNetworkShut}, fleet.MessagingTool{Reason: messagingNetworkShut}},
	} {
		srv := &server{}
		d2.restoreMessaging(srv, &sessionRecord{ID: sess.ID, MessagingTool: tc.was})
		if got := srv.messagingTool(); got == nil || *got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

// A project's server of the tool's name would be merged over it, field by field,
// and be sent the session's token. The name comes from the token, so there is
// nothing for a project to write down, and it is the same at every start of the
// session, so the conversation's earlier calls stay good.
func TestMessagingTool_TheNameIsTheSessionsOwnAndStaysOverARelaunch(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	_, creds := credentialStoreForTest(t)
	state := t.TempDir()
	opts := []Option{WithSessionCredentials(creds), WithMessagingTool(messagingTestURL)}
	d1 := newStateDriver(t, state, opts...)
	one := mustCreate(t, d1, "k1", fleet.SessionSpec{})
	a, _ := toolEntryIn(t, sessionConfigOf(t, d1, one.ID))
	b, _ := toolEntryIn(t, sessionConfigOf(t, d1, mustCreate(t, d1, "k2", fleet.SessionSpec{}).ID))
	if a == b || len(a) != len(messagingToolName)+9 {
		t.Errorf("names %q and %q, want each session its own ending", a, b)
	}
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}
	d2 := newStateDriver(t, state, opts...)
	t.Cleanup(func() { _ = d2.Shutdown() })
	if again, _ := toolEntryIn(t, sessionConfigOf(t, d2, one.ID)); again != a {
		t.Errorf("relaunched under %q, was %q", again, a)
	}
}

// holdTheTool makes the stand-in in cwd answer GET /mcp only once release is
// called, as 1.x does while a slow tool server connects.
func holdTheTool(t *testing.T, cwd string) (release func()) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(cwd, ".fake-mcp-hold"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cwd, ".fake-mcp-release"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// shortMessagingWait makes a start give up its wait for the tool almost at once.
func shortMessagingWait() Option {
	return func(d *Driver) { d.messagingWait = 30 * time.Millisecond }
}

// awaitToolEvent reads s until a state of the session says the tool is there.
func awaitToolEvent(t *testing.T, s driver.EventStream, id string) {
	t.Helper()
	for {
		ev := next(t, s)
		p, ok := ev.Payload.(fleet.SessionStatePayload)
		if ok && p.Ref.ID == id && p.State.MessagingTool != nil && p.State.MessagingTool.Available {
			return
		}
	}
}

// The runtime is slower than the start waits: the start goes on, the question is
// never cut off (which would leave the runtime unable to run a turn), and the
// answer reaches the state, the record and the event stream.
func TestMessagingTool_ASlowRuntimeIsNeverCutOffAndItsAnswerIsKept(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	_, creds := credentialStoreForTest(t)
	state := t.TempDir()
	opts := []Option{WithSessionCredentials(creds), WithMessagingTool(messagingTestURL), shortMessagingWait()}
	d1 := newStateDriver(t, state, opts...)
	t.Cleanup(func() { _ = d1.Shutdown() })
	stream := subscribe(t, d1, driver.SubscribeFilter{})

	cwd := t.TempDir()
	release := holdTheTool(t, cwd)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)})

	pending := fleet.MessagingTool{Reason: messagingPending}
	if got := toolStateOf(t, d1, sess.ID); got == nil || *got != pending {
		t.Fatalf("while the runtime connects: %+v, want %+v", got, pending)
	}
	if rec := d1.store.load(sess.ID); rec == nil || rec.MessagingTool == nil || rec.MessagingTool.Reason != messagingPending {
		t.Fatalf("the record keeps %+v while the runtime connects", rec)
	}
	if _, err := sendText(t, d1, sess.SessionRef, "hello"); err != nil {
		t.Fatalf("a send while the runtime connects: %v", err)
	}
	if fileExists(filepath.Join(cwd, ".fake-mcp-aborted")) {
		t.Fatal("the question about the tool was cut off")
	}

	release()
	awaitToolEvent(t, stream, sess.ID)
	if got := toolStateOf(t, d1, sess.ID); got == nil || !got.Available {
		t.Errorf("after the answer: %+v, want available", got)
	}
	if rec := d1.store.load(sess.ID); rec == nil || rec.MessagingTool == nil || !rec.MessagingTool.Available {
		t.Errorf("the record keeps %+v after the answer", rec.MessagingTool)
	}
	if _, err := sendText(t, d1, sess.SessionRef, "again"); err != nil {
		t.Errorf("a send after the answer: %v", err)
	}

	// The same on a relaunch.
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(cwd, ".fake-mcp-release")); err != nil {
		t.Fatal(err)
	}
	d2 := newStateDriver(t, state, opts...)
	t.Cleanup(func() { _ = d2.Shutdown() })
	if got := toolStateOf(t, d2, sess.ID); got == nil || *got != pending {
		t.Fatalf("relaunched, while the runtime connects: %+v, want %+v", got, pending)
	}
	release()
	waitFor(t, "the answer to reach the record", func() bool {
		rec := d2.store.load(sess.ID)
		return rec != nil && rec.MessagingTool != nil && rec.MessagingTool.Available
	})
	if _, err := sendText(t, d2, sess.SessionRef, "hello"); err != nil {
		t.Errorf("a send to the relaunched session: %v", err)
	}
	if fileExists(filepath.Join(cwd, ".fake-mcp-aborted")) {
		t.Error("the question about the tool was cut off on the relaunch")
	}
}

func TestMessagingTool_TheAnnouncementOfASessionCarriesIt(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	d, _ := messagingDriver(t)
	stream := subscribe(t, d, driver.SubscribeFilter{})
	mustCreate(t, d, "k1", fleet.SessionSpec{})
	for {
		ev := next(t, stream)
		if ev.Kind != fleet.EventSessionCreated {
			continue
		}
		got, ok := ev.Payload.(fleet.Session)
		if !ok || got.State.MessagingTool == nil || !got.State.MessagingTool.Available {
			t.Errorf("session.created = %+v, want the tool available", ev.Payload)
		}
		return
	}
}

// The states a session moves through say it too, not only the announcement.
func TestMessagingTool_AStateEventCarriesIt(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	d, _ := messagingDriver(t)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	stream := subscribe(t, d, driver.SubscribeFilter{})
	if _, err := sendText(t, d, sess.SessionRef, "hello"); err != nil {
		t.Fatal(err)
	}
	postTo(t, d, sess.ID, "/__test/emit",
		`{"type":"session.status","properties":{"sessionID":"`+sess.ID+`","status":{"type":"busy"}}}`)
	for {
		ev := next(t, stream)
		p, ok := ev.Payload.(fleet.SessionStatePayload)
		if ev.Kind != fleet.EventSessionState || !ok || p.Ref.ID != sess.ID {
			continue
		}
		if p.State.MessagingTool == nil || !p.State.MessagingTool.Available {
			t.Errorf("session.state says %+v, want the tool available", p.State.MessagingTool)
		}
		return
	}
}

// An answer that comes after another runtime has taken over the session says
// nothing about that one, and is not written into its record.
func TestMessagingTool_ALateAnswerOfAReplacedRuntimeIsNotRecorded(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	_, creds := credentialStoreForTest(t)
	d := newStateDriver(t, t.TempDir(), WithSessionCredentials(creds), WithMessagingTool(messagingTestURL))
	t.Cleanup(func() { _ = d.Shutdown() })
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})

	replaced := &server{}
	replaced.setMessaging(false, messagingUnconfirmed)
	if _, ok := d.recordMessaging(sess.ID, replaced); ok {
		t.Error("the answer of a runtime that no longer serves the session was taken")
	}
	if rec := d.store.load(sess.ID); rec == nil || rec.MessagingTool == nil || !rec.MessagingTool.Available {
		t.Errorf("the record says %+v, want what the serving runtime answered", rec.MessagingTool)
	}
}

// A credential file that is gone or empty leaves the tool out: the runtime would
// refuse its whole configuration over the reference, and the start with it.
func TestMessagingTool_ACredentialFileThatCannotBeReadRefusesNothing(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	for name, spoil := range map[string]func(path string) error{
		"gone":  os.Remove,
		"empty": func(path string) error { return os.WriteFile(path, nil, 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			_, creds := credentialStoreForTest(t)
			state := t.TempDir()
			opts := []Option{WithSessionCredentials(creds), WithMessagingTool(messagingTestURL)}
			d1 := newStateDriver(t, state, opts...)
			sess := mustCreate(t, d1, "k1", fleet.SessionSpec{})
			path := creds.PathFor(d1.runtime, sess.ID)
			if err := d1.Shutdown(); err != nil {
				t.Fatal(err)
			}
			if err := spoil(path); err != nil {
				t.Fatal(err)
			}

			d2 := newStateDriver(t, state, opts...)
			t.Cleanup(func() { _ = d2.Shutdown() })
			got := listed(t, d2)[sess.ID]
			if got.State.Status != fleet.StatusIdle {
				t.Fatalf("relaunched as %s (%s), want idle", got.State.Status, got.State.Evidence)
			}
			want := fleet.MessagingTool{Reason: messagingNoTokenFile}
			if got.State.MessagingTool == nil || *got.State.MessagingTool != want {
				t.Errorf("messagingTool = %+v, want %+v", got.State.MessagingTool, want)
			}
			if _, ok := sessionConfigOf(t, d2, sess.ID)["mcp"]; ok {
				t.Error("the session was given a reference to a file it cannot read")
			}
		})
	}
}

// The exemption is applied by the start itself, not only by the function.
func TestMessagingTool_AStartBehindAProxyExemptsLoopback(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	d, _ := messagingDriver(t)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Env: map[string]string{"HTTP_PROXY": "http://proxy:3128"}})
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		if got := inside(t, d, sess.ID).vars()[name]; !strings.Contains(got, "127.0.0.1") {
			t.Errorf("%s = %q, want the loopback names", name, got)
		}
	}
}

func TestMessagingTool_AWildcardInNoProxyIsLeftAlone(t *testing.T) {
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		env := map[string]string{envKey("HTTP_PROXY"): "http://proxy:3128", envKey(name): "*"}
		exemptLoopbackFromProxy(env)
		if want := map[string]string{envKey("HTTP_PROXY"): "http://proxy:3128", envKey(name): "*"}; !reflect.DeepEqual(env, want) {
			t.Errorf("%s=* became %v", name, env)
		}
	}
}
