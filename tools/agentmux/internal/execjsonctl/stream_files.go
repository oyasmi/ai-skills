package execjsonctl

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/apperr"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/instance"
)

const currentStreamName = "current.jsonl"

// An attempt gets a unique inode even if a state write fails and its turn
// number is reused. Inherited descriptors from a detached descendant can
// only write to that attempt's files.
func newTurnStream(dir string) (string, error) {
	file, err := os.CreateTemp(filepath.Join(dir, "turns"), "stream-*.stdout")
	if err != nil {
		return "", apperr.Wrap("execjson_process_error", err, "create turn stream")
	}
	if err := file.Close(); err != nil {
		return "", apperr.Wrap("execjson_process_error", err, "close turn stream")
	}
	return strings.TrimSuffix(filepath.Base(file.Name()), ".stdout"), nil
}

func turnOutputPath(inst instance.Instance, turn Turn) string {
	if turn.StreamID == "" {
		return outputPath(inst)
	}
	return filepath.Join(inst.TransportDir, "turns", turn.StreamID+".stdout")
}

func turnOutputEnd(inst instance.Instance, turn Turn) int64 {
	end := fileSize(turnOutputPath(inst, turn))
	if turn.StreamID != "" {
		end += turn.StartOffset
	}
	return max(end, turn.StartOffset)
}

func turnStderrPath(inst instance.Instance, turn Turn) string {
	if turn.StreamID == "" {
		return stderrPath(inst)
	}
	return filepath.Join(inst.TransportDir, "turns", turn.StreamID+".stderr")
}

func turnExitPath(inst instance.Instance, turn Turn) string {
	if turn.StreamID == "" {
		return exitCodePath(inst.TransportDir, turn.Index)
	}
	return filepath.Join(inst.TransportDir, "turns", turn.StreamID+".exit")
}

func publishTurnStream(dir, id string) {
	tmp := filepath.Join(dir, id+".link")
	if os.Symlink(filepath.Join("turns", id+".stdout"), tmp) == nil {
		if os.Rename(tmp, filepath.Join(dir, currentStreamName)) != nil {
			_ = os.Remove(tmp)
		}
	}
}
