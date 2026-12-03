package execjsonctl

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/apperr"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/capture"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/harnessarg"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/instance"
)

const (
	HarnessType     = "codex-cli-execjson"
	outputJSONLName = "output.jsonl"
	stderrLogName   = "stderr.log"
	stateFileName   = "state.json"
	processFileName = "process.json"
	commandLogName  = "command.log"

	defaultPollInterval = 250 * time.Millisecond
	interruptGrace      = 5 * time.Second
)

// Controller runs one detached process per prompt for the execjson harnesses.
// A turn process exiting leaves the instance idle so the next prompt can
// resume the CLI session.
type Controller struct {
	StateDir string
	PollMS   int
}

func (c Controller) poll() time.Duration {
	if c.PollMS > 0 {
		return time.Duration(c.PollMS) * time.Millisecond
	}
	return defaultPollInterval
}

func outputPath(inst instance.Instance) string {
	return filepath.Join(inst.TransportDir, outputJSONLName)
}
func stderrPath(inst instance.Instance) string {
	return filepath.Join(inst.TransportDir, stderrLogName)
}
func statePath(inst instance.Instance) string {
	return filepath.Join(inst.TransportDir, stateFileName)
}

func nowUTC() time.Time { return time.Now().UTC() }

// CanResume reports whether the CLI established a session that can be resumed.
func (c Controller) CanResume(inst instance.Instance) bool {
	if inst.TransportDir == "" {
		return false
	}
	st, err := loadState(statePath(inst))
	if err != nil {
		return false
	}
	return st.ResumeAvailable && st.ThreadID != ""
}

// Start prepares the transport directory. The first prompt starts a process.
func (c Controller) Start(ctx context.Context, inst instance.Instance, command, systemPrompt string, resume bool) (instance.Instance, error) {
	validate := ValidateCommand
	if harnessarg.IsStream(inst.HarnessType) {
		validate = func(command string) error {
			_, err := harnessarg.StreamArgs(command)
			return err
		}
	}
	if err := validate(command); err != nil {
		return instance.Instance{}, err
	}
	dir := inst.TransportDir
	if dir == "" {
		dir = filepath.Join(c.StateDir, "execjson", inst.SessionID)
	}
	if err := os.MkdirAll(filepath.Join(dir, "turns"), 0o755); err != nil {
		return instance.Instance{}, apperr.Wrap("execjson_process_error", err, "create transport dir")
	}
	for _, name := range []string{outputJSONLName, stderrLogName} {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return instance.Instance{}, apperr.Wrap("execjson_process_error", err, "create %s", name)
		}
		_ = f.Close()
	}

	threadID := ""
	if resume {
		threadID = inst.ThreadID
	}
	if err := saveState(filepath.Join(dir, stateFileName), initialState(threadID, nowUTC())); err != nil {
		return instance.Instance{}, err
	}

	inst.TransportDir = dir
	inst.ThreadID = threadID
	inst.Command = command
	inst.ProcessID = 0
	inst.ProcessGroupID = 0
	inst.PaneTitle = ""
	inst.Status = instance.StatusIdle
	inst.UpdatedAt = nowUTC()
	return inst, nil
}

