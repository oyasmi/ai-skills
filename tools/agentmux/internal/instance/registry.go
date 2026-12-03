package instance

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/apperr"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/harnessarg"
)

type Status string

const (
	StatusStarting Status = "starting"
	StatusIdle     Status = "idle"
	StatusBusy     Status = "busy"
	StatusExited   Status = "exited"
	StatusLost     Status = "lost"
)

type Instance struct {
	Name      string `json:"name"`
	Template  string `json:"template"`
	SessionID string `json:"session_id"`
	Model     string `json:"model"`
	// Effort is the role's thinking level in agentmux's own vocabulary. The
	// harness's translated spelling lives in Command, so a reader can tell a
	// clamped level ("max" recorded, `--effort high` launched) from an honored
	// one without re-deriving the mapping.
	Effort          string            `json:"effort,omitempty"`
	HarnessType     string            `json:"harness_type,omitempty"`
	SystemPrompt    string            `json:"system_prompt"`
	CWD             string            `json:"cwd"`
	Command         string            `json:"command"`
	Shell           string            `json:"shell"`
	Env             map[string]string `json:"env"`
	Status          Status            `json:"status"`
	PaneTitle       string            `json:"pane_title,omitempty"`
	ClaudeSessionID string            `json:"claude_session_id,omitempty"`
	ThreadID        string            `json:"thread_id,omitempty"`
	PiSessionID     string            `json:"pi_session_id,omitempty"`
	TransportDir    string            `json:"transport_dir,omitempty"`
	// ProcessID is the long-lived harness process for claude-code-ndjson, but
	// only the currently running turn for execjson harnesses, where it is 0
	// between turns. A dead ProcessID never implies a dead execjson instance.
	ProcessID      int       `json:"process_id,omitempty"`
	ProcessGroupID int       `json:"process_group_id,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	LastActivityAt time.Time `json:"last_activity_at"`
	// EndedAt and EndReason turn a dead instance into a tombstone instead of a
	// hole in the registry: an orchestrator that comes back to a worker needs to
	// tell "I mistyped the name" apart from "my worker died, and here is why".
	EndedAt   time.Time `json:"ended_at,omitempty"`
	EndReason string    `json:"end_reason,omitempty"`
	// LastError carries the harness's own explanation when it has one, such as
	// the stderr summary of a turn process that crashed.
	LastError string `json:"last_error,omitempty"`
	// BusyConfirmedAt is when the harness was last observed actually starting
	// work on a prompt. Zero means the transition was never seen, so status
	// signals from this instance may still describe the previous turn.
	BusyConfirmedAt time.Time `json:"busy_confirmed_at,omitempty"`
	FirstPromptSent bool      `json:"first_prompt_sent"`
	// ReadCursor is where `capture --new` last left off on a structured
	// harness, so watching a long run does not require the caller to track a
	// cursor across calls by hand. Empty means nothing has been read yet.
	ReadCursor       string `json:"read_cursor,omitempty"`
	PromptGeneration uint64 `json:"prompt_generation,omitempty"`
}

type Registry struct {
	Instances map[string]Instance `json:"instances"`
}

func Load(path string) (Registry, error) {
	r, err := loadUnlocked(path)
	if err != nil {
		return r, err
	}
	for name, inst := range r.Instances {
		if inst.HarnessType == harnessarg.Cursor {
			inst.Command = harnessarg.RedactStoredCursorAuth(inst.Command, inst.Env)
			r.Instances[name] = inst
		}
	}
	return r, nil
}

func loadUnlocked(path string) (Registry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Registry{Instances: map[string]Instance{}}, nil
		}
		return Registry{}, apperr.Wrap("registry_io_error", err, "read registry")
	}
	var r Registry
	if err := json.Unmarshal(b, &r); err != nil {
		return Registry{}, apperr.Wrap("registry_parse_error", err, "parse registry")
	}
	if r.Instances == nil {
		r.Instances = map[string]Instance{}
	}

	return r, nil
}

func Save(path string, reg Registry) error {
	return saveUnlocked(path, reg)
}

func saveUnlocked(path string, reg Registry) error {
	if reg.Instances == nil {
		reg.Instances = map[string]Instance{}
	}
	b, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return apperr.Wrap("registry_io_error", err, "marshal registry")
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "instances.json.*.tmp")
	if err != nil {
		return apperr.Wrap("registry_io_error", err, "create registry temp file")
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return apperr.Wrap("registry_io_error", err, "write registry temp file")
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return apperr.Wrap("registry_io_error", err, "close registry temp file")
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		_ = os.Remove(tmpName)
		return apperr.Wrap("registry_io_error", err, "chmod registry temp file")
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return apperr.Wrap("registry_io_error", err, "replace registry file")
	}
	return nil
}

func WithLocked(path string, fn func(*Registry) error) error {
	lockPath := path + ".lock"
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return apperr.Wrap("registry_lock_error", err, "open registry lock file")
	}
	defer lockFile.Close()

	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return apperr.Wrap("registry_lock_error", err, "lock registry file")
	}
	defer func() {
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
	}()

	reg, err := loadUnlocked(path)
	if err != nil {
		return err
	}
	if err := migrateCursorAuth(path, reg); err != nil {
		return apperr.Wrap("registry_io_error", err, "sanitize legacy Cursor state")
	}
	if err := fn(&reg); err != nil {
		return err
	}
	if err := saveUnlocked(path, reg); err != nil {
		return err
	}
	return nil
}

func (r Registry) Get(name string) (Instance, bool) {
	inst, ok := r.Instances[name]
	return inst, ok
}

func (r Registry) Put(inst Instance) {
	if r.Instances == nil {
		r.Instances = map[string]Instance{}
	}
	r.Instances[inst.Name] = inst
}

func (r Registry) Delete(name string) {
	if r.Instances == nil {
		return
	}
	delete(r.Instances, name)
}

func (r Registry) Sorted() []Instance {
	items := make([]Instance, 0, len(r.Instances))
	for _, inst := range r.Instances {
		items = append(items, inst)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].UpdatedAt.Equal(items[j].UpdatedAt) {
			return items[i].Name < items[j].Name
		}
		return items[i].UpdatedAt.After(items[j].UpdatedAt)
	})
	return items
}

// Ended reports whether the instance is a tombstone: a record kept for
// diagnosis after the agent it described stopped running.
func (i Instance) Ended() bool {
	return i.Status == StatusExited || i.Status == StatusLost
}

// Active lists only instances that can still take work.
func (r Registry) Active() []Instance {
	items := make([]Instance, 0, len(r.Instances))
	for _, inst := range r.Sorted() {
		if inst.Ended() {
			continue
		}
		items = append(items, inst)
	}
	return items
}

// CountActive is what max_instances limits; tombstones cost nothing to keep
// and must never block a new summon.
func (r Registry) CountActive() int {
	n := 0
	for _, inst := range r.Instances {
		if !inst.Ended() {
			n++
		}
	}
	return n
}
