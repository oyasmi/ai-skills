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

func TestCursorCLIAuthNeverEntersArtifacts(t *testing.T) {
	const key = "agentmux-test-auth-canary"
	dir, call := streamCLI(t, "cursor-cli", "--mode ask", `
test -n "${CURSOR_API_KEY:-}" || exit 43
printf '%s\n' "$@" > argv
cat >/dev/null
printf '%s\n' '{"type":"system","subtype":"init","session_id":"auth-test"}'
printf '%s\n' '{"type":"result","subtype":"success","result":"authenticated via env"}'
`)
	t.Setenv("CURSOR_API_KEY", key)
	for _, command := range []string{
		"cursor-agent --api-key " + key,
		"cursor-agent -H 'Authorization: Bearer " + key + "'",
	} {
		var stdout, stderr bytes.Buffer
		code := Run(context.Background(), []string{"summon", "--template", "worker", "--name", "unsafe", "--command", command, "--json"}, &stdout, &stderr)
		if code != 1 || strings.Contains(stdout.String()+stderr.String(), key) || !strings.Contains(stdout.String(), "config_invalid") {
			t.Fatalf("inline auth validation code=%d payload leaked=%v", code, strings.Contains(stdout.String()+stderr.String(), key))
		}
	}
	result := call(0, "run", "--keep", "--name", "auth", "--template", "worker", "--prompt", "probe", "--timeout", "3s")
	if result.data["content"] != "authenticated via env" || result.data["turn_state"] != "completed" {
		t.Fatalf("env auth failed: %v", result.data)
	}
	// Seed a registry from the previous release, including a secret-bearing
	// command in an already stopped instance.
	stateDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "agentmux")
	registry := filepath.Join(stateDir, "instances.json")
	data, err := os.ReadFile(registry)
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		Instances map[string]json.RawMessage `json:"instances"`
	}
	if err := json.Unmarshal(data, &reg); err != nil {
		t.Fatal(err)
	}
	row, err := json.Marshal(map[string]any{
		"name": "legacy", "harness_type": "cursor-cli", "status": "exited",
		"command": "cursor-agent --api-key=" + key, "env": map[string]string{"GROK_BUILD_API_KEY": key},
	})
	if err != nil {
		t.Fatal(err)
	}
	reg.Instances["legacy"] = row
	data, err = json.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(registry, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"inspect", "legacy", "--json"}, &stdout, &stderr); code != 0 ||
		strings.Contains(stdout.String()+stderr.String(), key) || !strings.Contains(stdout.String(), "command redacted") {
		t.Fatalf("legacy inspect code=%d, expected redacted command", code)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"logs", "auth"}, &stdout, &stderr); code != 0 ||
		strings.Contains(stdout.String()+stderr.String(), key) || !strings.Contains(stdout.String(), "authenticated via env") {
		t.Fatalf("logs code=%d, expected readable credential-free output", code)
	}
	inspected := call(0, "inspect", "auth")
	transport := inspected.data["transport_dir"].(string)
	for _, path := range []string{
		registry, filepath.Join(transport, "state.json"), filepath.Join(transport, "process.json"),
		filepath.Join(transport, "command.log"), filepath.Join(transport, "turns", "000.run.sh"),
		filepath.Join(transport, "output.jsonl"), filepath.Join(transport, "stderr.log"), filepath.Join(dir, "argv"),
	} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(key)) {
			t.Errorf("credential persisted to %s", filepath.Base(path))
		}
	}
}

