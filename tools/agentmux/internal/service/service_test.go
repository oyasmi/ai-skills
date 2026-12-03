package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/apperr"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/capture"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/config"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/execjsonctl"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/harnessarg"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/instance"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/ndjsonctl"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/rpcctl"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/tmuxctl"
)

type fakeTmux struct {
	sessions             map[string]bool
	hasSessionErr        error
	captureContent       string
	captureCalls         int
	captureSnapshotCalls int
	hasSessionCalls      []string
	paneInfoCalls        []string
	paneInfo             tmuxctl.PaneInfo
	paneTitles           []string
	paneTitleFor         map[string]string
	loads                []string
	sendKeys             []string
	killed               []string
	sendKeysHook         func(*fakeTmux, string, []string)
	mu                   sync.Mutex
}

func (f *fakeTmux) HasSession(_ context.Context, sessionID string) (bool, error) {
	f.hasSessionCalls = append(f.hasSessionCalls, sessionID)
	if f.hasSessionErr != nil {
		return false, f.hasSessionErr
	}
	return f.sessions[sessionID], nil
}

func (f *fakeTmux) NewSession(_ context.Context, sessionID, _ string, _ string, _ map[string]string) error {
	f.sessions[sessionID] = true
	return nil
}

func (f *fakeTmux) KillSession(_ context.Context, sessionID string) error {
	f.killed = append(f.killed, sessionID)
	delete(f.sessions, sessionID)
	return nil
}

func (f *fakeTmux) CapturePane(context.Context, string, int) (string, error) {
	f.captureCalls++
	return f.captureContent, nil
}

func (f *fakeTmux) CaptureSnapshot(context.Context, string, int) (tmuxctl.CaptureSnapshot, error) {
	f.captureSnapshotCalls++
	return tmuxctl.CaptureSnapshot{
		Content: f.captureContent,
		Info:    f.nextPaneInfo(),
	}, nil
}

// nextPaneInfo replays paneTitles one call at a time, holding on the last one,
// so a test can script a harness going busy and then idle.
func (f *fakeTmux) nextPaneInfo() tmuxctl.PaneInfo {
	info := f.paneInfo
	if len(f.paneTitles) == 0 {
		return info
	}
	info.PaneTitle = f.paneTitles[0]
	if len(f.paneTitles) > 1 {
		f.paneTitles = f.paneTitles[1:]
	}
	return info
}

func (f *fakeTmux) LoadBuffer(_ context.Context, data string) error {
	f.loads = append(f.loads, data)
	return nil
}

func (f *fakeTmux) PasteBuffer(context.Context, string) error {
	return nil
}

func (f *fakeTmux) SendKeys(_ context.Context, _ string, keys ...string) error {
	f.sendKeys = append(f.sendKeys, keys...)
	if f.sendKeysHook != nil {
		f.sendKeysHook(f, "", keys)
	}
	return nil
}

func (f *fakeTmux) Attach(string) *exec.Cmd {
	return nil
}

func (f *fakeTmux) PaneInfo(_ context.Context, target string) (tmuxctl.PaneInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paneInfoCalls = append(f.paneInfoCalls, target)
	if title, ok := f.paneTitleFor[target]; ok {
		info := f.paneInfo
		info.PaneTitle = title
		return info, nil
	}
	return f.nextPaneInfo(), nil
}

func TestListPrunesMissingSessions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
	})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"live": {
				Name:      "live",
				SessionID: "live-session",
				Status:    instance.StatusIdle,
				UpdatedAt: now,
			},
			"stale": {
				Name:      "stale",
				SessionID: "stale-session",
				Status:    instance.StatusIdle,
				UpdatedAt: now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	items, err := svc.List(ctx, false)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 live instance, got %d", len(items))
	}
	if items[0].Name != "live" {
		t.Fatalf("expected live instance to remain, got %q", items[0].Name)
	}

	saved, err := instance.Load(registryPath)
	if err != nil {
		t.Fatalf("reload registry: %v", err)
	}
	// The record survives as a tombstone: an orchestrator that comes back to a
	// worker must be able to tell a dead instance from a mistyped name.
	stale, ok := saved.Get("stale")
	if !ok {
		t.Fatal("a lost instance must be kept as a tombstone")
	}
	if stale.Status != instance.StatusLost || stale.EndReason != "session_lost" {
		t.Fatalf("unexpected tombstone: status=%s reason=%q", stale.Status, stale.EndReason)
	}
	if stale.EndedAt.IsZero() {
		t.Fatal("expected the tombstone to record when the instance ended")
	}

	withEnded, err := svc.List(ctx, true)
	if err != nil {
		t.Fatalf("list --all: %v", err)
	}
	if len(withEnded) != 2 {
		t.Fatalf("list --all must show tombstones, got %d instances", len(withEnded))
	}
}

func TestListPreservesRegistryWhenTmuxProbeFails(t *testing.T) {
	t.Parallel()

	probeErr := apperr.New("tmux_unavailable", "tmux executable is unavailable")
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions:      map[string]bool{"live-session": true},
		hasSessionErr: probeErr,
	})
	reg := instance.Registry{Instances: map[string]instance.Instance{
		"live": {
			Name:      "live",
			SessionID: "live-session",
			Status:    instance.StatusIdle,
			UpdatedAt: time.Now().UTC(),
		},
	}}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	if _, err := svc.List(context.Background(), false); err == nil || apperr.Code(err) != "tmux_unavailable" {
		t.Fatalf("expected tmux_unavailable, got %v", err)
	}
	saved, err := instance.Load(registryPath)
	if err != nil {
		t.Fatalf("reload registry: %v", err)
	}
	if _, ok := saved.Get("live"); !ok {
		t.Fatal("a probe failure must not prune a potentially live instance")
	}
}

func TestSummonIgnoresStaleInstancesForLimit(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{sessions: map[string]bool{}})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"stale": {
				Name:      "stale",
				SessionID: "stale-session",
				Status:    instance.StatusIdle,
				UpdatedAt: now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	res, err := svc.Summon(ctx, SummonInput{TemplateName: "worker", Name: "fresh"})
	if err != nil {
		t.Fatalf("summon: %v", err)
	}
	if res.Instance.Name != "fresh" {
		t.Fatalf("expected fresh instance, got %q", res.Instance.Name)
	}

	saved, err := instance.Load(registryPath)
	if err != nil {
		t.Fatalf("reload registry: %v", err)
	}
	if saved.CountActive() != 1 {
		t.Fatalf("expected only the fresh instance to be active, got %d", saved.CountActive())
	}
	stale, ok := saved.Get("stale")
	if !ok {
		t.Fatal("the stale instance must survive as a tombstone")
	}
	if !stale.Ended() {
		t.Fatalf("expected the stale instance to be marked ended, got %s", stale.Status)
	}
}

