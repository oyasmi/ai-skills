package execjsonctl

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/capture"
)

func (p *streamParser) agyRecord(r streamRecord) NormalizedMessage {
	kind := field[string](r, "event")
	switch kind {
	case "init":
		id := field[string](r, "conversation_id")
		p.observeID(id)
		return NormalizedMessage{Type: "system", ContentType: "init", Text: id}
	case "step_update":
		step := field[streamRecord](r, "step_update")
		if step != nil {
			p.observeID(field[string](r, "conversation_id"))
			p.observeID(field[string](step, "conversation_id"))
			return p.agyStep(step)
		}
	case "result":
		if result := field[streamRecord](r, "result"); result != nil {
			p.observeID(field[string](r, "conversation_id"))
			p.observeID(field[string](result, "conversation_id"))
			return p.agyResult(result)
		}
	}
	return NormalizedMessage{Type: "unknown", ContentType: kind}
}

func (p *streamParser) agyStep(step streamRecord) NormalizedMessage {
	kind := field[string](step, "step_type")
	state := field[string](step, "state")
	index := field[*int](step, "step_index")
	key := ""
	text := field[string](step, "text_delta")
	if index != nil && *index >= 0 {
		key = strconv.Itoa(*index)
		if kind == "user_input" {
			p.userSteps[*index] = true
		}
		if kind == "agent_response" && text != "" {
			p.stepTexts[*index] += text
		}
		if usage, ok := agyUsage(step); ok {
			// A later state update can send an empty usage snapshot. Keep the
			// last nonzero snapshot for a step, rather than double-counting it.
			p.stepUsages[*index] = usage
		}
	}
	if subagents := field[[]streamRecord](field[streamRecord](step, "subagent_info"), "subagents"); len(subagents) > 0 && state == "ACTIVE" {
		p.addTool(key, "started", "subagent", subagents[0], capture.CommandFact{}, "role", "type_name")
		return NormalizedMessage{Type: "tool_use", Tool: "subagent", ContentType: "started", Text: strings.TrimPrefix(p.progress, "subagent ")}
	}
	info := field[streamRecord](step, "tool_info")
	name := firstString(info, "name")
	if name == "" {
		name = firstString(step, "tool_name")
	}
	if kind == "tool" || name != "" {
		if _, ok := p.commands[key]; name == "" && key != "" && ok {
			name = "shell"
		}
		phase := strings.ToLower(state)
		var failed *bool
		switch state {
		case "ACTIVE":
			phase = "started"
		case "DONE":
			phase = "completed"
			value := false
			failed = &value
		case "ERROR", "FAILED", "CANCELED", "CANCELLED":
			phase = "failed"
			value := true
			failed = &value
		}
		params := objectField(info, "parameters")
		diagnostic := agyToolError(info)
		if diagnostic == "" {
			diagnostic = agyToolError(step)
		}
		if diagnostic != "" {
			phase = "failed"
			value := true
			failed = &value
			normalized := strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.ToLower(diagnostic))
			if strings.Contains(normalized, "permissiondenied") || strings.Contains(normalized, "notauthorized") ||
				strings.Contains(normalized, "userdenied") || strings.Contains(normalized, "approvalrequired") || strings.Contains(normalized, "deniedbypolicy") {
				subject := firstString(params, "CommandLine", "command", "TargetFile", "Path", "file_path", "path")
				p.execution.AddDenial(strings.TrimSpace(name + " " + subject + ": " + diagnostic))
			}
		}
		p.addTool(key, phase, name, params, capture.CommandFact{Failed: failed}, "CommandLine", "command", "Path", "TargetFile", "SearchPath", "Directory", "file_path", "target_file", "path", "Query", "Pattern", "query", "pattern", "Url", "url", "Role", "Description", "toolSummary")
		return toolMessage(name, phase, params)
	}
	switch kind {
	case "agent_response":
		return NormalizedMessage{Type: "assistant", Role: "assistant", ContentType: "text_delta", Text: text}
	case "user_input":
		return NormalizedMessage{Type: "user", Role: "user", ContentType: "replay"}
	default:
		return NormalizedMessage{Type: "unknown", ContentType: kind}
	}
}

func agyToolError(info streamRecord) string {
	if diagnostic := firstString(info, "error"); diagnostic != "" {
		return diagnostic
	}
	detail := field[streamRecord](info, "error")
	return strings.TrimSpace(firstString(detail, "code", "type") + " " + firstString(detail, "message", "error", "reason"))
}

