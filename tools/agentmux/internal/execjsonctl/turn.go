package execjsonctl

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/apperr"
)

type processMeta struct {
	Version     int       `json:"version"`
	Turn        int       `json:"turn"`
	PID         int       `json:"pid"`
	PGID        int       `json:"pgid"`
	StartedAt   time.Time `json:"started_at"`
	CWD         string    `json:"cwd"`
	Command     string    `json:"command"`
	Fingerprint string    `json:"fingerprint"`
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

func signalGroup(pgid int, sig syscall.Signal) error {
	if pgid <= 0 {
		return nil
	}
	err := syscall.Kill(-pgid, sig)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}

// spawnTurn launches one detached `codex exec` process. It must outlive the
// agentmux CLI invocation that created it, so it gets its own session and
// process group; the group is also what halt/interrupt signal, because the npm
// `codex` entrypoint is a node shim that forks the real binary.
func spawnTurn(scriptPath, cwd string, env map[string]string) (pid, pgid int, err error) {
	cmd := exec.Command("/bin/sh", scriptPath)
	cmd.Dir = cwd
	cmd.Env = envList(env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, 0, apperr.Wrap("execjson_process_error", err, "start execjson turn")
	}
	go func() { _ = cmd.Wait() }()
	pid = cmd.Process.Pid
	pgid, _ = syscall.Getpgid(pid)
	if pgid <= 0 {
		pgid = pid
	}
	return pid, pgid, nil
}

func saveProcessMeta(path string, meta processMeta) error {
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return apperr.Wrap("execjson_process_error", err, "marshal process meta")
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return apperr.Wrap("execjson_process_error", err, "write process meta")
	}
	return nil
}

func appendCommandLog(path, line string) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(time.Now().UTC().Format(time.RFC3339) + " " + line + "\n")
}

// procStart detects a zombie or a recycled PID on systems with Linux procfs.
// On other systems the exit marker and signal-0 liveness are sufficient.
func procStart(pid int) (string, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", false
	}
	end := strings.LastIndexByte(string(b), ')')
	if end < 0 {
		return "", false
	}
	fields := strings.Fields(string(b[end+1:]))
	if len(fields) <= 19 {
		return "", false
	}
	return fields[19], fields[0] == "Z" || fields[0] == "X"
}

// waitForExit blocks until the pid disappears or the deadline passes.
func waitForExit(ctx context.Context, pid int, timeout time.Duration) {
	waitUntilExit(ctx, func() bool { return processAlive(pid) }, timeout)
}

func waitUntilExit(ctx context.Context, alive func() bool, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for alive() && time.Now().Before(deadline) {
		if err := sleepPoll(ctx, 50*time.Millisecond); err != nil {
			return
		}
	}
}
