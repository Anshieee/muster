package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/futurelastic/muster/internal/drivers/opencode"
	"github.com/futurelastic/muster/internal/sessionslice"
)

// muster #706: the session slice, as far as the command knows it — the setting,
// the unit file `service install` writes for it, and the doctor row. Where a
// runtime is started is internal/sessionslice and the two drivers.

const (
	envSessionCPUQuota   = "FLEET_SESSION_CPU_QUOTA"
	envSessionMemoryHigh = "FLEET_SESSION_MEMORY_HIGH"

	// sliceMarker is the first line of a slice file this command wrote, and the
	// only thing that lets it change or remove one.
	sliceMarker = "# muster-session-slice: written by `muster service install`; the next run rewrites it. Put changes in a drop-in."

	// sliceWeight is the slice's share of CPU and disk against its siblings,
	// whose default is 100. An operator overrides it with a drop-in.
	sliceWeight = 20
)

var (
	reCPUQuota   = regexp.MustCompile(`^[1-9][0-9]*%$`)
	reMemoryHigh = regexp.MustCompile(`^(?:[1-9][0-9]*[KMGT]?|(?:[1-9][0-9]?|100)%)$`)
)

// newSessionSlice is the launcher the drivers start their runtimes through, or
// nil when there is none: not Linux, turned off, or a setting it cannot use.
func newSessionSlice(goos string, lookup func(string) (string, bool), logf func(string, ...any)) *sessionslice.Launcher {
	if goos != "linux" {
		return nil
	}
	raw, set := lookup(sessionslice.EnvName)
	name, note := sessionslice.ParseName(raw, set)
	if note != "" {
		logf("muster: %s", note)
	}
	return sessionslice.New(name, sessionslice.WithLogf(func(format string, args ...any) {
		logf("muster: "+format, args...)
	}))
}

// checkSliceLimits judges the two limits an operator may put on the slice. Both
// empty is no limit. A value is never echoed past its own key.
func checkSliceLimits(quota, memory string) error {
	if quota != "" && !reCPUQuota.MatchString(quota) {
		return fmt.Errorf("%s must be a percentage of one core, such as 600%%", envSessionCPUQuota)
	}
	if memory != "" && !reMemoryHigh.MatchString(memory) {
		return fmt.Errorf("%s must be a size such as 24G, or a percentage from 1%% to 100%%", envSessionMemoryHigh)
	}
	return nil
}

func renderSliceUnit(quota, memory string) string {
	var b strings.Builder
	b.WriteString(sliceMarker + "\n")
	b.WriteString("[Unit]\nDescription=muster: session runtimes\n\n")
	b.WriteString("[Slice]\n")
	fmt.Fprintf(&b, "CPUWeight=%d\nIOWeight=%d\n", sliceWeight, sliceWeight)
	if quota != "" {
		// "%" is literal in a resource setting; unit specifiers are not expanded there.
		b.WriteString("CPUQuota=" + quota + "\n")
	}
	if memory != "" {
		b.WriteString("MemoryHigh=" + memory + "\n")
	}
	return b.String()
}

// sliceSettings is what the unit install writes says about the slice.
type sliceSettings struct {
	Name, Note    string
	Quota, Memory string
}

func sliceSettingsFrom(carried [][2]string) sliceSettings {
	vars := map[string]string{}
	for _, kv := range carried {
		vars[kv[0]] = kv[1]
	}
	raw, set := vars[sessionslice.EnvName]
	s := sliceSettings{Quota: vars[envSessionCPUQuota], Memory: vars[envSessionMemoryHigh]}
	s.Name, s.Note = sessionslice.ParseName(raw, set)
	return s
}

// markedSliceFile reports whether the file at path is one this command wrote.
func markedSliceFile(raw []byte) bool { return bytes.HasPrefix(raw, []byte(sliceMarker)) }

// removeSliceFiles removes, from the user unit directory, every slice file this
// command wrote except the one called keep, and returns what it removed.
func removeSliceFiles(dir, keep string) ([]string, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.slice"))
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, path := range paths {
		if filepath.Base(path) == keep {
			continue
		}
		if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() {
			continue // a link or a directory is not a file this command wrote
		}
		raw, err := os.ReadFile(path)
		if err != nil || !markedSliceFile(raw) {
			continue
		}
		if err := os.Remove(path); err != nil {
			return removed, err
		}
		removed = append(removed, path)
	}
	return removed, nil
}