// SendPrompt writes the prompt to disk and spawns exactly one turn.
//
// Codex cannot accept input into a turn already in flight, and two concurrent
// `resume` processes would race on the same session file, so a busy instance
// rejects the prompt rather than queueing it.
func (c Controller) SendPrompt(ctx context.Context, inst instance.Instance, text string) (instance.Instance, error) {
	payload := strings.TrimSpace(text)
	if payload == "" {
		return inst, nil
	}
	if inst.TransportDir == "" {
		return inst, apperr.New("execjson_state_error", "instance has no transport dir")
	}
	stream := harnessarg.IsStream(inst.HarnessType)
	if inst.HarnessType == harnessarg.Cursor {
		if err := harnessarg.ValidateCursorEnv(inst.Env); err != nil {
			return inst, err
		}
	}
	var spawned Turn
	var blocked error
	err := withStateTransaction(statePath(inst), func(st *State) error {
		if i := runningTurn(st); i >= 0 {
			if turnAlive(inst, st.Turns[i]) {
				return apperr.New("execjson_instance_busy", fmt.Sprintf("instance %q is running a turn; wait for it before prompting again", inst.Name))
			}
			c.finalize(inst, st, i, false)
		}
		if st.Status == statusExited {
			return apperr.New("process_not_running", fmt.Sprintf("instance %q has been halted", inst.Name))
		}
		if st.ResumeError != "" {
			blocked = apperr.New("execjson_resume_unavailable", st.ResumeError+"; summon a new instance and include the required context")
			return nil
		}
		firstPrompt := !inst.FirstPromptSent
		if stream {
			firstPrompt = st.ThreadID == ""
		}
		if sp := strings.TrimSpace(inst.SystemPrompt); sp != "" && firstPrompt {
			payload = "[SYSTEM]\n" + sp + "\n\n[USER]\n" + payload
		}

		var command, resumeID string
		var stderrOffset int64
		if stream {
			var err error
			command, err = harnessarg.StreamTurnCommand(inst.HarnessType, inst.Command, st.ThreadID)
			if err != nil {
				return err
			}
			resumeID = st.ThreadID
			stderrOffset = fileSize(stderrPath(inst))
		} else {
			command = buildTurnCommand(inst.Command, st.ThreadID)
		}
		turn := len(st.Turns)
		if err := os.WriteFile(promptPath(inst.TransportDir, turn), []byte(payload+"\n"), 0o600); err != nil {
			return apperr.Wrap("execjson_process_error", err, "write prompt")
		}
		_ = os.Remove(exitCodePath(inst.TransportDir, turn))
		script := runScriptPath(inst.TransportDir, turn)
		startOffset := fileSize(outputPath(inst))
		var streamID string
		var err error
		if stream {
			streamID, err = newTurnStream(inst.TransportDir)
			if err != nil {
				return err
			}
			startOffset = st.LastReadOffset
			stderrOffset = 0
		}
		env := envList(inst.Env)
		var cursorFiles []string
		if inst.HarnessType == harnessarg.Cursor && len(harnessarg.CursorEnvSecrets(env)) > 0 {
			attempt := Turn{StreamID: streamID}
			cursorFiles = []string{turnOutputPath(inst, attempt), turnStderrPath(inst, attempt)}
		}
		if err := writeRunScript(inst.TransportDir, script, command, turn, streamID, len(cursorFiles) != 0); err != nil {
			return err
		}

		spawned, err = spawnTurn(script, inst.CWD, env, stream, cursorFiles...)
		if err != nil {
			return err
		}
		now := nowUTC()
		appendCommandLog(filepath.Join(inst.TransportDir, commandLogName), fmt.Sprintf("turn=%d pid=%d %s", turn, spawned.PID, command))
		if err := saveProcessMeta(filepath.Join(inst.TransportDir, processFileName), processMeta{
			Version:     1,
			Turn:        turn,
			PID:         spawned.PID,
			PGID:        spawned.PGID,
			StartedAt:   now,
			CWD:         inst.CWD,
			Command:     command,
			Fingerprint: "agentmux:" + inst.SessionID + ":" + st.ThreadID,
		}); err != nil {
			return err
		}
		spawned.StreamID = streamID
		spawned.Index = turn
		spawned.StartedAt = now
		spawned.StartOffset = startOffset
		spawned.State = TurnRunning
		spawned.ResumeID = resumeID
		spawned.StderrOffset = stderrOffset
		st.Turns = append(st.Turns, spawned)
		st.Status = statusBusy
		return nil
	}, func() {
		// Keep the transport lock until the failed launch is rolled back.
		if spawned.PID > 0 && (!stream || streamGroupAlive(spawned)) {
			_ = signalGroup(spawned.PGID, syscall.SIGKILL)
			waitUntilExit(context.WithoutCancel(ctx), func() bool { return turnAlive(inst, spawned) }, interruptGrace)
		}
	}, func() {
		if spawned.StreamID != "" {
			publishTurnStream(inst.TransportDir, spawned.StreamID)
		}
	})
	if err != nil {
		return inst, err
	}

	if blocked != nil {
		return inst, blocked
	}

	now := nowUTC()
	inst.ProcessID = spawned.PID
	inst.ProcessGroupID = spawned.PGID
	inst.PromptGeneration = max(inst.PromptGeneration, uint64(spawned.Index+1))
	inst.FirstPromptSent = true
	inst.Status = instance.StatusBusy
	inst.LastActivityAt = now
	inst.UpdatedAt = now
	return inst, nil
}

