package service

import (
	"context"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/apperr"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/capture"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/config"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/execjsonctl"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/harnessarg"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/instance"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/logx"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/naming"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/ndjsonctl"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/rpcctl"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/tmuxctl"
)

const (
	haltSecondInterruptDelay = 500 * time.Millisecond
	haltPollInterval         = 100 * time.Millisecond
	promptSubmitDelay        = 150 * time.Millisecond
	claudeCodeHarnessType    = "claude-code"
	codexCLIHarnessType      = "codex-cli"
	geminiCLIHarnessType     = "gemini-cli"

	// defaultPromptAckMS bounds how long a prompt waits for a title-signalling
	// harness to visibly start working. Overridable via defaults.status.prompt_ack_ms.
	defaultPromptAckMS = 5000

	// defaultTombstoneTTLMS is how long a dead instance stays queryable before
	// it is swept. Overridable via defaults.status.tombstone_ttl_ms.
	defaultTombstoneTTLMS = 24 * 60 * 60 * 1000

	// defaultStructuredMessages bounds `capture` on structured harnesses when
	// the caller gave no --history. Their message streams are one entry per
	// protocol event, so an unbounded default would flood the orchestrator.
	defaultStructuredMessages = 20
)

type tmuxClient interface {
	HasSession(ctx context.Context, sessionID string) (bool, error)
	NewSession(ctx context.Context, sessionID, cwd, command string, env map[string]string) error
	KillSession(ctx context.Context, sessionID string) error
	CapturePane(ctx context.Context, target string, history int) (string, error)
	CaptureSnapshot(ctx context.Context, target string, history int) (tmuxctl.CaptureSnapshot, error)
	LoadBuffer(ctx context.Context, data string) error
	PasteBuffer(ctx context.Context, target string) error
	SendKeys(ctx context.Context, target string, keys ...string) error
	Attach(sessionID string) *exec.Cmd
	PaneInfo(ctx context.Context, target string) (tmuxctl.PaneInfo, error)
}

type Service struct {
	Paths  config.Paths
	Config config.Config
	Tmux   tmuxClient
	NDJSON ndjsonctl.Controller
	Codex  execjsonctl.Controller
	PI     rpcctl.Controller
}

type SummonInput struct {
	TemplateName string
	Name         string
	CWD          *string
	Model        *string
	Effort       *string
	Command      *string
	SystemPrompt *string
	Prompt       *string
}

type SummonResult struct {
	Instance instance.Instance
	Reused   bool
	// Warnings reports shared working directories and harness configuration notes.
	Warnings []string
}

// TemplateSummary is the public, resolved view used by template list. It is
// intentionally separate from config.Template so unset values are explicit
// instead of appearing as unexplained blank cells.
type TemplateSummary struct {
	Name        string `json:"name"`
	Model       string `json:"model"`
	Effort      string `json:"effort"`
	HarnessType string `json:"harness_type"`
	CWD         string `json:"cwd"`
	Description string `json:"description"`
}

func New(paths config.Paths, cfg config.Config) Service {
	return Service{
		Paths:  paths,
		Config: cfg,
		Tmux: tmuxctl.Client{
			Socket:         cfg.Defaults.Tmux.Socket,
			LoadUserConfig: cfg.Defaults.Tmux.LoadUserConfig,
		},
		NDJSON: ndjsonctl.Controller{
			StateDir: paths.StateDir,
			PollMS:   cfg.Defaults.Capture.PollMS,
		},
		Codex: execjsonctl.Controller{
			StateDir: paths.StateDir,
			PollMS:   cfg.Defaults.Capture.PollMS,
		},
		PI: rpcctl.Controller{
			StateDir: paths.StateDir,
			PollMS:   cfg.Defaults.Capture.PollMS,
		},
	}
}

func (s Service) TemplateList() []TemplateSummary {
	out := make([]TemplateSummary, 0, len(s.Config.Templates))
	for name, tpl := range s.Config.Templates {
		model := firstNonBlank(tpl.Model, "default")
		effort := firstNonBlank(tpl.Effort, "default")
		out = append(out, TemplateSummary{
			Name:        name,
			Model:       model,
			Effort:      effort,
			CWD:         firstNonBlank(tpl.CWD, s.Config.Defaults.CWD),
			Description: tpl.Description,
			HarnessType: firstNonBlank(tpl.HarnessType, s.Config.Defaults.HarnessType),
		})
	}
	return out
}

func (s Service) withRegistry(ctx context.Context, fn func(*instance.Registry) error) error {
	return instance.WithLocked(s.Paths.Registry, fn)
}

func (s Service) withRegistryReconcileAll(ctx context.Context, fn func(*instance.Registry) error) error {
	return instance.WithLocked(s.Paths.Registry, func(reg *instance.Registry) error {
		if err := s.reconcileRegistry(ctx, reg); err != nil {
			return err
		}
		return fn(reg)
	})
}

func (s Service) withRegistryReconcileOne(ctx context.Context, name string, fn func(*instance.Registry) error) error {
	return instance.WithLocked(s.Paths.Registry, func(reg *instance.Registry) error {
		if err := s.reconcileOne(ctx, reg, name); err != nil {
			return err
		}
		return fn(reg)
	})
}

