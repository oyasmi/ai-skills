package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCursorStreamCLIProgressResumeAndRecovery(t *testing.T) {
	dir, call := streamCLI(t, "cursor-cli", "--mode ask --stream-partial-output", `
printf '%s\n' "$@" > argv
input=$(cat)
case "$input" in
  *INITIAL*)
    case "$input" in *ROLE*) :;; *) exit 38;; esac
    printf '%s\n' '{"type":"system","subtype":"init","session_id":"cursor-test"}'
    printf '%s\n' '{"type":"tool_call","subtype":"started","call_id":"call-1","tool_call":{"readToolCall":{"args":{"path":"README.md"}}}}'
    printf '%s' '{"type":"assistant","message":{"content":[{"type":"text","text":"FINAL'
    touch active
    while [ ! -f release ]; do sleep 0.02; done
    printf '%s\n' '"}]}}'
    printf '%s\n' '{"type":"result","subtype":"success","result":"preface FINAL","session_id":"cursor-test"}'
    ;;
  *FOLLOW*)
    grep -Fxq -- '--resume=cursor-test' argv || exit 39
    case "$input" in *ROLE*) exit 40;; esac
    printf '%s\n' '{"type":"system","subtype":"init","session_id":"cursor-test"}'
    printf '%s\n' '{"type":"result","subtype":"success","result":"FOLLOWED"}'
    ;;
  *SALVAGE*)
    grep -Fxq -- '--resume=cursor-test' argv || exit 39
    printf '%s\n' '{"type":"assistant","timestamp_ms":3,"message":{"content":[{"type":"text","text":"PARTIAL"}]}}'
    printf '%s' '{"type":"res'
    printf '%s\n' 'transport broke' >&2
    exit 7
    ;;
  *EMPTY*)
    exit 0
    ;;
esac
`)
	t.Cleanup(func() { _ = os.WriteFile(filepath.Join(dir, "release"), nil, 0o600) })
	call(0, "run", "--template", "worker", "--name", "cursor", "--prompt", "INITIAL", "--detach")
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "active")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child did not reach the half-written event")
		}
		time.Sleep(10 * time.Millisecond)
	}
	initial := call(0, "capture", "cursor", "--new")
	if initial.data["turn_state"] != "running" || initial.data["progress"] != "read README.md" ||
		initial.data["malformed_event_count"] != float64(0) || initial.data["content"] != "" {
		t.Fatalf("live capture=%v", initial.data)
	}
	if argv, err := os.ReadFile(filepath.Join(dir, "argv")); err != nil ||
		string(argv) != "--mode\nask\n--stream-partial-output\n-p\n--output-format\nstream-json\n--trust\n" {
		t.Fatalf("initial argv=%q error=%v", argv, err)
	}
	if busy := call(1, "prompt", "cursor", "--text", "not sent"); busy.errorCode != "execjson_instance_busy" {
		t.Fatalf("busy=%+v", busy)
	}
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	finished := call(0, "wait", "cursor", "--timeout", "3s", "--collect")
	if finished.data["content"] != "FINAL" || finished.data["session_id"] != "cursor-test" || finished.data["turn_state"] != "completed" ||
		finished.data["resume_available"] != true || finished.data["usage_known"] != false || finished.data["timed_out"] != false {
		t.Fatalf("finished=%v", finished.data)
	}
	increment := call(0, "capture", "cursor", "--new")
	if increment.data["raw_event_count"] != float64(2) || increment.data["malformed_event_count"] != float64(0) || increment.data["content"] != "FINAL" {
		t.Fatalf("increment=%v", increment.data)
	}
	call(0, "prompt", "cursor", "--text", "SALVAGE")
	failed := call(0, "wait", "cursor", "--timeout", "3s", "--collect")
	if failed.data["turn_state"] != "failed" || failed.data["content"] != "PARTIAL" || failed.data["exit_code"] != float64(7) ||
		failed.data["malformed_event_count"] != float64(1) || !strings.Contains(failed.data["last_error"].(string), "transport broke") {
		t.Fatalf("failed=%v", failed.data)
	}
	call(0, "prompt", "cursor", "--text", "EMPTY")
	noResult := call(0, "wait", "cursor", "--timeout", "3s", "--collect")
	if noResult.data["turn_state"] != "failed" || noResult.data["exit_code"] != float64(0) ||
		noResult.data["content"] != "" || noResult.data["last_error"] != "cursor-cli exited without a recognized terminal result" {
		t.Fatalf("exit 0 without result reused prior turn/stderr: %v", noResult.data)
	}
	call(0, "capture", "cursor", "--new")
	call(0, "halt", "cursor")
	call(0, "summon", "--template", "worker", "--name", "cursor")
	resumed := call(0, "inspect", "cursor")
	if resumed.data["thread_id"] != "cursor-test" || resumed.data["read_cursor"] != nil || resumed.data["end_reason"] != nil {
		t.Fatalf("resumed=%v", resumed.data)
	}
	call(0, "prompt", "cursor", "--text", "FOLLOW")
	followed := call(0, "wait", "cursor", "--timeout", "3s", "--collect")
	if followed.data["content"] != "FOLLOWED" || followed.data["turn_state"] != "completed" || followed.data["last_error"] != "" {
		t.Fatalf("followed=%v", followed.data)
	}
	call(0, "halt", "cursor")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"logs", "cursor"}, &stdout, &stderr); code != 0 ||
		!strings.Contains(stdout.String(), "[USER]\nFOLLOW") || !strings.Contains(stdout.String(), "[RESULT]\nFOLLOWED") {
		t.Fatalf("logs code=%d stdout=%q stderr=%q", code, &stdout, &stderr)
	}
	// A modified prefix must not attach to the prior provider conversation.
	call(0, "summon", "--template", "worker", "--name", "cursor", "--command", "cursor-agent --mode plan")
	changed := call(0, "inspect", "cursor")
	if changed.data["thread_id"] != nil || changed.data["first_prompt_sent"] != false {
		t.Fatalf("changed template inherited a session: %v", changed.data)
	}
}

