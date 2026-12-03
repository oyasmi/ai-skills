package execjsonctl

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/capture"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/harnessarg"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/instance"
)

func TestCursorStreamPrefersCompleteAnswerAndCorrelatesTools(t *testing.T) {
	t.Parallel()
	input := `{"type":"system","subtype":"init","session_id":"cursor-id"}
{"type":"assistant","message":{"content":[{"type":"text","text":"Checking."}]}}
{"type":"tool_call","subtype":"started","call_id":"1","tool_call":{"function":{"name":"shell","arguments":"{\"command\":\"go test ./...\\nsecond line\"}"}}}
{"type":"tool_call","subtype":"completed","call_id":"1","tool_call":{"shellToolCall":{"result":{"success":{"exitCode":2}}}}}
{"type":"tool_call","subtype":"started","call_id":"2","tool_call":{"writeToolCall":{"args":{"path":"src/main.go","content":"large private file body"}}}}
{"type":"assistant","message":{"content":[{"type":"text","text":"VERDICT: FAIL"},{"type":"thinking","text":"hidden"}]}}
{"type":"assistant","timestamp_ms":3,"message":{"content":[{"type":"text","text":"delta"}]}}
{"type":"result","subtype":"success","result":"Checking.VERDICT: FAIL","session_id":"cursor-id"}`
	out := parseTestStream(t, input, harnessarg.Cursor, "", false)
	if out.content != "VERDICT: FAIL" || out.terminal != TurnCompleted || out.usageKnown || out.sessionID != "cursor-id" || out.endOffset != int64(len(input)) {
		t.Fatalf("outcome=%+v", out)
	}
	if out.progress != "write src/main.go" || out.execution.ToolCalls != 2 ||
		len(out.execution.FilesTargeted) != 1 || out.execution.FilesTargeted[0] != "src/main.go" ||
		len(out.execution.Commands) != 1 {
		t.Fatalf("progress=%q execution=%+v", out.progress, out.execution)
	}
	cmd := out.execution.Commands[0]
	if cmd.Command != "go test ./..." || cmd.ExitCode == nil || *cmd.ExitCode != 2 || cmd.Failed == nil || !*cmd.Failed {
		t.Fatalf("shell command=%+v", cmd)
	}
}

func TestCursorStreamTerminalAndMalformedFrames(t *testing.T) {
	t.Parallel()
	partial := `{"type":"assistant","model_call_id":"call","message":{"content":[{"type":"text","text":"unfinished"}]}}` + "\n"
	for _, tc := range []struct {
		name, input, content, failure string
		terminal                      TurnState
		malformed                     int
		live                          bool
	}{
		{"missing result", partial, "unfinished", "", "", 0, false},
		{"live tail retried", partial + `{"type":"result"`, "unfinished", "", "", 0, true},
		{"dead tail consumed", partial + `{"type":"result"`, "unfinished", "", "", 1, false},
		{"empty success excludes delta", partial + `{"type":"result","subtype":"success","result":""}`, "", "", TurnCompleted, 0, false},
		{"result fallback", partial + `{"type":"result","result":"answer"}`, "answer", "", TurnCompleted, 0, false},
		{"failed with earlier error", `{"type":"error","message":"rate limit"}` + "\n" + `{"type":"result","subtype":"error","result":""}`, "", "rate limit", TurnFailed, 0, false},
		{"failed result preserves body and diagnostic", partial + `{"type":"result","subtype":"success","is_error":true,"result":"denied"}`, "unfinished", "denied", TurnFailed, 0, false},
		{"drift with invalid lines", "startup noise\n[]\n" + `{"type":"future","message":{"unknown":123}}` + "\n" + `{"type":"result","future_status":true}`, "", "unrecognized result", TurnFailed, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := parseTestStream(t, tc.input, harnessarg.Cursor, "", tc.live)
			if out.terminal != tc.terminal || out.content != tc.content || out.malformed != tc.malformed || !strings.Contains(out.error, tc.failure) {
				t.Fatalf("outcome=%+v", out)
			}
			end := len(tc.input)
			if tc.live {
				end = len(partial)
			}
			if out.endOffset != int64(end) {
				t.Fatalf("end=%d, want=%d", out.endOffset, end)
			}
		})
	}
}

