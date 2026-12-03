package execjsonctl

import (
	"encoding/json"
	"strings"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/capture"
)

func codexExecution(events []Event) capture.Execution {
	var execution capture.Execution
	var starts, terminals, replies, anonymousStarts, anonymousCompletes, commandStart int
	tools := map[string]bool{}
	commands := map[string]int{}
	finishTurn := func() {
		execution.ToolCalls += len(tools) + max(anonymousStarts, anonymousCompletes)
		turns := max(starts, terminals)
		if turns == 0 {
			turns = replies
		}
		execution.ModelTurns += turns
		commandStart = len(execution.Commands)
		clear(tools)
		clear(commands)
		starts, terminals, replies, anonymousStarts, anonymousCompletes = 0, 0, 0, 0, 0
	}
	for _, ev := range events {
		switch ev.Type {
		case "turn.started":
			finishTurn()
			starts++
		case "turn.completed", "turn.failed":
			terminals++
			var result streamRecord
			if json.Unmarshal(ev.Raw, &result) == nil {
				execution.ReadDenials(result["permission_denials"])
			}
		case "item.started", "item.updated", "item.completed":
			item := ev.Item
			switch item.Type {
			case "agent_message":
				if ev.Type == "item.completed" && strings.TrimSpace(item.Text) != "" {
					replies++
				}
				continue
			case "", "reasoning", "error", "todo_list":
				continue
			}
			switch {
			case item.ID != "":
				tools[item.ID] = true
			case ev.Type == "item.started":
				anonymousStarts++
			case ev.Type == "item.completed":
				anonymousCompletes++
			}
			switch item.Type {
			case "command_execution":
				recordCodexCommand(&execution, commands, commandStart, item)
			case "file_change":
				readCodexPaths(&execution, item.Raw)
			}
		}
	}
	finishTurn()
	return execution
}

func recordCodexCommand(execution *capture.Execution, commandIndex map[string]int, commandStart int, item Item) {
	fact := capture.CommandFact{Command: capture.ExecutionPreview(item.Command), ExitCode: item.ExitCode}
	switch {
	case item.Status == "failed":
		failed := true
		fact.Failed = &failed
	case item.ExitCode != nil || item.Status == "completed":
		failed := item.ExitCode != nil && *item.ExitCode != 0
		fact.Failed = &failed
	}
	i, known := commandIndex[item.ID]
	if item.ID == "" && len(execution.Commands) > commandStart && fact.Command != "" {
		i = len(execution.Commands) - 1
		previous := execution.Commands[i]
		known = previous.Command == fact.Command && previous.Failed == nil && (fact.ExitCode != nil || fact.Failed != nil)
	}
	if known {
		previous := &execution.Commands[i]
		if fact.ExitCode != nil {
			previous.ExitCode = fact.ExitCode
		}
		if fact.Failed != nil {
			previous.Failed = fact.Failed
		}
		return
	}
	if fact.Command != "" && len(execution.Commands) < capture.ExecutionPreviewLimit {
		if item.ID != "" {
			commandIndex[item.ID] = len(execution.Commands)
		}
		execution.Commands = append(execution.Commands, fact)
	}
}

func readCodexPaths(execution *capture.Execution, raw json.RawMessage) {
	var item streamRecord
	if json.Unmarshal(raw, &item) != nil {
		return
	}
	execution.AddPath(firstString(item, "path", "file_path", "target_path"))
	for _, raw := range field[[]json.RawMessage](item, "changes") {
		var path string
		if json.Unmarshal(raw, &path) == nil {
			execution.AddPath(path)
			continue
		}
		var change streamRecord
		if json.Unmarshal(raw, &change) == nil {
			execution.AddPath(firstString(change, "path", "file_path", "target_path"))
		}
	}
}