// Reconcile refreshes instance status from disk.
//
// The load-bearing rule: a dead process does NOT mean a dead instance. Between
// turns there is no process at all, so status is derived from whether a turn is
// in flight, never from ProcessID liveness alone.
func (c Controller) Reconcile(ctx context.Context, inst instance.Instance) (instance.Instance, error) {
	if inst.TransportDir == "" {
		inst.Status = instance.StatusLost
		inst.UpdatedAt = nowUTC()
		return inst, nil
	}
	if _, err := os.Stat(statePath(inst)); err != nil {
		if os.IsNotExist(err) {
			inst.Status = instance.StatusLost
			inst.UpdatedAt = nowUTC()
			return inst, nil
		}
		return inst, apperr.Wrap("execjson_state_error", err, "stat execjson state")
	}
	var st State
	if err := withStateLocked(statePath(inst), func(locked *State) error {
		c.sync(inst, locked)
		st = *locked
		return nil
	}); err != nil {
		return inst, err
	}
	return c.applyState(inst, st), nil
}

func (c Controller) applyState(inst instance.Instance, st State) instance.Instance {
	// Recover a submitted turn from durable transport state even if the
	// outer registry transaction failed after the launcher was saved.
	inst.PromptGeneration = max(inst.PromptGeneration, uint64(len(st.Turns)))
	inst.ThreadID = st.ThreadID
	switch {
	case st.Status == statusExited:
		inst.Status = instance.StatusExited
		inst.ProcessID = 0
		inst.ProcessGroupID = 0
	case st.Status == statusBusy:
		inst.Status = instance.StatusBusy
		if i := runningTurn(&st); i >= 0 {
			inst.ProcessID = st.Turns[i].PID
			inst.ProcessGroupID = st.Turns[i].PGID
		}
	default:
		inst.Status = instance.StatusIdle
		inst.ProcessID = 0
		inst.ProcessGroupID = 0
	}
	inst.LastError = st.LastError
	inst.UpdatedAt = nowUTC()
	return inst
}

// sync finalizes a running turn whose process has exited, and refreshes the
// thread id. Must be called with the state lock held.
func (c Controller) sync(inst instance.Instance, st *State) {
	i := runningTurn(st)
	if i < 0 {
		if st.Status != statusExited {
			st.Status = statusIdle
		}
		return
	}
	if turnAlive(inst, st.Turns[i]) {
		st.Status = statusBusy
		return
	}
	c.finalize(inst, st, i, false)
}

func turnAlive(inst instance.Instance, t Turn) bool {
	if harnessarg.IsStream(inst.HarnessType) {
		return streamGroupAlive(t)
	}
	return processAlive(t.PID)
}