func TestAntigravityStreamUsageBoundariesAndPermissions(t *testing.T) {
	t.Parallel()
	input := `{"event":"init","conversation_id":"parent"}
{"event":"step_update","step_update":{"step_index":1,"step_type":"user_input"}}
{"event":"step_update","step_update":{"step_index":4,"step_type":"agent_response","text_delta":"done","usage":{"input_tokens":1,"output_tokens":3}}}
{"event":"step_update","step_update":{"step_index":2,"step_type":"agent_response","text_delta":"First ","usage":{"input_tokens":5,"output_tokens":4,"thinking_tokens":3,"cache_read_tokens":2}}}
{"event":"step_update","step_update":{"step_index":2,"step_type":"agent_response","text_delta":"line","usage":{"input_tokens":0,"output_tokens":0}}}
{"event":"step_update","step_update":{"step_index":3,"step_type":"tool","state":"ACTIVE","tool_info":{"name":"write_to_file","parameters":"{\"TargetFile\":\"main.go\",\"Content\":\"body\"}"}}}
{"event":"result","result":{"status":"SUCCESS","response":"First linedone","structured_output":{"status":"done"},"usage":{"input_tokens":900,"output_tokens":90,"cache_read_tokens":50,"thinking_tokens":60},"denied_actions":["write outside cwd",6]}}`
	for _, resume := range []bool{false, true} {
		expected := ""
		want := Usage{InputTokens: 900, OutputTokens: 90, CachedInputTokens: 50, ReasoningOutputTokens: 60}
		if resume {
			expected = "parent"
			want = Usage{InputTokens: 6, OutputTokens: 7, CachedInputTokens: 2, ReasoningOutputTokens: 3}
		}
		out := parseTestStream(t, input, harnessarg.Antigravity, expected, false)
		if out.terminal != TurnCompleted || !out.usageKnown || out.usage != want || out.sessionID != "parent" ||
			!strings.Contains(out.content, "Denied actions: write outside cwd") || !strings.HasSuffix(out.content, "First line\ndone") ||
			string(out.structured) != `{"status":"done"}` || out.progress != "write_to_file main.go" || out.execution.ToolCalls != 1 {
			t.Fatalf("resume=%v outcome=%+v", resume, out)
		}
	}
	replay := strings.Replace(input, `{"event":"result"`, `{"event":"step_update","step_update":{"step_index":30,"step_type":"user_input"}}`+"\n"+`{"event":"result"`, 1)
	if out := parseTestStream(t, replay, harnessarg.Antigravity, "parent", false); out.usageKnown || out.usage != (Usage{}) {
		t.Fatalf("no per-turn usage can be inferred from replay: %+v", out)
	}
}

func TestAntigravityStreamFailureAndSessionVerification(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, expected, input, failure, content string
		terminal                                TurnState
		block                                   bool
	}{
		{"timeout", "", `{"event":"result","result":{"status":"SUCCESS","finished_reason":"print_timeout","denied_actions":["shell"],"response":"partial"}}`, "print_timeout (denied actions: shell)", "partial", TurnFailed, true},
		{"new id", "old", `{"event":"init","conversation_id":"new"}` + "\n" + `{"event":"result","conversation_id":"old","result":{"status":"SUCCESS","response":"wrong session"}}`, `expected "old" but CLI reported "new"`, "wrong session", TurnFailed, true},
		{"child id is not parent", "parent", `{"event":"step_update","step_update":{"state":"ACTIVE","subagent_info":{"subagents":[{"role":"Helper","conversation_id":"parent"}]}}}` + "\n" + `{"event":"result","result":{"status":"SUCCESS"}}`, "was not confirmed", "", TurnFailed, true},
		{"matched init plus empty result id", "parent", `{"event":"init","conversation_id":"parent"}` + "\n" + `{"event":"result","result":{"conversation_id":"","status":"ERROR","error":"network"}}`, "network", "", TurnFailed, false},
		{"structured-only", "", `{"event":"result","conversation_id":"new","result":{"status":"SUCCESS","structured_output":{"answer":42},"usage":{"input_tokens":-1,"output_tokens":2}}}`, "", `{"answer":42}`, TurnCompleted, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := parseTestStream(t, tc.input, harnessarg.Antigravity, tc.expected, false)
			if out.terminal != tc.terminal || !strings.Contains(out.error, tc.failure) || out.content != tc.content || (out.resumeIssue != "") != tc.block || out.usageKnown {
				t.Fatalf("outcome=%+v", out)
			}
		})
	}
}

