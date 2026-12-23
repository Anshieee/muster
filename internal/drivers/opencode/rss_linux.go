//go:build linux

package opencode

import (
	"os"
	"strconv"
	"strings"
)

// groupRSS is the resident memory, in bytes, of every process in process group pgid:
// the runtime and the tools it started that stayed in its group. ok is false when /proc
// cannot be read, or the group holds no process.
func groupRSS(pgid int) (int64, bool) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return 0, false
	}
	page := int64(os.Getpagesize())
	var total int64
	found := false
	for _, e := range ents {
		_, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue // gone since the listing, or not ours to read
		}
		// pid (comm) state ppid pgrp …: comm may hold spaces and parentheses, so the
		// fields are counted from the LAST ')'.
		s := string(stat)
		i := strings.LastIndexByte(s, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(s[i+1:])
		if len(f) < 3 {
			continue
		}
		if g, err := strconv.Atoi(f[2]); err != nil || g != pgid {
			continue
		}
		statm, err := os.ReadFile("/proc/" + e.Name() + "/statm")
		if err != nil {
			continue
		}
		m := strings.Fields(string(statm))
		if len(m) < 2 {
			continue
		}
		if pages, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			total += pages * page
			found = true
		}
	}
	return total, found
}

// cgroupRoot is where cgroup v2 is mounted.
const cgroupRoot = "/sys/fs/cgroup"

// oomCountDir is the control group whose memory.events counts a kernel memory
// kill of the runtime pid (muster #534, #706). ok is false where this service is
// not in a readable cgroup v2.
//
// A runtime started in the service's own group is counted there. One started in a
// slice has a scope of its own, and a scope cannot be read once the kill that
// emptied it has happened, so it is counted in the slice above it, whose count
// includes its scopes' and outlives them (countingGroup).
func oomCountDir(pid int) (string, bool) {
	own, ok := unifiedGroup("/proc/self/cgroup")
	if !ok {
		return "", false
	}
	child, ok := unifiedGroup("/proc/" + strconv.Itoa(pid) + "/cgroup")
	if !ok {
		child = own // gone already: the group it most likely was in
	}
	return cgroupRoot + countingGroup(own, child), true
}

// unifiedGroup reads the cgroup v2 path out of a /proc/<pid>/cgroup file.
func unifiedGroup(file string) (string, bool) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok && rest != "" {
			return rest, true
		}
	}
	return "", false
}

// rssAvailable reports whether the state reaches this build: on Linux the figure
// is always reachable when a process exists (muster #535).
const rssAvailable = true