func TestAntigravityStreamCLIRejectsWrongConversation(t *testing.T) {
	dir, call := streamCLI(t, "antigravity-cli", "--mode accept-edits", `
printf '%s\n' "$@" > argv
input=$(cat)
case "$input" in
  *FIRST*)
    case "$input" in *ROLE*) :;; *) exit 41;; esac
    printf '%s\n' '{"event":"init","conversation_id":"parent-test"}'
    printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","structured_output":{"answer":42}}}'
    ;;
  *SECOND*)
    grep -Fxq -- '--conversation=parent-test' argv || exit 42
    printf '%s\n' '{"event":"init","conversation_id":"wrong-test"}'
    printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"from the wrong session"}}'
    ;;
esac
`)
	first := call(0, "run", "--keep", "--template", "worker", "--name", "agy", "--prompt", "FIRST", "--timeout", "3s")
	if first.data["content"] != `{"answer":42}` || first.data["session_id"] != "parent-test" ||
		first.data["structured_output"].(map[string]any)["answer"] != float64(42) || first.data["turn_state"] != "completed" {
		t.Fatalf("first=%v", first.data)
	}
	if argv, err := os.ReadFile(filepath.Join(dir, "argv")); err != nil || string(argv) != "--mode\naccept-edits\n--output-format\nstream-json\n" {
		t.Fatalf("initial argv=%q error=%v", argv, err)
	}
	call(0, "prompt", "agy", "--text", "SECOND")
	second := call(0, "wait", "agy", "--timeout", "3s", "--collect")
	if second.data["session_id"] != "parent-test" || second.data["turn_state"] != "failed" || second.data["resume_available"] != false ||
		second.data["content"] != "from the wrong session" || !strings.Contains(second.data["last_error"].(string), `CLI reported "wrong-test"`) {
		t.Fatalf("second=%v", second.data)
	}
	if blocked := call(1, "prompt", "agy", "--text", "must not start"); blocked.errorCode != "execjson_resume_unavailable" {
		t.Fatalf("blocked=%+v", blocked)
	}
	call(0, "halt", "agy")
	started := call(0, "summon", "--template", "worker", "--name", "agy")
	if started.status != "idle" {
		t.Fatalf("fresh instance=%+v", started)
	}
	fresh := call(0, "inspect", "agy")
	if fresh.data["thread_id"] != nil || fresh.data["first_prompt_sent"] != false {
		t.Fatalf("wrong conversation leaked to new instance=%v", fresh.data)
	}
}

type streamCLIResponse struct {
	status    string
	data      map[string]any
	errorCode string
}

func streamCLI(t *testing.T, harness, flags, body string) (string, func(int, ...string) streamCLIResponse) {
	t.Helper()
	stateHome, configHome := setupXDGHome(t)
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	dir := t.TempDir()
	cmd := filepath.Join(dir, "fake cli")
	if err := os.WriteFile(cmd, []byte("#!/bin/sh\nset -eu\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	yaml := fmt.Sprintf("version: 1\ndefaults:\n  capture:\n    poll_ms: 5\ntemplates:\n  worker:\n    command: %q\n    harness_type: %s\n    system_prompt: ROLE\n    cwd: %q\n",
		fmt.Sprintf("'%s' %s", cmd, flags), harness, dir)
	writeDoctorConfig(t, configHome, yaml)
	return dir, func(wantCode int, args ...string) streamCLIResponse {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := Run(context.Background(), append(args, "--json"), &stdout, &stderr)
		if code != wantCode {
			t.Fatalf("%v code=%d want=%d stdout=%s stderr=%s", args, code, wantCode, &stdout, &stderr)
		}
		var response struct {
			Status    string         `json:"status"`
			Data      map[string]any `json:"data"`
			ErrorCode string         `json:"error_code"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
			t.Fatalf("%v invalid JSON: %v, stdout=%s", args, err, &stdout)
		}
		return streamCLIResponse{response.Status, response.Data, response.ErrorCode}
	}
}
