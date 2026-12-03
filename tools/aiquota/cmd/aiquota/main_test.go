package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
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

const disabledProviders = `{"claudeEnabled":false,"codexEnabled":false}`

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
	stdout, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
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

func TestRunProviderFilterMissExitsBeforeFetch(t *testing.T) {
	path := writeConfig(t, disabledProviders)
	code, out, errOut := captureRun(t, "-config", path, "-provider", " , claude , ", "-timeout", "50ms")
	if code != 2 || out != "" || !strings.Contains(errOut, "未匹配到任何已启用渠道") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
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
