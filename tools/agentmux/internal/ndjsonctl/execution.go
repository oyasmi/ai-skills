package ndjsonctl

import (
	"encoding/json"
	"strings"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/capture"
)

func claudeExecution(events []Event) capture.Execution {
	var execution capture.Execution
	turnMessages, toolIDs := map[string]bool{}, map[string]bool{}
	commandIndex := map[string]int{}
	var pendingTurns int
	for _, ev := range events {
		switch ev.Type {
		case "assistant", "user":
			if ev.Type == "assistant" {
				if ev.IsAPIError || ev.Message.Model == "<synthetic>" {
					continue
				}
				id := ev.Message.ID
				if id == "" {
					id = ev.UUID
				}
				if id == "" || !turnMessages[id] {
					pendingTurns++
				}
				turnMessages[id] = true
			}
			var parts []json.RawMessage
			_ = json.Unmarshal(ev.Message.Content, &parts)
			for _, raw := range parts {
				var part struct {
					Type      string              `json:"type"`
					ID        string              `json:"id"`
					Name      string              `json:"name"`
					Input     capture.ToolSubject `json:"input"`
					ToolUseID string              `json:"tool_use_id"`
					IsError   *bool               `json:"is_error"`
				}
				if json.Unmarshal(raw, &part) != nil {
					continue
				}
				switch part.Type {
				case "tool_use":
					if part.ID != "" && toolIDs[part.ID] {
						continue
					}
					toolIDs[part.ID] = true
					execution.ToolCalls++
					switch strings.ToLower(part.Name) {
					case "bash":
						if command := capture.ExecutionPreview(part.Input.Command); command != "" && len(execution.Commands) < capture.ExecutionPreviewLimit {
							if part.ID != "" {
								commandIndex[part.ID] = len(execution.Commands)
							}
							execution.Commands = append(execution.Commands, capture.CommandFact{Command: command})
						}
					case "edit", "write", "multiedit", "notebookedit":
						execution.AddPath(part.Input.EditPath())
					}
				case "tool_result":
					if i, ok := commandIndex[part.ToolUseID]; ok {
						failed := part.IsError != nil && *part.IsError
						execution.Commands[i].Failed = &failed
					}
				}
			}
		case "result":
			turns := pendingTurns
			if ev.NumTurns != nil && *ev.NumTurns >= 0 {
				turns = *ev.NumTurns
			}
			execution.ModelTurns += turns
			pendingTurns = 0
			clear(turnMessages)
			execution.ReadDenials(ev.PermissionDenials)
		}
	}
	execution.ModelTurns += pendingTurns
	return execution
}