// finalize resolves a turn whose process is gone. The three outcomes are
// distinguished by what reached output.jsonl, falling back to stderr when the
// process died before emitting any terminal event.
func (c Controller) finalize(inst instance.Instance, st *State, i int, cancelled bool) {
	if harnessarg.IsStream(inst.HarnessType) {
		c.finalizeStream(inst, st, i, cancelled)
		return
	}
	t := &st.Turns[i]
	events, next, err := readEvents(outputPath(inst), t.StartOffset)
	if err != nil {
		st.LastError = err.Error()
	}
	outcome := scanTurn(events, t.StartOffset)

	if outcome.ThreadID != "" {
		if st.ThreadID == "" {
			st.ThreadID = outcome.ThreadID
		} else if st.ThreadID != outcome.ThreadID {
			st.LastError = fmt.Sprintf("codex reported thread %s but instance tracks %s", outcome.ThreadID, st.ThreadID)
		}
		st.ResumeAvailable = true
	}

	t.EndedAt = nowUTC()
	t.EndOffset = outcome.EndOffset
	t.ExitCode = readExitCode(exitCodePath(inst.TransportDir, t.Index))
	t.PID = 0
	t.PGID = 0

	switch {
	case outcome.Terminal == "completed":
		t.State = TurnCompleted
		st.TotalInputTokens += outcome.Usage.InputTokens
		st.TotalOutputTokens += outcome.Usage.OutputTokens
		st.TotalCachedInputTokens += outcome.Usage.CachedInputTokens
		st.TotalReasoningOutputTokens += outcome.Usage.ReasoningOutputTokens
	case outcome.Terminal == "failed":
		t.State = TurnFailed
		t.Error = outcome.Error
		st.LastError = outcome.Error
	case cancelled:
		t.State = TurnCancelled
		t.Error = "interrupted"
	default:
		t.State = TurnFailed
		t.Error = summarizeStderr(stderrPath(inst))
		st.LastError = t.Error
	}

	st.TotalTurns++
	st.LastReadOffset = max(st.LastReadOffset, next)
	if st.Status != statusExited {
		st.Status = statusIdle
	}
}

func (c Controller) Capture(ctx context.Context, inst instance.Instance, opts capture.Options) (capture.Snapshot, error) {
	if harnessarg.IsStream(inst.HarnessType) {
		return c.captureStream(inst, opts)
	}
	st, err := c.load(inst)
	if err != nil {
		return capture.Snapshot{}, err
	}
	// Current scope reads the current (or most recent) turn. Session scope reads
	// from the beginning and lets history act as a message limit. A cursor
	// overrides both: it means "whatever is new since I last looked".
	from, err := captureFrom(opts, func() int64 {
		if opts.Scope == capture.ScopeSession {
			return 0
		}
		if i := lastTurn(&st); i >= 0 {
			return st.Turns[i].StartOffset
		}
		return 0
	})
	if err != nil {
		return capture.Snapshot{}, err
	}
	events, next, err := readEvents(outputPath(inst), from)
	if err != nil {
		return capture.Snapshot{}, err
	}
	msgs, content, usage := normalizeEventsWithPrompts(events, st.Turns, inst.TransportDir, from)

	turnState := ""
	if i := lastTurn(&st); i >= 0 {
		turnState = string(st.Turns[i].State)
	}
	extra := map[string]any{
		"usage":           usageMap(usage),
		"thread_id":       st.ThreadID,
		"turns":           st.TotalTurns,
		"turn_state":      turnState,
		"last_error":      st.LastError,
		"raw_event_count": len(events),
		"next_cursor":     capture.FormatCursor(next),
	}
	if execution := codexExecution(events); !execution.Empty() {
		extra["execution"] = execution
	}
	// The message trace is one entry per protocol event and can dwarf content.
	if opts.Trace {
		msgs = trimMessages(msgs, opts.History)
		if !opts.Raw {
			msgs = briefMessages(msgs)
		}
		extra["messages"] = msgs
	}
	return capture.Snapshot{
		History:    opts.History,
		Content:    content,
		CapturedAt: nowUTC(),
		Extra:      extra,
	}, nil
}

// Wait blocks until no turn is in flight. A turn that ends in turn.failed has
// still "completed" for wait's purposes; the failure surfaces through
// capture's last_error rather than through a wait error.
func (c Controller) Wait(ctx context.Context, inst instance.Instance, timeout time.Duration) (capture.Snapshot, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		next, err := c.Reconcile(ctx, inst)
		if err != nil {
			return capture.Snapshot{}, err
		}
		if next.Status != instance.StatusBusy {
			return capture.Snapshot{CapturedAt: nowUTC()}, nil
		}
		if time.Now().After(deadline) {
			return capture.Snapshot{}, apperr.New("capture_timeout", "timed out before the execjson turn finished")
		}
		if err := sleepPoll(ctx, c.poll()); err != nil {
			return capture.Snapshot{}, err
		}
	}
}

