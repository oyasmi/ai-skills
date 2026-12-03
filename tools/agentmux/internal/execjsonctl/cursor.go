package execjsonctl

import (
	"encoding/json"
	"sort"
	"strings"
)

func cursorTool(r streamRecord) (string, streamRecord, streamRecord) {
	payload := field[streamRecord](r, "tool_call")
	if payload == nil {
		payload = r
	}
	fn := field[streamRecord](payload, "function")
	if name := firstString(fn, "name"); name != "" {
		return name, objectField(fn, "arguments"), field[streamRecord](payload, "result")
	}
	keys := make([]string, 0, len(payload))
	for key := range payload {
		if strings.HasSuffix(key, "ToolCall") && key != "ToolCall" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		call := field[streamRecord](payload, keys[0])
		return strings.TrimSuffix(keys[0], "ToolCall"), objectField(call, "args"), field[streamRecord](call, "result")
	}
	return firstString(r, "name"), nil, nil
}

func cursorToolStatus(r, result streamRecord) streamCommand {
	// Some revisions wrap exit codes in a tagged success/rejected object.
	success := field[streamRecord](result, "success")
	var exit *int
	for _, source := range []streamRecord{result, success, r} {
		for _, key := range []string{"exit_code", "exitCode"} {
			if exit = field[*int](source, key); exit != nil {
				break
			}
		}
		if exit != nil {
			break
		}
	}
	var failed *bool
	switch {
	case field[bool](r, "is_error") || present(result["rejected"]) || present(result["error"]) || present(result["failure"]):
		value := true
		failed = &value
	case exit != nil:
		value := *exit != 0
		failed = &value
	case present(result["success"]):
		value := false
		failed = &value
	}
	return streamCommand{ExitCode: exit, Failed: failed}
}

func present(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

func (p *streamParser) cursorRecord(r streamRecord) NormalizedMessage {
	kind := field[string](r, "type")
	subtype := field[string](r, "subtype")
	switch kind {
	case "system", "user", "assistant", "tool_call", "result", "error":
		p.observeID(field[string](r, "session_id"))
	}
	switch kind {
	case "system":
		return NormalizedMessage{Type: "system", ContentType: subtype, Text: field[string](r, "session_id")}
	case "user":
		// The transcript inserts the exact prompt supplied to stdin once.
		return NormalizedMessage{Type: "user", Role: "user", ContentType: "replay"}
	case "assistant":
		var text strings.Builder
		for _, raw := range field[[]json.RawMessage](field[streamRecord](r, "message"), "content") {
			var part streamRecord
			if json.Unmarshal(raw, &part) == nil && field[string](part, "type") == "text" {
				text.WriteString(field[string](part, "text"))
			}
		}
		contentType := "text"
		if _, timestamp := r["timestamp_ms"]; timestamp || r["model_call_id"] != nil {
			contentType = "text_delta"
			if strings.TrimSpace(text.String()) != "" {
				p.partialText = text.String()
			}
		} else if strings.TrimSpace(text.String()) != "" {
			p.completeText = text.String()
		}
		return NormalizedMessage{Type: "assistant", Role: "assistant", ContentType: contentType, Text: text.String()}
	case "tool_call":
		name, args, result := cursorTool(r)
		if subtype == "" {
			subtype = "started"
		}
		key := firstString(r, "call_id", "id")
		if subtype == "completed" && name == "" {
			if _, ok := p.commands[key]; key != "" && ok {
				name = "shell"
			}
		}
		p.addTool(key, subtype, name, args, cursorToolStatus(r, result), "command", "path", "file_path", "target_file", "pattern", "url", "query")
		return toolMessage(name, subtype, args)
	case "error":
		p.error = streamError(r)
		return NormalizedMessage{Type: "system", ContentType: "error", Text: p.error}
	case "result":
		p.resultText = field[string](r, "result")
		p.terminal = TurnCompleted
		if field[bool](r, "is_error") || (subtype != "" && subtype != "success") ||
			(subtype == "" && field[*string](r, "result") == nil && field[*bool](r, "is_error") == nil) {
			p.terminal = TurnFailed
			if message := firstString(r, "result", "message"); message != "" {
				p.error = message
			} else if p.error == "" {
				p.error = strings.TrimSpace("cursor-cli reported an unsuccessful or unrecognized result " + subtype)
			}
		} else {
			p.error = ""
		}
		text := p.error
		if text == "" && p.completeText == "" {
			text = p.resultText
		}
		return NormalizedMessage{Type: "result", ContentType: string(p.terminal), Text: text}
	default:
		return NormalizedMessage{Type: "unknown", ContentType: kind}
	}
}