// List returns live instances. Tombstones are included only on request: they
// exist for diagnosis and must not clutter the common "what is running" read.
func (s Service) List(ctx context.Context, includeEnded bool) ([]instance.Instance, error) {
	var items []instance.Instance
	var reconcileErr error
	err := instance.WithLocked(s.Paths.Registry, func(reg *instance.Registry) error {
		reconcileErr = s.reconcileRegistryBestEffort(ctx, reg)
		if includeEnded {
			items = reg.Sorted()
			return nil
		}
		items = reg.Active()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return items, reconcileErr
}

func (s Service) Inspect(ctx context.Context, name string) (instance.Instance, error) {
	var out instance.Instance
	err := s.withRegistryReconcileOne(ctx, name, func(reg *instance.Registry) error {
		// inspect deliberately accepts tombstones: "it exited, here is when and
		// why" is exactly what the caller came to find out.
		inst, ok := reg.Get(name)
		if !ok {
			return apperr.New("instance_not_found", fmt.Sprintf("instance %q not found", name))
		}
		out = inst
		return nil
	})
	return out, err
}

// resumeStructured rebuilds a dead structured instance against its existing
// agent-side session, in a fresh transport dir so one directory maps to one
// process lifetime.
func (s Service) resumeStructured(ctx context.Context, h harness, old instance.Instance, resolved config.ResolvedTemplate, cwd, command string) (instance.Instance, error) {
	sessionID, err := naming.GenerateSessionID()
	if err != nil {
		return instance.Instance{}, err
	}
	now := time.Now()
	inst := old
	inst.SessionID = sessionID
	inst.Model = resolved.Model
	inst.Effort = resolved.Effort
	inst.HarnessType = resolved.HarnessType
	inst.SystemPrompt = resolved.SystemPrompt
	inst.CWD = cwd
	inst.Command = command
	inst.Shell = resolved.Shell
	inst.Env = resolved.Env
	inst.TransportDir = ""
	inst.ReadCursor = ""
	inst.PromptGeneration = 0
	inst.EndedAt = time.Time{}
	inst.EndReason = ""
	inst.LastError = ""
	inst.ProcessID = 0
	inst.ProcessGroupID = 0
	inst.Status = instance.StatusStarting
	inst.UpdatedAt = now
	inst.LastActivityAt = now
	return h.Start(ctx, inst, command, resolved.SystemPrompt, true)
}

func (s Service) Summon(ctx context.Context, in SummonInput) (SummonResult, error) {
	resolved, err := config.Resolve(s.Config, in.TemplateName, config.Override{
		CWD:          in.CWD,
		Model:        in.Model,
		Effort:       in.Effort,
		Command:      in.Command,
		SystemPrompt: in.SystemPrompt,
		Prompt:       in.Prompt,
	})
	if err != nil {
		return SummonResult{}, err
	}
	cwd, err := config.ExpandPath(resolved.CWD)
	if err != nil {
		return SummonResult{}, apperr.Wrap("config_invalid", err, "resolve cwd")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name, err = naming.GenerateName(resolved.Name, filepath.Base(cwd))
		if err != nil {
			return SummonResult{}, err
		}
	}
	var res SummonResult
	err = s.withRegistry(ctx, func(reg *instance.Registry) error {
		if inst, ok := reg.Get(name); ok {
			next, err := s.reconcile(ctx, inst)
			if err != nil {
				return err
			}
			if next.Status == instance.StatusLost || next.Status == instance.StatusExited {
				h, structured := s.harnessFor(next)
				if structured && next.Template == resolved.Name && next.HarnessType == resolved.HarnessType && h.CanResume(next) {
					command, warnings, err := BuildCommand(resolved, cwd, name)
					if err != nil {
						return err
					}
					if !harnessarg.IsStream(next.HarnessType) || (next.CWD == cwd && next.Command == command &&
						next.SystemPrompt == resolved.SystemPrompt && maps.Equal(next.Env, resolved.Env)) {
						resumed, err := s.resumeStructured(ctx, h, next, resolved, cwd, command)
						if err != nil {
							return err
						}
						reg.Put(resumed)
						res = SummonResult{Instance: resumed, Warnings: warnings}
						return nil
					}
				}
				// The name is free again; the tombstone is replaced below.
				reg.Delete(name)
			} else {
				inst = next
				reg.Put(inst)
				if inst.Template != resolved.Name {
					return apperr.New("instance_template_mismatch", fmt.Sprintf("instance %q already exists with template %q; use a new name to summon template %q", name, inst.Template, resolved.Name))
				}
				res = SummonResult{Instance: inst, Reused: true}
				return nil
			}
		}
		if s.Config.Defaults.MaxInstances > 0 {
			if err := s.reconcileRegistry(ctx, reg); err != nil {
				return err
			}
		}
		if s.Config.Defaults.MaxInstances > 0 && reg.CountActive() >= s.Config.Defaults.MaxInstances {
			return apperr.New("config_invalid", "max_instances exceeded")
		}
		sessionID, err := naming.GenerateSessionID()
		if err != nil {
			return err
		}
		command, warnings, err := BuildCommand(resolved, cwd, name)
		if err != nil {
			return err
		}
		now := time.Now()
		inst := instance.Instance{
			Name:            name,
			Template:        resolved.Name,
			SessionID:       sessionID,
			Model:           resolved.Model,
			Effort:          resolved.Effort,
			HarnessType:     resolved.HarnessType,
			SystemPrompt:    resolved.SystemPrompt,
			CWD:             cwd,
			Command:         command,
			Shell:           resolved.Shell,
			Env:             resolved.Env,
			Status:          instance.StatusStarting,
			CreatedAt:       now,
			UpdatedAt:       now,
			LastActivityAt:  now,
			FirstPromptSent: false,
		}
		if h, structured := s.harnessFor(inst); structured {
			started, err := h.Start(ctx, inst, command, resolved.SystemPrompt, false)
			if err != nil {
				return err
			}
			inst = started
		} else {
			if err := s.Tmux.NewSession(ctx, sessionID, cwd, shellCommand(inst.Shell, inst.Command), inst.Env); err != nil {
				return err
			}
			inst.Status = instance.StatusIdle
		}
		reg.Put(inst)
		res = SummonResult{Instance: inst, Warnings: warnings}
		return nil
	})
	if err != nil {
		return SummonResult{}, err
	}
	warnings, err := s.sharedCWDWarnings(ctx, res.Instance.Name, cwd)
	if err != nil {
		return SummonResult{}, err
	}
	res.Warnings = append(res.Warnings, warnings...)
	if prompt := strings.TrimSpace(resolved.Prompt); prompt != "" {
		inst, err := s.prompt(ctx, res.Instance.Name, prompt, "", &res.Instance)
		if err != nil {
			return SummonResult{}, err
		}
		res.Instance = inst
	}
	return res, nil
}

// sharedCWDWarnings reports other active instances already pointed at cwd.
func (s Service) sharedCWDWarnings(ctx context.Context, selfName, cwd string) ([]string, error) {
	var warnings []string
	err := s.withRegistry(ctx, func(reg *instance.Registry) error {
		for _, inst := range reg.Active() {
			if inst.Name == selfName || inst.CWD != cwd {
				continue
			}
			warnings = append(warnings, "cwd_shared:"+inst.Name)
		}
		return nil
	})
	return warnings, err
}

func (s Service) Prompt(ctx context.Context, name string, text string, key string) (instance.Instance, error) {
	return s.prompt(ctx, name, text, key, nil)
}

func (s Service) prompt(ctx context.Context, name, text, key string, expected *instance.Instance) (instance.Instance, error) {
	hasText := strings.TrimSpace(text) != ""
	if !hasText && strings.TrimSpace(key) == "" {
		return instance.Instance{}, apperr.New("invalid_arguments", "prompt requires --text or --key")
	}
	var mapped string
	if key != "" {
		var ok bool
		mapped, ok = validKey(key)
		if !ok {
			return instance.Instance{}, apperr.New("invalid_key", fmt.Sprintf("unsupported key %q", key))
		}
	}
	var inst instance.Instance
	var keyErr error
	err := s.withRegistryReconcileOne(ctx, name, func(reg *instance.Registry) error {
		current, ok := reg.Get(name)
		if !ok {
			return apperr.New("instance_not_found", fmt.Sprintf("instance %q not found", name))
		}
		if expected != nil && !sameTurn(*expected, current) {
			return generationChanged(name)
		}
		if current.Ended() {
			return endedError(current)
		}
		inst = current
		if hasText {
			if err := s.sendPrompt(ctx, &inst, text, !inst.FirstPromptSent); err != nil {
				return err
			}
			inst.PromptGeneration = max(inst.PromptGeneration, current.PromptGeneration+1)
		}
		h, structured := s.harnessFor(inst)
		if key != "" {
			if structured {
				if mapped == "C-c" {
					next, err := h.Interrupt(ctx, inst)
					keyErr = err
					if err == nil {
						inst = next
					}
				}
			} else {
				keyErr = s.Tmux.SendKeys(ctx, target(inst.SessionID), mapped)
				if keyErr == nil && !hasText {
					inst.PromptGeneration++
					inst.Status = instance.StatusBusy
					inst.UpdatedAt = time.Now()
					inst.LastActivityAt = inst.UpdatedAt
					inst.BusyConfirmedAt = time.Time{}
				}
			}
		}
		// Save a prompt that was already sent even if the optional key failed.
		reg.Put(inst)
		return nil
	})
	if err != nil {
		return instance.Instance{}, err
	}
	if keyErr != nil {
		return instance.Instance{}, keyErr
	}
	return inst, nil
}

func sameTransport(expected, current instance.Instance) bool {
	return expected.SessionID == current.SessionID && expected.TransportDir == current.TransportDir
}

func sameTurn(expected, current instance.Instance) bool {
	return sameTransport(expected, current) && expected.PromptGeneration == current.PromptGeneration
}

func generationChanged(name string) error {
	return apperr.New("instance_changed", fmt.Sprintf("instance %q changed to a different session or turn", name))
}

func (s Service) Capture(ctx context.Context, name string, opts capture.Options) (instance.Instance, capture.Snapshot, error) {
	return s.capture(ctx, name, opts, nil)
}

func (s Service) capture(ctx context.Context, name string, opts capture.Options, expected *instance.Instance) (instance.Instance, capture.Snapshot, error) {
	inst, err := s.getInstanceForCapture(ctx, name)
	if err != nil {
		return instance.Instance{}, capture.Snapshot{}, err
	}
	if expected != nil && !sameTurn(*expected, inst) {
		return instance.Instance{}, capture.Snapshot{}, generationChanged(name)
	}
	if inst.Status == instance.StatusLost {
		return instance.Instance{}, capture.Snapshot{}, apperr.New("session_not_found", fmt.Sprintf("session for %q not found", name))
	}
	if hs, structured := s.harnessFor(inst); structured {
		if (opts.New || strings.TrimSpace(opts.Since) != "") && opts.History > 0 {
			return instance.Instance{}, capture.Snapshot{}, apperr.New("invalid_arguments", "incremental capture requires --history 0 or an omitted --history")
		}
		if opts.New {
			if strings.TrimSpace(opts.Since) != "" {
				return instance.Instance{}, capture.Snapshot{}, apperr.New("invalid_arguments", "--new cannot be combined with --since")
			}
			opts.Since = inst.ReadCursor
			if opts.Since == "" {
				opts.Since = "0"
			}
		}
		// Raw, an explicit History, a non-empty Since, or New are each already
		// a deliberate ask for event-level detail, so they imply Trace too.
		// Resolved once, here, so every caller of this method gets the same
		// answer regardless of whether it came through the CLI's own --trace
		// flag: a direct Go caller that never touched --trace must not fall
		// back to the old "messages always included" behavior by accident.
		if opts.Raw || opts.History >= 0 || strings.TrimSpace(opts.Since) != "" || opts.New {
			opts.Trace = true
		}
		// An unset history must stay bounded here: a structured capture returns
		// one message per protocol event, so "everything" can be megabytes of
		// JSON for a single turn. Callers opt into that with --history 0.
		// An incremental read is already bounded by how much is new, so capping
		// it would silently drop output the caller will never see again.
		switch {
		case opts.New || strings.TrimSpace(opts.Since) != "":
			opts.History = 0
		case opts.History < 0:
			opts.History = defaultStructuredMessages
		}
		offset, err := offsetForInstance(inst, opts.Since)
		if err != nil {
			return instance.Instance{}, capture.Snapshot{}, err
		}
		opts.Since = offset
		snap, err := hs.Capture(ctx, inst, opts)
		if err != nil {
			return instance.Instance{}, capture.Snapshot{}, err
		}
		// --new persists where this read ended, so the next --new call against
		// this instance picks up from here without the caller tracking a
		// cursor across calls itself.
		nextCursor := bindCursor(inst, &snap)
		inst, err = s.commitStructuredCapture(ctx, inst, expected, opts.New, nextCursor)
		if err != nil {
			return instance.Instance{}, capture.Snapshot{}, err
		}
		return inst, snap, nil
	}
	if opts.New {
		return instance.Instance{}, capture.Snapshot{}, apperr.New("invalid_arguments",
			fmt.Sprintf("--new needs a recorded event stream, which harness %q does not have; use --history to bound the screen instead", inst.HarnessType))
	}
	if strings.TrimSpace(opts.Since) != "" {
		return instance.Instance{}, capture.Snapshot{}, apperr.New("invalid_arguments",
			fmt.Sprintf("--since needs a recorded event stream, which harness %q does not have; use --history to bound the screen instead", inst.HarnessType))
	}
	h := opts.History
	if h < 0 {
		h = s.Config.Defaults.Capture.History
	}
	snap, err := capture.Once(ctx, s.Tmux, target(inst.SessionID), h)
	if err != nil {
		return instance.Instance{}, capture.Snapshot{}, err
	}
	err = s.withRegistryReconcileOne(ctx, name, func(reg *instance.Registry) error {
		current, ok := reg.Get(name)
		if !ok {
			return apperr.New("instance_not_found", fmt.Sprintf("instance %q not found", name))
		}
		if !sameTransport(inst, current) || (expected != nil && !sameTurn(*expected, current)) {
			return generationChanged(name)
		}
		inst = current
		if snap.Dead {
			inst.Status = instance.StatusExited
			inst.PaneTitle = snap.PaneTitle
			inst = markEnded(inst, "process_exited")
			reg.Put(inst)
			return nil
		}
		inst.PaneTitle = snap.PaneTitle
		inst.UpdatedAt = time.Now()
		reg.Put(inst)
		return nil
	})
	if err != nil {
		return instance.Instance{}, capture.Snapshot{}, err
	}
	return inst, snap, nil
}

func offsetForInstance(inst instance.Instance, cursor string) (string, error) {
	if session, offset, ok := strings.Cut(strings.TrimSpace(cursor), ":"); ok {
		if session != inst.SessionID {
			return "", generationChanged(inst.Name)
		}
		return offset, nil
	}
	// Previously issued cursors were bare byte offsets.
	return cursor, nil
}

func bindCursor(inst instance.Instance, snap *capture.Snapshot) string {
	if cursor, ok := snap.Extra["next_cursor"].(string); ok && cursor != "" {
		bound := inst.SessionID + ":" + cursor
		snap.Extra["next_cursor"] = bound
		return bound
	}
	return ""
}

func (s Service) commitStructuredCapture(ctx context.Context, observed instance.Instance, expected *instance.Instance, advance bool, nextCursor string) (instance.Instance, error) {
	name := observed.Name
	var result instance.Instance
	err := s.withRegistryReconcileOne(ctx, name, func(reg *instance.Registry) error {
		current, ok := reg.Get(name)
		if !ok {
			return apperr.New("instance_not_found", fmt.Sprintf("instance %q not found", name))
		}
		if !sameTransport(observed, current) || (expected != nil && !sameTurn(*expected, current)) {
			return generationChanged(name)
		}
		if advance && observed.ReadCursor != current.ReadCursor {
			return apperr.New("instance_changed", fmt.Sprintf("another capture advanced the cursor for %q", name))
		}
		if advance {
			current.ReadCursor = nextCursor
		}
		current.UpdatedAt = time.Now()
		reg.Put(current)
		result = current
		return nil
	})
	return result, err
}

// Transcript reads the complete recorded conversation of a structured
// harness. Unlike Capture it also accepts ended instances, because a
// transport directory is the source of truth for post-run inspection. The
// caller owns the cursor; unlike capture --new, reading a transcript never
// advances a shared per-instance cursor.
func (s Service) Transcript(ctx context.Context, name, since string) (instance.Instance, capture.Snapshot, error) {
	var inst instance.Instance
	err := s.withRegistryReconcileOne(ctx, name, func(reg *instance.Registry) error {
		current, ok := reg.Get(name)
		if !ok {
			return apperr.New("instance_not_found", fmt.Sprintf("instance %q not found", name))
		}
		inst = current
		return nil
	})
	if err != nil {
		return instance.Instance{}, capture.Snapshot{}, err
	}
	hs, structured := s.harnessFor(inst)
	if !structured {
		return instance.Instance{}, capture.Snapshot{}, apperr.New("invalid_arguments",
			fmt.Sprintf("logs needs a structured harness; instance %q uses %s", name, inst.HarnessType))
	}
	offset, err := offsetForInstance(inst, since)
	if err != nil {
		return instance.Instance{}, capture.Snapshot{}, err
	}
	snap, err := hs.Capture(ctx, inst, capture.Options{
		History: 0,
		Scope:   capture.ScopeSession,
		Since:   offset,
		Trace:   true,
		Raw:     true,
	})
	if err != nil {
		return instance.Instance{}, capture.Snapshot{}, err
	}
	bindCursor(inst, &snap)
	return inst, snap, nil
}

// Wait blocks until the agent appears done with its current work.
//
// Reaching the timeout is a normal outcome, not a failure: the caller learns
// through Snapshot.TimedOut that the agent is still working, and the instance
// keeps its busy status. Only a broken instance produces an error.
func (s Service) Wait(ctx context.Context, name string, stableMS, timeoutMS int) (instance.Instance, capture.Snapshot, error) {
	return s.wait(ctx, name, stableMS, timeoutMS, nil)
}

func (s Service) WaitCollect(ctx context.Context, name string, stableMS, timeoutMS int) (instance.Instance, capture.Snapshot, capture.Snapshot, error) {
	inst, waited, err := s.Wait(ctx, name, stableMS, timeoutMS)
	if err != nil || waited.TimedOut {
		return inst, waited, capture.Snapshot{}, err
	}
	inst, collected, err := s.capture(ctx, name, capture.Options{History: -1, Scope: capture.ScopeCurrent}, &inst)
	return inst, waited, collected, err
}

func (s Service) wait(ctx context.Context, name string, stableMS, timeoutMS int, expected *instance.Instance) (instance.Instance, capture.Snapshot, error) {
	started := time.Now()
	inst, err := s.getInstanceForCapture(ctx, name)
	if err != nil {
		return instance.Instance{}, capture.Snapshot{}, err
	}
	if expected != nil && !sameTurn(*expected, inst) {
		return instance.Instance{}, capture.Snapshot{}, generationChanged(name)
	}
	waitCtx, cancel := s.watchTurn(ctx, inst)
	defer cancel(nil)
	if h, structured := s.harnessFor(inst); structured {
		snap, err := h.Wait(waitCtx, inst, time.Duration(timeoutMS)*time.Millisecond)
		if cause := context.Cause(waitCtx); cause != nil {
			return instance.Instance{}, capture.Snapshot{}, cause
		}
		if err != nil {
			if apperr.Code(err) != "capture_timeout" {
				return instance.Instance{}, capture.Snapshot{}, err
			}
			snap = capture.Snapshot{CapturedAt: time.Now(), TimedOut: true}
		}
		snap.ElapsedMS = int(time.Since(started).Milliseconds())
		err = s.withRegistryReconcileOne(ctx, name, func(reg *instance.Registry) error {
			current, ok := reg.Get(name)
			if !ok {
				return apperr.New("instance_not_found", fmt.Sprintf("instance %q not found", name))
			}
			if !sameTurn(inst, current) {
				return generationChanged(name)
			}
			inst = current
			inst.UpdatedAt = time.Now()
			reg.Put(inst)
			return nil
		})
		if err != nil {
			return instance.Instance{}, capture.Snapshot{}, err
		}
		return inst, snap, nil
	}
	if inst.Status == instance.StatusLost {
		return instance.Instance{}, capture.Snapshot{}, apperr.New("session_not_found", fmt.Sprintf("session for %q not found", name))
	}
	// wait is semantically "wait until the agent appears done"; the detection
	// strategy depends on what the configured harness can signal reliably.
	opts := capture.WaitOptions{
		History:     s.Config.Defaults.Capture.History,
		StableMS:    stableMS,
		TimeoutMS:   timeoutMS,
		PollMS:      s.Config.Defaults.Capture.PollMS,
		TitleState:  titleStateFunc(inst.HarnessType),
		SettleUntil: s.settleUntil(inst, stableMS),
	}
	var snap capture.Snapshot
	if opts.TitleState != nil {
		// Title-driven harnesses need no screen scraping at all.
		snap, err = capture.WaitUntilTitleIdle(waitCtx, s.Tmux, target(inst.SessionID), opts)
	} else {
		snap, err = capture.WaitStable(waitCtx, s.Tmux, target(inst.SessionID), opts)
	}
	if cause := context.Cause(waitCtx); cause != nil {
		return instance.Instance{}, capture.Snapshot{}, cause
	}
	if err != nil {
		return instance.Instance{}, capture.Snapshot{}, err
	}
	snap.ElapsedMS = int(time.Since(started).Milliseconds())
	err = s.withRegistryReconcileOne(ctx, name, func(reg *instance.Registry) error {
		current, ok := reg.Get(name)
		if !ok {
			return apperr.New("instance_not_found", fmt.Sprintf("instance %q not found", name))
		}
		if !sameTurn(inst, current) {
			return generationChanged(name)
		}
		inst = current
		if snap.Dead {
			inst.Status = instance.StatusExited
			inst.PaneTitle = snap.PaneTitle
			inst = markEnded(inst, "process_exited")
			reg.Put(inst)
			return nil
		}
		// A timed-out wait observed no completion, so it must not report idle.
		if !snap.TimedOut && (opts.TitleState != nil || stableMS > 0) {
			inst.Status = instance.StatusIdle
		}
		inst.PaneTitle = snap.PaneTitle
		inst.UpdatedAt = time.Now()
		reg.Put(inst)
		return nil
	})
	if err != nil {
		return instance.Instance{}, capture.Snapshot{}, err
	}
	// wait reports completion, never content.
	snap.Content = ""
	snap.Digest = ""
	return inst, snap, nil
}

// A concurrently submitted turn can keep a transport busy after the observed
// turn ended. Stop polling that transport once its registry generation moves.
func (s Service) watchTurn(ctx context.Context, observed instance.Instance) (context.Context, context.CancelCauseFunc) {
	waitCtx, cancel := context.WithCancelCause(ctx)
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-waitCtx.Done():
				return
			case <-ticker.C:
				reg, err := instance.Load(s.Paths.Registry)
				if err != nil {
					cancel(err)
					return
				}
				current, ok := reg.Get(observed.Name)
				if !ok || !sameTurn(observed, current) {
					cancel(generationChanged(observed.Name))
					return
				}
			}
		}
	}()
	return waitCtx, cancel
}