// writeSessionSlice makes the slice files match the settings: one file for the
// configured name, none when the slice is off, and never a change to a file this
// command did not write. It reports whether anything moved, so that install
// reloads the manager with the unit. Nothing is restarted or stopped: a reload
// applies the limits to a slice that is running, and stopping one would end
// every session in it.
func (e svcEnv) writeSessionSlice(p svcPaths, s sliceSettings, rep *svcReport) (changed bool, err error) {
	if e.GOOS != "linux" {
		return false, nil
	}
	if s.Note != "" {
		fmt.Fprintf(e.Out, "  note      %s\n", s.Note)
	}
	dir := filepath.Dir(p.Unit)
	removed, err := removeSliceFiles(dir, s.Name)
	for _, path := range removed {
		rep.line("slice", true, "removed "+path)
	}
	changed = len(removed) > 0
	if err != nil {
		return changed, err
	}
	if s.Name != "" {
		path := filepath.Join(dir, s.Name)
		old, err := os.ReadFile(path)
		switch {
		case err == nil && !markedSliceFile(old):
			rep.line("slice", false, path+" was not written by muster and is left as it is")
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return changed, err
		default:
			wrote, err := writeIfChanged(path, renderSliceUnit(s.Quota, s.Memory))
			if err != nil {
				return changed, err
			}
			rep.line("slice", wrote, path)
			changed = changed || wrote
		}
	}
	return changed, nil
}

// removeSessionSlice is uninstall's half: the files this command wrote go. The
// slice is never stopped, because that would end every session still in it.
func (e svcEnv) removeSessionSlice(ctx context.Context, p svcPaths) error {
	if e.GOOS != "linux" {
		return nil
	}
	removed, err := removeSliceFiles(filepath.Dir(p.Unit), "")
	for _, path := range removed {
		fmt.Fprintf(e.Out, "slice     removed    %s\n", path)
	}
	if len(removed) > 0 {
		// Best effort, as uninstall's own reload is.
		_, _ = e.run(ctx, "systemctl", "--user", "daemon-reload")
	}
	return err
}

// --- doctor ---------------------------------------------------------------

// sliceFacts is what the runtime.slice row is judged from.
type sliceFacts struct {
	GOOS       string
	Name, Note string
	// Probe is why a runtime started now would not be placed, nil when it would.
	Probe error
	// UnitFile says a unit file exists for the slice; FileQuota and FileMemory
	// are what it sets.
	UnitFile              bool
	FileQuota, FileMemory string
	// NeedsReload says a file of the slice changed since the manager read it.
	NeedsReload bool
	// ServiceCapped and SliceCapped say whether a memory limit is set on the
	// service's unit and on the slice.
	ServiceCapped, SliceCapped bool
	// Outside counts session runtimes in the service's own group, -1 unknown.
	Outside int
}

// doctorSessionSlice gathers the facts. A variable so that a test of doctor
// starts no scope and asks no manager.
var doctorSessionSlice = readSliceFacts

