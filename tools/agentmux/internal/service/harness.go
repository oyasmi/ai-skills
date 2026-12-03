package service

import (
	"context"
	"os/exec"
	"time"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/capture"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/execjsonctl"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/harnessarg"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/instance"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/ndjsonctl"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/rpcctl"
)

// harness is a structured (non-tmux) agent transport.
//
// This is a dispatch seam, not a shared implementation: the ndjson and execjson
// controllers have genuinely different process models and share no code. The
// interface exists only so the service layer does not grow a branch per harness.
type harness interface {
	Start(ctx context.Context, inst instance.Instance, command, systemPrompt string, resume bool) (instance.Instance, error)
	Reconcile(ctx context.Context, inst instance.Instance) (instance.Instance, error)
	SendPrompt(ctx context.Context, inst instance.Instance, text string) (instance.Instance, error)
	Capture(ctx context.Context, inst instance.Instance, opts capture.Options) (capture.Snapshot, error)
	Wait(ctx context.Context, inst instance.Instance, timeout time.Duration) (capture.Snapshot, error)
	Interrupt(ctx context.Context, inst instance.Instance) (instance.Instance, error)
	Halt(ctx context.Context, inst instance.Instance, immediately bool, timeout time.Duration) error
	Attach(inst instance.Instance) *exec.Cmd
	CanResume(inst instance.Instance) bool
}

var (
	_ harness = ndjsonctl.Controller{}
	_ harness = execjsonctl.Controller{}
	_ harness = rpcctl.Controller{}
)

// harnessFor returns the structured controller for an instance, or false when
// the instance is driven through tmux.
func (s Service) harnessFor(inst instance.Instance) (harness, bool) {
	switch inst.HarnessType {
	case ndjsonctl.HarnessType:
		return s.NDJSON, true
	case execjsonctl.HarnessType, harnessarg.Antigravity, harnessarg.Cursor:
		return s.Codex, true
	case rpcctl.HarnessType:
		return s.PI, true
	default:
		return nil, false
	}
}

// HarnessTypes lists every harness this binary can drive, so a caller can pick
// a template without discovering support by trial and error.
func HarnessTypes() []string {
	return []string{
		claudeCodeHarnessType,
		codexCLIHarnessType,
		geminiCLIHarnessType,
		ndjsonctl.HarnessType,
		execjsonctl.HarnessType,
		harnessarg.Antigravity,
		harnessarg.Cursor,
		rpcctl.HarnessType,
	}
}

// IsStructuredHarness reports whether a harness type talks a protocol instead
// of driving a terminal. Callers use it to decide which observation fields are
// meaningful: a structured instance has no screen, cursor or pane title.
func IsStructuredHarness(harnessType string) bool {
	switch harnessType {
	case ndjsonctl.HarnessType, execjsonctl.HarnessType, rpcctl.HarnessType, harnessarg.Antigravity, harnessarg.Cursor:
		return true
	default:
		return false
	}
}
