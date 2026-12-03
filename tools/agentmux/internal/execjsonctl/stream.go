package execjsonctl

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/harnessarg"
)

type streamRecord map[string]json.RawMessage

func field[T any](record streamRecord, key string) T {
	var value T
	if json.Unmarshal(record[key], &value) != nil {
		var zero T
		return zero
	}
	return value
}

func firstString(record streamRecord, keys ...string) string {
	for _, key := range keys {
		if value := field[string](record, key); strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func objectField(record streamRecord, key string) streamRecord {
	if object := field[streamRecord](record, key); object != nil {
		return object
	}
	var object streamRecord
	if json.Unmarshal([]byte(field[string](record, key)), &object) == nil {
		return object
	}
	return nil
}

type streamOutcome struct {
	terminal    TurnState
	error       string
	content     string
	sessionID   string
	resumeIssue string
	usage       Usage
	usageKnown  bool
	structured  json.RawMessage
	progress    string
	execution   streamExecution
	endOffset   int64
	events      int
	malformed   int
	messages    []NormalizedMessage
}

type streamExecution struct {
	ToolCalls     int             `json:"tool_calls"`
	Commands      []streamCommand `json:"commands,omitempty"`
	FilesTargeted []string        `json:"files_targeted,omitempty"`
	DeniedActions []string        `json:"denied_actions,omitempty"`
}

type streamCommand struct {
	Command  string `json:"command"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Failed   *bool  `json:"failed,omitempty"`
}

const maxExecutionPreviews = 12

type streamParser struct {
	streamOutcome
	cursor         bool
	expected       string
	completeText   string
	partialText    string
	resultText     string
	firstOtherID   string
	matchedSession bool
	stepTexts      map[int]string
	stepUsages     map[int]Usage
	userSteps      map[int]bool
	toolSteps      map[string]bool
	commands       map[string]int
}

// parseStream reads a single turn's bounded byte range. A live, unterminated
// line is retried from its original offset. Once the process exits, a valid
// last object without a newline is accepted and a truncated tail is counted.
func parseStream(r io.Reader, start, from int64, live, trace bool, harness, expected string) (streamOutcome, error) {
	p := streamParser{
		cursor: harness == harnessarg.Cursor, expected: expected,
		stepTexts: map[int]string{}, stepUsages: map[int]Usage{}, userSteps: map[int]bool{},
		toolSteps: map[string]bool{}, commands: map[string]int{},
	}
	p.endOffset = start
	reader := bufio.NewReader(r)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return streamOutcome{}, err
		}
		if len(line) > 0 && !(live && err == io.EOF) {
			offset := p.endOffset
			p.endOffset += int64(len(line))
			if trimmed := bytes.TrimSpace(line); len(trimmed) != 0 {
				var record streamRecord
				if json.Unmarshal(trimmed, &record) != nil || record == nil {
					if offset >= from {
						p.malformed++
						if trace {
							raw, _ := json.Marshal(string(trimmed))
							p.messages = append(p.messages, NormalizedMessage{Type: "unknown", ContentType: "malformed_event", Raw: raw})
						}
					}
				} else {
					msg := p.record(record)
					if offset >= from {
						p.events++
						if trace {
							msg.Raw = trimmed
							p.messages = append(p.messages, msg)
						}
					}
				}
			}
		}
		if err == io.EOF {
			break
		}
	}
	p.finish()
	return p.streamOutcome, nil
}

func (p *streamParser) record(r streamRecord) NormalizedMessage {
	if p.cursor {
		return p.cursorRecord(r)
	}
	return p.agyRecord(r)
}

func (p *streamParser) observeID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	if p.expected != "" {
		if id == p.expected {
			p.matchedSession = true
		} else if p.firstOtherID == "" {
			p.firstOtherID = id
		}
	}
	p.sessionID = id
}

func (p *streamParser) finish() {
	if !p.cursor {
		p.finishAgy()
	} else {
		switch {
		case p.completeText != "":
			p.content = p.completeText
		case strings.TrimSpace(p.resultText) != "":
			p.content = p.resultText
		case p.terminal == "":
			p.content = p.partialText
		}
	}
	if p.firstOtherID != "" {
		p.resumeIssue = fmt.Sprintf("session mismatch: expected %q but CLI reported %q", p.expected, p.firstOtherID)
	} else if !p.cursor && p.expected != "" && p.terminal == TurnCompleted && !p.matchedSession {
		p.resumeIssue = fmt.Sprintf("session verification failed: expected conversation %q was not confirmed in the stream", p.expected)
	} else if p.expected == "" && p.sessionID == "" && (p.content != "" || p.terminal == TurnCompleted || p.execution.ToolCalls > 0) {
		p.resumeIssue = "CLI did not report a session ID for follow-up"
	}
	if p.resumeIssue != "" && p.expected != "" {
		p.terminal = TurnFailed
		p.error = p.resumeIssue
	}
}

func (p *streamParser) addTool(key, phase, name string, args streamRecord, status streamCommand, paths ...string) {
	if key != "" && !p.toolSteps[key] {
		p.toolSteps[key] = true
		p.execution.ToolCalls++
	} else if key == "" && phase == "started" {
		p.execution.ToolCalls++
	}
	if phase == "started" && name != "" {
		p.progress = preview(strings.TrimSpace(name + " " + firstString(args, paths...)))
	}
	switch strings.ToLower(name) {
	case "shell", "bash", "run_terminal_cmd", "run_command", "terminal", "execute_command":
		command := preview(firstString(args, "CommandLine", "command"))
		if i, ok := p.commands[key]; key != "" && ok {
			existing := &p.execution.Commands[i]
			if status.ExitCode != nil {
				existing.ExitCode = status.ExitCode
			}
			if status.Failed != nil && (existing.Failed == nil || !*existing.Failed) {
				existing.Failed = status.Failed
			}
		} else if command != "" && len(p.execution.Commands) < maxExecutionPreviews {
			status.Command = command
			p.commands[key] = len(p.execution.Commands)
			p.execution.Commands = append(p.execution.Commands, status)
		}
	case "edit", "write", "edit_file", "write_file", "search_replace", "str_replace", "apply_patch", "replace_file_content", "multi_replace_file_content", "write_to_file":
		path := strings.TrimSpace(firstString(args, "Path", "TargetFile", "path", "file_path", "target_file"))
		if path == "" || len(p.execution.FilesTargeted) >= maxExecutionPreviews {
			return
		}
		for _, existing := range p.execution.FilesTargeted {
			if existing == path {
				return
			}
		}
		p.execution.FilesTargeted = append(p.execution.FilesTargeted, path)
	}
}

func preview(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return truncate(strings.Join(strings.Fields(line), " "), 80)
}

func streamError(r streamRecord) string {
	if message := firstString(r, "error", "message"); message != "" {
		return message
	}
	return firstString(field[streamRecord](r, "error"), "message")
}

func toolMessage(name, phase string, args streamRecord) NormalizedMessage {
	kind := "tool_use"
	if phase == "completed" || phase == "failed" {
		kind = "toolResult"
	}
	subject := firstString(args, "CommandLine", "command", "Path", "TargetFile", "path", "file_path", "target_file", "SearchPath", "Directory", "Query", "Pattern", "query", "pattern", "Url", "url", "Role", "Description", "toolSummary")
	return NormalizedMessage{Type: kind, Tool: name, ContentType: phase, Text: preview(subject)}
}