func TestStreamExecutionAndUsageInDefaultJSON(t *testing.T) {
	_, call := streamCLI(t, "cursor-cli", "--mode ask", `
input=$(cat)
printf '%s\n' '{"type":"system","subtype":"init","session_id":"digest-test"}'
case "$input" in
  *FIRST*)
    printf '%s\n' '{"type":"tool_call","subtype":"started","call_id":"shell-1","model_call_id":"model-1","tool_call":{"shellToolCall":{"args":{"command":"go test ./..."}}}}'
    printf '%s\n' '{"type":"tool_call","subtype":"completed","call_id":"shell-1","tool_call":{"shellToolCall":{"result":{"success":{"exitCode":0}}}}}'
    printf '%s\n' '{"type":"usage","subtype":"model_call","model_call_id":"model-1","usage":{"inputTokens":2,"outputTokens":1,"cacheReadTokens":12,"cacheWriteTokens":1}}'
    printf '%s\n' '{"type":"result","subtype":"success","result":"first","usage":{"inputTokens":5,"outputTokens":3,"cacheReadTokens":50,"cacheWriteTokens":4}}'
    ;;
  *SECOND*)
    printf '%s\n' '{"type":"tool_call","subtype":"started","call_id":"edit","model_call_id":"model-2","tool_call":{"writeToolCall":{"args":{"path":"task.txt","fileText":"elide file body"}}}}'
    printf '%s\n' '{"type":"tool_call","subtype":"completed","call_id":"edit","tool_call":{"writeToolCall":{"args":{"path":"task.txt"},"result":{"rejected":{"reason":"Permission denied"}}}}}'
    printf '%s\n' '{"type":"result","subtype":"success","result":"second","permission_denials":[{"tool_name":"Write","tool_input":{"file_path":"other.txt","content":"elide denied file body"}}],"usage":{"inputTokens":7,"outputTokens":4,"cacheReadTokens":16,"cacheWriteTokens":2}}'
    ;;
  *UNKNOWN*)
    printf '%s\n' '{"type":"result","subtype":"success","result":"third","usage":{"inputTokens":"7","outputTokens":1}}'
    ;;
esac
`)
	first := call(0, "run", "--template", "worker", "--name", "digest", "--keep", "--prompt", "FIRST", "--timeout", "3s")
	assertDefaultExecution(t, first, 1, 1, 5, true)
	commands := first.data["execution"].(map[string]any)["commands"].([]any)
	command := commands[0].(map[string]any)
	if command["command"] != "go test ./..." || command["exit_code"] != float64(0) || command["failed"] != false ||
		first.data["usage"].(map[string]any)["cache_creation_input_tokens"] != float64(4) {
		t.Fatalf("unexpected command or usage: %v", first.data)
	}
	call(0, "prompt", "digest", "--text", "SECOND")
	second := call(0, "wait", "digest", "--timeout", "3s", "--collect")
	assertDefaultExecution(t, second, 1, 1, 7, true)
	execution := second.data["execution"].(map[string]any)
	if fmt.Sprint(execution["files_targeted"]) != "[task.txt]" || fmt.Sprint(execution["denied_actions"]) != "[write task.txt Write other.txt]" {
		t.Fatalf("second execution=%v", execution)
	}
	session := call(0, "capture", "digest", "--scope", "session")
	assertDefaultExecution(t, session, 2, 2, 12, true)
	if session.data["usage"].(map[string]any)["cache_read_input_tokens"] != float64(66) {
		t.Fatalf("session usage=%v", session.data["usage"])
	}
	call(0, "prompt", "digest", "--text", "UNKNOWN")
	last := call(0, "wait", "digest", "--timeout", "3s", "--collect")
	if last.data["usage_known"] != false || last.data["usage_complete"] != false {
		t.Fatalf("malformed usage reported as known: %v", last.data)
	}
	session = call(0, "capture", "digest", "--scope", "session")
	assertDefaultExecution(t, session, 3, 2, 12, false)
}

func assertDefaultExecution(t *testing.T, result streamCLIResponse, modelTurns, toolCalls, input int, complete bool) {
	t.Helper()
	execution, ok := result.data["execution"].(map[string]any)
	if !ok || result.data["messages"] != nil || execution["model_turns"] != float64(modelTurns) || execution["tool_calls"] != float64(toolCalls) {
		t.Fatalf("expected default execution summary, got %v", result.data)
	}
	usage := result.data["usage"].(map[string]any)
	if usage["input_tokens"] != float64(input) || result.data["usage_known"] != true || result.data["usage_complete"] != complete {
		t.Fatalf("unexpected usage: %v", result.data)
	}
}

