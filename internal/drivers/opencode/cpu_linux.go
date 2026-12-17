//go:build linux

package opencode

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// processCPU is the CPU time, user and system, process pid has used since it started,
// all its threads together, read from /proc (muster #596). ok is false when it cannot
// be read. The unit is the kernel's USER_HZ, 100 a second on every platform Go runs on
// for this purpose.
func processCPU(pid int) (time.Duration, bool) {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	// pid (comm) state ppid pgrp …: comm may hold spaces and parentheses, so the
	// fields are counted from the LAST ')'. utime and stime are fields 14 and 15 of
	// the line, which are the 12th and 13th after comm.
	s := string(stat)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, false
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 13 {
		return 0, false
	}
	ut, err1 := strconv.ParseInt(f[11], 10, 64)
	st, err2 := strconv.ParseInt(f[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	return time.Duration(ut+st) * (time.Second / 100), true
}