// settleUntil guards against idle signals that still describe the previous turn.
func (s Service) settleUntil(inst instance.Instance, stableMS int) time.Time {
	if inst.Status != instance.StatusBusy {
		return time.Time{}
	}
	// The harness was seen starting this turn, so its signals are current: an
	// idle reading now really is this turn finishing.
	if !inst.BusyConfirmedAt.IsZero() && !inst.BusyConfirmedAt.Before(inst.LastActivityAt) {
		return time.Time{}
	}
	settle := stableMS
	if settle < 0 {
		settle = s.Config.Defaults.Capture.StableMS
	}
	if settle <= 0 {
		return time.Time{}
	}
	last := inst.LastActivityAt
	if last.IsZero() {
		last = inst.UpdatedAt
	}
	if last.IsZero() {
		return time.Time{}
	}
	return last.Add(time.Duration(settle) * time.Millisecond)
}

func (s Service) getInstanceForCapture(ctx context.Context, name string) (instance.Instance, error) {
	var out instance.Instance
	err := s.withRegistryReconcileOne(ctx, name, func(reg *instance.Registry) error {
		inst, err := s.requireActiveInstance(reg, name)
		if err != nil {
			return err
		}
		out = inst
		return nil
	})
	return out, err
}

func (s Service) Halt(ctx context.Context, name string) (instance.Instance, error) {
	return s.HaltWithOptions(ctx, name, false, 5*time.Second)
}

