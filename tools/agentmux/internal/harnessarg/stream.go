package harnessarg

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/apperr"
)

const (
	Antigravity = "antigravity-cli"
	Cursor      = "cursor-cli"
)

func IsStream(harness string) bool {
	return harness == Antigravity || harness == Cursor
}

// StreamArgs parses a command prefix as literal arguments. Quotes group words;
// shell operators and expansions are not executed by either stream harness.
func StreamArgs(command string) ([]string, error) {
	var args []string
	var word strings.Builder
	var quote rune
	var started, escaped bool
	for _, r := range command {
		switch {
		case escaped:
			if quote == '"' && !strings.ContainsRune(`"\$`+"`", r) {
				word.WriteByte('\\')
			}
			word.WriteRune(r)
			escaped = false
		case quote != 0:
			switch {
			case r == quote:
				quote = 0
			case quote == '"' && r == '\\':
				escaped = true
			default:
				word.WriteRune(r)
			}
		case r == '\n' || r == '\r' || strings.ContainsRune("|><&;`()", r):
			return nil, apperr.New("config_invalid", "stream command must be a CLI prefix without shell operators")
		case unicode.IsSpace(r):
			if started {
				args = append(args, word.String())
				word.Reset()
				started = false
			}
		case r == '\'' || r == '"':
			quote, started = r, true
		case r == '\\':
			escaped, started = true, true
		default:
			word.WriteRune(r)
			started = true
		}
	}
	if quote != 0 || escaped {
		return nil, apperr.New("config_invalid", "stream command has an unterminated quote or escape")
	}
	if started {
		args = append(args, word.String())
	}
	if len(args) == 0 || args[0] == "" || strings.ContainsAny(args[0], "=\x00") {
		return nil, apperr.New("config_invalid", "stream command must start with an executable; set environment in env")
	}
	return args, nil
}

var plainArg = regexp.MustCompile(`^[a-zA-Z0-9_./:@%+=,-]+$`)

func FormatStreamCommand(args []string) string {
	words := make([]string, len(args))
	for i, arg := range args {
		words[i] = arg
		if !plainArg.MatchString(arg) {
			words[i] = shellQuote(arg)
		}
	}
	return strings.Join(words, " ")
}

