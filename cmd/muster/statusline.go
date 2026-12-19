package main

import (
	"context"
	"flag"
	"io"
	"log"
	"os"

	"github.com/futurelastic/muster/internal/drivers/tmux"
	"github.com/futurelastic/muster/internal/statusline"
)

// statusLineRelayArg is the subcommand the agent CLI runs as its status line, in a
// session started with the opt-in (muster #577). It is not a command an operator
// types: the service writes the whole command line into the session's settings.
const statusLineRelayArg = "statusline-relay"

// runStatusLineRelay is `muster statusline-relay --dir D --credential C
// [--account A] [--isolated]`. It reads the CLI's document on standard input,
// records the plan usage in it under D, and prints what the person's own status
// line prints for the same document. A is the engine's own account metadata file,
// read on every run so a login switch mid-session is seen; the email and plan it
// names stamp the figures. It exits 0 whatever happens: a status line that fails
// shows the person an error where their own line used to be, so every failure of
// its own is swallowed and only the person's command speaks.
func runStatusLineRelay(args []string, stdin io.Reader, stdout io.Writer) int {
	fs := flag.NewFlagSet(statusLineRelayArg, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", "", "the session's figures directory")
	credential := fs.String("credential", "", "the credential the session runs on")
	account := fs.String("account", "", "the engine's own account metadata file (email and plan), never a token")
	isolated := fs.Bool("isolated", false, "the session reads only the project's own settings")
	if err := fs.Parse(args); err != nil {
		// Still pass the person's own line through: the flags only say where to
		// record.
		*dir = ""
	}
	_ = statusline.Relay(context.Background(), stdin, stdout, statusline.Options{
		Dir: *dir, Credential: *credential, AccountPath: *account, Isolated: *isolated,
	})
	return 0
}

// statusLinePlanLimitsOn is the per-machine opt-in (muster #577): whether a session
// that does not say is started with the status line relay. Off unless the config
// file sets statusLinePlanLimits to true; a nil receiver is "no file".
func (c *fileConfig) statusLinePlanLimitsOn() bool {
	return c != nil && c.StatusLinePlanLimits != nil && *c.StatusLinePlanLimits
}

// statusLineRelayOptions is the driver option for the opt-in. The relay is this
// very binary, so the driver is told its path; a path it cannot find leaves the
// driver unable to relay, which a create that asks for it is refused for and a
// machine default is not.
func statusLineRelayOptions(cfgFile *fileConfig) []tmux.Option {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("muster: status line relay unavailable — this binary's own path is unknown: %v (#577)", err)
		exe = ""
	}
	on := cfgFile.statusLinePlanLimitsOn()
	if on {
		log.Printf("muster: statusLinePlanLimits is on — sessions that do not say start with this service as their engine status line, and the person's own is passed through (#577)")
	}
	return []tmux.Option{tmux.WithStatusLineRelay(exe, on)}
}
