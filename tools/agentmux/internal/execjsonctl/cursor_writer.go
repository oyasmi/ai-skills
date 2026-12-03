package execjsonctl

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/harnessarg"
)

const cursorWriterArg = "--internal-cursor-stream-writer"

// The detached writer must outlive the CLI invocation that submitted the
// prompt. Re-exec this binary to keep inherited credentials in memory only.
func init() {
	if len(os.Args) == 5 && os.Args[1] == cursorWriterArg && os.Getenv("AGENTMUX_CURSOR_WRITER") == "1" {
		_ = os.Unsetenv("AGENTMUX_CURSOR_WRITER")
		os.Exit(cursorWriter(os.Args[2], os.Args[3], os.Args[4]))
	}
}

func cursorWriter(script, stdout, stderr string) int {
	secrets := harnessarg.CursorEnvSecrets(os.Environ())
	r, w, err := os.Pipe()
	if err != nil {
		return 125
	}
	defer r.Close()
	defer w.Close()
	er, ew, err := os.Pipe()
	if err != nil {
		return 125
	}
	defer er.Close()
	defer ew.Close()

	out, err := os.OpenFile(stdout, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 125
	}
	defer out.Close()
	diagnostics, err := os.OpenFile(stderr, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 125
	}
	defer diagnostics.Close()

	// Other members of this group receive the same signal. Keep the writer
	// alive to drain their redacted output during graceful shutdown.
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	cmd := exec.Command("/bin/sh", script)
	cmd.Stdout, cmd.Stderr = w, ew
	if err := cmd.Start(); err != nil {
		return 125
	}
	_ = w.Close()
	_ = ew.Close()

	var writers sync.WaitGroup
	writers.Add(2)
	go func() {
		defer writers.Done()
		filterCursorOutput(out, r, secrets, true)
	}()
	go func() {
		defer writers.Done()
		filterCursorOutput(diagnostics, er, secrets, false)
	}()
	_ = cmd.Wait()
	pid := os.Getpid()
	for cursorWriterHasPeers(pid) {
		time.Sleep(25 * time.Millisecond)
	}
	// A detached descendant may still hold the pipe open. Drain already
	// available bytes without waiting indefinitely for that descriptor.
	deadline := time.Now().Add(25 * time.Millisecond)
	_ = r.SetReadDeadline(deadline)
	_ = er.SetReadDeadline(deadline)
	writers.Wait()
	return 0
}

func cursorWriterHasPeers(pid int) bool {
	if runtime.GOOS == "linux" {
		if alive, available := linuxGroupSnapshot(pid, pid); available {
			return alive
		}
	}
	alive, _ := groupProcessTable(pid, pid)
	return alive
}

func filterCursorOutput(dst io.Writer, src io.Reader, secrets []string, jsonLines bool) {
	reader := bufio.NewReader(src)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) != 0 {
			if jsonLines {
				line = harnessarg.RedactJSONValues(line, secrets)
			} else {
				line = harnessarg.RedactBytes(line, secrets)
			}
			if _, err := dst.Write(line); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
