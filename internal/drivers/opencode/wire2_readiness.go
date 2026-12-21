package opencode

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/privfs"
)

// The 2.x configuration window (muster #696).
//
// A 2.x server answers HTTP before it has loaded its configuration
// (docs/adr/575, "the window"): the default agent holds only the rules it ships
// with until this start's configuration arrives, which the runtime announces
// with the `agent.updated` event. A session created against the window races
// it — a first turn sent before the configuration landed runs under the default
// agent, without this session's own permission rules, provider policy or
// agents. 1.x has no such window: its readiness route answers only once the
// server is up with its configuration, so this wait is 2.x only.
//
// The signal the driver asks for by hand, rather than following the event bus,
// is the marker rule it writes into the session's own configuration: a
// start-unique `external_directory` pattern that matches no real path, so it is
// inert, and that the driver then looks for in what the runtime says its agents
// hold. Finding it is the same fact as the `agent.updated` event — the
// configuration this start wrote is the one the runtime is running with — and
// it needs no event subscription, no agent id, and no parsing of a shape the
// runtime may change.

// wire2ReadinessToken returns a start-unique token for the marker rule. The
// per-start value is what makes "found" mean THIS start's configuration and not
// a previous one's still in the runtime's memory.
func wire2ReadinessToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("opencode: preparing the readiness marker: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// wire2MarkerPattern is the `external_directory` pattern the marker rule uses.
// It is a literal directory name no real path has, so a rule for it can never
// grant or deny anything a session asks about.
func wire2MarkerPattern(token string) string { return "muster-readiness-" + token + "/*" }

// writeWire2ReadinessMarker adds the start's marker rule to the session's
// configuration after writeSessionConfig has written it, and returns the token
// the rule carries. It is a 2.x-only step, called from the launch path right
// after writeSessionConfig so the file the runtime is handed holds the marker
// from its first read.
//
// The marker lives under `permission.external_directory`, the same block a
// pre-approved session's outside-directory rules use; the rule is appended (the
// runtime lets the last match win, and the pattern matches nothing real) and the
// block is created if this session had none, so the wait can be asked of any
// session. A configuration this driver did not just write, or one it cannot
// parse, is an error the caller turns into a failed start.
func writeWire2ReadinessMarker(dir string) (string, error) {
	token, err := wire2ReadinessToken()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, permissionConfigRel)
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("opencode: reading the session's config for the readiness marker: %w", err)
	}
	out, err := wire2ConfigWithMarker(raw, token)
	if err != nil {
		return "", fmt.Errorf("opencode: the session's config is not the one this driver wrote: %w", err)
	}
	if err := privfs.WriteFile(path, append(out, '\n')); err != nil {
		return "", fmt.Errorf("opencode: writing the session's config with the readiness marker: %w", err)
	}
	return token, nil
}

// wire2ConfigWithMarker returns the session's configuration with the marker rule
// added to `permission.external_directory`, keeping the order and the text of
// every member already in it.
//
// It edits level by level with decodeObject (top, permission,
// external_directory) and carries every other member as the raw bytes it was
// read with. It must not decode into a map[string]any and encode again: that
// sorts every object's keys, and in a permission map the order is the meaning —
// the runtime lets the last match win, so an operator's
// `{"git push *":"allow","*":"deny"}` would come back reordered and inverted
// (muster #696 round 3). The marker is appended as the last `external_directory`
// entry, after every rule already there.
func wire2ConfigWithMarker(raw []byte, token string) ([]byte, error) {
	top, err := decodeObject(raw)
	if err != nil {
		return nil, err
	}

	permAt := memberIndex(top, "permission")
	var perm []member
	if permAt >= 0 {
		if perm, err = decodeObject(top[permAt].value); err != nil {
			return nil, err
		}
	}

	extAt := memberIndex(perm, "external_directory")
	var ext []member
	if extAt >= 0 {
		if ext, err = decodeObject(perm[extAt].value); err != nil {
			return nil, err
		}
	}
	ext = append(ext, member{key: wire2MarkerPattern(token), value: json.RawMessage(`"deny"`)})
	extRaw, err := encodeOrderedObject(ext)
	if err != nil {
		return nil, err
	}
	perm = setMember(perm, extAt, "external_directory", extRaw)

	permRaw, err := encodeOrderedObject(perm)
	if err != nil {
		return nil, err
	}
	top = setMember(top, permAt, "permission", permRaw)

	return encodeOrderedObject(top)
}

