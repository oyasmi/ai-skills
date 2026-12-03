package rpcctl

import (
	"encoding/json"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/capture"
)

func piExecution(events []Event) capture.Execution {
	var execution capture.Execution
	toolIDs := map[string]bool{}
	commands := map[string]int{}
	for _, ev := range events {
		if ev.Type != "message_end" {
			continue
		}
		switch ev.Message.Role {
		case "assistant":
			execution.ModelTurns++
			var parts []json.RawMessage
			_ = json.Unmarshal(ev.Message.Content, &parts)
			for _, raw := range parts {
				var part struct {
					Type string              `json:"type"`
					ID   string              `json:"id"`
					Name string              `json:"name"`
					Args capture.ToolSubject `json:"arguments"`
				}
				if json.Unmarshal(raw, &part) != nil || part.Type != "toolCall" || (part.ID != "" && toolIDs[part.ID]) {
					continue
				}
				toolIDs[part.ID] = true
				execution.ToolCalls++
				switch part.Name {
				case "bash":
					if command := capture.ExecutionPreview(part.Args.Command); command != "" && len(execution.Commands) < capture.ExecutionPreviewLimit {
						if part.ID != "" {
							commands[part.ID] = len(execution.Commands)
						}
						execution.Commands = append(execution.Commands, capture.CommandFact{Command: command})
					}
				case "edit", "write":
					execution.AddPath(part.Args.EditPath())
				}
			}
		case "toolResult":
			var result struct {
				Message struct {
					ID      string `json:"toolCallId"`
					IsError *bool  `json:"isError"`
				} `json:"message"`
			}
			if json.Unmarshal(ev.Raw, &result) == nil {
				if i, ok := commands[result.Message.ID]; ok {
					execution.Commands[i].Failed = result.Message.IsError
				}
			}
		}
	}
	return execution
}
