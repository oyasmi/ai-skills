package capture

import (
	"encoding/json"
	"slices"
	"strings"
)

const ExecutionPreviewLimit = 12

// Execution records facts the harness reported about its work. Paths are tool
// targets and do not attest that the agent actually changed the workspace.
type Execution struct {
	ModelTurns    int           `json:"model_turns,omitempty"`
	ToolCalls     int           `json:"tool_calls"`
	Commands      []CommandFact `json:"commands,omitempty"`
	FilesTargeted []string      `json:"files_targeted,omitempty"`
	DeniedActions []string      `json:"denied_actions,omitempty"`
}

type CommandFact struct {
	Command  string `json:"command"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Failed   *bool  `json:"failed,omitempty"`
}

func (e Execution) Empty() bool {
	return e.ModelTurns == 0 && e.ToolCalls == 0 && len(e.Commands) == 0 && len(e.FilesTargeted) == 0 && len(e.DeniedActions) == 0
}

func (e *Execution) Merge(other Execution) {
	e.ModelTurns += other.ModelTurns
	e.ToolCalls += other.ToolCalls
	e.Commands = append(e.Commands, other.Commands[:min(len(other.Commands), max(0, ExecutionPreviewLimit-len(e.Commands)))]...)
	for _, path := range other.FilesTargeted {
		e.AddPath(path)
	}
	for _, denial := range other.DeniedActions {
		e.AddDenial(denial)
	}
}

func (e *Execution) AddPath(path string) {
	path = strings.TrimSpace(path)
	if path != "" && len(e.FilesTargeted) < ExecutionPreviewLimit && !slices.Contains(e.FilesTargeted, path) {
		e.FilesTargeted = append(e.FilesTargeted, path)
	}
}

func (e *Execution) AddDenial(reason string) {
	reason = ExecutionPreview(reason)
	if reason != "" && len(e.DeniedActions) < ExecutionPreviewLimit && !slices.Contains(e.DeniedActions, reason) {
		e.DeniedActions = append(e.DeniedActions, reason)
	}
}

// ReadDenials projects string notices and structured tool subjects.
func (e *Execution) ReadDenials(raw json.RawMessage) {
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		if !json.Valid(raw) {
			return
		}
		entries = []json.RawMessage{raw}
	}
	for _, entry := range entries {
		var text string
		if json.Unmarshal(entry, &text) == nil {
			e.AddDenial(text)
			continue
		}
		var denial struct {
			ToolName    string          `json:"tool_name"`
			Action      json.RawMessage `json:"action"`
			DisplayName string          `json:"display_name"`
			Tool        string          `json:"tool"`
			Name        string          `json:"name"`
			ToolInput   ToolSubject     `json:"tool_input"`
			Input       ToolSubject     `json:"input"`
			Description string          `json:"description"`
			Reason      string          `json:"reason"`
			ToolSubject
		}
		if json.Unmarshal(entry, &denial) == nil {
			var action string
			_ = json.Unmarshal(denial.Action, &action)
			name := firstNonblank(denial.ToolName, denial.Tool, denial.Name, action)
			subject := firstNonblank(denial.ToolInput.String(), denial.Input.String(), denial.DisplayName, denial.Description, denial.Reason, denial.ToolSubject.String())
			e.AddDenial(strings.TrimSpace(name + " " + subject))
		}
	}
}

type ToolSubject struct {
	Command      string `json:"command"`
	Path         string `json:"path"`
	FilePath     string `json:"file_path"`
	NotebookPath string `json:"notebook_path"`
	Pattern      string `json:"pattern"`
	URL          string `json:"url"`
	Query        string `json:"query"`
}

func (s ToolSubject) EditPath() string {
	return firstNonblank(s.FilePath, s.NotebookPath, s.Path)
}

func (s ToolSubject) String() string {
	return firstNonblank(s.Command, s.EditPath(), s.Pattern, s.URL, s.Query)
}

func firstNonblank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func ExecutionPreview(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	runes := []rune(strings.Join(strings.Fields(line), " "))
	if len(runes) > 80 {
		return string(runes[:79]) + "…"
	}
	return string(runes)
}
