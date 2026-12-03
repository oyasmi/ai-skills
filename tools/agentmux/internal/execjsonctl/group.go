package execjsonctl

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

type procEntry struct {
	group   int
	session int
	state   string
	start   string
}

func readProcEntry(pid int) procEntry {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return procEntry{}
	}
	end := strings.LastIndexByte(string(b), ')')
	if end < 0 {
		return procEntry{}
	}
	fields := strings.Fields(string(b[end+1:]))
	if len(fields) < 20 {
		return procEntry{}
	}
	group, _ := strconv.Atoi(fields[2])
	session, _ := strconv.Atoi(fields[3])
	return procEntry{group: group, session: session, state: fields[0], start: fields[19]}
}

func liveProcessState(state string) bool {
	return state != "" && state[0] != 'Z' && state[0] != 'X'
}

// The exit marker belongs to the launcher. Children may still be running in
// its group after that marker exists, including after an interrupt or halt.
func streamGroupAlive(turn Turn) bool {
	if turn.PGID <= 0 {
		return false
	}
	if err := syscall.Kill(-turn.PGID, 0); err == syscall.ESRCH {
		return false
	}
	if runtime.GOOS == "linux" {
		leader := readProcEntry(turn.PID)
		if turn.ProcessStart != "" && leader.start != "" && leader.start != turn.ProcessStart {
			return false
		}
		if leader.group == turn.PGID && liveProcessState(leader.state) {
			return true
		}
		if alive, ok := linuxGroupSnapshot(turn.PGID, 0); ok {
			if alive {
				return true
			}
			// /proc directory enumeration and stat reads are separate. Check
			// once more after a negative scan in case a member exited after
			// forking a child that missed the first enumeration.
			if err := syscall.Kill(-turn.PGID, 0); err == syscall.ESRCH {
				return false
			}
			if alive, ok := linuxGroupSnapshot(turn.PGID, 0); ok {
				return alive
			}
		}
	}
	// Darwin lacks procfs. Filter zombies using the native process table.
	alive, available := groupProcessTable(turn.PGID, 0)
	return alive || !available
}

func groupProcessTable(pgid, excludePID int) (alive, available bool) {
	b, err := exec.Command("/bin/ps", "-e", "-o", "pid=", "-o", "pgid=", "-o", "stat=").Output()
	if err != nil {
		return false, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] != strconv.Itoa(excludePID) && fields[1] == strconv.Itoa(pgid) && liveProcessState(fields[2]) {
			return true, true
		}
	}
	return false, true
}

func linuxGroupSnapshot(pgid, excludePID int) (alive, available bool) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, false
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == excludePID {
			continue
		}
		proc := readProcEntry(pid)
		if proc.group == pgid && proc.session == pgid && liveProcessState(proc.state) {
			return true, true
		}
	}
	return false, true
}