func TestInspectDowngradesExpiredBusyToIdle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
	})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:           "worker",
				SessionID:      "live-session",
				Status:         instance.StatusBusy,
				LastActivityAt: now.Add(-11 * time.Second),
				UpdatedAt:      now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inst.Status != instance.StatusIdle {
		t.Fatalf("expected idle after busy ttl expiry, got %s", inst.Status)
	}
}

func TestInspectKeepsBusyBeforeTTLExpires(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
	})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:           "worker",
				SessionID:      "live-session",
				Status:         instance.StatusBusy,
				LastActivityAt: now.Add(-2 * time.Second),
				UpdatedAt:      now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("expected busy before ttl expiry, got %s", inst.Status)
	}
}

func TestInspectKeepsBusyWhenBusyTTLIsZero(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
	})
	zero := 0
	svc.Config.Defaults.Status.BusyTTLMS = &zero
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:           "worker",
				SessionID:      "live-session",
				Status:         instance.StatusBusy,
				LastActivityAt: now.Add(-5 * time.Minute),
				UpdatedAt:      now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("expected busy when ttl is zero, got %s", inst.Status)
	}
}

func TestInspectClaudeCodeBusyTurnsIdleWhenPaneTitleShowsIdle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
		paneInfo: tmuxctl.PaneInfo{PaneTitle: "✳ Ready"},
	})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:           "worker",
				SessionID:      "live-session",
				Status:         instance.StatusBusy,
				HarnessType:    "claude-code",
				LastActivityAt: now.Add(-2 * time.Second),
				UpdatedAt:      now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inst.Status != instance.StatusIdle {
		t.Fatalf("expected idle from pane title, got %s", inst.Status)
	}
	if inst.PaneTitle != "✳ Ready" {
		t.Fatalf("expected pane title to persist, got %q", inst.PaneTitle)
	}
}

func TestInspectClaudeCodeBusyStaysBusyWhenPaneTitleShowsSpinner(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
		paneInfo: tmuxctl.PaneInfo{PaneTitle: "⠋ Thinking"},
	})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:           "worker",
				SessionID:      "live-session",
				Status:         instance.StatusBusy,
				HarnessType:    "claude-code",
				LastActivityAt: now.Add(-2 * time.Second),
				UpdatedAt:      now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("expected busy before ttl expiry, got %s", inst.Status)
	}
	if inst.PaneTitle != "⠋ Thinking" {
		t.Fatalf("expected pane title to persist, got %q", inst.PaneTitle)
	}
}

func TestInspectClaudeCodeIgnoresExpiredTTLWhenPaneTitleShowsSpinner(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
		paneInfo: tmuxctl.PaneInfo{PaneTitle: "⠋ Thinking"},
	})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:           "worker",
				SessionID:      "live-session",
				Status:         instance.StatusBusy,
				HarnessType:    "claude-code",
				LastActivityAt: now.Add(-2 * time.Minute),
				UpdatedAt:      now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("expected busy despite expired ttl, got %s", inst.Status)
	}
}

func TestInspectClaudeCodeIgnoresExpiredTTLWhenPaneTitleIsUnknown(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
		paneInfo: tmuxctl.PaneInfo{PaneTitle: "Working on task"},
	})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:           "worker",
				SessionID:      "live-session",
				Status:         instance.StatusBusy,
				HarnessType:    "claude-code",
				LastActivityAt: now.Add(-2 * time.Minute),
				UpdatedAt:      now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("expected busy despite expired ttl and unknown title, got %s", inst.Status)
	}
}

func TestInspectCodexCLIBusyTurnsIdleWhenPaneTitleShowsText(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
		paneInfo: tmuxctl.PaneInfo{PaneTitle: "Ready 123"},
	})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:           "worker",
				SessionID:      "live-session",
				Status:         instance.StatusBusy,
				HarnessType:    "codex-cli",
				LastActivityAt: now.Add(-2 * time.Second),
				UpdatedAt:      now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inst.Status != instance.StatusIdle {
		t.Fatalf("expected idle from pane title, got %s", inst.Status)
	}
	if inst.PaneTitle != "Ready 123" {
		t.Fatalf("expected pane title to persist, got %q", inst.PaneTitle)
	}
}

func TestInspectCodexCLIBusyStaysBusyWhenPaneTitleShowsSpinner(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
		paneInfo: tmuxctl.PaneInfo{PaneTitle: "⠋ Thinking"},
	})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:           "worker",
				SessionID:      "live-session",
				Status:         instance.StatusBusy,
				HarnessType:    "codex-cli",
				LastActivityAt: now.Add(-2 * time.Minute),
				UpdatedAt:      now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("expected busy despite expired ttl, got %s", inst.Status)
	}
	if inst.PaneTitle != "⠋ Thinking" {
		t.Fatalf("expected pane title to persist, got %q", inst.PaneTitle)
	}
}

func TestInspectGeminiCLIBusyTurnsIdleWhenPaneTitleShowsIdle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
		paneInfo: tmuxctl.PaneInfo{PaneTitle: "◇ Ready"},
	})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:           "worker",
				SessionID:      "live-session",
				Status:         instance.StatusBusy,
				HarnessType:    "gemini-cli",
				LastActivityAt: now.Add(-2 * time.Second),
				UpdatedAt:      now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inst.Status != instance.StatusIdle {
		t.Fatalf("expected idle from pane title, got %s", inst.Status)
	}
	if inst.PaneTitle != "◇ Ready" {
		t.Fatalf("expected pane title to persist, got %q", inst.PaneTitle)
	}
}

func TestInspectGeminiCLIBusyStaysBusyWhenPaneTitleShowsBusyMarker(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
		paneInfo: tmuxctl.PaneInfo{PaneTitle: "✦ Working…"},
	})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:           "worker",
				SessionID:      "live-session",
				Status:         instance.StatusBusy,
				HarnessType:    "gemini-cli",
				LastActivityAt: now.Add(-2 * time.Second),
				UpdatedAt:      now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("expected busy before ttl expiry, got %s", inst.Status)
	}
	if inst.PaneTitle != "✦ Working…" {
		t.Fatalf("expected pane title to persist, got %q", inst.PaneTitle)
	}
}

func TestInspectGeminiCLIIgnoresExpiredTTLWhenPaneTitleShowsBusyMarker(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
		paneInfo: tmuxctl.PaneInfo{PaneTitle: "✦ Working…"},
	})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:           "worker",
				SessionID:      "live-session",
				Status:         instance.StatusBusy,
				HarnessType:    "gemini-cli",
				LastActivityAt: now.Add(-2 * time.Minute),
				UpdatedAt:      now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("expected busy despite expired ttl, got %s", inst.Status)
	}
}

