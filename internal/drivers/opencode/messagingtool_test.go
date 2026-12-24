package opencode

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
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

	mcp, _ := sessionConfigOf(t, d, sess.ID)["mcp"].(map[string]any)
	got, _ := mcp[messagingToolName].(map[string]any)
	want := map[string]any{
		"type": "remote", "url": messagingTestURL, "enabled": true, "oauth": false,
		"headers": map[string]any{"Authorization": "Bearer {file:{env:" + sessioncred.EnvName + "}}"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mcp[%s] = %v, want %v", messagingToolName, got, want)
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
	if want := []string{messagingToolName, messagingToolName + "-2"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("mcp = %v, want %v", names, want)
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
	spec := fleet.SessionSpec{Env: map[string]string{sessioncred.EnvName: "/token"}}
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
	mcp, _ := sessionConfigOf(t, d2, sess.ID)["mcp"].(map[string]any)
	entry, _ := mcp[messagingToolName].(map[string]any)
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
		d2.restoreMessaging(srv, &sessionRecord{MessagingTool: tc.was})
		if got := srv.messagingTool(); got == nil || *got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}
