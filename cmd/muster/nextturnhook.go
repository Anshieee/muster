package main

import (
	"encoding/json"
	"flag"
	"io"
	"log"
	"os"
	"time"

	"github.com/futurelastic/muster/internal/drivers/tmux"
	"github.com/futurelastic/muster/internal/nextturn"
)

// nextTurnHookArg is the subcommand the agent CLI runs as a hook, in a session
// the service started (muster #749). It is not a command an operator types: the
// service writes the whole command line into the session's settings.
const nextTurnHookArg = "next-turn-hook"

// maxHookInput bounds what is read from the engine: a hook's input carries a
// tool's whole result, which has no bound of its own.
const maxHookInput = 64 << 20

// runNextTurnHook is `muster next-turn-hook --dir D`. It reads one hook call on
// standard input, hands the session what waits in D, and always exits 0: a hook
// that fails shows the person an error, or blocks their prompt.
func runNextTurnHook(args []string, stdin io.Reader, stdout io.Writer) int {
	fs := flag.NewFlagSet(nextTurnHookArg, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", "", "the session's spool directory")
	if err := fs.Parse(args); err != nil || *dir == "" {
		return 0
	}
	var in nextturn.HookInput
	if err := json.NewDecoder(io.LimitReader(stdin, maxHookInput)).Decode(&in); err != nil {
		return 0
	}
	if out := (nextturn.Spool{Dir: *dir}).Hook(in, time.Now()); out != nil {
		_, _ = stdout.Write(out)
	}
	return 0
}

// nextTurnOptions tells the driver which binary its sessions' hooks run: this
// one. Without a path the driver refuses waiting messages rather than losing
// them.
func nextTurnOptions() []tmux.Option {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("muster: messages that wait for a session's next turn are unavailable — this binary's own path is unknown: %v (#749)", err)
		return nil
	}
	return []tmux.Option{tmux.WithNextTurnHook(exe)}
}