func parseTestStream(t *testing.T, input, harness, expected string, live bool) streamOutcome {
	t.Helper()
	out, err := parseStream(strings.NewReader(input), 0, 0, live, true, harness, expected)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestStreamInterruptSettlesAndKeepsConfirmedSession(t *testing.T) {
	dir := t.TempDir()
	cmd := filepath.Join(dir, "cursor-agent")
	body := `#!/bin/sh
cat >/dev/null
trap 'exit 130' INT
printf '%s\n' '{"type":"system","subtype":"init","session_id":"active-session"}'
touch ready
while :; do sleep 0.05; done
`
	if err := os.WriteFile(cmd, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c := Controller{StateDir: dir}
	inst, err := c.Start(ctx, instance.Instance{Name: "worker", SessionID: "i_test", HarnessType: harnessarg.Cursor, CWD: dir}, shellQuote(cmd), "", false)
	if err != nil {
		t.Fatal(err)
	}
	busy, err := c.SendPrompt(ctx, inst, "start")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Halt(ctx, busy, true, time.Second) })
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake CLI did not initialize")
		}
		time.Sleep(10 * time.Millisecond)
	}
	inst, err = c.Interrupt(ctx, busy)
	if err != nil || inst.Status != instance.StatusIdle || inst.ProcessID != 0 || inst.ThreadID != "active-session" || !c.CanResume(inst) {
		t.Fatalf("interrupt: inst=%+v err=%v", inst, err)
	}
	snap, err := c.Capture(ctx, inst, capture.Options{Scope: capture.ScopeCurrent})
	if err != nil || snap.Extra["turn_state"] != string(TurnCancelled) || snap.Extra["last_error"] != "interrupted" {
		t.Fatalf("capture: extra=%v err=%v", snap.Extra, err)
	}
}

func TestCursorStreamAccumulatesDeltasAndUsesTurnUsage(t *testing.T) {
	t.Parallel()
	frames := `{"type":"assistant","timestamp_ms":1,"message":{"content":[{"type":"text","text":"Part"}]}}
{"type":"assistant","timestamp_ms":2,"message":{"content":[{"type":"text","text":" one."}]}}
{"type":"assistant","model_call_id":"call-1","timestamp_ms":3,"message":{"content":[{"type":"text","text":"Part one."}]}}
{"type":"usage","subtype":"model_call","model_call_id":"call-1","usage":{"inputTokens":10,"outputTokens":2,"cacheReadTokens":7,"cacheWriteTokens":1}}
{"type":"usage","subtype":"model_call","model_call_id":"call-1","usage":{"inputTokens":10,"outputTokens":2,"cacheReadTokens":7,"cacheWriteTokens":1}}
{"type":"assistant","timestamp_ms":4,"message":{"content":[{"type":"text","text":" Part"}]}}
{"type":"assistant","timestamp_ms":5,"message":{"content":[{"type":"text","text":" two."}]}}`
	partial := parseTestStream(t, frames, harnessarg.Cursor, "", false)
	if partial.content != "Part one. Part two." || !partial.usageKnown || partial.usage.InputTokens != 10 || partial.usage.OutputTokens != 2 {
		t.Fatalf("partial=%+v", partial)
	}
	finished := parseTestStream(t, frames+"\n"+`{"type":"assistant","message":{"content":[{"type":"text","text":"Final answer"}]}}
{"type":"result","subtype":"success","result":"Part one. Final answer","usage":{"inputTokens":12,"outputTokens":5,"cacheReadTokens":8,"cacheWriteTokens":3,"reasoningTokens":1}}`, harnessarg.Cursor, "", false)
	if finished.content != "Final answer" || !finished.usageKnown || finished.usage.InputTokens != 12 || finished.usage.OutputTokens != 5 {
		t.Fatalf("finished=%+v", finished)
	}
}

