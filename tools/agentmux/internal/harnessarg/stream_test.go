package harnessarg

import (
	"reflect"
	"strings"
	"testing"
)

func TestStreamInvocation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, harness, command, model, effort string
		want                                  []string
		warning                               string
	}{
		{"agy independent effort", Antigravity, "agy", "", "minimal",
			[]string{"agy", "--effort", "low", "--output-format", "stream-json", "--conversation=provider-id"}, "headless tools"},
		{"cursor model bracket", Cursor, "cursor-agent --mode ask", "model[context=1m]", "max",
			[]string{"cursor-agent", "--mode", "ask", "--model", "model[context=1m,effort=max]", "-p", "--output-format", "stream-json", "--trust", "--resume=provider-id"}, ""},
		{"cursor explicit flags", Cursor, "agent --model custom -p --output-format=stream-json --trust --force", "ignored", "high",
			[]string{"agent", "--model", "custom", "-p", "--output-format=stream-json", "--trust", "--force", "--resume=provider-id"}, "effort needs an injected model"},
		{"cursor explicit placeholder", Cursor, `agent --model '$MODEL[effort=$EFFORT]' --mode ask`, "chosen", "off",
			[]string{"agent", "--model", "chosen[effort=low]", "--mode", "ask", "-p", "--output-format", "stream-json", "--trust", "--resume=provider-id"}, ""},
		{"cursor router", Cursor, "agent --mode ask", "auto", "high",
			[]string{"agent", "--mode", "ask", "--model", "auto", "-p", "--output-format", "stream-json", "--trust", "--resume=provider-id"}, "router defaults"},
		{"cursor pinned effort", Cursor, "agent --mode ask", "model[effort=low]", "high",
			[]string{"agent", "--mode", "ask", "--model", "model[effort=low]", "-p", "--output-format", "stream-json", "--trust", "--resume=provider-id"}, "already specifies effort="},
		{"agy unset placeholder", Antigravity, `agy --model "$MODEL" --settings '{"label":"test ; spaces"}' --effort=xhigh`, "", "max",
			[]string{"agy", "--settings", `{"label":"test ; spaces"}`, "--effort=xhigh", "--output-format", "stream-json", "--conversation=provider-id"}, "placeholder is unset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := StreamArgs(tc.command)
			if err != nil {
				t.Fatal(err)
			}
			mapped, _ := EffortValue(tc.harness, tc.effort)
			expanded, warnings, err := ApplyStreamOptions(tc.harness, args, tc.model, tc.effort, strings.NewReplacer("$MODEL", tc.model, "$EFFORT", mapped).Replace)
			if err != nil {
				t.Fatal(err)
			}
			command, err := StreamTurnCommand(tc.harness, FormatStreamCommand(expanded), "provider-id")
			if err != nil {
				t.Fatal(err)
			}
			got, err := StreamArgs(command)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("argv=%q, error=%v, want %q", got, err, tc.want)
			}
			if (tc.warning == "" && len(warnings) != 0) || !strings.Contains(strings.Join(warnings, " "), tc.warning) {
				t.Fatalf("warnings=%v, want %q", warnings, tc.warning)
			}
		})
	}
}

func TestStreamRejectsConflictingCommands(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ harness, command, want string }{
		{Antigravity, "agy --print=hello", "agentmux manages"},
		{Antigravity, "agy -i hello", "agentmux manages"},
		{Antigravity, "agy -r old", "agentmux manages"},
		{Antigravity, "agy --input-format stream-json", "plain stdin"},
		{Antigravity, "agy --effort --sandbox", "requires a value"},
		{Cursor, "cursor-agent --resume=current", "agentmux manages"},
		{Cursor, "cursor-agent --output-format json", "stream-json stdout"},
		{Cursor, "cursor-agent --trust=false", "does not accept"},
		{Cursor, "cursor-agent --effort high", "unsupported flag"},
		{Cursor, "cursor-agent -p positional", "positional argument"},
		{Cursor, "cursor-agent | cat", "shell operators"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			args, err := StreamArgs(tc.command)
			if err == nil {
				_, _, err = ApplyStreamOptions(tc.harness, args, "", "", func(s string) string { return s })
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error=%v, want %q", err, tc.want)
			}
		})
	}
}

func TestCursorRejectsCredentialArguments(t *testing.T) {
	t.Parallel()
	for _, command := range []string{
		"cursor-agent --api-key dummy-review-secret",
		"cursor-agent --api-key=dummy-review-secret",
		"cursor-agent -H 'Authorization: Bearer dummy-review-secret'",
		"cursor-agent --header='Authorization: Bearer dummy-review-secret'",
		"cursor-agent --endpoint=https://user:dummy-review-secret@example.test",
	} {
		args, err := StreamArgs(command)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = ApplyStreamOptions(Cursor, args, "", "", func(s string) string { return s })
		if err == nil || strings.Contains(err.Error(), "dummy-review-secret") {
			t.Errorf("got %v, want an error without the credential", err)
		}
	}
}

func TestCursorNormalizesShortModelInTemplatesAndSavedCommands(t *testing.T) {
	t.Parallel()
	for _, prefix := range []string{"cursor-agent -m pinned", "cursor-agent -m=pinned"} {
		raw, err := StreamArgs(prefix)
		if err != nil {
			t.Fatal(err)
		}
		args, _, err := ApplyStreamOptions(Cursor, raw, "override", "", func(s string) string { return s })
		if err != nil {
			t.Fatal(err)
		}
		for _, command := range []string{prefix, FormatStreamCommand(args)} {
			got, err := StreamTurnCommand(Cursor, command, "")
			if err != nil || strings.Contains(got, " -m") || strings.Contains(got, "override") ||
				!(strings.Contains(got, " --model pinned ") || strings.Contains(got, " --model=pinned ")) {
				t.Fatalf("command=%q err=%v", got, err)
			}
		}
	}
}

func TestCursorRejectsPersistedCredentialEnvironment(t *testing.T) {
	for _, name := range []string{"CURSOR_AUTH_TOKEN", "CURSOR_AUTH_HEADERS", "HTTP_AUTHORIZATION", "CUSTOM_ACCESS_TOKEN"} {
		if err := ValidateCursorEnv(map[string]string{name: "synthetic-test-value"}); err == nil || strings.Contains(err.Error(), "synthetic-test-value") {
			t.Errorf("%s: credential was accepted or disclosed: %v", name, err)
		}
	}
}

func TestCursorRedactsEscapedTokenInJSONKeysAndValues(t *testing.T) {
	const data = `{"\u0073ynthetic":"prefix s\u0079nthetic suffix","status":"okay"}`
	clean := RedactJSONValues([]byte(data), []string{"synthetic"})
	const want = `{"**************":"****************************","status":"okay"}`
	if string(clean) != want || len(clean) != len(data) {
		t.Fatalf("unexpected redacted frame %s", clean)
	}
}