func TestInspectGeminiCLIIgnoresExpiredTTLWhenPaneTitleIsUnknown(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
		paneInfo: tmuxctl.PaneInfo{PaneTitle: "Working on task"},
	})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:           "worker",
				SessionID:      "live-session",
				Status:         instance.StatusBusy,
				HarnessType:    "gemini-cli",
				LastActivityAt: now.Add(-2 * time.Minute),
				UpdatedAt:      now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("expected busy despite expired ttl and unknown title, got %s", inst.Status)
	}
}

func TestInspectUnknownHarnessStillUsesTTLInsteadOfPaneTitle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{
		sessions: map[string]bool{"live-session": true},
		paneInfo: tmuxctl.PaneInfo{PaneTitle: "✳ Ready"},
	})
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:           "worker",
				SessionID:      "live-session",
				Status:         instance.StatusBusy,
				HarnessType:    "unknown",
				LastActivityAt: now.Add(-2 * time.Second),
				UpdatedAt:      now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("expected busy when harness is unknown, got %s", inst.Status)
	}
}

func TestClaudeCodeTitleIsIdleSupportsWrappedMarker(t *testing.T) {
	t.Parallel()

	if !claudeCodeTitleIsIdle(" [ ✳ ] Ready") {
		t.Fatalf("expected wrapped idle marker to be accepted")
	}
}

func TestClaudeCodeTitleIsIdleRejectsSpinnerMarker(t *testing.T) {
	t.Parallel()

	if claudeCodeTitleIsIdle(" (⠋) Thinking") {
		t.Fatalf("expected spinner marker to stay non-idle")
	}
}

func TestGeminiCLITitleIsIdleSupportsWrappedMarker(t *testing.T) {
	t.Parallel()

	if !geminiCLITitleIsIdle(" [ ◇ ] Ready") {
		t.Fatalf("expected wrapped idle marker to be accepted")
	}
}

func TestCodexCLITitleIsIdleSupportsWrappedText(t *testing.T) {
	t.Parallel()

	if !codexCLITitleIsIdle(" [ Ready42 ]") {
		t.Fatalf("expected wrapped text to be treated as idle")
	}
}

func TestCodexCLITitleIsIdleRejectsSpinnerMarker(t *testing.T) {
	t.Parallel()

	if codexCLITitleIsIdle(" (⠋) Thinking") {
		t.Fatalf("expected spinner marker to stay non-idle")
	}
}

func TestGeminiCLITitleIsIdleRejectsBusyMarker(t *testing.T) {
	t.Parallel()

	if geminiCLITitleIsIdle(" (✦) Working…") {
		t.Fatalf("expected busy marker to stay non-idle")
	}
}

func TestSummonReuseReturnsReusedAndSendsPrompt(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{sessions: map[string]bool{"live-session": true}}
	svc, registryPath := newTestService(t, tmux)
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker-a": {
				Name:            "worker-a",
				Template:        "worker",
				SessionID:       "live-session",
				Status:          instance.StatusIdle,
				UpdatedAt:       now,
				LastActivityAt:  now,
				FirstPromptSent: true,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	res, err := svc.Summon(ctx, SummonInput{TemplateName: "worker", Name: "worker-a", Prompt: strPtr("continue")})
	if err != nil {
		t.Fatalf("summon: %v", err)
	}
	if !res.Reused {
		t.Fatalf("expected reused result")
	}
	if len(tmux.loads) != 1 || tmux.loads[0] != "continue" {
		t.Fatalf("expected prompt to be sent on reuse, got %v", tmux.loads)
	}
}

// Agentmux isolates agent processes, not files: two writers sharing a
// checkout will race on the same working tree and Git state, so summoning
// into an already-occupied cwd must be flagged, though not refused.
func TestSummonWarnsOnSharedCWD(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{sessions: map[string]bool{"live-session": true}}
	svc, registryPath := newTestService(t, tmux)
	svc.Config.Defaults.MaxInstances = 0
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker-a": {
				Name:            "worker-a",
				Template:        "worker",
				SessionID:       "live-session",
				CWD:             svc.Config.Templates["worker"].CWD,
				Status:          instance.StatusIdle,
				UpdatedAt:       now,
				LastActivityAt:  now,
				FirstPromptSent: true,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	res, err := svc.Summon(ctx, SummonInput{TemplateName: "worker", Name: "worker-b"})
	if err != nil {
		t.Fatalf("summon: %v", err)
	}
	if len(res.Warnings) != 1 || res.Warnings[0] != "cwd_shared:worker-a" {
		t.Fatalf("expected a cwd_shared warning naming worker-a, got %v", res.Warnings)
	}

	// A tombstone sharing the cwd is not a live conflict.
	if _, err := svc.HaltWithOptions(ctx, "worker-a", true, 0); err != nil {
		t.Fatalf("halt worker-a: %v", err)
	}
	if _, err := svc.HaltWithOptions(ctx, "worker-b", true, 0); err != nil {
		t.Fatalf("halt worker-b: %v", err)
	}
	res, err = svc.Summon(ctx, SummonInput{TemplateName: "worker", Name: "worker-c"})
	if err != nil {
		t.Fatalf("summon after halt: %v", err)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("expected no warnings once the other instances are stopped, got %v", res.Warnings)
	}
}

func TestSummonRejectsReuseAcrossTemplates(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{sessions: map[string]bool{"live-session": true}}
	svc, registryPath := newTestService(t, tmux)
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker-a": {
				Name:      "worker-a",
				Template:  "other-template",
				SessionID: "live-session",
				Status:    instance.StatusIdle,
				UpdatedAt: now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	_, err := svc.Summon(ctx, SummonInput{TemplateName: "worker", Name: "worker-a"})
	if err == nil || !strings.Contains(err.Error(), "already exists with template") {
		t.Fatalf("unexpected error: %v", err)
	}
	if code := apperr.Code(err); code != "instance_template_mismatch" {
		t.Fatalf("unexpected error code: %s", code)
	}
}