func (s Service) AttachCommand(inst instance.Instance) *exec.Cmd {
	if h, structured := s.harnessFor(inst); structured {
		return h.Attach(inst)
	}
	return s.Tmux.Attach(inst.SessionID)
}

func (s Service) HaltWithOptions(ctx context.Context, name string, immediately bool, timeout time.Duration) (instance.Instance, error) {
	return s.halt(ctx, name, immediately, timeout, nil)
}

func (s Service) halt(ctx context.Context, name string, immediately bool, timeout time.Duration, expected *instance.Instance) (instance.Instance, error) {
	var out instance.Instance
	err := s.withRegistryReconcileOne(ctx, name, func(reg *instance.Registry) error {
		inst, ok := reg.Get(name)
		if !ok {
			return apperr.New("instance_not_found", fmt.Sprintf("instance %q not found", name))
		}
		if expected != nil && !sameTurn(*expected, inst) {
			return generationChanged(name)
		}
		if inst.Ended() {
			// Halting an instance that already stopped is a no-op, not an error:
			// the caller wanted it stopped and it is.
			out = inst
			return nil
		}
		if h, structured := s.harnessFor(inst); structured {
			if err := h.Halt(ctx, inst, immediately, timeout); err != nil {
				return err
			}
		} else {
			exists, err := s.Tmux.HasSession(ctx, inst.SessionID)
			if err != nil {
				return err
			}
			if !exists {
				inst.Status = instance.StatusExited
				inst = markEnded(inst, "process_exited")
				reg.Put(inst)
				out = inst
				return nil
			}
			if immediately {
				if err := s.Tmux.KillSession(ctx, inst.SessionID); err != nil {
					return err
				}
			} else {
				if err := s.haltGracefully(ctx, inst.SessionID, timeout); err != nil {
					return err
				}
			}
		}
		inst.Status = instance.StatusExited
		inst = markEnded(inst, "halted")
		reg.Put(inst)
		out = inst
		return nil
	})
	if err != nil {
		return instance.Instance{}, err
	}
	return out, nil
}

