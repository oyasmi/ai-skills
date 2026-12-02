package providers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/config"
)

func TestBuildOrderAndFiltering(t *testing.T) {
	home := t.TempDir()
	defaultCodex := filepath.Join(home, ".codex")
	workCodex := filepath.Join(home, ".codex-work")
	_ = os.MkdirAll(defaultCodex, 0o700)
	_ = os.MkdirAll(workCodex, 0o700)

	yes := true
	no := false
	dupPath := defaultCodex
	cfg := config.Default()
	cfg.CodexProfiles = []config.CodexProfile{
		config.DefaultCodexProfile(),
		{ID: "work", Label: "工作", HomePath: &workCodex, Enabled: &yes},
		{ID: "dup-home", Label: "重复目录", HomePath: &dupPath, Enabled: &yes},
		{ID: "off", Label: "禁用", HomePath: &workCodex, Enabled: &no},
	}
	cfg.AntigravityEnabled = true
	cfg.GeminiEnabled = true
	cfg.CursorEnabled = true
	cfg.ZaiEnabled = true
	cfg.ZaiToken = "tok"
	cfg.CustomProviders = []config.CustomProvider{
		{ID: "disabled-gw", DisplayName: "Disabled", URL: "https://a.test", Enabled: &no},
		{ID: "enabled-gw", DisplayName: "Enabled", URL: "https://b.test"},
	}

	list := buildWithEnv(cfg, home, func(string) string { return "" })
	gotIDs := make([]string, len(list))
	for i, p := range list {
		gotIDs[i] = p.ID()
	}

	want := []string{
		"claude",
		"codex",
		"codex:work",
		"antigravity",
		"gemini",
		"cursor",
		"zai",
		"custom:enabled-gw",
	}
	if len(gotIDs) != len(want) {
		t.Fatalf("Build IDs = %v, want %v", gotIDs, want)
	}
	for i := range want {
		if gotIDs[i] != want[i] {
			t.Errorf("pos %d: got %q, want %q (all=%v)", i, gotIDs[i], want[i], gotIDs)
		}
	}
}
