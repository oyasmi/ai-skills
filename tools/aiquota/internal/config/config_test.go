package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadMissingFileYieldsDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Found {
		t.Fatal("expected Found=false for a missing file")
	}
	if !cfg.ClaudeEnabled || !cfg.CodexEnabled {
		t.Fatal("expected defaults to enable Claude and Codex")
	}
	if len(cfg.CodexProfiles) != 1 || !cfg.CodexProfiles[0].IsDefault() {
		t.Fatalf("expected 1 default codex profile, got %+v", cfg.CodexProfiles)
	}
	if cfg.ZaiEnabled || cfg.AntigravityEnabled || cfg.GeminiEnabled || cfg.CursorEnabled {
		t.Fatal("expected optional providers disabled by default")
	}
	if cfg.AntigravityAllowCLIExecution {
		t.Fatal("expected antigravityAllowCLIExecution false by default")
	}
	if cfg.AntigravitySource != "auto" || cfg.GeminiSource != "cli" || cfg.CursorSource != "app" || cfg.CursorPlanMode != "auto" {
		t.Fatalf("unexpected default sources: %+v", cfg)
	}
}

func TestLoadPartialFilePreservesDefaultsForMissingKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"zaiEnabled": true, "zaiToken": "tok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.Found {
		t.Fatal("expected Found=true")
	}
	if !cfg.ClaudeEnabled || !cfg.CodexEnabled {
		t.Fatal("expected untouched keys to keep their defaults")
	}
	if len(cfg.CodexProfiles) != 1 || !cfg.CodexProfiles[0].IsDefault() {
		t.Fatalf("expected missing codexProfiles to default to [default], got %+v", cfg.CodexProfiles)
	}
	if !cfg.ZaiEnabled || cfg.ZaiToken != "tok" {
		t.Fatal("expected zai fields to be read from file")
	}
}

func TestLoadFullQuotaListConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	content := `{
		"codexEnabled": true,
		"codexProfiles": [
			{"id": "default", "label": "默认账号", "homePath": null, "enabled": true},
			{"id": "work", "label": "工作账号", "homePath": "~/.codex-work", "enabled": true},
			{"id": "off", "label": "禁用", "homePath": "/tmp/off", "enabled": false}
		],
		"antigravityEnabled": true,
		"antigravitySource": "cli",
		"antigravityUseProxy": true,
		"geminiEnabled": true,
		"geminiSource": "web",
		"geminiUseProxy": true,
		"cursorEnabled": true,
		"cursorSource": "app",
		"cursorPlanMode": "unified",
		"cursorUseProxy": true,
		"customProviders": [
			{"id": "a", "displayName": "A", "url": "https://a.test", "enabled": false},
			{"id": "b", "displayName": "B", "url": "https://b.test"}
		]
	}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.CodexProfiles) != 3 {
		t.Fatalf("expected 3 codex profiles, got %d", len(cfg.CodexProfiles))
	}
	if cfg.CodexProfiles[0].ProviderID() != "codex" || cfg.CodexProfiles[0].DisplayName() != "Codex" {
		t.Fatalf("unexpected default profile: %+v", cfg.CodexProfiles[0])
	}
	if cfg.CodexProfiles[1].ProviderID() != "codex:work" || cfg.CodexProfiles[1].DisplayName() != "Codex · 工作账号" {
		t.Fatalf("unexpected work profile: %+v", cfg.CodexProfiles[1])
	}
	if cfg.CodexProfiles[2].IsEnabled() {
		t.Fatal("expected disabled codex profile")
	}
	// Missing antigravityAllowCLIExecution must remain false even when source is cli.
	if !cfg.AntigravityEnabled || cfg.AntigravitySource != "cli" || cfg.AntigravityAllowCLIExecution {
		t.Fatalf("unexpected antigravity config: %+v", cfg)
	}
	if !cfg.GeminiEnabled || cfg.GeminiSource != "web" || !cfg.GeminiUseProxy {
		t.Fatalf("unexpected gemini config: %+v", cfg)
	}
	if !cfg.CursorEnabled || cfg.CursorSource != "app" || cfg.CursorPlanMode != "unified" || !cfg.CursorUseProxy {
		t.Fatalf("unexpected cursor config: %+v", cfg)
	}
	if cfg.CustomProviders[0].IsEnabled() {
		t.Fatal("expected custom provider a to be disabled")
	}
	if !cfg.CustomProviders[1].IsEnabled() {
		t.Fatal("expected custom provider b to default enabled=true")
	}
}

func TestLoadInvalidJSONErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected an error for invalid JSON")
	}
}

func TestCustomProviderDetectEnabledDefaultsTrue(t *testing.T) {
	var c CustomProvider
	if !c.DetectEnabled() {
		t.Fatal("expected autoDetect to default to true when unset")
	}
	off := false
	c.AutoDetect = &off
	if c.DetectEnabled() {
		t.Fatal("expected autoDetect to respect an explicit false")
	}
}

func TestProxyValidationAndSubprocessEnv(t *testing.T) {
	cases := []struct {
		proxy  Proxy
		usable bool
		str    string
	}{
		{Proxy{Type: ProxyNone, Host: "127.0.0.1", Port: 7890}, false, "none"},
		{Proxy{Type: ProxyHTTP, Host: "127.0.0.1", Port: 0}, false, "none"},
		{Proxy{Type: ProxyHTTP, Host: "127.0.0.1", Port: 70000}, false, "none"},
		{Proxy{Type: ProxyHTTP, Host: "bad host", Port: 7890}, false, "none"},
		{Proxy{Type: ProxyHTTP, Host: " 127.0.0.1 ", Port: 7890}, true, "http://127.0.0.1:7890"},
		{Proxy{Type: ProxySOCKS5, Host: "::1", Port: 1080}, true, "socks5://[::1]:1080"},
	}
	for _, tc := range cases {
		if got := tc.proxy.Usable(); got != tc.usable {
			t.Errorf("Proxy(%+v).Usable() = %v, want %v", tc.proxy, got, tc.usable)
		}
		if got := tc.proxy.String(); got != tc.str {
			t.Errorf("Proxy(%+v).String() = %q, want %q", tc.proxy, got, tc.str)
		}
	}
	p := Proxy{Type: ProxyHTTP, Host: "127.0.0.1", Port: 7890}
	if env := p.SubprocessEnv(false); env != nil {
		t.Fatalf("expected nil env when useProxy=false, got %v", env)
	}
	env := p.SubprocessEnv(true)
	if env["HTTPS_PROXY"] != "http://127.0.0.1:7890" || env["NO_PROXY"] != "127.0.0.1,localhost,::1" {
		t.Fatalf("unexpected subprocess proxy env: %v", env)
	}
}
