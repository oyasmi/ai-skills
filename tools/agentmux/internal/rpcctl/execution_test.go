package rpcctl

import (
	"strings"
	"testing"
)

func TestPiExecutionFollowsAssistantToolCalls(t *testing.T) {
	t.Parallel()
	input := `{"type":"message_end","message":{"role":"assistant","content":[{"type":"toolCall","id":"b1","name":"bash","arguments":{"command":"go test ./..."}},{"type":"toolCall","id":"w1","name":"write","arguments":{"path":"result.txt"}}]}}
{"type":"message_end","message":{"role":"toolResult","toolCallId":"b1","isError":false}}
{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"finished"}]}}`
	var events []Event
	for _, line := range strings.Split(input, "\n") {
		ev, err := parseEvent(0, 0, []byte(line))
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, ev)
	}
	got := piExecution(events)
	if got.ModelTurns != 2 || got.ToolCalls != 2 || len(got.Commands) != 1 || got.Commands[0].Command != "go test ./..." ||
		got.Commands[0].Failed == nil || *got.Commands[0].Failed || strings.Join(got.FilesTargeted, ",") != "result.txt" {
		t.Fatalf("execution=%+v", got)
	}
}