// A role's model and effort must reach the harness without the template author
// having to know where the flag goes. Before injection existed, a template that
// named a model without a $MODEL placeholder ran the CLI's default while every
// command still reported the configured model.
func TestBuildCommandInjectsModelAndEffortPerHarness(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		harnessType string
		command     string
		model       string
		effort      string
		want        string
	}{
		{
			name:        "claude ndjson takes --model and --effort",
			harnessType: ndjsonctl.HarnessType,
			command:     "claude --dangerously-skip-permissions",
			model:       "opus",
			effort:      "max",
			want:        "claude --dangerously-skip-permissions --model 'opus' --effort max",
		},
		{
			name:        "claude clamps a level it does not have",
			harnessType: claudeCodeHarnessType,
			command:     "claude",
			effort:      "minimal",
			want:        "claude --effort low",
		},
		{
			name:        "codex effort is a config override, not a flag",
			harnessType: execjsonctl.HarnessType,
			command:     "codex exec --sandbox read-only --skip-git-repo-check",
			model:       "gpt-5.6-luna",
			effort:      "xhigh",
			want:        "codex exec --sandbox read-only --skip-git-repo-check --model 'gpt-5.6-luna' -c model_reasoning_effort=xhigh",
		},
		{
			name:        "codex spells off as none",
			harnessType: execjsonctl.HarnessType,
			command:     "codex exec",
			effort:      "off",
			want:        "codex exec -c model_reasoning_effort=none",
		},
		{
			name:        "pi calls it --thinking",
			harnessType: rpcctl.HarnessType,
			command:     "pi",
			model:       "zai-coding-cn/glm-5.2",
			effort:      "high",
			want:        "pi --model 'zai-coding-cn/glm-5.2' --thinking high",
		},
		{
			name:        "a hand-written flag wins over injection",
			harnessType: ndjsonctl.HarnessType,
			command:     "claude --model haiku --effort low",
			model:       "opus",
			effort:      "max",
			want:        "claude --model haiku --effort low",
		},
		{
			name:        "a $MODEL placeholder is honored where it sits",
			harnessType: ndjsonctl.HarnessType,
			command:     "claude --model $MODEL --verbose",
			model:       "sonnet",
			effort:      "high",
			want:        "claude --model sonnet --verbose --effort high",
		},
		{
			name:        "a $EFFORT placeholder is honored where it sits",
			harnessType: rpcctl.HarnessType,
			command:     "pi --thinking $EFFORT",
			effort:      "max",
			want:        "pi --thinking max",
		},
		{
			name:        "pi thinking folded into the model pattern is left alone",
			harnessType: rpcctl.HarnessType,
			command:     "pi",
			model:       "zai-coding-cn/glm-5.2:high",
			effort:      "max",
			want:        "pi --model 'zai-coding-cn/glm-5.2:high'",
		},
		{
			name:        "a codex config override already in the command wins",
			harnessType: execjsonctl.HarnessType,
			command:     "codex exec -c model_reasoning_effort=medium",
			effort:      "max",
			want:        "codex exec -c model_reasoning_effort=medium",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := BuildCommand(config.ResolvedTemplate{
				Name:        "role",
				Command:     tc.command,
				Model:       tc.model,
				Effort:      tc.effort,
				HarnessType: tc.harnessType,
			}, "/tmp/work", "role-a")
			if err != nil {
				t.Fatalf("buildCommand: %v", err)
			}
			if got != tc.want {
				t.Fatalf("command mismatch\n got: %s\nwant: %s", got, tc.want)
			}
		})
	}
}

// An injected effort has to survive codex exec's command-prefix validation,
// which rejects flags it does not recognise. Building the command in the
// service and validating it in the controller are far enough apart that only an
// end-to-end assertion catches a mismatch.
func TestInjectedCodexEffortPassesExecJSONCommandValidation(t *testing.T) {
	t.Parallel()

	command, _, err := BuildCommand(config.ResolvedTemplate{
		Name:        "reviewer",
		Command:     "codex exec --sandbox read-only --skip-git-repo-check",
		Model:       "gpt-5.6-luna",
		Effort:      "max",
		HarnessType: execjsonctl.HarnessType,
	}, "/tmp/work", "reviewer-a")
	if err != nil {
		t.Fatalf("buildCommand: %v", err)
	}
	if err := execjsonctl.ValidateCommand(command); err != nil {
		t.Fatalf("codex rejected its own injected flags: %v", err)
	}
}

// A harness agentmux has no flag table for cannot honor a role's strength. The
// error names the escape hatch instead of leaving the setting silently inert.
func TestSummonRejectsModelOnAHarnessWithNoKnownFlag(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, _ := newTestService(t, &fakeTmux{sessions: map[string]bool{}})
	svc.Config.Templates["exotic"] = config.Template{
		Command:     "some-agent --run",
		HarnessType: "some-agent",
		Model:       "whatever",
		CWD:         svc.Config.Defaults.CWD,
	}

	_, err := svc.Summon(ctx, SummonInput{TemplateName: "exotic", Name: "exotic-a"})
	if err == nil {
		t.Fatal("expected a model on an unknown harness to be rejected")
	}
	if code := apperr.Code(err); code != "invalid_arguments" {
		t.Fatalf("expected invalid_arguments, got %s", code)
	}
	if !strings.Contains(err.Error(), "$MODEL") {
		t.Fatalf("error must point at the escape hatch, got: %v", err)
	}
}

// gemini has a model flag but no thinking knob, so a role must not be able to
// ask it for one and believe it happened.
func TestSummonRejectsEffortOnAHarnessThatCannotThinkHarder(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, _ := newTestService(t, &fakeTmux{sessions: map[string]bool{}})
	svc.Config.Templates["gemini"] = config.Template{
		Command:     "gemini",
		HarnessType: geminiCLIHarnessType,
		Effort:      "high",
		CWD:         svc.Config.Defaults.CWD,
	}

	_, err := svc.Summon(ctx, SummonInput{TemplateName: "gemini", Name: "gemini-a"})
	if err == nil {
		t.Fatal("expected effort on gemini-cli to be rejected")
	}
	if code := apperr.Code(err); code != "invalid_arguments" {
		t.Fatalf("expected invalid_arguments, got %s", code)
	}
}

// Every harness this binary can drive must be in the flag table; otherwise a
// role pointed at it silently loses its model and effort.
func TestEveryHarnessTypeHasAModelAndEffortMapping(t *testing.T) {
	t.Parallel()

	for _, harnessType := range HarnessTypes() {
		if !harnessarg.SupportsModel(harnessType) {
			t.Errorf("harness %q has no model mapping", harnessType)
		}
		// gemini-cli genuinely has no thinking knob; every other harness does.
		if harnessType == geminiCLIHarnessType {
			continue
		}
		for _, level := range harnessarg.Levels() {
			if _, ok := harnessarg.EffortValue(harnessType, level); !ok {
				t.Errorf("harness %q cannot express effort %q", harnessType, level)
			}
		}
	}
}

