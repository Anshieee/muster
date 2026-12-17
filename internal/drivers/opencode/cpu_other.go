//go:build !linux

package opencode

import (
	"context"
	"os/exec"
	"strconv"
	"time"
)

// processCPU is the CPU time process pid has used since it started, as `ps -o time`
// reports it (to a hundredth of a second on macOS, to a second elsewhere), which is
// what there is to read where there is no /proc (muster #596). ok is false when ps
// cannot be run or says nothing about pid.
func processCPU(pid int) (time.Duration, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-o", "time=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, false
	}
	return parsePsTime(string(out))
}
