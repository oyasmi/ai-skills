//go:build !linux

package providers

import (
	"context"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

func liveListCandidateProcesses(uid uint32) []agProcessEntry {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-ww", "-u", strconv.FormatUint(uint64(uid), 10), "-o", "pid=,args=").Output()
	if err != nil {
		return nil
	}
	var res []agProcessEntry
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		sp := strings.IndexAny(line, " \t")
		if sp <= 0 {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(line[:sp]))
		if err != nil || pid <= 0 {
			continue
		}
		cmd := strings.TrimSpace(line[sp+1:])
		if cmd == "" {
			continue
		}
		firstToken := strings.Fields(cmd)[0]
		if !isAntigravityCandidateExe(firstToken) && !strings.Contains(strings.ToLower(cmd), "antigravity") {
			continue
		}
		res = append(res, agProcessEntry{
			pid:            pid,
			uid:            uid,
			command:        cmd,
			executablePath: firstToken,
		})
	}
	return res
}

func liveListeningTCPPorts(pid int) []int {
	if pid <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "lsof", "-nP", "-a", "-p", strconv.Itoa(pid), "-iTCP", "-sTCP:LISTEN", "-Fn").Output()
	if err != nil {
		return nil
	}
	portSet := map[int]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "n") {
			continue
		}
		idx := strings.LastIndex(line, ":")
		if idx < 0 || idx+1 >= len(line) {
			continue
		}
		portStr := strings.TrimSpace(line[idx+1:])
		if port, err := strconv.Atoi(portStr); err == nil && port >= 1 && port <= 65535 {
			portSet[port] = true
		}
	}
	ports := make([]int, 0, len(portSet))
	for p := range portSet {
		ports = append(ports, p)
	}
	sort.Ints(ports)
	return ports
}
