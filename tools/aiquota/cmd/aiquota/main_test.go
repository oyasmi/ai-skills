package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/quota"
)

type stubProvider struct {
	id, brand, name string
}

func (s stubProvider) ID() string                           { return s.id }
func (s stubProvider) BrandID() string                      { return s.brand }
func (s stubProvider) Name() string                         { return s.name }
func (s stubProvider) Fetch(context.Context) quota.Snapshot { return quota.Snapshot{ID: s.id} }

func TestFilterProvidersMatchesBrandAndInstanceID(t *testing.T) {
	all := []quota.Provider{
		stubProvider{"claude", "claude", "Claude"},
		stubProvider{"codex", "codex", "Codex"},
		stubProvider{"codex:work", "codex", "Codex · 工作"},
		stubProvider{"gemini", "gemini", "Gemini"},
		stubProvider{"custom:gw", "custom:gw", "GW"},
	}

	byBrand := filterProviders(all, []string{"codex"})
	if len(byBrand) != 2 || byBrand[0].ID() != "codex" || byBrand[1].ID() != "codex:work" {
		t.Fatalf("expected brand 'codex' to match both codex profiles, got %+v", byBrand)
	}

	byInstance := filterProviders(all, []string{"codex:work", "custom:gw"})
	if len(byInstance) != 2 || byInstance[0].ID() != "codex:work" || byInstance[1].ID() != "custom:gw" {
		t.Fatalf("expected exact instance matches, got %+v", byInstance)
	}
}

const disabledProviderFlags = `
	"claudeEnabled": false,
	"codexEnabled": false,
	"antigravityEnabled": false,
	"geminiEnabled": false,
	"cursorEnabled": false,
	"zaiEnabled": false`

const disabledProviders = "{" + disabledProviderFlags + "}"

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func captureRun(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	t.Setenv("AIQUOTA_CACHE_DIR", t.TempDir())
	stdout, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	stderr, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	code := run(args, stdout, stderr)
	if _, err := stdout.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := stderr.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(stdout)
	if err != nil {
		t.Fatal(err)
	}
	errOut, err := io.ReadAll(stderr)
	if err != nil {
		t.Fatal(err)
	}
	return code, string(out), string(errOut)
}

func TestRunVersionIgnoresAnUnreadableConfig(t *testing.T) {
	code, out, errOut := captureRun(t, "-version", "-config", t.TempDir())
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if out != "aiquota dev (unknown)\n" {
		t.Fatalf("stdout = %q", out)
	}
	if errOut != "" {
		t.Fatalf("stderr = %q", errOut)
	}
}

func TestRunHelpAndUnknownFlag(t *testing.T) {
	code, out, errOut := captureRun(t, "-h")
	if code != 0 || out != "" || !strings.Contains(errOut, "用法") {
		t.Fatalf("help: exit %d stdout %q stderr %q", code, out, errOut)
	}

	code, out, errOut = captureRun(t, "-not-a-flag")
	if code != 2 || out != "" || errOut == "" {
		t.Fatalf("unknown flag: exit %d stdout %q stderr %q", code, out, errOut)
	}
}

func TestRunRejectsUnreadableAndInvalidConfigBeforeAnyFetch(t *testing.T) {
	code, out, errOut := captureRun(t, "-config", t.TempDir(), "-timeout", "50ms")
	if code != 1 || out != "" || !strings.Contains(errOut, "读取配置失败") {
		t.Fatalf("directory config: exit %d stdout %q stderr %q", code, out, errOut)
	}

	path := writeConfig(t, `{"claudeEnabled":`)
	code, out, errOut = captureRun(t, "-config", path, "-timeout", "50ms")
	if code != 1 || out != "" || !strings.Contains(errOut, "解析配置失败") {
		t.Fatalf("bad json: exit %d stdout %q stderr %q", code, out, errOut)
	}
}

