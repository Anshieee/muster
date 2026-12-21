package tmux

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessioncred"
)

// muster #637: the wrapper must drop an inherited credential variable BEFORE
// it applies the caller's staged environment. A value inherited from the
// service's own environment could name a different session's token file, and an
// inherited value must never win — dropping it after the staged file would
// instead make the inherited value the winner whenever the create did not set
// one, which is exactly the wrong session's credential.
func TestEnvScriptDropsTheCredentialBeforeStaging(t *testing.T) {
	i := strings.Index(envRecordScript, "unset "+sessioncred.EnvName)
	if i < 0 {
		t.Fatalf("the wrapper must unset %s", sessioncred.EnvName)
	}
	stage := strings.Index(envRecordScript, "done < \"$2\"")
	if stage < 0 {
		t.Fatal("the wrapper must apply the staged environment")
	}
	if stage < i {
		t.Fatalf("the unset of %s must come before the staged environment is applied", sessioncred.EnvName)
	}
}

// The real script, run through a real shell, with the variable inherited: the
// agent that starts must not see the inherited value at all.
func TestEnvScriptInheritedCredentialNeverReachesTheAgent(t *testing.T) {
	sh := shellForTest(t)
	record := filepath.Join(t.TempDir(), "rec")

	cmd := exec.Command(sh, "-c", envRecordScript, "muster", record, "", "",
		"/bin/sh", "-c", `printf '%s' "$`+sessioncred.EnvName+`"`)
	cmd.Env = append(os.Environ(), sessioncred.EnvName+"=/some/other/session/token")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run wrapper: %v", err)
	}
	if got := string(out); got != "" {
		t.Fatalf("the agent saw %s=%q; an inherited value must be dropped", sessioncred.EnvName, got)
	}
}

// When the create does stage one, the staged value is what the agent sees, even
// though an inherited value was present in the service's own environment.
func TestEnvScriptStagedCredentialWins(t *testing.T) {
	sh := shellForTest(t)
	dir := t.TempDir()
	record := filepath.Join(dir, "rec")
	envPath := filepath.Join(dir, "env")
	const staged = "/staged/session/token"
	if err := os.WriteFile(envPath, []byte(sessioncred.EnvName+"="+staged+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(sh, "-c", envRecordScript, "muster", record, envPath, "",
		"/bin/sh", "-c", `printf '%s' "$`+sessioncred.EnvName+`"`)
	cmd.Env = append(os.Environ(), sessioncred.EnvName+"=/some/other/session/token")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run wrapper: %v", err)
	}
	if got := string(out); got != staged {
		t.Fatalf("the agent saw %s=%q, want the staged %q", sessioncred.EnvName, got, staged)
	}
}

func TestWithCredentialGrant(t *testing.T) {
	const path = "/var/lib/muster/session-tokens/abc.token"

	if got := withCredentialGrant(nil, path); got != nil {
		t.Fatalf("a nil spec stays nil, got %+v", got)
	}

	sb := &fleet.SandboxSpec{ReadPaths: []fleet.AbsolutePath{"/existing"}}
	if got := withCredentialGrant(sb, ""); got != sb {
		t.Fatal("an empty path must return the spec unchanged")
	}

	got := withCredentialGrant(sb, path)
	if !reflect.DeepEqual(got.ReadPaths, []fleet.AbsolutePath{"/existing", path}) {
		t.Fatalf("ReadPaths = %v", got.ReadPaths)
	}
	if !reflect.DeepEqual(sb.ReadPaths, []fleet.AbsolutePath{"/existing"}) {
		t.Fatalf("the caller's spec was mutated: %v", sb.ReadPaths)
	}

	again := withCredentialGrant(got, path)
	if !reflect.DeepEqual(again.ReadPaths, got.ReadPaths) {
		t.Fatalf("adding the same path twice must not duplicate it: %v", again.ReadPaths)
	}
}