// ApplyStreamOptions keeps CLI mode and resume ownership with agentmux. The
// accepted options are explicit so a positional prompt or a subcommand cannot
// consume input or turn the invocation back into an interactive session.
func ApplyStreamOptions(harness string, args []string, model, effort string, expand func(string) string) ([]string, []string, error) {
	effort = strings.TrimSpace(effort)
	if err := ValidateEffort(harness, effort); err != nil {
		return nil, nil, apperr.New("invalid_arguments", err.Error())
	}
	mapped, _ := EffortValue(harness, effort)
	model = strings.TrimSpace(model)
	executable := expand(args[0])
	if executable == "" || strings.ContainsRune(executable, 0) {
		return nil, nil, apperr.New("config_invalid", "stream command executable is empty or contains NUL")
	}
	out := []string{executable}
	seen := map[string]string{}
	var warnings []string
	var manualModel, manualEffort bool
	for i := 1; i < len(args); i++ {
		raw := args[i]
		flag, value, inline := strings.Cut(raw, "=")
		if harness == Cursor {
			if cursorAuthFlag(flag) {
				return nil, nil, apperr.New("config_invalid", "cursor-cli: inline API keys and headers are not supported; use Cursor CLI login or set CURSOR_API_KEY in the calling environment")
			}
			if flag == "-m" {
				flag = "--model"
			}
		}
		kind := streamOption(harness, flag)
		invalid := func(reason string) ([]string, []string, error) {
			return nil, nil, apperr.New("config_invalid", fmt.Sprintf("%s command option %q: %s", harness, flag, reason))
		}
		if kind == optionManaged {
			return invalid("agentmux manages print mode, stdout protocol and session selection")
		}
		if kind == optionUnknown {
			return nil, nil, apperr.New("config_invalid", fmt.Sprintf("%s command argument %d is an unsupported flag or positional argument; agentmux supplies prompts over stdin", harness, i))
		}
		withValue := inline
		if kind == optionValue && !inline {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return invalid("requires a value")
			}
			i++
			value, withValue = args[i], true
		} else if kind == optionOptional && !inline && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			i++
			value, withValue = args[i], true
		} else if kind == optionBool && inline {
			if harness != Antigravity || (value != "true" && value != "false") {
				return invalid("does not accept this value")
			}
		}
		manualModel = manualModel || strings.Contains(value, "$MODEL")
		manualEffort = manualEffort || strings.Contains(value, "$EFFORT")
		if withValue {
			if (model == "" && strings.Contains(value, "$MODEL")) || (mapped == "" && strings.Contains(value, "$EFFORT")) {
				warnings = append(warnings, fmt.Sprintf("%s: omitted %s because its model or effort placeholder is unset", harness, flag))
				continue
			}
			value = expand(value)
			if strings.ContainsRune(value, 0) {
				return invalid("value contains NUL")
			}
		}
		if (flag == "--output-format" && value != "stream-json") || (flag == "--input-format" && value != "text") {
			return invalid("agentmux requires plain stdin and stream-json stdout")
		}
		seen[flag] = value
		switch {
		case inline || (withValue && strings.HasPrefix(value, "-") && strings.HasPrefix(flag, "--")):
			out = append(out, flag+"="+value)
		case withValue:
			out = append(out, flag, value)
		default:
			out = append(out, flag)
		}
	}
	if harness == Cursor {
		if err := validateCursorArgs(out); err != nil {
			return nil, nil, err
		}
	}
	_, explicitModel := seen["--model"]
	appendModel := model != "" && !explicitModel && !manualModel
	if harness == Cursor && mapped != "" && !manualEffort {
		if appendModel {
			var warning string
			model, warning = cursorModel(model, mapped)
			if warning != "" {
				warnings = append(warnings, warning)
			}
		} else {
			warnings = append(warnings, "cursor-cli: effort needs an injected model; set effort= in a command-specified model")
		}
	}
	if appendModel {
		if strings.ContainsRune(model, 0) {
			return nil, nil, apperr.New("invalid_arguments", "model contains NUL")
		}
		out = append(out, "--model", model)
	}
	if _, explicit := seen["--effort"]; harness == Antigravity && mapped != "" && !explicit && !manualEffort {
		out = append(out, "--effort", mapped)
	}
	return out, append(warnings, permissionWarnings(harness, seen)...), nil
}

var cursorBracketModel = regexp.MustCompile(`^([^\[\]]+)\[([^\[\]]*)\]$`)
var cursorBracketEffort = regexp.MustCompile(`(?:^|,)\s*effort\s*=`)

func cursorModel(model, effort string) (string, string) {
	switch {
	case model == "auto":
		return model, `cursor-cli: model "auto" uses router defaults and ignores configured effort`
	case !strings.ContainsAny(model, "[]"):
		return model + "[effort=" + effort + "]", ""
	}
	parts := cursorBracketModel.FindStringSubmatch(model)
	if parts == nil {
		return model, "cursor-cli: model has unsupported bracket syntax; effort was left as configured in the CLI"
	}
	if cursorBracketEffort.MatchString(parts[2]) {
		return model, "cursor-cli: model already specifies effort=; keeping that value"
	}
	inner := strings.TrimSpace(parts[2])
	if inner != "" {
		inner += ","
	}
	return parts[1] + "[" + inner + "effort=" + effort + "]", ""
}

type optionKind int

const (
	optionUnknown optionKind = iota
	optionManaged
	optionBool
	optionValue
	optionOptional
)