func TestRunReportsNoEnabledProviders(t *testing.T) {
	path := writeConfig(t, disabledProviders)
	code, out, errOut := captureRun(t, "-config", path, "-timeout", "50ms")
	if code != 0 || errOut != "" {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if !strings.Contains(out, "没有已启用的渠道") || !strings.Contains(out, path) {
		t.Fatalf("stdout = %q", out)
	}
}

func TestRunJSONEmptyProviderList(t *testing.T) {
	path := writeConfig(t, disabledProviders)
	code, out, errOut := captureRun(t, "-j", "-config", path, "-timeout", "50ms")
	if code != 0 || errOut != "" {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	var payload struct {
		OK        bool   `json:"ok"`
		Now       string `json:"now"`
		Providers []any  `json:"providers"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("unmarshal %q: %v", out, err)
	}
	if !payload.OK || payload.Now == "" || payload.Providers == nil || len(payload.Providers) != 0 {
		t.Fatalf("payload = %+v", payload)
	}
}

func TestRunProviderFilterUsesOnlyTheMatchingLocalProvider(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/quota" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"used":12.5}`))
	}))
	defer server.Close()

	// Provider clients clone the default transport. Restrict those clones to
	// the fake endpoint even if provider selection or proxy handling regresses.
	original := http.DefaultTransport
	transport := original.(*http.Transport).Clone()
	transport.Proxy = nil
	localAddr := server.Listener.Addr().String()
	dial := transport.DialContext
	var blocked atomic.Int32
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != localAddr {
			blocked.Add(1)
			return nil, fmt.Errorf("unexpected network destination %q", addr)
		}
		return dial(ctx, network, addr)
	}
	http.DefaultTransport = transport
	t.Cleanup(func() {
		http.DefaultTransport = original
		if got := blocked.Load(); got != 0 {
			t.Errorf("attempted %d requests outside the fake endpoint", got)
		}
	})

	body := fmt.Sprintf(`{%s,
		"customProviders": [{
			"id": "local",
			"displayName": "Test provider",
			"url": %q,
			"method": "GET",
			"enabled": true,
			"autoDetect": false,
			"useProxy": false,
			"windows": [{"label": "5h", "usedPath": "used"}]
		}]
	}`, disabledProviderFlags, server.URL+"/quota")
	path := writeConfig(t, body)

	code, out, errOut := captureRun(t, "-config", path, "-provider", " , claude , ", "-timeout", "2s", "-json")
	if code != 2 || out != "" || !strings.Contains(errOut, "未匹配到任何已启用渠道") {
		t.Fatalf("miss: exit %d stdout %q stderr %q", code, out, errOut)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("filter miss contacted the provider %d times", got)
	}

	code, out, errOut = captureRun(t, "-config", path, "-provider", " custom:local ", "-json", "-timeout", "2s")
	if code != 0 || errOut != "" {
		t.Fatalf("hit: exit %d stderr %q stdout %q", code, errOut, out)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("filter hit made %d requests, want 1", got)
	}
	var payload struct {
		OK        bool `json:"ok"`
		Providers []struct {
			ID      string         `json:"id"`
			Name    string         `json:"name"`
			State   quota.State    `json:"state"`
			Windows []quota.Window `json:"windows"`
		} `json:"providers"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("unmarshal %q: %v", out, err)
	}
	if !payload.OK || len(payload.Providers) != 1 {
		t.Fatalf("payload = %+v", payload)
	}
	got := payload.Providers[0]
	if got.ID != "custom:local" || got.Name != "Test provider" || got.State != quota.StateOK ||
		len(got.Windows) != 1 || got.Windows[0].Label != "5h" || got.Windows[0].UsedPercent != 12.5 {
		t.Fatalf("provider = %+v", got)
	}
}

func TestRunExplicitConfigWinsOverEnvironment(t *testing.T) {
	explicit := writeConfig(t, disabledProviders)
	fromEnv := writeConfig(t, disabledProviders)
	t.Setenv("AIQUOTA_CONFIG", fromEnv)

	code, out, errOut := captureRun(t, "-config", explicit, "-timeout", "50ms")
	if code != 0 || errOut != "" {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if !strings.Contains(out, explicit) || strings.Contains(out, fromEnv) {
		t.Fatalf("flag did not win: stdout %q", out)
	}

	code, out, errOut = captureRun(t, "-timeout", "50ms")
	if code != 0 || !strings.Contains(out, fromEnv) || strings.Contains(out, explicit) {
		t.Fatalf("env fallback: exit %d stdout %q stderr %q", code, out, errOut)
	}
}
