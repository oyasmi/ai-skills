package ndjsonctl

import (
	"strings"
	"testing"
)

func TestClaudeExecutionUsesObservedCallsAndPermissionDenials(t *testing.T) {
	t.Parallel()
	input := `{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"go test ./..."}},{"type":"tool_use","id":"t2","name":"NotebookEdit","input":{"notebook_path":"notes.ipynb"}}]}}
{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"go test ./..."}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":true}]}}
{"type":"assistant","is_api_error_message":true,"message":{"id":"synthetic","content":[{"type":"text","text":"Synthetic"}]}}
{"type":"result","num_turns":3,"permission_denials":["blocked network",{"tool_name":"Write","tool_input":{"file_path":"denied.txt","content":"file contents must not appear"}}]}
{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"Next turn"}]}}`
	var events []Event
	for _, line := range strings.Split(input, "\n") {
		ev, err := parseEvent(0, 0, []byte(line))
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, ev)
	}
	got := claudeExecution(events)
	if got.ModelTurns != 4 || got.ToolCalls != 2 || strings.Join(got.FilesTargeted, ",") != "notes.ipynb" ||
		strings.Join(got.DeniedActions, ",") != "blocked network,Write denied.txt" || len(got.Commands) != 1 ||
		got.Commands[0].Failed == nil || !*got.Commands[0].Failed {
		t.Fatalf("execution=%+v", got)
	}
}
