package instance

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/harnessarg"
)

const cursorAuthMigration = ".cursor-auth-v2"
const redactedAudit = "[legacy Cursor command redacted]"

type cursorArtifact struct {
	path string
	data []byte
	kind string
}

// Clean managed transport files, including unregistered historical directories
// whose launchers identify the Cursor protocol. Run under the registry lock.
func migrateCursorAuth(path string, reg Registry) error {
	root := filepath.Join(filepath.Dir(path), "execjson")
	info, err := os.Lstat(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && !info.IsDir() {
		return nil
	}
	marker := filepath.Join(root, cursorAuthMigration)
	_, err = os.Stat(marker)
	scan := errors.Is(err, os.ErrNotExist)
	if err != nil && !scan {
		return err
	}
	type legacyTransport struct {
		name    string
		secrets []string
	}
	known := map[string]legacyTransport{}
	registryChanged := false
	persistRegistry := func() error {
		if registryChanged {
			return saveUnlocked(path, reg)
		}
		return nil
	}
	for name, inst := range reg.Instances {
		if inst.HarnessType != harnessarg.Cursor {
			continue
		}
		secrets, unsafe := harnessarg.CursorCommandSecrets(inst.Command)
		envCount := len(inst.Env)
		secrets = append(secrets, harnessarg.StripCursorEnv(inst.Env)...)
		registryChanged = registryChanged || unsafe || envCount != len(inst.Env)
		expected := filepath.Join(root, inst.SessionID)
		if inst.TransportDir == expected && filepath.Dir(expected) == root && (unsafe || len(secrets) > 0 || scan) {
			known[expected] = legacyTransport{name: name, secrets: secrets}
		}
		inst.Command = harnessarg.RedactStoredCursorAuth(inst.Command, inst.Env)
		inst.LastError = string(harnessarg.RedactBytes([]byte(inst.LastError), secrets))
		reg.Instances[name] = inst
	}
	if !scan && len(known) == 0 {
		return persistRegistry()
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return persistRegistry()
	}
	if err != nil {
		return err
	}
	for _, dir := range entries {
		if !dir.IsDir() {
			continue
		}
		transport := filepath.Join(root, dir.Name())
		legacy, isCursor := known[transport]
		if (scan || isCursor) && (isCursor || strings.HasPrefix(dir.Name(), "i_")) {
			secrets, hidden, err := migrateCursorTransport(transport, isCursor, legacy.secrets)
			if err != nil {
				return err
			}
			if isCursor {
				inst := reg.Instances[legacy.name]
				clean := string(harnessarg.RedactBytes([]byte(inst.LastError), secrets))
				if hidden && clean != "" {
					clean = "legacy Cursor diagnostic withheld"
				}
				registryChanged = registryChanged || clean != inst.LastError
				inst.LastError = clean
				reg.Instances[legacy.name] = inst
			}
		}
	}
	// Save independently of the command and before marking migration complete.
	if err := persistRegistry(); err != nil {
		return err
	}
	if scan {
		return replaceCursorFile(marker, nil, 0o600)
	}
	return nil
}

func migrateCursorTransport(dir string, isCursor bool, secrets []string) ([]string, bool, error) {
	// Use the same lock as execjson readers and writers while replacing old
	// artifacts. Open descendants keep the old inode after an atomic rename.
	lock, err := os.OpenFile(filepath.Join(dir, "state.json.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return nil, false, err
	}

	var affected []cursorArtifact
	legacyLaunch := false
	add := func(path, kind string) error {
		data, err := regularFile(path)
		if err != nil || data == nil {
			return err
		}
		var commands []string
		switch kind {
		case "process":
			var record struct {
				Command string `json:"command"`
			}
			if json.Unmarshal(data, &record) == nil {
				commands = append(commands, record.Command)
			}
		case "log":
			for _, line := range strings.Split(string(data), "\n") {
				if _, pid, ok := strings.Cut(line, " pid="); ok {
					if _, command, ok := strings.Cut(pid, " "); ok {
						commands = append(commands, command)
					}
				}
			}
		case "script":
			parts := strings.SplitN(string(data), "\n", 4)
			if len(parts) == 4 {
				if command, _, ok := strings.Cut(parts[3], ` < "$DIR/turns/`); ok {
					commands = append(commands, command)
					legacyLaunch = legacyLaunch || strings.Contains(parts[3], `>> "$DIR/output.jsonl"`)
				}
			}
		}
		unsafe := false
		for _, command := range commands {
			// Prior Cursor launches always recorded stream-json and --trust.
			if strings.Contains(command, "stream-json") && strings.Contains(command, "--trust") {
				isCursor = true
			}
			values, secret := harnessarg.CursorCommandSecrets(command)
			if secret {
				unsafe = true
				secrets = append(secrets, values...)
			}
		}
		if unsafe || kind != "script" {
			artifact := cursorArtifact{path: path, data: data, kind: kind}
			if unsafe {
				artifact.kind = "unsafe_" + kind
			}
			affected = append(affected, artifact)
		}
		return nil
	}
	if err := add(filepath.Join(dir, "process.json"), "process"); err != nil {
		return nil, false, err
	}
	if err := add(filepath.Join(dir, "command.log"), "log"); err != nil {
		return nil, false, err
	}
	turns := filepath.Join(dir, "turns")
	if info, err := os.Lstat(turns); err == nil && info.IsDir() {
		files, err := os.ReadDir(turns)
		if err != nil {
			return nil, false, err
		}
		for _, file := range files {
			if strings.HasSuffix(file.Name(), ".run.sh") {
				if err := add(filepath.Join(turns, file.Name()), "script"); err != nil {
					return nil, false, err
				}
			}
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	if !isCursor {
		return nil, false, nil
	}

	// Do this before removing the credential-bearing audit entries. A retry
	// after an I/O failure can still recover the values to scrub.
	hidden := len(secrets) == 0 && legacyLaunch
	for _, file := range []string{"output.jsonl", "stderr.log", "state.json"} {
		path := filepath.Join(dir, file)
		data, err := regularFile(path)
		if err != nil {
			return nil, false, err
		}
		if data == nil {
			continue
		}
		if len(secrets) == 0 && file != "state.json" && len(data) != 0 {
			hidden = true
		}
		clean := redactCursorOutput(data, secrets, file)
		if hidden {
			switch file {
			case "output.jsonl", "stderr.log":
				// Keep legacy offsets stable while withholding the transcript.
				clean = bytes.Repeat([]byte(" "), len(data))
			case "state.json":
				clean, err = hideCursorDiagnostics(data)
				if err != nil {
					return nil, false, err
				}
			}
		}
		if !bytes.Equal(data, clean) || (legacyLaunch && file != "state.json") {
			if err := replaceCursorFile(path, clean, 0o600); err != nil {
				return nil, false, err
			}
		}
	}
	for _, artifact := range affected {
		switch artifact.kind {
		case "unsafe_script":
			if err := replaceCursorFile(artifact.path, []byte("#!/bin/sh\n# "+redactedAudit+"\nexit 1\n"), 0o700); err != nil {
				return nil, false, err
			}
		case "process", "unsafe_process", "log", "unsafe_log":
			data := redactCursorOutput(artifact.data, secrets, filepath.Base(artifact.path))
			if artifact.kind == "unsafe_process" {
				var record map[string]json.RawMessage
				if err := json.Unmarshal(data, &record); err != nil {
					return nil, false, err
				}
				record["command"], _ = json.Marshal(redactedAudit)
				data, err = json.MarshalIndent(record, "", "  ")
				if err != nil {
					return nil, false, err
				}
			}
			if artifact.kind == "unsafe_log" {
				data = []byte(redactedAudit + "\n")
			}
			if !bytes.Equal(artifact.data, data) {
				if err := replaceCursorFile(artifact.path, data, 0o600); err != nil {
					return nil, false, err
				}
			}
		}
	}
	return secrets, hidden, nil
}

func hideCursorDiagnostics(data []byte) ([]byte, error) {
	var state map[string]json.RawMessage
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	delete(state, "last_error")
	delete(state, "resume_error")
	if raw := state["turns"]; raw != nil {
		var turns []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &turns); err != nil {
			return nil, err
		}
		for _, turn := range turns {
			delete(turn, "error")
		}
		state["turns"], _ = json.Marshal(turns)
	}
	return json.MarshalIndent(state, "", "  ")
}

func regularFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

func redactCursorOutput(data []byte, secrets []string, file string) []byte {
	if len(secrets) == 0 {
		return data
	}
	switch file {
	case "state.json", "process.json":
		return harnessarg.RedactJSONValues(data, secrets)
	case "output.jsonl":
		var out bytes.Buffer
		for _, line := range bytes.SplitAfter(data, []byte("\n")) {
			out.Write(harnessarg.RedactJSONValues(line, secrets))
		}
		return out.Bytes()
	default:
		return harnessarg.RedactBytes(data, secrets)
	}
}

func replaceCursorFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".cursor-redaction-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
