package execjsonctl

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/apperr"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/capture"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/instance"
)

func streamTurn(f *os.File, turn Turn, end, from int64, trace bool, harness string) (streamOutcome, error) {
	return parseStream(io.NewSectionReader(f, turn.StartOffset, max(0, end-turn.StartOffset)), turn.StartOffset, from,
		turn.State == TurnRunning, trace, harness, turn.ResumeID)
}

func (c Controller) captureStream(inst instance.Instance, opts capture.Options) (capture.Snapshot, error) {
	var st State
	var size int64
	if err := withStateLocked(statePath(inst), func(locked *State) error {
		c.sync(inst, locked)
		st = *locked
		// Pair the file boundary and turn list under the lock so a new prompt
		// cannot append a different turn to this snapshot's active range.
		size = fileSize(outputPath(inst))
		return nil
	}); err != nil {
		return capture.Snapshot{}, err
	}
	from, err := captureFrom(opts, func() int64 {
		if opts.Scope != capture.ScopeSession && len(st.Turns) > 0 {
			return st.Turns[len(st.Turns)-1].StartOffset
		}
		return 0
	})
	if err != nil {
		return capture.Snapshot{}, err
	}
	f, err := os.Open(outputPath(inst))
	if err != nil {
		return capture.Snapshot{}, apperr.Wrap("execjson_parse_error", err, "open output")
	}
	defer f.Close()

	var latest streamOutcome
	var execution capture.Execution
	var usage Usage
	var selected, knownUsage, completeUsage int
	var events, malformed int
	var messages = []NormalizedMessage{}
	next := from
	last := lastTurn(&st)
	turns := st.Turns
	if opts.Since == "" && opts.Scope != capture.ScopeSession && last >= 0 {
		turns = turns[last:]
	}
	for _, turn := range turns {
		end := turn.EndOffset
		if turn.State == TurnRunning {
			end = size
		}
		if opts.Since != "" && end <= from {
			continue
		}
		out, err := streamTurn(f, turn, end, from, opts.Trace, inst.HarnessType)
		if err != nil {
			return capture.Snapshot{}, apperr.Wrap("execjson_parse_error", err, "read stream for turn %d", turn.Index)
		}
		if opts.Since != "" && out.endOffset <= from {
			continue
		}
		next = max(next, out.endOffset)
		latest = out
		execution.Merge(out.execution)
		usage = usage.add(out.usage)
		selected++
		if out.usageKnown {
			knownUsage++
		}
		if out.usageComplete {
			completeUsage++
		}
		events += out.events
		malformed += out.malformed
		if !opts.Trace {
			continue
		}
		if turn.StartOffset >= from && out.endOffset > turn.StartOffset {
			if b, err := os.ReadFile(promptPath(inst.TransportDir, turn.Index)); err == nil {
				messages = append(messages, NormalizedMessage{Type: "user", Role: "user", ContentType: "text", Text: strings.TrimSpace(string(b))})
			}
		}
		for _, msg := range out.messages {
			if msg.ContentType != "replay" || opts.Raw {
				messages = append(messages, msg)
			}
		}
	}

	turnState := ""
	var lastError string
	if last >= 0 {
		turnState = string(st.Turns[last].State)
		lastError = st.Turns[last].Error
		if st.Turns[last].State == TurnRunning {
			lastError = latest.error
		}
	}
	extra := map[string]any{
		"session_id": st.ThreadID, "resume_available": st.ResumeAvailable,
		"turn_state": turnState, "turns": st.TotalTurns, "last_error": lastError,
		"usage": usageMap(usage), "usage_known": knownUsage > 0,
		"usage_complete": selected > 0 && completeUsage == selected, "cost_known": false,
		"raw_event_count": events, "malformed_event_count": malformed, "next_cursor": capture.FormatCursor(next),
	}
	if st.ResumeError != "" {
		extra["resume_error"] = st.ResumeError
	}
	if latest.progress != "" {
		extra["progress"] = latest.progress
	}
	if !execution.Empty() {
		extra["execution"] = execution
	}
	if len(latest.structured) > 0 {
		extra["structured_output"] = latest.structured
	}
	if last >= 0 && st.Turns[last].ExitCode != nil {
		extra["exit_code"] = *st.Turns[last].ExitCode
	}
	if opts.Trace {
		messages = trimMessages(messages, opts.History)
		if !opts.Raw {
			messages = briefMessages(messages)
		}
		extra["messages"] = messages
	}
	return capture.Snapshot{History: opts.History, Content: latest.content, CapturedAt: nowUTC(), Extra: extra}, nil
}

