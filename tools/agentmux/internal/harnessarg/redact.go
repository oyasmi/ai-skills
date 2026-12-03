package harnessarg

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

// Preserve recorded byte ranges while masking known cleartext, shell-quoted
// and JSON-escaped representations. Values are processed longest first.
func RedactBytes(data []byte, secrets []string) []byte {
	values := make([]string, 0, len(secrets)*3)
	for _, value := range secrets {
		if value == "" {
			continue
		}
		encoded, _ := json.Marshal(value)
		values = append(values, value, strings.ReplaceAll(value, "'", "'\"'\"'"), string(encoded[1:len(encoded)-1]))
	}
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	for _, value := range values {
		if bytes.Contains(data, []byte(value)) {
			data = bytes.ReplaceAll(data, []byte(value), bytes.Repeat([]byte("*"), len(value)))
		}
	}
	return data
}

// Preserve JSON syntax and byte offsets while masking both values and
// dynamic keys. CLI serializers may escape even ordinary ASCII characters.
func RedactJSONValues(data []byte, secrets []string) []byte {
	if len(secrets) == 0 || len(data) == 0 {
		return data
	}
	if !json.Valid(data) {
		return RedactBytes(data, secrets)
	}
	var out bytes.Buffer
	last := 0
	for start := 0; start < len(data); start++ {
		if data[start] != '"' {
			continue
		}
		end := start + 1
		for ; data[end] != '"'; end++ {
			if data[end] == '\\' {
				end++
			}
		}
		raw := data[start+1 : end]
		clean := RedactBytes(raw, secrets)
		if bytes.ContainsRune(clean, '\\') {
			quoted := append([]byte{'"'}, clean...)
			quoted = append(quoted, '"')
			var decoded string
			if json.Unmarshal(quoted, &decoded) != nil || containsSecret(decoded, secrets) {
				clean = bytes.Repeat([]byte("*"), len(raw))
			}
		}
		out.Write(data[last : start+1])
		out.Write(clean)
		last = end
		start = end
	}
	out.Write(data[last:])
	return out.Bytes()
}

func containsSecret(text string, secrets []string) bool {
	return slices.ContainsFunc(secrets, func(secret string) bool {
		return secret != "" && strings.Contains(text, secret)
	})
}
