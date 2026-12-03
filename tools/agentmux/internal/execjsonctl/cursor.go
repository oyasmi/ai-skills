package execjsonctl

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/capture"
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

func cursorToolStatus(r, result streamRecord) capture.CommandFact {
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
	case field[bool](r, "is_error") || cursorToolDenied(result) || present(result["error"]) || present(result["failure"]):
		value := true
		failed = &value
	case exit != nil:
		value := *exit != 0
		failed = &value
	case present(result["success"]):
		value := false
		failed = &value
	}
	return capture.CommandFact{ExitCode: exit, Failed: failed}
}

func cursorToolDenied(result streamRecord) bool {
	return present(result["rejected"]) || present(result["permission_denied"])
}

func present(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

func (p *streamParser) cursorRecord(r streamRecord) NormalizedMessage {
	kind := field[string](r, "type")
	subtype := field[string](r, "subtype")
	if id := firstString(r, "model_call_id"); id != "" {
		switch kind {
		case "assistant", "tool_call", "usage":
			if p.cursorModelIDs == nil {
				p.cursorModelIDs = map[string]bool{}
			}
			p.cursorModelIDs[id] = true
		}
	}
	switch kind {
	case "system", "user", "assistant", "tool_call", "result", "error", "usage":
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
		contentType := p.observeCursorText(r, text.String())
		return NormalizedMessage{Type: "assistant", Role: "assistant", ContentType: contentType, Text: text.String()}
	case "usage":
		if id := firstString(r, "model_call_id"); subtype == "model_call" && id != "" {
			if u, ok := cursorUsage(r); ok {
				if p.cursorCalls == nil {
					p.cursorCalls = map[string]Usage{}
				}
				p.cursorCalls[id] = u
			}
		}
		return NormalizedMessage{Type: "system", ContentType: "usage"}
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
		if args == nil {
			args = field[streamRecord](result, "success")
		}
		p.addTool(key, subtype, name, args, cursorToolStatus(r, result), "command", "path", "file_path", "target_file", "pattern", "url", "query")
		if cursorToolDenied(result) {
			p.execution.AddDenial(strings.TrimSpace(name + " " + firstString(args, "command", "path", "file_path", "target_file")))
		}
		return toolMessage(name, subtype, args)
	case "error":
		p.error = streamError(r)
		return NormalizedMessage{Type: "system", ContentType: "error", Text: p.error}
	case "result":
		p.resultText = field[string](r, "result")
		p.resultTurns = field[int](r, "num_turns")
		p.execution.ReadDenials(r["permission_denials"])
		p.execution.ReadDenials(r["denied_actions"])
		p.usage, p.usageKnown = cursorUsage(r)
		p.usageComplete = p.usageKnown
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

// Timestamped assistant frames without a call ID are deltas. A frame with a
// call ID flushes the buffered text for that segment; a frame without either
// field is the complete assistant message. Keep snapshots out of the delta
// stream to avoid replaying the same words.
func (p *streamParser) observeCursorText(r streamRecord, text string) string {
	switch {
	case firstString(r, "model_call_id") != "":
		replayed := p.cursorDeltas.String() == text
		p.cursorBuffered.WriteString(text)
		p.cursorDeltas.Reset()
		if replayed {
			return "replay"
		}
		return "text"
	case r["timestamp_ms"] != nil:
		p.cursorDeltas.WriteString(text)
		return "text_delta"
	case strings.TrimSpace(text) != "":
		replayed := p.cursorBuffered.String()+p.cursorDeltas.String() == text
		p.completeText = text
		p.cursorMessages++
		p.cursorDeltas.Reset()
		p.cursorBuffered.Reset()
		if replayed {
			return "replay"
		}
	}
	return "text"
}

func (p *streamParser) finishCursor() {
	partial := p.cursorBuffered.String() + p.cursorDeltas.String()
	switch {
	case p.terminal == "" && strings.TrimSpace(partial) != "":
		p.content = partial
	case p.completeText != "":
		p.content = p.completeText
	case strings.TrimSpace(p.resultText) != "":
		p.content = p.resultText
	}
	p.execution.ModelTurns = max(len(p.cursorModelIDs), p.cursorMessages)
	if p.resultTurns > 0 {
		p.execution.ModelTurns = p.resultTurns
	}
	if p.execution.ModelTurns == 0 && strings.TrimSpace(p.content) != "" && p.terminal != TurnFailed {
		p.execution.ModelTurns = 1
	}
	// result.usage covers the prompt. Model-call snapshots cover the
	// calls individually; adding both sources would double-count them.
	if !p.usageKnown && len(p.cursorCalls) > 0 {
		for _, u := range p.cursorCalls {
			p.usage = p.usage.add(u)
		}
		p.usageKnown = true
	}
}

func cursorUsage(record streamRecord) (Usage, bool) {
	raw := field[streamRecord](record, "usage")
	input, output := field[*int64](raw, "inputTokens"), field[*int64](raw, "outputTokens")
	if input == nil || output == nil || *input < 0 || *output < 0 {
		return Usage{}, false
	}
	usage := Usage{InputTokens: *input, OutputTokens: *output}
	for _, fieldSpec := range []struct {
		key string
		dst *int64
	}{
		{"cacheReadTokens", &usage.CachedInputTokens},
		{"cacheWriteTokens", &usage.CacheCreationTokens},
		{"reasoningTokens", &usage.ReasoningOutputTokens},
	} {
		if !present(raw[fieldSpec.key]) {
			continue
		}
		value := field[*int64](raw, fieldSpec.key)
		if value == nil || *value < 0 {
			return Usage{}, false
		}
		*fieldSpec.dst = *value
	}
	return usage, true
}
