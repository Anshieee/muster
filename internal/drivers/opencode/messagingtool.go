package opencode

import (
	"context"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessioncred"
)

// The service's own messaging tool (muster #639).
//
// Every session started in isolated mode is given the tool that lists sessions,
// sends to one and answers one (muster #638), as one more remote server under
// the session's own `mcp` key, beside the operator's (operatortoolservers.go).
// It takes no setting of its own and applies to every permission mode, confined
// or not.
//
// It authenticates as the session, with the credential muster #637 mints for it.
// The entry carries a REFERENCE to the token file the session's environment
// names, `{file:{env:…}}`, which the runtime expands when it reads its
// configuration: the token is in no file the driver writes and in no environment
// variable. Both supported lines were measured doing this (1.19.6, 2.6.6).
//
// # It never refuses a start
//
// An operator's server that does not connect refuses the create, because a
// session meant to have it and silently without it is a failure. This one is the
// opposite: most sessions never send a message, so a start goes ahead without it
// and the session's state says so, with the reason (fleet.MessagingTool). That
// is why it is not in server.toolServers, the list both refusing checks read.
//
// # What reaches it
//
// The runtime connects a tool server when it starts and never tries a failed one
// again (measured on both lines), so whatever the address is must answer then:
// the service listens before this driver starts anything, and accepts the
// handshake from a credential that is not yet bound to a session.

// messagingToolName is what the server is called in a session's configuration;
// the runtime prefixes the tools' names with it. Distinct on purpose: a
// project's own server of the same name is merged over it, field by field.
const messagingToolName = "muster-sessions"

// messagingToolWait bounds how long a start waits for the runtime to say the
// tool is connected. The endpoint is this service on loopback.
const messagingToolWait = 5 * time.Second

// The reasons a session is without the tool. Fixed sentences: a runtime's own
// error text echoes addresses and commands.
const (
	messagingNoCredentialFeature = "this machine gives sessions no credential of their own (sessionCredentials is off), " +
		"and the tool authenticates with one"
	messagingNoCredential = "this session has no credential of its own, and the tool authenticates with one"
	messagingNoAddress    = "the service has no loopback address for the session to reach it on"
	messagingNetworkShut  = "the session's sandbox closes the network, and on Linux that includes loopback, " +
		"which is how the tool is reached"
	messagingUnconfirmed = "the session's runtime could not be asked whether the tool connected when it started"
	messagingOldRuntime  = "the session's runtime was started before the tool was offered; it is given the tool " +
		"when its runtime next starts"
	messagingMovedAddress = "the service's address has changed since the session's runtime started; it is given " +
		"the tool again when its runtime next starts"
)

// WithMessagingTool gives every session this driver starts in isolated mode the
// service's messaging tool (muster #639). endpoint is the URL of the endpoint on
// this machine's loopback address, or "" when the service has none, which the
// session's state then says. Without this option a session is neither given the
// tool nor said to be without it.
func WithMessagingTool(endpoint string) Option {
	return func(d *Driver) { d.messaging = messagingOffer{offered: true, url: endpoint} }
}

// messagingOffer is what WithMessagingTool was given.
type messagingOffer struct {
	offered bool
	url     string
}

// messagingStart is what one start does about the tool: the entry to write, or
// the reason there is none. The zero value is a driver that does not offer it.
type messagingStart struct {
	name   string
	entry  map[string]any
	absent string
}

// messagingFor decides what a start of spec does about the tool. It is judged
// again on every start, a relaunch and a wake included.
func (d *Driver) messagingFor(spec fleet.SessionSpec, plan *sandboxPlan, operator toolServerConfig) messagingStart {
	if !d.messaging.offered || d.shared != nil {
		return messagingStart{}
	}
	switch {
	case d.sessionCreds == nil:
		return messagingStart{absent: messagingNoCredentialFeature}
	case spec.Env[sessioncred.EnvName] == "":
		return messagingStart{absent: messagingNoCredential}
	case d.messaging.url == "":
		return messagingStart{absent: messagingNoAddress}
	case plan != nil && plan.mechanism == sandbox.MechanismLinux && plan.network == fleet.SandboxNetworkClosed:
		// macOS's closed network still allows loopback.
		return messagingStart{absent: messagingNetworkShut}
	}
	// An operator's server is never replaced or renamed; this one moves aside.
	name := messagingToolName
	for n := 2; operator.rendered[name] != nil; n++ {
		name = messagingToolName + "-" + strconv.Itoa(n)
	}
	return messagingStart{name: name, entry: map[string]any{
		"type": "remote",
		"url":  d.messaging.url,
		"headers": map[string]string{
			"Authorization": "Bearer {file:{env:" + sessioncred.EnvName + "}}",
		},
		// The endpoint takes the credential and nothing else: no sign-in of the
		// runtime's own.
		"oauth":   false,
		"enabled": true,
	}}
}

// servers is the `mcp` block of a session's configuration: the operator's
// servers, plus this one when it is given. The operator's map is not changed.
func (m messagingStart) servers(operator map[string]any) map[string]any {
	if m.entry == nil {
		return operator
	}
	out := make(map[string]any, len(operator)+1)
	for name, def := range operator {
		out[name] = def
	}
	out[m.name] = m.entry
	return out
}