func TestInspectReconcilesOnlyTargetInstance(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{sessions: map[string]bool{"live-session": true}}
	svc, registryPath := newTestService(t, tmux)
	now := time.Now().UTC()
	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			"worker": {
				Name:      "worker",
				SessionID: "live-session",
				Status:    instance.StatusIdle,
				UpdatedAt: now,
			},
			"other": {
				Name:      "other",
				SessionID: "other-session",
				Status:    instance.StatusIdle,
				UpdatedAt: now,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	_, err := svc.Inspect(ctx, "worker")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if got := strings.Join(tmux.hasSessionCalls, ","); got != "live-session" {
		t.Fatalf("expected only target session to be reconciled, got %q", got)
	}

	saved, err := instance.Load(registryPath)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	if _, ok := saved.Get("other"); !ok {
		t.Fatalf("expected unrelated instance to remain untouched")
	}
}

func TestPromptSendsTextAndSubmit(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{sessions: map[string]bool{"live-session": true}}
	svc, registryPath := newTestService(t, tmux)
	saveRunningInstance(t, registryPath, "worker", "live-session", instance.StatusIdle, true, time.Now().UTC())

	inst, err := svc.Prompt(ctx, "worker", "fix it", "")
	if err != nil {
		t.Fatalf("prompt: %v", err)
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("expected busy status, got %s", inst.Status)
	}
	if len(tmux.loads) != 1 || tmux.loads[0] != "fix it" {
		t.Fatalf("unexpected load buffer calls: %v", tmux.loads)
	}
	if got := strings.Join(tmux.sendKeys, ","); got != "Enter" {
		t.Fatalf("unexpected send keys: %s", got)
	}
}

func TestPromptRejectsInvalidKey(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, registryPath := newTestService(t, &fakeTmux{sessions: map[string]bool{"live-session": true}})
	saveRunningInstance(t, registryPath, "worker", "live-session", instance.StatusIdle, true, time.Now().UTC())

	_, err := svc.Prompt(ctx, "worker", "", "BadKey")
	if err == nil || !strings.Contains(err.Error(), "unsupported key") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCaptureStableMarksIdleAndReturnsContent(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{
		sessions:       map[string]bool{"live-session": true},
		captureContent: "screen output",
		paneInfo:       tmuxctl.PaneInfo{Width: 80, Height: 24},
	}
	svc, registryPath := newTestService(t, tmux)
	svc.Config.Defaults.Capture.PollMS = 1
	saveRunningInstance(t, registryPath, "worker", "live-session", instance.StatusBusy, true, time.Now().UTC().Add(-2*time.Second))

	inst, snap, err := svc.Capture(ctx, "worker", capture.Options{History: 10, Scope: capture.ScopeCurrent})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("expected busy, got %s", inst.Status)
	}
	if snap.Content != "screen output" {
		t.Fatalf("unexpected content: %q", snap.Content)
	}
	if tmux.captureSnapshotCalls == 0 {
		t.Fatalf("expected capture to use combined snapshot sampling")
	}
	if tmux.captureCalls != 0 {
		t.Fatalf("expected capture to avoid standalone capture-pane calls, got %d", tmux.captureCalls)
	}
	saved, err := instance.Load(registryPath)
	if err != nil {
		t.Fatalf("reload registry: %v", err)
	}
	current, ok := saved.Get("worker")
	if !ok {
		t.Fatalf("expected worker to remain in registry")
	}
	if current.Status != instance.StatusBusy {
		t.Fatalf("expected capture to preserve busy status, got %s", current.Status)
	}
}

func TestWaitOmitsContent(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{
		sessions:       map[string]bool{"live-session": true},
		captureContent: "screen output",
		paneInfo:       tmuxctl.PaneInfo{Width: 80, Height: 24},
	}
	svc, registryPath := newTestService(t, tmux)
	svc.Config.Defaults.Capture.PollMS = 1
	saveRunningInstance(t, registryPath, "worker", "live-session", instance.StatusBusy, true, time.Now().UTC().Add(-2*time.Second))

	_, snap, err := svc.Wait(ctx, "worker", 1, 1000)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if snap.Content != "" {
		t.Fatalf("expected empty content for wait, got %q", snap.Content)
	}
	if tmux.captureSnapshotCalls == 0 {
		t.Fatalf("expected wait to use combined snapshot sampling")
	}
	if tmux.captureCalls != 0 {
		t.Fatalf("expected wait to avoid standalone capture-pane calls, got %d", tmux.captureCalls)
	}
}

func TestWaitClaudeCodeReturnsEarlyFromPaneTitle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{
		sessions:       map[string]bool{"live-session": true},
		captureContent: "screen output",
		paneInfo:       tmuxctl.PaneInfo{Width: 80, Height: 24, PaneTitle: "✳ Ready"},
	}
	svc, registryPath := newTestService(t, tmux)
	saveRunningInstance(t, registryPath, "worker", "live-session", instance.StatusBusy, true, time.Now().UTC().Add(-5*time.Second))

	reg, err := instance.Load(registryPath)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	inst := reg.Instances["worker"]
	inst.HarnessType = "claude-code"
	reg.Put(inst)
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, snap, err := svc.Wait(ctx, "worker", 1500, 1000)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if inst.Status != instance.StatusIdle {
		t.Fatalf("expected idle, got %s", inst.Status)
	}
	if snap.PaneTitle != "✳ Ready" {
		t.Fatalf("expected pane title in snapshot, got %q", snap.PaneTitle)
	}
	if snap.StableForMS != 0 {
		t.Fatalf("expected early return before stability accounting, got %d", snap.StableForMS)
	}
	if tmux.captureCalls != 0 {
		t.Fatalf("expected claude-code wait to avoid capture-pane, got %d calls", tmux.captureCalls)
	}
}

func TestWaitGeminiCLIReturnsEarlyFromPaneTitle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{
		sessions:       map[string]bool{"live-session": true},
		captureContent: "screen output",
		paneInfo:       tmuxctl.PaneInfo{Width: 80, Height: 24, PaneTitle: "◇ Ready"},
	}
	svc, registryPath := newTestService(t, tmux)
	saveRunningInstance(t, registryPath, "worker", "live-session", instance.StatusBusy, true, time.Now().UTC().Add(-5*time.Second))

	reg, err := instance.Load(registryPath)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	inst := reg.Instances["worker"]
	inst.HarnessType = "gemini-cli"
	reg.Put(inst)
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, snap, err := svc.Wait(ctx, "worker", 1500, 1000)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if inst.Status != instance.StatusIdle {
		t.Fatalf("expected idle, got %s", inst.Status)
	}
	if snap.PaneTitle != "◇ Ready" {
		t.Fatalf("expected pane title in snapshot, got %q", snap.PaneTitle)
	}
	if snap.StableForMS != 0 {
		t.Fatalf("expected early return before stability accounting, got %d", snap.StableForMS)
	}
	if tmux.captureCalls != 0 {
		t.Fatalf("expected gemini-cli wait to avoid capture-pane, got %d calls", tmux.captureCalls)
	}
}