func TestCursorTokenPolicyAndLegacyTransportMigration(t *testing.T) {
	canary := strings.Repeat("synthetic-cursor-value-", 2)
	dir, call := streamCLI(t, "cursor-cli", "--mode ask", `
test -n "${CURSOR_AUTH_TOKEN:-}" || exit 43
cat >/dev/null
printf '{"type":"system","subtype":"diagnostic","session_id":"auth-passed","detail":"%s"}\n' "$CURSOR_AUTH_TOKEN"
printf 'provider diagnostic %s\n' "$CURSOR_AUTH_TOKEN" >&2
printf '%s\n' '{"type":"result","subtype":"success","session_id":"auth-passed","result":"authorized fixture"}'
`)
	t.Setenv("CURSOR_AUTH_TOKEN", canary)
	stateDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "agentmux")
	legacyDir := filepath.Join(stateDir, "execjson", "i_legacy")
	orphanDir := filepath.Join(stateDir, "execjson", "i_orphan")
	legacyCommand := "cursor-agent --header 'Authorization: Bearer " + canary + "'"
	legacyOutput, err := json.Marshal(map[string]any{"type": "result", "subtype": "success", "result": "recorded output " + canary})
	if err != nil {
		t.Fatal(err)
	}
	files := []string{"command.log", "process.json", "turns/000.run.sh", "output.jsonl", "stderr.log", "state.json"}
	for _, transport := range []string{legacyDir, orphanDir} {
		if err := os.MkdirAll(filepath.Join(transport, "turns"), 0o700); err != nil {
			t.Fatal(err)
		}
		data := []string{
			"2026-01-01T00:00:00Z turn=0 pid=100 " + legacyCommand + " -p --output-format stream-json --trust\n",
			fmt.Sprintf(`{"command":%q,"pid":100}`, legacyCommand+" -p --output-format stream-json --trust"),
			"#!/bin/sh\nset -u\nDIR=/example\n" + legacyCommand + ` -p --output-format stream-json --trust < "$DIR/turns/000.prompt"` + "\n",
			string(legacyOutput) + "\n",
			"legacy diagnostic " + canary + "\n",
			fmt.Sprintf(`{"status":"exited","last_error":%q,"turns":[{"index":0,"state":"completed","end_offset":%d}]}`, canary, len(legacyOutput)+1),
		}
		for i, name := range files {
			if err := os.WriteFile(filepath.Join(transport, name), []byte(data[i]), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	registry := filepath.Join(stateDir, "instances.json")
	record := fmt.Sprintf(`{"instances":{"old":{"name":"old","session_id":"i_legacy","harness_type":"cursor-cli","transport_dir":%q,"status":"exited","command":%q,"env":{"CURSOR_AUTH_TOKEN":%q},"last_error":%q}}}`,
		legacyDir, legacyCommand, canary, canary)
	if err := os.WriteFile(registry, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	detail := call(0, "inspect", "old")
	if strings.Contains(fmt.Sprint(detail.data), canary) || !strings.Contains(detail.data["command"].(string), "redacted") {
		t.Fatal("legacy inspect exposed a credential")
	}
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"logs", "old"}, &stdout, &stderr)
	if code != 0 || strings.Contains(stdout.String()+stderr.String(), canary) || !strings.Contains(stdout.String(), "recorded output") {
		t.Fatalf("legacy logs code=%d, expected redacted transcript", code)
	}
	for _, path := range append([]string{registry}, append(migrationPaths(legacyDir, files), migrationPaths(orphanDir, files)...)...) {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(canary)) {
			t.Errorf("credential survived migration in %s", path)
		}
	}

	configHome := os.Getenv("XDG_CONFIG_HOME")
	cfgPath := filepath.Join(configHome, "agentmux", "config.yaml")
	original, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	withToken := append(bytes.Clone(original), []byte(fmt.Sprintf("    env:\n      CURSOR_AUTH_TOKEN: %q\n", canary))...)
	writeDoctorConfig(t, configHome, string(withToken))
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"summon", "--template", "worker", "--name", "denied", "--json"}, &stdout, &stderr); code == 0 ||
		strings.Contains(stdout.String()+stderr.String(), canary) {
		t.Fatalf("config auth validation code=%d", code)
	}
	writeDoctorConfig(t, configHome, string(original))
	result := call(0, "run", "--keep", "--name", "new", "--template", "worker", "--prompt", "verify", "--timeout", "3s")
	if result.data["content"] != "authorized fixture" {
		t.Fatalf("inherited auth did not reach the executable: %v", result.data)
	}
	info := call(0, "inspect", "new")
	transport := info.data["transport_dir"].(string)
	paths := append([]string{registry, filepath.Join(dir, "fake cli")}, migrationPaths(transport, files)...)
	stdoutFiles, err := filepath.Glob(filepath.Join(transport, "turns", "*.stdout"))
	if err != nil || len(stdoutFiles) != 1 {
		t.Fatalf("expected one turn output: %v err=%v", stdoutFiles, err)
	}
	stderrPath := strings.TrimSuffix(stdoutFiles[0], ".stdout") + ".stderr"
	for _, path := range []string{stdoutFiles[0], stderrPath} {
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(data, bytes.Repeat([]byte("*"), len(canary))) {
			t.Fatalf("expected redacted diagnostic in %s: %v", path, err)
		}
	}
	paths = append(paths, stdoutFiles[0], stderrPath)
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(canary)) {
			t.Errorf("inherited credential appeared in %s", path)
		}
	}
}

