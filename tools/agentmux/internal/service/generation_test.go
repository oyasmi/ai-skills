package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oyasmi/ai-skills/tools/agentmux/internal/apperr"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/capture"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/execjsonctl"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/instance"
	"github.com/oyasmi/ai-skills/tools/agentmux/internal/tmuxctl"
)

func TestCollectAndRunCleanupRejectSuccessorTurn(t *testing.T) {
	ctx := context.Background()
	svc, registry := newTestService(t, &fakeTmux{})
	dir := t.TempDir()
	svc.Codex.StateDir = dir
	script := filepath.Join(dir, "cursor-fixture")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
last=$(cat)
printf '%s\n' '{"type":"system","subtype":"init","session_id":"provider"}'
case "$last" in
   *first*) printf '%s\n' '{"type":"result","subtype":"success","result":"first"}' ;;
   *second*) while [ ! -e release ]; do sleep 0.01; done
             printf '%s\n' '{"type":"result","subtype":"success","result":"second","usage":{"inputTokens":42,"outputTokens":1}}' ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	inst, err := svc.Codex.Start(ctx, instance.Instance{
		Name: "worker", SessionID: "i_turn_test", HarnessType: "cursor-cli", CWD: dir,
	}, script, "", false)
	if err != nil {
		t.Fatal(err)
	}
	seedRegistry(t, registry, inst)
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(dir, "release"), nil, 0o600)
		_, _ = svc.HaltWithOptions(ctx, inst.Name, true, time.Second)
	})
	sent, err := svc.Prompt(ctx, inst.Name, "first", "")
	if err != nil {
		t.Fatal(err)
	}
	waited, _, err := svc.Wait(ctx, inst.Name, 0, 3000)
	if err != nil || !sameTurn(sent, waited) {
		t.Fatalf("first wait: %+v %v", waited, err)
	}
	second, err := svc.Prompt(ctx, inst.Name, "second", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.prompt(ctx, inst.Name, "stale submission", "", &waited); apperr.Code(err) != "instance_changed" {
		t.Fatalf("a queued submission accepted a successor generation: %v", err)
	}
	if _, _, err := svc.capture(ctx, inst.Name, capture.Options{History: -1}, &waited); apperr.Code(err) != "instance_changed" {
		t.Fatalf("collect read the successor instead of rejecting it: %v", err)
	}
	if _, err := svc.halt(ctx, inst.Name, true, time.Second, &sent); apperr.Code(err) != "instance_changed" {
		t.Fatalf("cleanup attempted to halt a different turn: %v", err)
	}
	current, err := svc.Inspect(ctx, inst.Name)
	if err != nil || !sameTurn(second, current) || current.Status != instance.StatusBusy {
		t.Fatalf("successor was disrupted: %+v err=%v", current, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, result, err := svc.WaitCollect(ctx, inst.Name, 0, 3000)
	if err != nil || result.Content != "second" || result.Extra["turn_state"] != "completed" {
		t.Fatalf("wait did not collect the successor's own work: %+v err=%v", result, err)
	}
	_, incremental, err := svc.Capture(ctx, inst.Name, capture.Options{New: true, History: -1, Scope: capture.ScopeCurrent})
	if err != nil {
		t.Fatal(err)
	}
	var answers []string
	for _, msg := range incremental.Extra["messages"].([]execjsonctl.NormalizedMessage) {
		if msg.Type == "result" {
			answers = append(answers, msg.Text)
		}
	}
	if strings.Join(answers, ",") != "first,second" {
		t.Fatalf("initial incremental capture skipped earlier turns: %v", answers)
	}
}

func TestCaptureNewDoesNotSkipHistoryOrAdvanceReplacedSession(t *testing.T) {
	svc, registry := newTestService(t, &fakeTmux{})
	ctx := context.Background()
	newTransport := func(id string) instance.Instance {
		dir := t.TempDir()
		writeExecJSONState(t, dir, `{"status":"idle","turns":[{"index":0,"state":"completed","start_offset":0}]}`)
		var output strings.Builder
		for i := 0; i < defaultStructuredMessages+3; i++ {
			fmt.Fprintf(&output, `{"type":"item.completed","item":{"id":"item_%d","type":"agent_message","text":"event %d"}}`+"\n", i, i)
		}
		if err := os.WriteFile(filepath.Join(dir, "output.jsonl"), []byte(output.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		return instance.Instance{Name: "worker", SessionID: id, HarnessType: execjsonctl.HarnessType, TransportDir: dir, Status: instance.StatusIdle}
	}

	old := newTransport("i_previous")
	seedRegistry(t, registry, old)
	if _, _, err := svc.Capture(ctx, old.Name, capture.Options{New: true, History: 2}); apperr.Code(err) != "invalid_arguments" {
		t.Fatalf("history cap silently dropped incremental events: %v", err)
	}
	observed, snap, err := svc.Capture(ctx, old.Name, capture.Options{New: true, History: -1})
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Extra["messages"].([]execjsonctl.NormalizedMessage); len(got) != defaultStructuredMessages+3 || got[0].Text != "event 0" {
		t.Fatalf("capture advanced past omitted events: %+v", got)
	}
	if _, err := svc.HaltWithOptions(ctx, old.Name, true, time.Second); err != nil {
		t.Fatal(err)
	}
	replacement := newTransport("i_replacement")
	seedRegistry(t, registry, replacement)
	if _, err := svc.commitStructuredCapture(ctx, observed, nil, true, observed.ReadCursor); apperr.Code(err) != "instance_changed" {
		t.Fatalf("replacement accepted a stale pending cursor: %v", err)
	}
	if _, _, err := svc.Capture(ctx, old.Name, capture.Options{Since: observed.ReadCursor, History: -1}); apperr.Code(err) != "instance_changed" {
		t.Fatalf("replacement accepted a stale explicit cursor: %v", err)
	}
	current, err := svc.Inspect(ctx, replacement.Name)
	if err != nil || current.ReadCursor != "" {
		t.Fatalf("replacement cursor was changed: %+v err=%v", current, err)
	}
}

type waitGenerationTmux struct {
	fakeTmux
	entered chan struct{}
}

func (f *waitGenerationTmux) CaptureSnapshot(ctx context.Context, target string, history int) (tmuxctl.CaptureSnapshot, error) {
	close(f.entered)
	<-ctx.Done()
	return tmuxctl.CaptureSnapshot{}, ctx.Err()
}

func TestWaitCollectStopsOnConcurrentPromptGeneration(t *testing.T) {
	tmux := &waitGenerationTmux{
		fakeTmux: fakeTmux{sessions: map[string]bool{"live": true}},
		entered:  make(chan struct{}),
	}
	svc, registry := newTestService(t, tmux)
	saveRunningInstance(t, registry, "worker", "live", instance.StatusIdle, true, time.Now())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, _, _, err := svc.WaitCollect(ctx, "worker", 1500, 3000)
		result <- err
	}()
	select {
	case <-tmux.entered:
	case <-ctx.Done():
		t.Fatal("original wait did not start")
	}
	if err := instance.WithLocked(registry, func(reg *instance.Registry) error {
		inst, _ := reg.Get("worker")
		inst.PromptGeneration++
		reg.Put(inst)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-result; apperr.Code(err) != "instance_changed" {
		t.Fatalf("the wait continued watching the successor: %v", err)
	}
}