// Interrupt cancels the running turn. codex exec has no in-band interrupt, so
// SIGINT ends the process and therefore the turn.
func (c Controller) Interrupt(ctx context.Context, inst instance.Instance) (instance.Instance, error) {
	if harnessarg.IsStream(inst.HarnessType) {
		st, err := c.stopStream(ctx, inst, syscall.SIGINT, interruptGrace, false)
		if err != nil {
			return inst, err
		}
		return c.applyState(inst, st), nil
	}
	var pid, pgid int
	if err := withStateLocked(statePath(inst), func(st *State) error {
		if i := runningTurn(st); i >= 0 {
			pid, pgid = st.Turns[i].PID, st.Turns[i].PGID
		}
		return nil
	}); err != nil {
		return inst, err
	}
	if pid == 0 || !processAlive(pid) {
		return c.Reconcile(ctx, inst)
	}
	if err := signalGroup(pgid, syscall.SIGINT); err != nil {
		return inst, apperr.Wrap("execjson_process_error", err, "interrupt codex turn process group")
	}
	waitForExit(ctx, pid, interruptGrace)
	if processAlive(pid) {
		if err := signalGroup(pgid, syscall.SIGKILL); err != nil {
			return inst, apperr.Wrap("execjson_process_error", err, "kill codex turn process group")
		}
		waitForExit(ctx, pid, interruptGrace)
	}

	var st State
	if err := withStateLocked(statePath(inst), func(locked *State) error {
		if i := runningTurn(locked); i >= 0 {
			c.finalize(inst, locked, i, true)
		}
		st = *locked
		return nil
	}); err != nil {
		return inst, err
	}
	return c.applyState(inst, st), nil
}

func (c Controller) Halt(ctx context.Context, inst instance.Instance, immediately bool, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if harnessarg.IsStream(inst.HarnessType) {
		sig := syscall.SIGTERM
		if immediately {
			sig, timeout = syscall.SIGKILL, interruptGrace
		}
		_, err := c.stopStream(ctx, inst, sig, timeout, true)
		return err
	}
	var pid, pgid int
	if err := withStateLocked(statePath(inst), func(st *State) error {
		if i := runningTurn(st); i >= 0 {
			pid, pgid = st.Turns[i].PID, st.Turns[i].PGID
		}
		return nil
	}); err != nil {
		return err
	}
	if pid > 0 && processAlive(pid) {
		if immediately {
			if err := signalGroup(pgid, syscall.SIGKILL); err != nil {
				return apperr.Wrap("execjson_process_error", err, "kill codex turn process group")
			}
		} else {
			if err := signalGroup(pgid, syscall.SIGTERM); err != nil {
				return apperr.Wrap("execjson_process_error", err, "terminate codex turn process group")
			}
			waitForExit(ctx, pid, timeout)
			if processAlive(pid) {
				if err := signalGroup(pgid, syscall.SIGKILL); err != nil {
					return apperr.Wrap("execjson_process_error", err, "kill codex turn process group")
				}
			}
		}
		waitForExit(ctx, pid, interruptGrace)
	}
	if err := withStateLocked(statePath(inst), func(st *State) error {
		if i := runningTurn(st); i >= 0 {
			c.finalize(inst, st, i, true)
		}
		st.Status = statusExited
		return nil
	}); err != nil {
		return err
	}
	return nil
}

func (c Controller) Attach(inst instance.Instance) *exec.Cmd {
	if harnessarg.IsStream(inst.HarnessType) {
		current := filepath.Join(inst.TransportDir, currentStreamName)
		if _, err := os.Stat(current); os.IsNotExist(err) {
			// Users can attach before the first prompt; follow the name when
			// a new isolated stream is published.
			_ = os.Symlink(outputJSONLName, current)
		}
		return exec.Command("tail", "-F", current)
	}
	return exec.Command("tail", "-f", outputPath(inst))
}

func (c Controller) load(inst instance.Instance) (State, error) {
	var st State
	err := withStateLocked(statePath(inst), func(locked *State) error {
		c.sync(inst, locked)
		st = *locked
		return nil
	})
	return st, err
}