func (s Service) haltGracefully(ctx context.Context, sessionID string, timeout time.Duration) error {
	if err := s.Tmux.SendKeys(ctx, target(sessionID), "C-c"); err != nil {
		return err
	}
	exists, err := s.Tmux.HasSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}

	deadline := time.Now().Add(timeout)
	secondInterruptAt := time.Now().Add(haltSecondInterruptDelay)
	secondSent := false

	for {
		exists, err := s.Tmux.HasSession(ctx, sessionID)
		if err != nil {
			return err
		}
		if !exists {
			return nil
		}
		now := time.Now()
		if !secondSent && !now.Before(secondInterruptAt) {
			if err := s.Tmux.SendKeys(ctx, target(sessionID), "C-c"); err != nil {
				return err
			}
			secondSent = true
			exists, err := s.Tmux.HasSession(ctx, sessionID)
			if err != nil {
				return err
			}
			if !exists {
				return nil
			}
		}
		if !now.Before(deadline) {
			if !secondSent {
				if err := s.Tmux.SendKeys(ctx, target(sessionID), "C-c"); err != nil {
					return err
				}
				secondSent = true
				exists, err := s.Tmux.HasSession(ctx, sessionID)
				if err != nil {
					return err
				}
				if !exists {
					return nil
				}
			}
			break
		}

		wait := haltPollInterval
		if remaining := time.Until(deadline); remaining < wait {
			wait = remaining
		}
		if !secondSent {
			if untilSecond := time.Until(secondInterruptAt); untilSecond > 0 && untilSecond < wait {
				wait = untilSecond
			}
		}
		if wait <= 0 {
			continue
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}

	exists, err = s.Tmux.HasSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if exists {
		return s.Tmux.KillSession(ctx, sessionID)
	}
	return nil
}

