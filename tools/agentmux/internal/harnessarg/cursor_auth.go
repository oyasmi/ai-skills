package harnessarg

import (
	"net/url"
	"strings"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/apperr"
)

const redactedCursorCommand = "[cursor-cli command redacted]"

func cursorAuthFlag(flag string) bool {
	return flag == "--api-key" || flag == "--header" || strings.HasPrefix(flag, "-H")
}

// A plain URL is enough to configure an endpoint. Userinfo and query values
// can contain credentials and would survive in the process audit files.
func cursorEndpointURL(value string) bool {
	u, err := url.Parse(value)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" &&
		u.User == nil && !u.ForceQuery && u.RawQuery == "" && u.Fragment == ""
}

func ValidateCursorEnv(env map[string]string) error {
	for _, key := range []string{"CURSOR_API_KEY", "GROK_BUILD_API_KEY"} {
		if env[key] != "" {
			return apperr.New("config_invalid", "cursor-cli: set "+key+" in the calling environment or use Cursor CLI login")
		}
	}
	if endpoint := env["CURSOR_API_ENDPOINT"]; endpoint != "" && !cursorEndpointURL(endpoint) {
		return apperr.New("config_invalid", "cursor-cli: CURSOR_API_ENDPOINT in config must be a plain HTTP(S) URL without credentials, query, or fragment")
	}
	return nil
}

// RedactStoredCursorAuth migrates registry snapshots from versions that
// accepted inline auth. Old launchers and transcripts are standalone files.
func RedactStoredCursorAuth(command string, env map[string]string) string {
	delete(env, "CURSOR_API_KEY")
	delete(env, "GROK_BUILD_API_KEY")
	if endpoint := env["CURSOR_API_ENDPOINT"]; endpoint != "" && !cursorEndpointURL(endpoint) {
		delete(env, "CURSOR_API_ENDPOINT")
	}
	args, err := StreamArgs(command)
	if err != nil || validateCursorArgs(args) != nil {
		return redactedCursorCommand
	}
	return command
}

// validateCursorArgs also guards the launch path for commands obtained from an
// existing registry, where template validation is not repeated on prompt.
func validateCursorArgs(args []string) error {
	for i := 1; i < len(args); i++ {
		name, value, inline := strings.Cut(args[i], "=")
		if cursorAuthFlag(name) {
			return apperr.New("config_invalid", "cursor-cli: inline API keys and headers are not supported; use Cursor CLI login or set CURSOR_API_KEY in the calling environment")
		}
		switch name {
		case "-e", "--endpoint":
			if !inline && i+1 < len(args) {
				i++
				value = args[i]
			}
			if !cursorEndpointURL(value) {
				return apperr.New("config_invalid", "cursor-cli: endpoint must be a plain HTTP(S) URL without credentials, query, or fragment")
			}
		default:
			if !inline && streamOption(Cursor, name) == optionValue && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
		}
	}
	return nil
}
