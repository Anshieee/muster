package opencode

// The wire protocol a running opencode server speaks (muster #696, the split of
// the `launch` part of the plan on #575).
//
// The driver was written against the 1.x line: routes answered unwrapped, a
// session listing standing in for readiness. opencode 2.x is a different wire
// (docs/adr/575-opencode-2x-wire.md): every route lives under `/api/`, every
// answer is wrapped in `{data: ...}`, readiness is its own route, and several
// request and answer shapes moved. Rather than fork the call sites, the driver
// keeps its 1.x shapes and `exchange` (client.go) translates a request and its
// answer when the server it is talking to speaks 2.x. The protocol is chosen
// from the runtime's version, kept on the server that is running, and kept in
// the session's record, so a session that ran on one line is read back on that
// line and never started on the other by accident.
//
// The service keeps refusing a 2.x runtime (musters #667/#696): the range in
// runtimeversion.go does not change, and requireSupportedRuntime still refuses.
// The 2.x path here is reached only through the test seam (allowWire2) the rig
// uses to get past that refusal, while the service itself is unchanged.
type wireProtocol uint8

const (
	// wire1 is the 1.x line this service supports: `/session` routes answered
	// unwrapped, a 200 from `GET /session` as readiness.
	wire1 wireProtocol = iota
	// wire2 is the 2.x line: `/api/...` routes, every answer wrapped in
	// `{data: ...}`, `GET /api/info` as readiness.
	wire2
)

// String names the protocol the way a person reads it, for a log line or a
// reason. It never names a path or a version.
func (w wireProtocol) String() string {
	if w == wire2 {
		return "2.x"
	}
	return "1.x"
}

// wireForVersion is the ONE place the protocol is chosen from a runtime version
// (muster #696): an opencode 2.x runtime speaks the 2.x wire, and everything
// else — including a version that could not be read — the 1.x one the driver
// was built for. It is the same major-version split the supported range's upper
// bound is written at (runtimeversion.go), stated once.
func wireForVersion(v semver) wireProtocol {
	if v.set && v.major >= 2 {
		return wire2
	}
	return wire1
}

// The protocol as the session's record carries it (persist.go). A record from
// before the field existed has none, and reads as the 1.x line every session
// created before it ran on — the same forward-compatible shape as the record's
// other optional fields.
const (
	wire1RecordName = "1.x"
	wire2RecordName = "2.x"
)

// wireRecordName is the value the record's Wire field holds for w.
func (w wireProtocol) wireRecordName() string {
	if w == wire2 {
		return wire2RecordName
	}
	return wire1RecordName
}

// wireFromRecordName reads the protocol a record kept. Anything but the 2.x
// name — including the empty string of a record written before the field
// existed — is the 1.x line.
func wireFromRecordName(name string) wireProtocol {
	if name == wire2RecordName {
		return wire2
	}
	return wire1
}

// wire2Username is the basic-auth user a 2.x server accepts, always, whatever
// OPENCODE_SERVER_USERNAME it was started with (docs/adr/575 §2: a 2.x server
// answers 401 to any other user). The driver authenticates as this name against
// a 2.x server and keeps the 1.x name for 1.x.
const wire2Username = "opencode"

// usernameForWire is the basic-auth user the driver presents to a server on w:
// the name the driver itself was built with on the 1.x line (oneName, the
// driver's configured username), and the fixed name a 2.x server always accepts
// otherwise. The 1.x name is NOT assumed to be the default, because
// WithCredential can name a driver something else and the 1.x line honours
// whatever OPENCODE_SERVER_USERNAME the child was started with.
func usernameForWire(w wireProtocol, oneName string) string {
	if w == wire2 {
		return wire2Username
	}
	return oneName
}

// allowWire2 is the test seam the rig uses to get past the service's refusal of
// a 2.x runtime (muster #696). The service never sets it — 2.x stays refused in
// the service — so in production a start is always wire1, and only a test that
// holds a real 2.x binary turns it on.
type allowWire2 bool