func (s Service) reconcileRegistry(ctx context.Context, reg *instance.Registry) error {
	for name, inst := range reg.Instances {
		if inst.Ended() {
			if s.tombstoneExpired(inst) {
				reg.Delete(name)
			}
			continue
		}
		next, err := s.reconcile(ctx, inst)
		if err != nil {
			return err
		}
		reg.Put(s.tombstoneIfEnded(next))
	}
	return nil
}

// reconcileRegistryBestEffort is used by list, which is a diagnostic query and
// should still show healthy instances when one external harness is unavailable.
// The first probe error is returned as a warning to the caller, while the
// registry changes for successful probes are still persisted by WithLocked.
func (s Service) reconcileRegistryBestEffort(ctx context.Context, reg *instance.Registry) error {
	var firstErr error
	for name, inst := range reg.Instances {
		if inst.Ended() {
			if s.tombstoneExpired(inst) {
				reg.Delete(name)
			}
			continue
		}
		next, err := s.reconcile(ctx, inst)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		reg.Put(s.tombstoneIfEnded(next))
	}
	return firstErr
}

// tombstoneIfEnded stamps an instance that reconcile just found dead.
func (s Service) tombstoneIfEnded(inst instance.Instance) instance.Instance {
	if !inst.Ended() {
		return inst
	}
	reason := "process_exited"
	if inst.Status == instance.StatusLost {
		reason = "session_lost"
	}
	return markEnded(inst, reason)
}

// tombstoneExpired keeps the registry from growing without bound. Until the TTL
// passes, a dead instance stays queryable; 0 keeps tombstones forever.
func (s Service) tombstoneExpired(inst instance.Instance) bool {
	ttl := defaultTombstoneTTLMS
	if s.Config.Defaults.Status.TombstoneTTLMS != nil {
		ttl = *s.Config.Defaults.Status.TombstoneTTLMS
	}
	if ttl <= 0 {
		return false
	}
	ended := inst.EndedAt
	if ended.IsZero() {
		ended = inst.UpdatedAt
	}
	if ended.IsZero() {
		return false
	}
	return time.Since(ended) >= time.Duration(ttl)*time.Millisecond
}

func (s Service) reconcileOne(ctx context.Context, reg *instance.Registry, name string) error {
	inst, ok := reg.Get(name)
	if !ok {
		return nil
	}
	if inst.Ended() {
		return nil
	}
	next, err := s.reconcile(ctx, inst)
	if err != nil {
		return err
	}
	reg.Put(s.tombstoneIfEnded(next))
	return nil
}

func (s Service) requireActiveInstance(reg *instance.Registry, name string) (instance.Instance, error) {
	inst, ok := reg.Get(name)
	if !ok {
		return instance.Instance{}, apperr.New("instance_not_found", fmt.Sprintf("instance %q not found", name))
	}
	if inst.Ended() {
		return instance.Instance{}, endedError(inst)
	}
	return inst, nil
}

