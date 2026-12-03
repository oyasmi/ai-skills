package execjsonctl

import (
	"context"
	"os"
	"testing"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/capture"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/instance"
)

func TestCodexDefaultCaptureReportsFileChangesAndCommands(t *testing.T) {
	t.Parallel()
	c := Controller{StateDir: t.TempDir()}
	ctx := context.Background()
	inst, err := c.Start(ctx, instance.Instance{SessionID: "i_test", HarnessType: HarnessType}, "codex exec", "", false)
	if err != nil {
		t.Fatal(err)
	}
	stream := `{"type":"turn.started"}
{"type":"item.started","item":{"id":"item_0","type":"command_execution","command":"go test ./..."}}
{"type":"item.completed","item":{"id":"item_0","type":"command_execution","exit_code":2,"status":"failed"}}
{"type":"item.completed","item":{"id":"item_1","type":"file_change","changes":[{"path":"file.go"},{"file_path":"other.go"},"file.go",17]}}
{"type":"turn.completed"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"item_0","type":"file_change","path":"second.go"}}
{"type":"turn.completed"}
`
	if err := os.WriteFile(outputPath(inst), []byte(stream), 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := c.Capture(ctx, inst, capture.Options{Scope: capture.ScopeSession})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := snap.Extra["execution"].(capture.Execution)
	if !ok || snap.Extra["messages"] != nil || got.ModelTurns != 2 || got.ToolCalls != 3 ||
		len(got.FilesTargeted) != 3 || got.FilesTargeted[2] != "second.go" || len(got.Commands) != 1 {
		t.Fatalf("capture=%v", snap.Extra)
	}
	command := got.Commands[0]
	if command.Command != "go test ./..." || command.ExitCode == nil || *command.ExitCode != 2 || command.Failed == nil || !*command.Failed {
		t.Fatalf("command=%+v", command)
	}
}