func (p *streamParser) agyResult(r streamRecord) NormalizedMessage {
	p.resultText = field[string](r, "response")
	if raw := r["structured_output"]; present(raw) {
		p.structured = raw
	} else {
		p.structured = nil
	}
	p.resultTurns = field[int](r, "num_turns")
	p.execution.ReadDenials(r["denied_actions"])
	p.execution.ReadDenials(r["permission_denials"])
	p.usage, p.usageKnown = agyUsage(r)
	p.terminal, p.error = TurnCompleted, ""
	status, reason := strings.TrimSpace(field[string](r, "status")), strings.TrimSpace(field[string](r, "finished_reason"))
	if status != "SUCCESS" || reason != "" {
		p.terminal = TurnFailed
		p.error = strings.TrimSpace(streamError(r))
		if p.error == "" {
			switch {
			case reason != "":
				p.error = "antigravity-cli stopped: " + reason
			case status != "":
				p.error = "antigravity-cli reported status " + status
			default:
				p.error = "antigravity-cli result is missing status"
			}
		}
	}
	if len(p.execution.DeniedActions) > 0 {
		notice := "denied actions: " + strings.Join(p.execution.DeniedActions, ", ")
		if p.terminal == TurnFailed {
			p.error += " (" + notice + ")"
			return NormalizedMessage{Type: "result", ContentType: string(p.terminal), Text: p.error}
		}
		if strings.TrimSpace(p.resultText) == "" && !present(p.structured) && !p.agyHasText() {
			p.terminal = TurnFailed
			p.error = "antigravity-cli produced no answer after permission denials: " + notice
			return NormalizedMessage{Type: "result", ContentType: string(p.terminal), Text: p.error}
		}
		return NormalizedMessage{Type: "result", ContentType: "permission_notice", Text: notice}
	}
	text := p.error
	if text == "" && len(p.stepTexts) == 0 {
		text = p.resultText
		if text == "" {
			text = string(p.structured)
		}
	}
	return NormalizedMessage{Type: "result", ContentType: string(p.terminal), Text: text}
}

func (p *streamParser) agyHasText() bool {
	for _, text := range p.stepTexts {
		if strings.TrimSpace(text) != "" {
			return true
		}
	}
	return false
}

func agyUsage(record streamRecord) (Usage, bool) {
	raw := field[streamRecord](record, "usage")
	var values [5]int64
	for i, key := range []string{"input_tokens", "output_tokens", "cache_read_tokens", "thinking_tokens", "total_tokens"} {
		if i >= 2 && len(raw[key]) == 0 {
			continue
		}
		value := field[*int64](raw, key)
		if value == nil || *value < 0 {
			return Usage{}, false
		}
		values[i] = *value
	}
	usage := Usage{InputTokens: values[0], OutputTokens: values[1], CachedInputTokens: values[2], ReasoningOutputTokens: values[3]}
	return usage, usage != (Usage{}) || values[4] != 0
}

func (p *streamParser) finishAgy() {
	keys := make([]int, 0, len(p.stepTexts))
	for key := range p.stepTexts {
		keys = append(keys, key)
	}
	sort.Ints(keys)
	var joined, contiguous strings.Builder
	for _, key := range keys {
		step := p.stepTexts[key]
		prev := joined.String()
		if prev != "" && !strings.HasSuffix(prev, "\n") && !strings.HasPrefix(step, "\n") {
			joined.WriteByte('\n')
		}
		joined.WriteString(step)
		contiguous.WriteString(step)
	}
	switch {
	case strings.TrimSpace(p.resultText) != "" && p.resultText != contiguous.String():
		p.content = p.resultText
	case strings.TrimSpace(joined.String()) != "":
		p.content = joined.String()
	case len(p.structured) > 0:
		p.content = string(p.structured)
	}
	if p.terminal == TurnCompleted && len(p.execution.DeniedActions) > 0 {
		p.content = strings.TrimSpace(fmt.Sprintf("[antigravity-cli permission notice] Denied actions: %s\n\n%s", strings.Join(p.execution.DeniedActions, ", "), p.content))
	}
	// Only an authoritative per-turn result establishes full coverage.
	// Step events are useful as subtotals even when some steps omit usage.
	p.usageComplete = p.expected == "" && p.usageKnown && p.terminal == TurnCompleted
	if p.expected != "" || !p.usageKnown {
		p.usage, p.usageKnown = Usage{}, false
		// A resumed result reports cumulative conversation usage. Only step
		// snapshots belong to this turn, unless the stream replayed history.
		if p.expected == "" || len(p.userSteps) <= 1 {
			for _, usage := range p.stepUsages {
				p.usage = p.usage.add(usage)
				p.usageKnown = true
			}
		}
	}
	p.execution.ModelTurns = len(p.stepTexts)
	if p.expected == "" && p.resultTurns > 0 {
		p.execution.ModelTurns = p.resultTurns
	}
	if p.execution.ModelTurns == 0 && strings.TrimSpace(p.resultText) != "" {
		p.execution.ModelTurns = 1
	}
}