// memberIndex is the position of key in members, or -1 when it is absent.
func memberIndex(members []member, key string) int {
	for i, m := range members {
		if m.key == key {
			return i
		}
	}
	return -1
}

// setMember replaces the value of members[at] when at is a real position, and
// otherwise appends a new member with that key and value.
func setMember(members []member, at int, key string, value json.RawMessage) []member {
	if at >= 0 {
		members[at].value = value
		return members
	}
	return append(members, member{key: key, value: value})
}

// encodeOrderedObject writes members as one JSON object in the order given, each
// value as the bytes it already carries. json.Marshal* would sort an object's
// keys, which is exactly what must not happen to a permission map.
func encodeOrderedObject(members []member) ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, m := range members {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(m.key)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		if len(m.value) == 0 {
			b.WriteString("null")
			continue
		}
		b.Write(m.value)
	}
	b.WriteByte('}')
	var out bytes.Buffer
	if err := json.Indent(&out, b.Bytes(), "", "  "); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// wire2AgentRoute is where the runtime says what its agents hold (docs/adr/575:
// `GET /api/agent`). The whole list is read, not one agent's entry, so the wait
// needs no agent id and cannot be defeated by the default agent's name.
const wire2AgentRoute = "/api/agent"

// readyVersionMismatchError is the refusal when the version the runtime reports
// on its readiness route is not the version the binary reported (muster #696
// item 5): the process answering on the port is not the one this start
// resolved, so nothing should be created against it.
type readyVersionMismatchError struct{ want, got string }

func (e *readyVersionMismatchError) Error() string {
	if e.got == "" {
		return "opencode: the runtime answering the readiness route did not report a version; expected " + e.want
	}
	return "opencode: the runtime answering the readiness route reports version " + e.got + ", not the " + e.want + " the binary reported"
}

// readyVersionOf reads the version a readiness answer reports, from resp.
func readyVersionOf(resp *http.Response) string {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return readyVersion(body)
}

// readyVersion reads the runtime version a readiness answer reports (muster #696
// item 5): the `version` field of the `/api/info` object, with the 2.x
// `{data: ...}` wrapper stripped first if it is there (docs/adr/575). An answer
// that is not an object, or has no version, reports "" — the caller reports the
// mismatch rather than guessing a version from another field.
func readyVersion(body []byte) string {
	var m map[string]any
	if err := json.Unmarshal(wire2Unwrap(body), &m); err != nil {
		return ""
	}
	v, _ := m["version"].(string)
	return v
}

// waitForConfigLoaded blocks until the runtime reports the configuration this
// start wrote — its marker rule present in what the agents hold — the child
// exits, or the readiness budget runs out. It is 2.x only; the caller runs it
// after the readiness wait and before anything is created on the server.
//
// A body that is not the agent list (a redirect, a page) simply does not carry
// the token and is polled again, exactly as a body that is still the default
// agent's does: the ONE thing that ends the wait early is the token, and a
// server that never loads this start's configuration ends it as a timeout the
// caller reports, rather than a start that silently ran with the wrong rules.
func waitForConfigLoaded(ctx context.Context, srv *server, token string, exited <-chan struct{}) error {
	budget := readyBudget(ctx)
	cctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	client := &http.Client{Timeout: 2 * time.Second}
	ticker := time.NewTicker(readyPollInterval)
	defer ticker.Stop()

	for {
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, srv.baseURL+wire2AgentRoute, nil)
		if err == nil {
			req.SetBasicAuth(srv.username, srv.password)
			if resp, err := client.Do(req); err == nil {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK && bytes.Contains(body, []byte(token)) {
					return nil
				}
			}
		}
		select {
		case <-cctx.Done():
			if oerr := ctx.Err(); oerr != nil {
				return &driver.StepTimeout{Step: stepConfig, Err: oerr}
			}
			return &driver.StepTimeout{Step: stepConfig, Budget: budget, Err: cctx.Err()}
		case <-exited:
			return errExitedBeforeReady
		case <-ticker.C:
		}
	}
}