// endedError explains a dead instance with everything the tombstone recorded,
// so the caller can decide between resummoning and reporting a real failure.
func endedError(inst instance.Instance) error {
	msg := fmt.Sprintf("instance %q is not running", inst.Name)
	if inst.EndReason != "" {
		msg += " (" + inst.EndReason + ")"
	}
	if inst.LastError != "" {
		msg += ": " + firstLine(inst.LastError)
	}
	return apperr.New("process_not_running", msg)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

// markEnded records why an instance stopped. The first reason observed wins:
// a later sweep must not overwrite "halted" with a generic "session_lost".
func markEnded(inst instance.Instance, reason string) instance.Instance {
	if inst.EndedAt.IsZero() {
		inst.EndedAt = time.Now()
	}
	if inst.EndReason == "" {
		inst.EndReason = reason
	}
	inst.UpdatedAt = time.Now()
	return inst
}

func (s Service) sendPrompt(ctx context.Context, inst *instance.Instance, text string, allowSystem bool) error {
	payload := strings.TrimSpace(text)
	if payload == "" {
		return nil
	}
	if h, structured := s.harnessFor(*inst); structured {
		next, err := h.SendPrompt(ctx, *inst, payload)
		if err != nil {
			return err
		}
		*inst = next
		return nil
	}
	systemPrompt := strings.TrimSpace(inst.SystemPrompt)
	if allowSystem && !inst.FirstPromptSent && systemPrompt != "" {
		payload = "[SYSTEM]\n" + systemPrompt + "\n\n[USER]\n" + payload
	}
	if err := s.Tmux.LoadBuffer(ctx, payload); err != nil {
		return err
	}
	if err := s.Tmux.PasteBuffer(ctx, target(inst.SessionID)); err != nil {
		return err
	}
	if err := waitForPromptSubmit(ctx); err != nil {
		return err
	}
	if err := s.Tmux.SendKeys(ctx, target(inst.SessionID), "Enter"); err != nil {
		return err
	}
	inst.FirstPromptSent = true
	inst.Status = instance.StatusBusy
	inst.UpdatedAt = time.Now()
	inst.LastActivityAt = inst.UpdatedAt
	inst.BusyConfirmedAt = time.Time{}
	s.confirmPromptStarted(ctx, inst)
	return nil
}

// confirmPromptStarted waits for a title-signalling harness to react to the
// prompt that was just submitted.
//
// Until the harness flips its title to a busy marker, that title still
// describes the previous turn, and every reader -- wait, inspect, list -- would
// conclude the new work is already finished. Observing the transition once, here,
// makes all later idle readings trustworthy for this turn.
//
// It is deliberately best effort: the prompt has already been delivered, so a
// tmux error or an unresponsive harness must not turn a successful send into a
// failure. Callers fall back to the settle window when no transition was seen.
func (s Service) confirmPromptStarted(ctx context.Context, inst *instance.Instance) {
	titleState := titleStateFunc(inst.HarnessType)
	if titleState == nil {
		return
	}
	budget := s.promptAckTimeout()
	if budget <= 0 {
		return
	}
	poll := time.Duration(s.Config.Defaults.Capture.PollMS) * time.Millisecond
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	deadline := time.Now().Add(budget)
	for {
		info, err := s.Tmux.PaneInfo(ctx, target(inst.SessionID))
		if err != nil {
			logx.Debug("prompt_ack_probe_failed", map[string]any{
				"instance": inst.Name,
				"error":    err.Error(),
			})
			return
		}
		if titleState(info.PaneTitle) == capture.TitleBusy {
			inst.PaneTitle = info.PaneTitle
			inst.BusyConfirmedAt = time.Now()
			return
		}
		if info.Dead || !time.Now().Before(deadline) {
			logx.Debug("prompt_ack_not_observed", map[string]any{
				"instance":   inst.Name,
				"pane_title": info.PaneTitle,
				"dead":       info.Dead,
			})
			return
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s Service) promptAckTimeout() time.Duration {
	ms := defaultPromptAckMS
	if s.Config.Defaults.Status.PromptAckMS != nil {
		ms = *s.Config.Defaults.Status.PromptAckMS
	}
	return time.Duration(ms) * time.Millisecond
}

func waitForPromptSubmit(ctx context.Context) error {
	timer := time.NewTimer(promptSubmitDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s Service) reconcile(ctx context.Context, inst instance.Instance) (instance.Instance, error) {
	if h, structured := s.harnessFor(inst); structured {
		next, err := h.Reconcile(ctx, inst)
		if err != nil {
			logx.Debug("reconcile_structured_failed", map[string]any{
				"instance":     inst.Name,
				"session_id":   inst.SessionID,
				"harness_type": inst.HarnessType,
				"error":        err.Error(),
			})
			return inst, err
		}
		return next, nil
	}
	exists, err := s.Tmux.HasSession(ctx, inst.SessionID)
	if err != nil {
		return inst, err
	}
	if !exists {
		if inst.Status != instance.StatusExited {
			inst.Status = instance.StatusLost
		}
		inst.UpdatedAt = time.Now()
		return inst, nil
	}
	info, err := s.Tmux.PaneInfo(ctx, target(inst.SessionID))
	if err != nil {
		logx.Debug("reconcile_pane_info_failed", map[string]any{
			"instance":   inst.Name,
			"session_id": inst.SessionID,
			"error":      err.Error(),
		})
		return inst, err
	}
	inst.PaneTitle = info.PaneTitle
	if info.Dead {
		inst.Status = instance.StatusExited
	} else if inst.Status == instance.StatusBusy {
		if titleState := titleStateFunc(inst.HarnessType); titleState != nil {
			switch titleState(info.PaneTitle) {
			case capture.TitleIdle:
				// A title read this soon after a prompt still describes the
				// previous turn; keep the instance busy until it can be trusted.
				if !time.Now().Before(s.settleUntil(inst, -1)) {
					inst.Status = instance.StatusIdle
				}
			case capture.TitleBusy, capture.TitleUnknown:
				// Harnesses with title signals should be governed by pane title
				// rather than time-based busy TTL degradation.
			}
		} else if s.busyExpired(inst) {
			inst.Status = instance.StatusIdle
		}
	} else if inst.Status != instance.StatusBusy {
		inst.Status = instance.StatusIdle
	}
	inst.UpdatedAt = time.Now()
	return inst, nil
}

func titleStateFunc(harnessType string) capture.TitleStateFunc {
	switch harnessType {
	case claudeCodeHarnessType:
		return claudeCodeTitleState
	case codexCLIHarnessType:
		return codexCLITitleState
	case geminiCLIHarnessType:
		return geminiCLITitleState
	default:
		return nil
	}
}

func claudeCodeTitleIsIdle(paneTitle string) bool {
	return claudeCodeTitleState(paneTitle) == capture.TitleIdle
}

// claudeCodeTitleState detects agent state from Claude Code's pane_title.
// Known compatible: Claude Code CLI ≥ 1.0 (as of 2026-04).
//   - idle: first significant rune is ✳ (U+2733)
//   - busy: first significant rune is a Braille pattern (U+2800–U+28FF)
//   - unknown: cannot determine (title empty or unrecognized format)
func claudeCodeTitleState(paneTitle string) capture.TitleState {
	trimmed := strings.TrimSpace(paneTitle)
	if trimmed == "" {
		return capture.TitleUnknown
	}
	significant := firstTitleMarkerRunes(trimmed, 4)
	if len(significant) == 0 {
		return capture.TitleUnknown
	}
	for _, r := range significant {
		switch {
		case r == '\u2733':
			return capture.TitleIdle
		case r >= '\u2800' && r <= '\u28ff':
			return capture.TitleBusy
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			return capture.TitleUnknown
		}
	}
	return capture.TitleUnknown
}

func geminiCLITitleIsIdle(paneTitle string) bool {
	return geminiCLITitleState(paneTitle) == capture.TitleIdle
}

func codexCLITitleIsIdle(paneTitle string) bool {
	return codexCLITitleState(paneTitle) == capture.TitleIdle
}

// codexCLITitleState detects agent state from Codex CLI's pane_title.
// Known compatible: Codex CLI ≥ 0.1 (as of 2026-04).
//   - busy: first significant rune is a Braille pattern (U+2800–U+28FF)
//   - idle: first significant rune is anything else (Codex shows a static prompt)
//   - unknown: title is empty or has no significant runes
func codexCLITitleState(paneTitle string) capture.TitleState {
	trimmed := strings.TrimSpace(paneTitle)
	if trimmed == "" {
		return capture.TitleUnknown
	}
	significant := firstTitleMarkerRunes(trimmed, 1)
	if len(significant) == 0 {
		return capture.TitleUnknown
	}
	if r := significant[0]; r >= '\u2800' && r <= '\u28ff' {
		return capture.TitleBusy
	}
	return capture.TitleIdle
}

// geminiCLITitleState detects agent state from Gemini CLI's pane_title.
// Known compatible: Gemini CLI ≥ 0.1 (as of 2026-04).
//   - idle: first significant rune is ◇ (U+25C7)
//   - busy: first significant rune is ✦ (U+2726)
//   - unknown: cannot determine (title empty or unrecognized format)
func geminiCLITitleState(paneTitle string) capture.TitleState {
	trimmed := strings.TrimSpace(paneTitle)
	if trimmed == "" {
		return capture.TitleUnknown
	}
	significant := firstTitleMarkerRunes(trimmed, 4)
	if len(significant) == 0 {
		return capture.TitleUnknown
	}
	for _, r := range significant {
		switch {
		case r == '\u25c7':
			return capture.TitleIdle
		case r == '\u2726':
			return capture.TitleBusy
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			return capture.TitleUnknown
		}
	}
	return capture.TitleUnknown
}

// firstTitleMarkerRunes extracts up to limit significant runes from a pane title,
// skipping structural formatting characters commonly used by harness CLIs:
// brackets, parentheses, braces, angle brackets, colons, dashes, pipes, and whitespace.
// These characters wrap status indicators (e.g. "[model] ✳ task") but are not
// themselves state markers.
func firstTitleMarkerRunes(s string, limit int) []rune {
	if limit <= 0 {
		return nil
	}
	var out []rune
	for _, r := range []rune(s) {
		if unicode.IsSpace(r) {
			continue
		}
		switch r {
		case '[', ']', '(', ')', '{', '}', '<', '>', ':', '-', '|':
			continue
		}
		out = append(out, r)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func firstNonBlank(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func (s Service) busyExpired(inst instance.Instance) bool {
	if inst.Status != instance.StatusBusy {
		return false
	}
	if s.Config.Defaults.Status.BusyTTLMS == nil {
		return false
	}
	if *s.Config.Defaults.Status.BusyTTLMS == 0 {
		return false
	}
	last := inst.LastActivityAt
	if last.IsZero() {
		last = inst.UpdatedAt
	}
	return time.Since(last) >= time.Duration(*s.Config.Defaults.Status.BusyTTLMS)*time.Millisecond
}

func target(sessionID string) string {
	return sessionID + ":0.0"
}

func shellCommand(shell, command string) string {
	if shell == "" {
		shell = "/bin/bash -lc"
	}
	return shell + " " + quote(command)
}

func quote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", "'\"'\"'") + "'"
}

// BuildCommand turns a template's command into the argv a harness is actually
// launched with: placeholders expanded, and the role's model and effort added in
// whatever spelling this harness understands.
//
// Injection is what makes `model:` and `effort:` mean something on their own. It
// used to be that only a `$MODEL` placeholder had any effect, so a template that
// named a model without one silently ran the CLI's default -- a role that looked
// configured and was not.
func BuildCommand(resolved config.ResolvedTemplate, cwd, instanceName string) (string, []string, error) {
	if harnessarg.IsStream(resolved.HarnessType) {
		if resolved.HarnessType == harnessarg.Cursor {
			if err := harnessarg.ValidateCursorEnv(resolved.Env); err != nil {
				return "", nil, err
			}
		}
		args, err := harnessarg.StreamArgs(resolved.Command)
		if err != nil {
			return "", nil, err
		}
		args, warnings, err := harnessarg.ApplyStreamOptions(resolved.HarnessType, args, resolved.Model, resolved.Effort, func(arg string) string {
			return expandCommand(arg, resolved.HarnessType, strings.TrimSpace(resolved.Model), strings.TrimSpace(resolved.Effort), cwd, instanceName, resolved.Name)
		})
		return harnessarg.FormatStreamCommand(args), warnings, err
	}
	extra, err := harnessarg.Flags(resolved.HarnessType, resolved.Command, resolved.Model, resolved.Effort)
	if err != nil {
		return "", nil, err
	}
	command := strings.TrimSpace(resolved.Command)
	if len(extra) > 0 {
		command += " " + strings.Join(extra, " ")
	}
	return expandCommand(command, resolved.HarnessType, resolved.Model, resolved.Effort, cwd, instanceName, resolved.Name), nil, nil
}

func expandCommand(command, harnessType, model, effort, cwd, instanceName, templateName string) string {
	// $EFFORT expands to the harness's own spelling, so a hand-placed
	// placeholder and an injected flag carry the same value.
	effortValue := effort
	if mapped, ok := harnessarg.EffortValue(harnessType, effort); ok {
		effortValue = mapped
	}
	r := strings.NewReplacer(
		"$MODEL", model,
		"$EFFORT", effortValue,
		"$CWD", cwd,
		"$INSTANCE", instanceName,
		"$TEMPLATE", templateName,
	)
	return r.Replace(command)
}

func validKey(key string) (string, bool) {
	switch key {
	case "Enter":
		return "Enter", true
	case "C-c":
		return "C-c", true
	case "Escape":
		return "Escape", true
	case "Up":
		return "Up", true
	case "Down":
		return "Down", true
	case "Tab":
		return "Tab", true
	default:
		return "", false
	}
}