func migrationPaths(dir string, names []string) []string {
	paths := make([]string, 0, len(names))
	for _, name := range names {
		paths = append(paths, filepath.Join(dir, name))
	}
	return paths
}

func TestCursorLegacyOutputWithoutRecoverableCredentialsIsWithheld(t *testing.T) {
	_, call := streamCLI(t, "cursor-cli", "", "exit 0")
	stateDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "agentmux")
	transport := filepath.Join(stateDir, "execjson", "i_inherited")
	if err := os.MkdirAll(filepath.Join(transport, "turns"), 0o700); err != nil {
		t.Fatal(err)
	}
	canary := "synthetic-expired-token"
	output := fmt.Sprintf("{\"type\":\"result\",\"result\":%q}\n", canary)
	registry := filepath.Join(stateDir, "instances.json")
	files := map[string]string{
		registry:                                 fmt.Sprintf(`{"instances":{"old":{"name":"old","session_id":"i_inherited","harness_type":"cursor-cli","transport_dir":%q,"status":"exited","command":"cursor-agent","last_error":%q}}}`, transport, canary),
		filepath.Join(transport, "state.json"):   fmt.Sprintf(`{"status":"exited","last_error":%q,"turns":[{"index":0,"state":"failed","end_offset":%d,"error":%q}]}`, canary, len(output), canary),
		filepath.Join(transport, "output.jsonl"): output,
		filepath.Join(transport, "stderr.log"):   canary + "\n",
	}
	for path, data := range files {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	info := call(0, "inspect", "old")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"logs", "old"}, &stdout, &stderr)
	if code != 0 || stdout.Len() != 0 || strings.Contains(fmt.Sprint(info.data)+stderr.String(), canary) {
		t.Fatalf("unverified legacy output was shown, exit=%d", code)
	}
	for path := range files {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(canary)) {
			t.Errorf("unverified legacy credential remains in %s", path)
		}
	}
}

func TestAntigravitySessionDistinguishesResultTotalsFromPartialSteps(t *testing.T) {
	_, call := streamCLI(t, "antigravity-cli", "", `
input=$(cat)
printf '%s\n' '{"event":"init","conversation_id":"agy-usage"}'
case "$input" in
  *FIRST*)
    printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"first","usage":{"input_tokens":9,"output_tokens":2}}}'
    ;;
  *SECOND*)
    printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","step_index":5,"text_delta":"second","usage":{"input_tokens":5,"output_tokens":3}}}'
    printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","step_index":7,"text_delta":" missing usage"}}'
    printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"second missing usage","usage":{"input_tokens":99,"output_tokens":88}}}'
    ;;
esac
`)
	first := call(0, "run", "--keep", "--template", "worker", "--name", "agy-usage", "--prompt", "FIRST", "--timeout", "3s")
	if first.data["usage_complete"] != true {
		t.Fatalf("authoritative turn usage marked incomplete: %v", first.data)
	}
	call(0, "prompt", "agy-usage", "--text", "SECOND")
	second := call(0, "wait", "agy-usage", "--collect", "--timeout", "3s")
	if second.data["usage_known"] != true || second.data["usage_complete"] != false ||
		second.data["usage"].(map[string]any)["input_tokens"] != float64(5) {
		t.Fatalf("resumed usage was inflated or flagged complete: %v", second.data)
	}
	session := call(0, "capture", "agy-usage", "--scope", "session")
	if session.data["usage_known"] != true || session.data["usage_complete"] != false ||
		session.data["usage"].(map[string]any)["input_tokens"] != float64(14) {
		t.Fatalf("session usage was inflated or flagged complete: %v", session.data)
	}
}