func streamOption(harness, flag string) optionKind {
	switch flag {
	case "--resume", "-r", "--continue", "-c", "--conversation", "--", "--help", "-h", "--version", "-v":
		return optionManaged
	case "--model", "--mode", "--add-dir", "--output-format":
		return optionValue
	}
	if harness == Antigravity {
		switch flag {
		case "-p", "--print", "--prompt", "-i", "--prompt-interactive", "--remote-control", "--remote-agent":
			return optionManaged
		case "--agent", "--effort", "--input-format", "--json-schema", "--log-file", "--print-timeout", "--project", "--settings":
			return optionValue
		case "--dangerously-skip-permissions", "--disable-slash-commands", "--sandbox", "--new-project":
			return optionBool
		}
	} else {
		switch flag {
		case "-p", "--print", "--trust", "--stream-partial-output", "-f", "--force", "--yolo", "--plan", "--auto-review", "--approve-mcps", "--skip-worktree-setup":
			return optionBool
		case "-e", "--endpoint", "--sandbox", "--workspace", "--plugin-dir", "--worktree-base":
			return optionValue
		case "-w", "--worktree":
			return optionOptional
		}
	}
	return optionUnknown
}

func permissionWarnings(harness string, seen map[string]string) []string {
	has := func(flag string) bool { value, ok := seen[flag]; return ok && value != "false" }
	var warnings []string
	if harness == Cursor {
		if !has("-f") && !has("--force") && !has("--yolo") && seen["--mode"] != "ask" && seen["--mode"] != "plan" && !has("--plan") {
			warnings = append(warnings, "cursor-cli: print mode may propose edits without writing them; use -f/--force/--yolo only for an authorized write role")
		}
		if has("--worktree") || has("-w") || has("--workspace") {
			warnings = append(warnings, "cursor-cli: --worktree/--workspace can move tool execution outside the configured cwd")
		}
	} else {
		if seen["--mode"] == "plan" {
			warnings = append(warnings, "antigravity-cli: --mode plan adds planning instructions and can auto-approve plan review in headless mode; use CLI permissions for read-only roles")
		}
		if !has("--dangerously-skip-permissions") && seen["--mode"] != "accept-edits" && seen["--mode"] != "auto" && !has("--agent") && !has("--settings") {
			warnings = append(warnings, "antigravity-cli: headless tools requiring review may be denied; configure CLI permission rules for writes")
		}
	}
	return warnings
}

// StreamTurnCommand appends only the protocol options the prefix lacks.
func StreamTurnCommand(harness, command, sessionID string) (string, error) {
	if harness == Cursor && command == redactedCursorCommand {
		return "", apperr.New("config_invalid", "cursor-cli: legacy command contained inline credentials; update its template, halt this instance and summon it again")
	}
	args, err := StreamArgs(command)
	if err != nil {
		return "", err
	}
	if harness == Cursor {
		for i := 1; i < len(args); i++ {
			flag, value, inline := strings.Cut(args[i], "=")
			if flag == "-m" {
				flag = "--model"
				args[i] = flag
				if inline {
					args[i] += "=" + value
				}
			}
			if !inline && streamOption(Cursor, flag) == optionValue && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
		}
		if err := validateCursorArgs(args); err != nil {
			return "", err
		}
	}
	seen := map[string]bool{}
	for i := 1; i < len(args); i++ {
		flag, _, inline := strings.Cut(args[i], "=")
		seen[flag] = true
		kind := streamOption(harness, flag)
		if !inline && (kind == optionValue || (kind == optionOptional && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-"))) {
			i++
		}
	}
	if harness == Cursor && !seen["--print"] && !seen["-p"] {
		args = append(args, "-p")
	}
	if !seen["--output-format"] {
		args = append(args, "--output-format", "stream-json")
	}
	if harness == Cursor && !seen["--trust"] {
		args = append(args, "--trust")
	}
	if sessionID != "" {
		flag := "--conversation"
		if harness == Cursor {
			flag = "--resume"
		}
		// An equals value unambiguously binds the ID even if it starts with '-'.
		args = append(args, flag+"="+sessionID)
	}
	return FormatStreamCommand(args), nil
}