func (c Controller) finalizeStream(inst instance.Instance, st *State, i int, cancelled bool) {
	t := &st.Turns[i]
	t.EndedAt = nowUTC()
	t.EndOffset = fileSize(outputPath(inst))
	t.ExitCode = readExitCode(exitCodePath(inst.TransportDir, t.Index))
	f, err := os.Open(outputPath(inst))
	var out streamOutcome
	if err == nil {
		ended := *t
		ended.State = TurnCompleted // drain any unterminated final line
		out, err = streamTurn(f, ended, t.EndOffset, t.StartOffset, false, inst.HarnessType)
		_ = f.Close()
	}
	if out.resumeIssue != "" {
		st.ResumeAvailable = false
		st.ResumeError = out.resumeIssue
	} else if st.ThreadID == "" && out.sessionID != "" {
		st.ThreadID = out.sessionID
		st.ResumeAvailable = true
	}
	t.PID, t.PGID = 0, 0
	switch {
	case err != nil:
		t.State, t.Error = TurnFailed, fmt.Sprintf("read %s stream: %v", inst.HarnessType, err)
	case out.terminal == TurnFailed:
		t.State, t.Error = TurnFailed, out.error
	case out.terminal == TurnCompleted:
		// A protocol result describes the actual turn; exit status is exposed
		// separately since some CLIs fail during cleanup after a valid result.
		t.State = TurnCompleted
	case cancelled:
		t.State, t.Error = TurnCancelled, "interrupted"
	default:
		t.State = TurnFailed
		t.Error = fmt.Sprintf("%s exited without a recognized terminal result", inst.HarnessType)
		if out.events == 0 && out.malformed > 0 {
			t.Error = fmt.Sprintf("%s output could not be parsed", inst.HarnessType)
		}
		if out.error != "" {
			t.Error += ": " + out.error
		} else if stderr := tailFileFrom(stderrPath(inst), t.StderrOffset, 2048); stderr != "" {
			t.Error += ": " + stderr
		}
	}
	st.LastError = t.Error
	st.TotalTurns++
	st.TotalInputTokens += out.usage.InputTokens
	st.TotalOutputTokens += out.usage.OutputTokens
	st.TotalCachedInputTokens += out.usage.CachedInputTokens
	st.TotalCacheCreationTokens += out.usage.CacheCreationTokens
	st.TotalReasoningOutputTokens += out.usage.ReasoningOutputTokens
	st.LastReadOffset = t.EndOffset
	if st.Status != statusExited {
		st.Status = statusIdle
	}
}

// stopStream keeps the state lock across signal and settlement. A concurrent
// prompt cannot start another process between the signal and finalization.
func (c Controller) stopStream(ctx context.Context, inst instance.Instance, sig syscall.Signal, timeout time.Duration, halt bool) (State, error) {
	var result State
	err := withStateLocked(statePath(inst), func(st *State) error {
		if i := runningTurn(st); i >= 0 {
			t := st.Turns[i]
			alive := func() bool { return streamGroupAlive(t) }
			cancelled := alive()
			if cancelled {
				if err := signalGroup(t.PGID, sig); err != nil {
					return apperr.Wrap("execjson_process_error", err, "signal %s turn group", inst.HarnessType)
				}
				waitUntilExit(ctx, alive, timeout)
				if alive() {
					if err := signalGroup(t.PGID, syscall.SIGKILL); err != nil {
						return apperr.Wrap("execjson_process_error", err, "kill %s turn group", inst.HarnessType)
					}
					waitUntilExit(ctx, alive, interruptGrace)
					if alive() {
						return apperr.New("execjson_process_error", "turn process group still running after SIGKILL")
					}
				}
			}
			c.finalizeStream(inst, st, i, cancelled)
		}
		if halt {
			st.Status = statusExited
		}
		result = *st
		return nil
	})
	return result, err
}
