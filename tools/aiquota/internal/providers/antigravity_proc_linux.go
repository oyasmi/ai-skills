//go:build linux

package providers

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

func liveListCandidateProcesses(uid uint32) []agProcessEntry {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []agProcessEntry
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		procUID, ok := linuxProcUID(pid)
		if !ok || procUID != uid {
			continue
		}
		exe, _ := os.Readlink(filepath.Join("/proc", e.Name(), "exe"))
		cmdlineBytes, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || len(cmdlineBytes) == 0 {
			continue
		}
		parts := bytes.Split(cmdlineBytes, []byte{0})
		var args []string
		for _, p := range parts {
			if len(p) > 0 {
				args = append(args, string(p))
			}
		}
		if len(args) == 0 {
			continue
		}
		cmd := strings.Join(args, " ")
		checkPath := exe
		if checkPath == "" {
			checkPath = args[0]
		}
		if !isAntigravityCandidateExe(checkPath) && !isAntigravityCandidateExe(args[0]) {
			continue
		}
		out = append(out, agProcessEntry{
			pid:            pid,
			uid:            procUID,
			command:        cmd,
			executablePath: exe,
		})
	}
	return out
}

func linuxProcUID(pid int) (uint32, bool) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "Uid:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				u, err := strconv.ParseUint(fields[1], 10, 32)
				if err == nil {
					return uint32(u), true
				}
			}
		}
	}
	return 0, false
}

func liveListeningTCPPorts(pid int) []int {
	if pid <= 0 {
		return nil
	}
	inodes := linuxSocketInodes(pid)
	if len(inodes) == 0 {
		return nil
	}
	portSet := map[int]bool{}
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		for _, p := range linuxListeningPortsForInodes(table, inodes) {
			portSet[p] = true
		}
	}
	ports := make([]int, 0, len(portSet))
	for p := range portSet {
		ports = append(ports, p)
	}
	sort.Ints(ports)
	return ports
}

func linuxSocketInodes(pid int) map[string]bool {
	fdDir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join(fdDir, e.Name()))
		if err != nil {
			continue
		}
		if strings.HasPrefix(target, "socket:[") && strings.HasSuffix(target, "]") {
			inode := target[len("socket:[") : len(target)-1]
			out[inode] = true
		}
	}
	return out
}

func linuxListeningPortsForInodes(path string, inodes map[string]bool) []int {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var ports []int
	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		if i == 0 {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		// st == "0A" is TCP_LISTEN
		if fields[3] != "0A" {
			continue
		}
		if !inodes[fields[9]] {
			continue
		}
		idx := strings.LastIndex(fields[1], ":")
		if idx < 0 || idx+1 >= len(fields[1]) {
			continue
		}
		portHex := fields[1][idx+1:]
		if b, err := hex.DecodeString(portHex); err == nil && len(b) == 2 {
			port := int(b[0])<<8 | int(b[1])
			if port >= 1 && port <= 65535 {
				ports = append(ports, port)
			}
		}
	}
	return ports
}