func TestWaitCodexCLIReturnsEarlyFromPaneTitle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{
		sessions:       map[string]bool{"live-session": true},
		captureContent: "screen output",
		paneInfo:       tmuxctl.PaneInfo{Width: 80, Height: 24, PaneTitle: "Ready"},
	}
	svc, registryPath := newTestService(t, tmux)
	saveRunningInstance(t, registryPath, "worker", "live-session", instance.StatusBusy, true, time.Now().UTC().Add(-5*time.Second))

	reg, err := instance.Load(registryPath)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	inst := reg.Instances["worker"]
	inst.HarnessType = "codex-cli"
	reg.Put(inst)
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}

	inst, snap, err := svc.Wait(ctx, "worker", 1500, 1000)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if inst.Status != instance.StatusIdle {
		t.Fatalf("expected idle, got %s", inst.Status)
	}
	if snap.PaneTitle != "Ready" {
		t.Fatalf("expected pane title in snapshot, got %q", snap.PaneTitle)
	}
	if snap.StableForMS != 0 {
		t.Fatalf("expected early return before stability accounting, got %d", snap.StableForMS)
	}
	if tmux.captureCalls != 0 {
		t.Fatalf("expected codex-cli wait to avoid capture-pane, got %d calls", tmux.captureCalls)
	}
}

// The prompt-to-title race: a TUI harness needs a moment to react, so right
// after a prompt its pane title still shows the previous turn's idle marker.
// Believing it made wait report a task as finished before the agent had even
// read it.
func TestWaitDistrustsStaleIdleTitleRightAfterPrompt(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{
		sessions:       map[string]bool{"live-session": true},
		captureContent: "screen output",
		paneInfo:       tmuxctl.PaneInfo{Width: 80, Height: 24, PaneTitle: "✳ Ready"},
	}
	svc, registryPath := newTestService(t, tmux)
	svc.Config.Defaults.Capture.PollMS = 1
	saveRunningInstance(t, registryPath, "worker", "live-session", instance.StatusBusy, true, time.Now().UTC())
	setHarnessType(t, registryPath, "worker", "claude-code")

	inst, snap, err := svc.Wait(ctx, "worker", 1500, 200)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !snap.TimedOut {
		t.Fatal("an idle title inside the settle window must not end the wait")
	}
	if snap.SawBusy {
		t.Fatal("the harness never reported busy in this scenario")
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("a timed-out wait must leave the instance busy, got %s", inst.Status)
	}
	saved, err := instance.Load(registryPath)
	if err != nil {
		t.Fatalf("reload registry: %v", err)
	}
	current, _ := saved.Get("worker")
	if current.Status != instance.StatusBusy {
		t.Fatalf("expected the registry to keep busy, got %s", current.Status)
	}
}

// Reconcile reads the same title and must apply the same guard, otherwise
// inspect would contradict wait right after a prompt.
func TestReconcileKeepsBusyForStaleIdleTitle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{
		sessions: map[string]bool{"live-session": true},
		paneInfo: tmuxctl.PaneInfo{Width: 80, Height: 24, PaneTitle: "✳ Ready"},
	}
	svc, _ := newTestService(t, tmux)

	fresh, err := svc.reconcile(ctx, instance.Instance{
		Name:           "worker",
		SessionID:      "live-session",
		HarnessType:    "claude-code",
		Status:         instance.StatusBusy,
		LastActivityAt: time.Now(),
	})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if fresh.Status != instance.StatusBusy {
		t.Fatalf("expected busy inside the settle window, got %s", fresh.Status)
	}

	settled, err := svc.reconcile(ctx, instance.Instance{
		Name:           "worker",
		SessionID:      "live-session",
		HarnessType:    "claude-code",
		Status:         instance.StatusBusy,
		LastActivityAt: time.Now().Add(-5 * time.Second),
	})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if settled.Status != instance.StatusIdle {
		t.Fatalf("expected idle once the title can be trusted, got %s", settled.Status)
	}
}

// Timing out is how a long task reports "still working"; it must not surface as
// a command failure, and it must not fabricate an idle status.
func TestWaitTimeoutReportsStillBusyWithoutError(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{
		sessions:       map[string]bool{"live-session": true},
		captureContent: "screen that never settles within the timeout",
		paneInfo:       tmuxctl.PaneInfo{Width: 80, Height: 24},
	}
	svc, registryPath := newTestService(t, tmux)
	svc.Config.Defaults.Capture.PollMS = 1
	saveRunningInstance(t, registryPath, "worker", "live-session", instance.StatusBusy, true, time.Now().UTC().Add(-5*time.Second))

	inst, snap, err := svc.Wait(ctx, "worker", 60000, 100)
	if err != nil {
		t.Fatalf("wait must not fail on timeout: %v", err)
	}
	if !snap.TimedOut {
		t.Fatal("expected the snapshot to report the timeout")
	}
	if snap.ElapsedMS <= 0 {
		t.Fatalf("expected elapsed time to be reported, got %d", snap.ElapsedMS)
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("expected the instance to stay busy, got %s", inst.Status)
	}
}

// A fixed settle window can only ever be a guess. prompt therefore watches the
// harness actually pick the work up, which is what makes every later idle
// reading meaningful -- even for a harness that takes longer to start than any
// window we would dare to hard-code.
func TestPromptConfirmsTheHarnessStartedWorking(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{
		sessions:   map[string]bool{"live-session": true},
		paneInfo:   tmuxctl.PaneInfo{Width: 80, Height: 24},
		paneTitles: []string{"✳ Ready", "✳ Ready", "⠋ Thinking"},
	}
	svc, registryPath := newTestService(t, tmux)
	svc.Config.Defaults.Capture.PollMS = 1
	saveRunningInstance(t, registryPath, "worker", "live-session", instance.StatusIdle, true, time.Now().UTC())
	setHarnessType(t, registryPath, "worker", "claude-code")

	inst, err := svc.Prompt(ctx, "worker", "do the task", "")
	if err != nil {
		t.Fatalf("prompt: %v", err)
	}
	if inst.BusyConfirmedAt.IsZero() {
		t.Fatal("expected prompt to observe the harness starting")
	}
	if inst.Status != instance.StatusBusy {
		t.Fatalf("expected busy after prompt, got %s", inst.Status)
	}

	// The transition was seen, so the next idle title is this turn ending and
	// wait may return immediately.
	tmux.paneTitles = []string{"✳ Ready"}
	waited, snap, err := svc.Wait(ctx, "worker", 1500, 1000)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if snap.TimedOut {
		t.Fatal("a confirmed turn must not need the settle window")
	}
	if waited.Status != instance.StatusIdle {
		t.Fatalf("expected idle, got %s", waited.Status)
	}
}

