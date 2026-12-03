package harnessarg

import (
	"net/url"
	"slices"
	"strings"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/apperr"
)

const redactedCursorCommand = "[cursor-cli command redacted]"

func cursorAuthFlag(flag string) bool {
	switch strings.ToLower(flag) {
	case "--api-key", "--auth-token", "--access-token", "--token", "--header", "--headers", "--authorization", "--cookie", "--password":
		return true
	}
	return strings.HasPrefix(flag, "-H")
}

// A plain URL is enough to configure an endpoint. Userinfo and query values
// can contain credentials and would survive in the process audit files.
func cursorEndpointURL(value string) bool {
	u, err := url.Parse(value)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" &&
		u.User == nil && !u.ForceQuery && u.RawQuery == "" && u.Fragment == ""
}

func cursorSecretEnv(key string) bool {
	key = strings.ToUpper(key)
	for _, suffix := range []string{"API_KEY", "AUTH_KEY", "ACCESS_KEY", "SIGNING_KEY", "TOKEN", "SECRET", "PASSWORD", "PASSWD", "HEADER", "HEADERS", "AUTHORIZATION", "COOKIE", "COOKIES", "CREDENTIAL", "CREDENTIALS", "PRIVATE_KEY"} {
		if key == suffix || strings.HasSuffix(key, "_"+suffix) {
			return true
		}
	}
	return false
}

func ValidateCursorEnv(env map[string]string) error {
	for key, value := range env {
		if value != "" && cursorSecretEnv(key) {
			return apperr.New("config_invalid", "cursor-cli: put authentication variables in the calling environment or use Cursor CLI login")
		}
		if value != "" && key == "CURSOR_API_ENDPOINT" && !cursorEndpointURL(value) {
			return apperr.New("config_invalid", "cursor-cli: CURSOR_API_ENDPOINT in config must be a plain HTTP(S) URL without credentials, query, or fragment")
		}
	}
	return nil
}

// StripCursorEnv removes auth fields from saved registry data and returns their
// values for sanitizing legacy logs. The caller owns the env map.
func StripCursorEnv(env map[string]string) []string {
	var secrets []string
	for key, value := range env {
		if cursorSecretEnv(key) || (key == "CURSOR_API_ENDPOINT" && !cursorEndpointURL(value)) {
			secrets = append(secrets, CursorEnvSecrets([]string{key + "=" + value})...)
			delete(env, key)
		}
	}
	return secrets
}

// CursorEnvSecrets extracts inherited values without recording key/value
// pairs in the command, registry, or transport metadata.
func CursorEnvSecrets(env []string) []string {
	var secrets []string
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || value == "" {
			continue
		}
		if strings.EqualFold(key, "CURSOR_API_ENDPOINT") && !cursorEndpointURL(value) {
			secrets = append(secrets, cursorEndpointSecrets(value)...)
			continue
		}
		if !cursorSecretEnv(key) {
			continue
		}
		secrets = append(secrets, value)
		upper := strings.ToUpper(key)
		for line := range strings.SplitSeq(value, "\n") {
			if line != value {
				secrets = append(secrets, strings.TrimSpace(line))
			}
			if strings.HasSuffix(upper, "HEADER") || strings.HasSuffix(upper, "HEADERS") || strings.HasSuffix(upper, "AUTHORIZATION") {
				secrets = append(secrets, cursorHeaderSecrets(line)...)
			}
		}
	}
	return secrets
}

func RedactStoredCursorAuth(command string, env map[string]string) string {
	StripCursorEnv(env)
	_, unsafe := CursorCommandSecrets(command)
	if unsafe {
		return redactedCursorCommand
	}
	return command
}

// CursorCommandSecrets is for migration of previously generated prefixes and
// launch audit records. Unknown syntax cannot safely be shown as a command.
func CursorCommandSecrets(command string) (secrets []string, unsafe bool) {
	if command == redactedCursorCommand {
		return nil, false
	}
	args, err := StreamArgs(command)
	if err != nil {
		return nil, true
	}
	for i := 1; i < len(args); i++ {
		name, value, inline := strings.Cut(args[i], "=")
		switch {
		case cursorAuthFlag(name):
			unsafe = true
			if !inline {
				if strings.HasPrefix(name, "-H") && len(name) > 2 {
					value = name[2:]
				} else if i+1 < len(args) {
					i++
					value = args[i]
				}
			}
			secrets = append(secrets, value)
			secrets = append(secrets, cursorHeaderSecrets(value)...)
		case name == "-e" || name == "--endpoint":
			if !inline && i+1 < len(args) {
				i++
				value = args[i]
			}
			if !cursorEndpointURL(value) {
				unsafe = true
				secrets = append(secrets, cursorEndpointSecrets(value)...)
			}
		default:
			if !inline && streamOption(Cursor, name) == optionValue && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
		}
	}
	secrets = slices.DeleteFunc(secrets, func(value string) bool { return value == "" })
	return secrets, unsafe
}

func cursorHeaderSecrets(value string) []string {
	var secrets []string
	if _, component, ok := strings.Cut(value, ":"); ok {
		value = strings.TrimSpace(component)
		secrets = append(secrets, value)
	}
	if words := strings.Fields(value); len(words) == 2 && (strings.EqualFold(words[0], "Bearer") || strings.EqualFold(words[0], "Basic")) {
		secrets = append(secrets, words[1])
	}
	return secrets
}

func cursorEndpointSecrets(value string) []string {
	secrets := []string{value}
	if parsed, err := url.Parse(value); err == nil {
		if password, exists := parsed.User.Password(); exists {
			secrets = append(secrets, password)
		}
		for _, values := range parsed.Query() {
			secrets = append(secrets, values...)
		}
	}
	return secrets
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
