package agent

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
)

// Process tells a process apart from a later one with the same pid.
type Process struct {
	Pid       int    `json:"pid"`
	StartTime int64  `json:"startTime"` // clock ticks since boot
	BootID    string `json:"bootId"`
}

var bootID = sync.OnceValue(func() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
})

func startTime(pid int) (int64, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	// The name is in parentheses and may hold spaces and parentheses itself.
	f := bytes.Fields(b[bytes.LastIndexByte(b, ')')+1:])
	if len(f) < 20 || f[0][0] == 'Z' || f[0][0] == 'X' {
		return 0, false
	}
	t, err := strconv.ParseInt(string(f[19]), 10, 64)
	return t, err == nil
}

func FindProcess(pid int) Process {
	t, _ := startTime(pid)
	return Process{Pid: pid, StartTime: t, BootID: bootID()}
}

func (p Process) Alive() bool {
	if p.Pid <= 0 || p.BootID != bootID() {
		return false
	}
	t, ok := startTime(p.Pid)
	return ok && t == p.StartTime
}

// openWith finds a living process started with one of flags followed by the session id.
func openWith(id string, flags ...string) int {
	if id == "" {
		return 0
	}
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		b, _ := os.ReadFile("/proc/" + e.Name() + "/cmdline")
		args := strings.Split(string(b), "\x00")
		for i, a := range args {
			for _, f := range flags {
				if (a == f && i+1 < len(args) && args[i+1] == id) || a == f+"="+id {
					return pid
				}
			}
			if a == "--" {
				break
			}
		}
	}
	return 0
}