// When the harness never visibly starts, the observation is missing and the
// conservative settle window has to take over again.
func TestPromptWithoutAcknowledgementKeepsSettleGuard(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{
		sessions:   map[string]bool{"live-session": true},
		paneInfo:   tmuxctl.PaneInfo{Width: 80, Height: 24},
		paneTitles: []string{"✳ Ready"},
	}
	svc, registryPath := newTestService(t, tmux)
	svc.Config.Defaults.Capture.PollMS = 1
	svc.Config.Defaults.Status.PromptAckMS = intPointer(20)
	saveRunningInstance(t, registryPath, "worker", "live-session", instance.StatusIdle, true, time.Now().UTC())
	setHarnessType(t, registryPath, "worker", "claude-code")

	inst, err := svc.Prompt(ctx, "worker", "do the task", "")
	if err != nil {
		t.Fatalf("prompt: %v", err)
	}
	if !inst.BusyConfirmedAt.IsZero() {
		t.Fatal("no busy title was ever shown, so nothing may be confirmed")
	}

	_, snap, err := svc.Wait(ctx, "worker", 1500, 100)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !snap.TimedOut {
		t.Fatal("an unconfirmed turn must not trust the stale idle title")
	}
}

func TestHaltGracefullySendsDoubleInterruptBeforeKilling(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{sessions: map[string]bool{"live-session": true}}
	svc, registryPath := newTestService(t, tmux)
	saveRunningInstance(t, registryPath, "worker", "live-session", instance.StatusIdle, true, time.Now().UTC())

	inst, err := svc.HaltWithOptions(ctx, "worker", false, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("halt: %v", err)
	}
	if inst.Status != instance.StatusExited {
		t.Fatalf("expected exited status, got %s", inst.Status)
	}
	if got := strings.Join(tmux.sendKeys, ","); got != "C-c,C-c" {
		t.Fatalf("expected double interrupt before kill, got %s", got)
	}
	if len(tmux.killed) != 1 || tmux.killed[0] != "live-session" {
		t.Fatalf("unexpected killed sessions: %v", tmux.killed)
	}
	saved, err := instance.Load(registryPath)
	if err != nil {
		t.Fatalf("reload registry: %v", err)
	}
	tomb, ok := saved.Get("worker")
	if !ok {
		t.Fatal("expected a tombstone for the halted instance")
	}
	if tomb.Status != instance.StatusExited || tomb.EndReason != "halted" {
		t.Fatalf("unexpected tombstone: status=%s reason=%q", tomb.Status, tomb.EndReason)
	}
	live, err := svc.List(context.Background(), false)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(live) != 0 {
		t.Fatalf("a halted instance must not show up in list, got %v", live)
	}
}

func TestHaltGracefullyStopsWithoutKillWhenSecondInterruptEndsSession(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{
		sessions: map[string]bool{"live-session": true},
		sendKeysHook: func(f *fakeTmux, _ string, keys []string) {
			if len(keys) == 1 && keys[0] == "C-c" && len(f.sendKeys) == 2 {
				delete(f.sessions, "live-session")
			}
		},
	}
	svc, registryPath := newTestService(t, tmux)
	saveRunningInstance(t, registryPath, "worker", "live-session", instance.StatusIdle, true, time.Now().UTC())

	inst, err := svc.HaltWithOptions(ctx, "worker", false, 700*time.Millisecond)
	if err != nil {
		t.Fatalf("halt: %v", err)
	}
	if inst.Status != instance.StatusExited {
		t.Fatalf("expected exited status, got %s", inst.Status)
	}
	if got := strings.Join(tmux.sendKeys, ","); got != "C-c,C-c" {
		t.Fatalf("expected two interrupts, got %s", got)
	}
	if len(tmux.killed) != 0 {
		t.Fatalf("expected no force kill, got %v", tmux.killed)
	}
	if _, ok := tmux.sessions["live-session"]; ok {
		t.Fatalf("expected session to be gone")
	}
	saved, err := instance.Load(registryPath)
	if err != nil {
		t.Fatalf("reload registry: %v", err)
	}
	if tomb, ok := saved.Get("worker"); !ok || tomb.EndReason != "halted" {
		t.Fatalf("expected a halted tombstone, got %+v (present=%v)", tomb, ok)
	}
}

func TestHaltImmediatelyKillsSessionWithoutInterrupts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmux := &fakeTmux{sessions: map[string]bool{"live-session": true}}
	svc, registryPath := newTestService(t, tmux)
	saveRunningInstance(t, registryPath, "worker", "live-session", instance.StatusIdle, true, time.Now().UTC())

	inst, err := svc.HaltWithOptions(ctx, "worker", true, 0)
	if err != nil {
		t.Fatalf("halt: %v", err)
	}
	if inst.Status != instance.StatusExited {
		t.Fatalf("expected exited status, got %s", inst.Status)
	}
	if len(tmux.sendKeys) != 0 {
		t.Fatalf("expected no interrupts, got %v", tmux.sendKeys)
	}
	if len(tmux.killed) != 1 || tmux.killed[0] != "live-session" {
		t.Fatalf("unexpected killed sessions: %v", tmux.killed)
	}
}

func TestNDJSONHarnessDoesNotUseTmuxForPromptWaitCaptureHalt(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a local fake process")
	}
	ctx := context.Background()
	tmux := &fakeTmux{sessions: map[string]bool{}}
	svc, registryPath := newTestService(t, tmux)
	fake := writeServiceFakeClaude(t, svc.Paths.StateDir)
	svc.Config.Templates["ndjson"] = config.Template{
		Command:     fake,
		HarnessType: ndjsonctl.HarnessType,
		CWD:         svc.Paths.StateDir,
		Shell:       "/bin/bash -lc",
		Env:         map[string]string{},
	}

	res, err := svc.Summon(ctx, SummonInput{TemplateName: "ndjson", Name: "agent"})
	if err != nil {
		t.Fatalf("summon ndjson: %v", err)
	}
	if res.Instance.HarnessType != ndjsonctl.HarnessType {
		t.Fatalf("expected ndjson harness, got %q", res.Instance.HarnessType)
	}
	if len(tmux.sessions) != 0 {
		t.Fatalf("expected ndjson summon not to create tmux sessions")
	}
	if _, err := svc.Prompt(ctx, "agent", "hello", ""); err != nil {
		t.Fatalf("prompt ndjson: %v", err)
	}
	inst, _, err := svc.Wait(ctx, "agent", 1, 2000)
	if err != nil {
		t.Fatalf("wait ndjson: %v", err)
	}
	if inst.Status != instance.StatusIdle {
		t.Fatalf("expected idle after wait, got %s", inst.Status)
	}
	_, snap, err := svc.Capture(ctx, "agent", capture.Options{Scope: capture.ScopeCurrent})
	if err != nil {
		t.Fatalf("capture ndjson: %v", err)
	}
	if snap.Content != "service done" {
		t.Fatalf("expected ndjson content, got %q", snap.Content)
	}
	if tmux.captureCalls != 0 || tmux.captureSnapshotCalls != 0 || len(tmux.sendKeys) != 0 {
		t.Fatalf("expected no tmux interaction, capture=%d snapshot=%d keys=%v", tmux.captureCalls, tmux.captureSnapshotCalls, tmux.sendKeys)
	}
	if _, err := svc.HaltWithOptions(ctx, "agent", true, 0); err != nil {
		t.Fatalf("halt ndjson: %v", err)
	}
	saved, err := instance.Load(registryPath)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	halted, ok := saved.Get("agent")
	if !ok {
		t.Fatal("expected a tombstone for the halted ndjson instance")
	}
	if halted.Status != instance.StatusExited || halted.EndReason != "halted" {
		t.Fatalf("unexpected tombstone: status=%s reason=%q", halted.Status, halted.EndReason)
	}
}

func TestTranscriptReadsStructuredTombstoneHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a local fake process")
	}
	ctx := context.Background()
	svc, _ := newTestService(t, &fakeTmux{sessions: map[string]bool{}})
	fake := writeServiceFakeClaude(t, svc.Paths.StateDir)
	svc.Config.Templates["ndjson"] = config.Template{
		Command:     fake,
		HarnessType: ndjsonctl.HarnessType,
		CWD:         svc.Paths.StateDir,
		Shell:       "/bin/bash -lc",
		Env:         map[string]string{},
	}
	if _, err := svc.Summon(ctx, SummonInput{TemplateName: "ndjson", Name: "audit"}); err != nil {
		t.Fatalf("summon: %v", err)
	}
	if _, err := svc.Prompt(ctx, "audit", "original prompt", ""); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	if _, _, err := svc.Wait(ctx, "audit", 1, 2000); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if _, err := svc.HaltWithOptions(ctx, "audit", true, 0); err != nil {
		t.Fatalf("halt: %v", err)
	}
	inst, snap, err := svc.Transcript(ctx, "audit", "")
	if err != nil {
		t.Fatalf("transcript tombstone: %v", err)
	}
	if !inst.Ended() {
		t.Fatalf("transcript should return the ended instance, got %s", inst.Status)
	}
	msgs, ok := snap.Extra["messages"].([]ndjsonctl.NormalizedMessage)
	if !ok {
		t.Fatalf("unexpected transcript messages type %T", snap.Extra["messages"])
	}
	var text string
	for _, msg := range msgs {
		text += msg.Text + "\n"
	}
	if !strings.Contains(text, "hello") || !strings.Contains(text, "service done") {
		t.Fatalf("transcript lost conversation history: %q", text)
	}
}

func TestNewUsesConfiguredTmuxSocket(t *testing.T) {
	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			Tmux:  config.TmuxDefaults{Socket: "/tmp/custom-agentmux.sock", LoadUserConfig: true},
			Shell: "/bin/bash -lc",
		},
		Templates: map[string]config.Template{
			"worker": {Command: "echo test"},
		},
	}

	svc := New(config.Paths{}, cfg)
	client, ok := svc.Tmux.(tmuxctl.Client)
	if !ok {
		t.Fatalf("unexpected tmux client type %T", svc.Tmux)
	}
	if client.Socket != "/tmp/custom-agentmux.sock" {
		t.Fatalf("expected configured socket, got %q", client.Socket)
	}
	if !client.LoadUserConfig {
		t.Fatalf("expected load_user_config to be propagated")
	}
}

func newTestService(t *testing.T, tmux tmuxClient) (Service, string) {
	t.Helper()

	dir := t.TempDir()
	registryPath := filepath.Join(dir, "instances.json")
	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			Tmux:         config.TmuxDefaults{Socket: config.DefaultSocketPath},
			Status:       config.StatusDefaults{BusyTTLMS: intPtr(10000)},
			Shell:        "/bin/bash -lc",
			CWD:          dir,
			Env:          map[string]string{},
			Capture:      config.CaptureDefaults{History: 120, StableMS: 1500, PollMS: 250},
			MaxInstances: 1,
		},
		Templates: map[string]config.Template{
			"worker": {
				Command:     "echo test",
				Model:       "sonnet",
				HarnessType: claudeCodeHarnessType,
				CWD:         dir,
				Shell:       "/bin/bash -lc",
				Env:         map[string]string{},
			},
		},
	}

	return Service{
		Paths:  config.Paths{Registry: registryPath, StateDir: dir},
		Config: cfg,
		Tmux:   tmux,
		NDJSON: ndjsonctl.Controller{StateDir: dir, PollMS: 10},
	}, registryPath
}

func intPtr(v int) *int {
	return &v
}

func strPtr(v string) *string {
	return &v
}

func writeServiceFakeClaude(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "fake-service-claude")
	script := `#!/bin/sh
printf '{"type":"system","subtype":"init","session_id":"550e8400-e29b-41d4-a716-446655440000"}\n'
while IFS= read -r line; do
  uuid=$(printf '%s' "$line" | sed -n 's/.*"uuid":"\([^"]*\)".*/\1/p')
  printf '{"type":"user","uuid":"%s","session_id":"550e8400-e29b-41d4-a716-446655440000","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}\n' "$uuid"
  printf '{"type":"assistant","session_id":"550e8400-e29b-41d4-a716-446655440000","message":{"role":"assistant","content":[{"type":"text","text":"service done"}],"usage":{"input_tokens":1,"output_tokens":1}}}\n'
  printf '{"type":"result","subtype":"success","is_error":false,"result":"service done","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"session_id":"550e8400-e29b-41d4-a716-446655440000"}\n'
  printf '{"type":"system","subtype":"session_state_changed","state":"idle","session_id":"550e8400-e29b-41d4-a716-446655440000"}\n'
done
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake service claude: %v", err)
	}
	return path
}

func saveRunningInstance(t *testing.T, registryPath, name, sessionID string, status instance.Status, firstPromptSent bool, lastActivityAt time.Time) {
	t.Helper()

	reg := instance.Registry{
		Instances: map[string]instance.Instance{
			name: {
				Name:            name,
				SessionID:       sessionID,
				Status:          status,
				UpdatedAt:       lastActivityAt,
				LastActivityAt:  lastActivityAt,
				FirstPromptSent: firstPromptSent,
			},
		},
	}
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}
}

func setHarnessType(t *testing.T, registryPath, name, harnessType string) {
	t.Helper()

	reg, err := instance.Load(registryPath)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	inst := reg.Instances[name]
	inst.HarnessType = harnessType
	reg.Put(inst)
	if err := instance.Save(registryPath, reg); err != nil {
		t.Fatalf("save registry: %v", err)
	}
}

func intPointer(v int) *int { return &v }