func TestStreamTurnWaitsForChildAfterLauncherExits(t *testing.T) {
	t.Run("natural result after launcher exits", func(t *testing.T) { testStreamChildAfterLauncher(t, false) })
	t.Run("halt escalates against remaining group", func(t *testing.T) { testStreamChildAfterLauncher(t, true) })
}

func testStreamChildAfterLauncher(t *testing.T, halt bool) {
	t.Helper()
	dir := t.TempDir()
	cmd := filepath.Join(dir, "cursor-agent")
	body := `#!/bin/sh
(
  trap '' TERM
  touch child-ready
  while [ ! -e allow-child-exit ]; do sleep 0.01; done
  printf '%s\n' '{"type":"result","subtype":"success","result":"late output"}'
) &
while [ ! -e child-ready ]; do sleep 0.01; done
exit 0
`
	if err := os.WriteFile(cmd, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c := Controller{StateDir: dir, PollMS: 5}
	inst, err := c.Start(ctx, instance.Instance{Name: "worker", SessionID: "i_test", HarnessType: harnessarg.Cursor, CWD: dir}, shellQuote(cmd), "", false)
	if err != nil {
		t.Fatal(err)
	}
	busy, err := c.SendPrompt(ctx, inst, "start")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(dir, "allow-child-exit"), nil, 0o600)
		_ = signalGroup(busy.ProcessGroupID, syscall.SIGKILL)
	})
	st, err := loadState(statePath(busy))
	if err != nil {
		t.Fatal(err)
	}
	exitPath := turnExitPath(busy, st.Turns[0])
	deadline := time.Now().Add(3 * time.Second)
	for readExitCode(exitPath) == nil {
		if time.Now().After(deadline) {
			t.Fatal("launcher did not exit")
		}
		time.Sleep(5 * time.Millisecond)
	}
	next, err := c.Reconcile(ctx, busy)
	if err != nil || next.Status != instance.StatusBusy || next.ProcessGroupID != busy.ProcessGroupID {
		t.Fatalf("launcher exited while child still runs: inst=%+v err=%v", next, err)
	}
	if !halt {
		if err := os.WriteFile(filepath.Join(dir, "allow-child-exit"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		next = waitIdle(t, c, next)
		snap, err := c.Capture(ctx, next, capture.Options{Scope: capture.ScopeCurrent})
		if err != nil || snap.Extra["turn_state"] != string(TurnCompleted) || snap.Content != "late output" {
			t.Fatalf("late group result was lost: %+v error=%v", snap, err)
		}
		return
	}
	beforeHalt := time.Now()
	if err := c.Halt(ctx, next, false, 80*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if time.Since(beforeHalt) < 80*time.Millisecond || streamGroupAlive(Turn{PID: busy.ProcessID, PGID: busy.ProcessGroupID}) {
		t.Fatal("halt returned before waiting for and killing the remaining group")
	}
	if err := os.WriteFile(filepath.Join(dir, "allow-child-exit"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := c.Capture(ctx, next, capture.Options{Scope: capture.ScopeCurrent})
	if err != nil || snap.Extra["turn_state"] != string(TurnCancelled) || snap.Content != "" {
		t.Fatalf("capture after stopping group: %+v error=%v", snap, err)
	}
}

func TestCursorRetryFlushAndFailedEmptyResult(t *testing.T) {
	input := `{"type":"assistant","timestamp_ms":1,"model_call_id":"a","message":{"content":[{"type":"text","text":"one"}]}}
{"type":"assistant","timestamp_ms":2,"model_call_id":"a","message":{"content":[{"type":"text","text":" two"}]}}
{"type":"assistant","timestamp_ms":3,"message":{"content":[{"type":"text","text":"one two"}]}}
{"type":"retry","subtype":"starting","attempt":1,"is_resume":true}
{"type":"assistant","timestamp_ms":4,"message":{"content":[{"type":"text","text":" three"}]}}
{"type":"result","subtype":"error","is_error":true,"result":""}`
	for _, diagnostic := range []string{"", "provider unavailable"} {
		frames := strings.Replace(input, `"result":""`, fmt.Sprintf(`"result":%q`, diagnostic), 1)
		got := parseTestStream(t, frames, harnessarg.Cursor, "", false)
		if got.content != "one two three" || got.terminal != TurnFailed || got.error == "" {
			t.Fatalf("content=%q terminal=%q error=%q", got.content, got.terminal, got.error)
		}
	}
}

func TestCursorSnapshotWithoutCallIDAtModelBoundary(t *testing.T) {
	input := `{"type":"assistant","timestamp_ms":1,"message":{"content":[{"type":"text","text":"ha"}]}}
{"type":"assistant","timestamp_ms":2,"message":{"content":[{"type":"text","text":"ha"}]}}
{"type":"assistant","timestamp_ms":3,"message":{"content":[{"type":"text","text":"haha!"}]}}
{"type":"usage","subtype":"model_call","model_call_id":"call","usage":{"inputTokens":8,"outputTokens":2}}
{"type":"result","subtype":"error","is_error":true,"result":"provider unavailable"}`
	out := parseTestStream(t, input, harnessarg.Cursor, "", true)
	if out.content != "haha!" || out.messages[2].Text != "!" || !out.usageKnown || out.usageComplete {
		t.Fatalf("unexpected snapshot or usage: %+v", out)
	}
}

func TestCursorShellFailureVariants(t *testing.T) {
	for _, tc := range []struct {
		result string
		code   int
	}{
		{`{"failure":{"exitCode":12}}`, 12},
		{`{"timeout":{"timeoutMs":1000}}`, 0},
		{`{"spawnError":{"error":"spawn failed"}}`, 0},
	} {
		out := parseTestStream(t, `{"type":"tool_call","subtype":"started","call_id":"c","tool_call":{"shellToolCall":{"args":{"command":"probe"}}}}`+"\n"+
			`{"type":"tool_call","subtype":"completed","call_id":"c","tool_call":{"shellToolCall":{"result":`+tc.result+`}}}`, harnessarg.Cursor, "", false)
		command := out.execution.Commands[0]
		if command.Failed == nil || !*command.Failed || (tc.code > 0 && (command.ExitCode == nil || *command.ExitCode != tc.code)) {
			t.Errorf("%s: %+v", tc.result, command)
		}
	}
}

func TestAntigravitySingleDenialWithNullStructuredOutput(t *testing.T) {
	for _, tc := range []struct {
		denials string
		state   TurnState
	}{
		{`{"action":"write","display_name":"Update file"}`, TurnFailed},
		{`[]`, TurnCompleted},
	} {
		input := `{"event":"result","result":{"status":"SUCCESS","response":"","structured_output":null,"denied_actions":` + tc.denials + `}}`
		out := parseTestStream(t, input, harnessarg.Antigravity, "", false)
		if out.terminal != tc.state || out.content != "" || out.structured != nil {
			t.Errorf("denials=%s: state=%s content=%q structured=%s", tc.denials, out.terminal, out.content, out.structured)
		}
	}
}

func TestAntigravityPermissionOnlySuccessAndIncompleteUsage(t *testing.T) {
	input := `{"event":"init","conversation_id":"target"}
{"event":"step_update","step_update":{"step_index":2,"step_type":"agent_response","usage":{"input_tokens":8,"output_tokens":1}}}
{"event":"step_update","step_update":{"step_index":3,"step_type":"agent_response"}}
{"event":"step_update","step_update":{"step_index":4,"step_type":"tool","state":"ERROR","tool_info":{"name":"write_to_file","parameters":{"TargetFile":"example.txt"},"error":{"code":"PERMISSION_DENIED","message":"Permission denied by policy"}}}}
{"event":"result","result":{"status":"SUCCESS","response":"","usage":{"input_tokens":800,"output_tokens":200},"denied_actions":[{"action":"run_command","display_name":"Shell command"}]}}`
	out := parseTestStream(t, input, harnessarg.Antigravity, "target", false)
	if out.terminal != TurnFailed || !strings.Contains(out.error, "permission") ||
		!strings.Contains(strings.Join(out.execution.DeniedActions, ","), "Shell command") ||
		!strings.Contains(strings.Join(out.execution.DeniedActions, ","), "example.txt") ||
		!out.usageKnown || out.usageComplete || out.usage.InputTokens != 8 {
		t.Fatalf("terminal=%q error=%q execution=%+v usage=%+v complete=%v", out.terminal, out.error, out.execution, out.usage, out.usageComplete)
	}
	empty := parseTestStream(t, `{"event":"result","result":{"status":"SUCCESS","response":""}}`, harnessarg.Antigravity, "", false)
	if empty.terminal != TurnCompleted {
		t.Fatalf("normal empty result was rejected: %s", empty.error)
	}
	partial := parseTestStream(t, strings.ReplaceAll(strings.ReplaceAll(input,
		`"response":""`, `"response":"answer"`), `"input_tokens":800`, `"input_tokens":900`), harnessarg.Antigravity, "target", false)
	if partial.terminal != TurnCompleted || !partial.usageKnown || partial.usageComplete || !strings.Contains(partial.content, "permission notice") {
		t.Fatalf("partial permission result: content=%q terminal=%q complete=%v", partial.content, partial.terminal, partial.usageComplete)
	}
}

func TestStreamEscapedWriterCannotContaminateNextTurn(t *testing.T) {
	t.Run("direct output", func(t *testing.T) {
		for _, env := range os.Environ() {
			if key, _, ok := strings.Cut(env, "="); ok && len(harnessarg.CursorEnvSecrets([]string{env})) > 0 {
				t.Setenv(key, "")
			}
		}
		testStreamEscapedWriter(t)
	})
	t.Run("credential-filtered output", func(t *testing.T) {
		t.Setenv("CURSOR_AUTH_TOKEN", "synthetic-not-a-real-credential")
		testStreamEscapedWriter(t)
	})
}

func testStreamEscapedWriter(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := filepath.Join(dir, "cursor-fixture")
	body := `#!/bin/sh
input=$(cat)
case "$input" in
  *first*)
    AGENTMUX_TEST_ESCAPE=1 ` + shellQuote(testBin) + ` -test.run='^TestStreamEscapeHelper$'
    printf '%s\n' '{"type":"result","subtype":"success","session_id":"isolated","result":"first"}'
    ;;
  *second*)
    touch second-ready
    while [ ! -f detached-finished ]; do sleep 0.01; done
    printf '%s\n' '{"type":"assistant","timestamp_ms":1,"session_id":"isolated","message":{"content":[{"type":"text","text":"NEW"}]}}'
    exit 4
    ;;
esac
`
	if err := os.WriteFile(cmd, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c := Controller{StateDir: dir, PollMS: 5}
	inst, err := c.Start(ctx, instance.Instance{Name: "worker", SessionID: "i_test", HarnessType: harnessarg.Cursor, CWD: dir}, shellQuote(cmd), "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(dir, "second-ready"), nil, 0o600)
		_ = c.Halt(ctx, inst, true, time.Second)
	})
	first, err := c.SendPrompt(ctx, inst, "first")
	if err != nil {
		t.Fatal(err)
	}
	first = waitIdle(t, c, first)
	second, err := c.SendPrompt(ctx, first, "second")
	if err != nil {
		t.Fatal(err)
	}
	second = waitIdle(t, c, second)
	snap, err := c.Capture(ctx, second, capture.Options{Scope: capture.ScopeCurrent, History: 0, Trace: true, Raw: true})
	if err != nil || snap.Content != "NEW" || snap.Extra["turn_state"] != "failed" ||
		strings.Contains(fmt.Sprint(snap.Extra), "detached-old") {
		t.Fatalf("current capture includes prior attempt: content=%q extra=%v error=%v", snap.Content, snap.Extra, err)
	}
}

func TestStreamEscapeHelper(t *testing.T) {
	if os.Getenv("AGENTMUX_TEST_ESCAPE") != "1" {
		return
	}
	cmd := exec.Command("/bin/sh", "-c", `
for _ in $(seq 1 300); do
  if [ -f second-ready ]; then
    # A redacting writer may already have closed the old pipe. Keep
    # the test's coordination file independent of that subprocess.
    (
      printf '%s\n' '{"type":"result","subtype":"success","session_id":"isolated","result":"detached-old"}'
      printf '%s\n' 'detached-old stderr' >&2
    )
    touch detached-finished
    exit 0
  fi
  sleep 0.01
done
`)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}