// exemptLoopbackFromProxy adds the loopback names to NO_PROXY when the session's
// environment names a proxy. The 1.x line sends a request for a loopback address
// to HTTP_PROXY unless told otherwise (measured on 1.19.6), and the tool would
// then never connect. A session with no proxy is left as it is.
func exemptLoopbackFromProxy(env map[string]string) {
	proxied := false
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		if env[envKey(name)] != "" {
			proxied = true
		}
	}
	if !proxied {
		return
	}
	var list []string
	seen := map[string]bool{}
	add := func(value string) {
		for _, entry := range strings.Split(value, ",") {
			if entry = strings.TrimSpace(entry); entry != "" && !seen[entry] {
				seen[entry] = true
				list = append(list, entry)
			}
		}
	}
	add(env[envKey("NO_PROXY")])
	add(env[envKey("no_proxy")])
	add("127.0.0.1,localhost,::1")
	env[envKey("NO_PROXY")] = strings.Join(list, ",")
	env[envKey("no_proxy")] = strings.Join(list, ",")
}

// runtimeStatusWord is a runtime's status word, fit to be repeated to a reader.
var runtimeStatusWord = regexp.MustCompile(`^[a-z_ -]{1,32}$`)

// checkMessagingTool asks the session's runtime whether it connected the tool
// and records the answer on the server. It never fails a start.
func (d *Driver) checkMessagingTool(ctx context.Context, srv *server, cwd fleet.AbsolutePath) {
	if srv == nil || srv.messagingName == "" {
		return
	}
	// Bounded here as well: a runtime that does not answer must not spend the
	// whole of the start's deadline on a question the start does not depend on.
	ctx, cancel := context.WithTimeout(ctx, messagingToolWait)
	defer cancel()
	now, pause := d.settleClock()
	giveUpAt := now().Add(messagingToolWait)
	path := "/mcp?directory=" + url.QueryEscape(string(cwd))
	for {
		var status map[string]struct {
			Status string `json:"status"`
		}
		if err := d.do(ctx, srv, "GET", path, nil, &status); err != nil {
			srv.setMessaging(false, messagingUnconfirmed)
			return
		}
		st, listed := status[srv.messagingName]
		word := st.Status
		switch {
		case listed && word == toolServerConnectedStatus:
			srv.setMessaging(true, "")
			return
		case listed && word != "pending":
		case !listed && srv.wire == wire2:
			// 2.x lists a server once it has loaded the folder's configuration.
			word = "not listed"
		case !listed:
			// 1.x connects before it answers: what it does not list it will not.
			srv.setMessaging(false, messagingNotConnected("not listed"))
			return
		}
		settling := !listed || word == "pending"
		if !settling || !now().Before(giveUpAt) {
			srv.setMessaging(false, messagingNotConnected(word))
			return
		}
		select {
		case <-pause(toolServerSettleWait):
		case <-ctx.Done():
			srv.setMessaging(false, messagingUnconfirmed)
			return
		}
	}
}

func messagingNotConnected(word string) string {
	if !runtimeStatusWord.MatchString(word) {
		word = "something else"
	}
	return "the session's runtime reported the tool " + word + ", not connected, when it started"
}

// setMessaging records what is known of the tool in this server's session.
func (s *server) setMessaging(available bool, reason string) {
	s.messaging.Store(&fleet.MessagingTool{Available: available, Reason: reason})
}

// messagingTool is what a state of this server's session reports, nil when the
// driver does not say.
func (s *server) messagingTool() *fleet.MessagingTool {
	if s == nil {
		return nil
	}
	held := s.messaging.Load()
	if held == nil {
		return nil
	}
	out := *held
	return &out
}

// recordedMessaging is what a session's record keeps of the tool, so that a
// session found parked, or a runtime taken over, after a restart is described
// by what its runtime was started with.
type recordedMessaging struct {
	URL       string `json:"url,omitempty"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

// messagingRecord is what the record keeps for srv, nil when the driver does not
// offer the tool.
func (d *Driver) messagingRecord(srv *server) *recordedMessaging {
	held := srv.messagingTool()
	if held == nil {
		return nil
	}
	return &recordedMessaging{URL: d.messaging.url, Available: held.Available, Reason: held.Reason}
}

// restoreMessaging puts on srv, a server rebuilt from rec without a start, what
// can be said of the tool in the runtime that was started for it.
func (d *Driver) restoreMessaging(srv *server, rec *sessionRecord) {
	if !d.messaging.offered || d.shared != nil {
		return
	}
	was := rec.MessagingTool
	switch {
	case d.sessionCreds == nil:
		srv.setMessaging(false, messagingNoCredentialFeature)
	case was == nil:
		srv.setMessaging(false, messagingOldRuntime)
	case was.Available && was.URL != d.messaging.url:
		srv.setMessaging(false, messagingMovedAddress)
	default:
		srv.setMessaging(was.Available, was.Reason)
	}
}