func readSliceFacts(ctx context.Context, getenv func(string) string, set bool) sliceFacts {
	f := sliceFacts{GOOS: hostOS(), Outside: -1}
	if f.GOOS != "linux" {
		return f
	}
	f.Name, f.Note = sessionslice.ParseName(getenv(sessionslice.EnvName), set)
	if f.Name == "" {
		return f
	}
	f.Probe = sessionslice.New(f.Name).Check(ctx)

	show := func(unit, property string) string {
		cmd := sessionslice.ManagerCommand(ctx, "--user", "show", "--value", "-p", property, unit)
		if cmd == nil {
			return ""
		}
		out, err := cmd.Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	path := sliceFilePath(show(f.Name, "FragmentPath"), f.Name)
	if raw, err := os.ReadFile(path); err == nil {
		f.UnitFile = true
		f.FileQuota, f.FileMemory = sliceFileValue(raw, "CPUQuota"), sliceFileValue(raw, "MemoryHigh")
	}
	f.NeedsReload = show(f.Name, "NeedDaemonReload") == "yes"
	capped := func(unit string) bool {
		for _, property := range []string{"MemoryHigh", "MemoryMax"} {
			if v := show(unit, property); v != "" && v != "infinity" {
				return true
			}
		}
		return false
	}
	f.ServiceCapped, f.SliceCapped = capped(svcUnitName), capped(f.Name)
	if group := show(svcUnitName, "ControlGroup"); group != "" {
		f.Outside = runtimesIn("/sys/fs/cgroup"+group, "/proc")
	}
	return f
}

// sliceFilePath is where the slice's unit file is read from: where the manager
// says it loaded it, and else where install writes it. The manager has no answer
// for a file written since it last looked, which is the state install's own
// doctor run is in. The account's home is asked for when the environment names
// none, as the unit's does not.
func sliceFilePath(fragment, name string) string {
	if fragment != "" {
		return fragment
	}
	home, err := os.UserHomeDir()
	if err != nil {
		u, uerr := user.Current()
		if uerr != nil {
			return ""
		}
		home = u.HomeDir
	}
	return filepath.Join(home, ".config", "systemd", "user", name)
}

// sliceFileValue is the last value a unit file gives a setting.
func sliceFileValue(raw []byte, key string) string {
	v := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), key+"="); ok {
			v = strings.TrimSpace(rest)
		}
	}
	return v
}

// runtimesIn counts the session runtimes among the processes of one control
// group: opencode servers, and multiplexer servers (not their clients, which
// belong in the service's group). -1 when the group cannot be read.
func runtimesIn(group, proc string) int {
	raw, err := os.ReadFile(filepath.Join(group, "cgroup.procs"))
	if err != nil {
		return -1
	}
	n := 0
	for _, pid := range strings.Fields(string(raw)) {
		comm, _ := os.ReadFile(filepath.Join(proc, pid, "comm"))
		cmdline, _ := os.ReadFile(filepath.Join(proc, pid, "cmdline"))
		if strings.TrimSpace(string(comm)) == "tmux: server" ||
			opencode.IsServerCommand(strings.ReplaceAll(string(cmdline), "\x00", " ")) {
			n++
		}
	}
	return n
}

// judgeSessionSlice is the runtime.slice row. quota and memory are what this
// environment sets.
func judgeSessionSlice(f sliceFacts, quota, memory string) doctorRow {
	row := doctorRow{ID: "runtime.slice", Refs: []int{706}}
	switch {
	case f.GOOS != "linux":
		row.Status, row.Summary = statusSkip, "slices exist on Linux only"
		return row
	case f.Note != "":
		row.Status, row.Summary = statusWarn, f.Note
		return row
	case f.Name == "":
		row.Status, row.Summary = statusSkip, "off: "+sessionslice.EnvName+" is empty"
		return row
	}
	var warns []string
	if f.Probe != nil {
		warns = append(warns, "session runtimes start outside "+f.Name+": "+f.Probe.Error())
	}
	if err := checkSliceLimits(quota, memory); err != nil {
		warns = append(warns, err.Error())
	}
	switch {
	case !f.UnitFile:
		warns = append(warns, "there is no slice unit file for "+f.Name+", so it has the default weight: run `muster service install`")
	default:
		if quota != "" && f.FileQuota != quota {
			warns = append(warns, envSessionCPUQuota+" is set and the slice file does not carry it: set it in the service unit, not a drop-in, and run `muster service install`")
		}
		if memory != "" && f.FileMemory != memory {
			warns = append(warns, envSessionMemoryHigh+" is set and the slice file does not carry it: set it in the service unit, not a drop-in, and run `muster service install`")
		}
	}
	if f.NeedsReload {
		warns = append(warns, "the slice's files changed since the service manager read them: run `systemctl --user daemon-reload`")
	}
	if f.ServiceCapped && !f.SliceCapped {
		warns = append(warns, "the service's unit limits memory, which no longer covers the session runtimes: set "+envSessionMemoryHigh)
	}
	if len(warns) > 0 {
		row.Status, row.Summary = statusWarn, strings.Join(warns, "; ")
	} else {
		row.Status, row.Summary = statusPass, "session runtimes start in "+f.Name
	}
	if f.Outside > 0 {
		row.Detail = fmt.Sprintf("%d session runtime(s) are still in the service's own group; each moves when it is next started", f.Outside)
	}
	return row
}
