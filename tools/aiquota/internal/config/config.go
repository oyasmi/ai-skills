// Package config reads QuotaList's configuration file. It is deliberately
// read-only: the macOS app owns this file, and two writers would fight over it.
// Unknown keys (display mode, refresh interval, history switch...) are ignored.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// DefaultPath is QuotaList's config location. It is intentionally not
// XDG-aware: the app hardcodes ~/.config, and honoring XDG_CONFIG_HOME here
// would silently point the two tools at different files.
func DefaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "quota-list", "config.json")
}

// Resolve picks the config path: explicit flag, then AIQUOTA_CONFIG, then the
// QuotaList default.
func Resolve(flagPath string) string {
	if flagPath != "" {
		return flagPath
	}
	if env := os.Getenv("AIQUOTA_CONFIG"); env != "" {
		return env
	}
	return DefaultPath()
}

type ProxyType string

const (
	ProxyNone   ProxyType = "none"
	ProxyHTTP   ProxyType = "http"
	ProxySOCKS5 ProxyType = "socks5"
)

// Proxy is the single app-wide proxy; each provider opts in via its own flag.
type Proxy struct {
	Type ProxyType `json:"type"`
	Host string    `json:"host"`
	Port int       `json:"port"`
}

// ValidatedEndpoint returns the trimmed host and port when the proxy is active
// and well-formed (valid type, non-empty host without whitespace/control chars,
// port in 1..65535).
func (p Proxy) ValidatedEndpoint() (string, int, bool) {
	if p.Type != ProxyHTTP && p.Type != ProxySOCKS5 {
		return "", 0, false
	}
	if p.Port < 1 || p.Port > 65535 {
		return "", 0, false
	}
	host := strings.TrimSpace(p.Host)
	if host == "" {
		return "", 0, false
	}
	for _, r := range host {
		if unicode.IsSpace(r) || r < 0x20 || r == 0x7f {
			return "", 0, false
		}
	}
	return host, p.Port, true
}

// Usable reports whether the proxy is fully configured.
func (p Proxy) Usable() bool {
	_, _, ok := p.ValidatedEndpoint()
	return ok
}

func (p Proxy) String() string {
	host, port, ok := p.ValidatedEndpoint()
	if !ok {
		return "none"
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("%s://%s:%d", p.Type, host, port)
}

// SubprocessEnv returns standard proxy environment variables for one-shot CLI
// subprocesses (e.g. `agy`) when useProxy is enabled. Loopback stays excluded.
func (p Proxy) SubprocessEnv(useProxy bool) map[string]string {
	if !useProxy || !p.Usable() {
		return nil
	}
	u := p.String()
	const noProxy = "127.0.0.1,localhost,::1"
	return map[string]string{
		"HTTP_PROXY":  u,
		"HTTPS_PROXY": u,
		"ALL_PROXY":   u,
		"NO_PROXY":    noProxy,
		"http_proxy":  u,
		"https_proxy": u,
		"all_proxy":   u,
		"no_proxy":    noProxy,
	}
}

// CodexProfile describes one independently logged-in Codex installation rooted
// at its own CODEX_HOME. The default profile follows the process CODEX_HOME
// environment variable and then falls back to ~/.codex.
type CodexProfile struct {
	ID       string  `json:"id"`
	Label    string  `json:"label"`
	HomePath *string `json:"homePath"`
	Enabled  *bool   `json:"enabled"`
}

const (
	DefaultCodexProfileID    = "default"
	DefaultCodexProfileLabel = "默认账号"
)

// DefaultCodexProfile matches QuotaList's built-in default Codex profile.
func DefaultCodexProfile() CodexProfile {
	enabled := true
	return CodexProfile{
		ID:      DefaultCodexProfileID,
		Label:   DefaultCodexProfileLabel,
		Enabled: &enabled,
	}
}

func (p CodexProfile) IsDefault() bool {
	return strings.TrimSpace(p.ID) == DefaultCodexProfileID
}

func (p CodexProfile) IsEnabled() bool {
	return p.Enabled == nil || *p.Enabled
}

// ProviderID keeps "codex" for the default profile and uses "codex:<id>" for
// additional profiles, matching QuotaList.
func (p CodexProfile) ProviderID() string {
	if p.IsDefault() {
		return "codex"
	}
	return "codex:" + strings.TrimSpace(p.ID)
}

func (p CodexProfile) DisplayName() string {
	cleaned := strings.TrimSpace(p.Label)
	if cleaned == "" || (p.IsDefault() && cleaned == DefaultCodexProfileLabel) {
		return "Codex"
	}
	return "Codex · " + cleaned
}

func (p CodexProfile) CleanedHomePath() string {
	if p.HomePath == nil {
		return ""
	}
	return strings.TrimSpace(*p.HomePath)
}

// WindowMapping maps JSON keypaths of a custom endpoint onto one quota window.
type WindowMapping struct {
	Label         string `json:"label"`
	UsedPath      string `json:"usedPath"`      // keypath to a 0–100 percentage
	RemainingPath string `json:"remainingPath"` // balance style: remaining / total
	TotalPath     string `json:"totalPath"`
	ResetPath     string `json:"resetPath"`  // ISO string or unix seconds/millis
	DetailUnit    string `json:"detailUnit"` // e.g. "$"
}

// CustomProvider is a user-configured third-party plan exposed over HTTP.
type CustomProvider struct {
	ID          string            `json:"id"`
	DisplayName string            `json:"displayName"`
	ShortCode   string            `json:"shortCode"`
	ColorHex    string            `json:"colorHex"`
	URL         string            `json:"url"`
	Method      string            `json:"method"`
	Headers     map[string]string `json:"headers"`
	Body        string            `json:"body"`
	Windows     []WindowMapping   `json:"windows"`
	AutoDetect  *bool             `json:"autoDetect"`
	UseProxy    bool              `json:"useProxy"`
	Enabled     *bool             `json:"enabled"`
}

// DetectEnabled reports whether heuristic field detection should run. It
// defaults to true, matching QuotaList.
func (c CustomProvider) DetectEnabled() bool {
	return c.AutoDetect == nil || *c.AutoDetect
}

// IsEnabled reports whether this custom provider is enabled. It defaults to
// true so older config files missing the key remain active.
func (c CustomProvider) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// Config is the subset of QuotaList's config this tool cares about.
type Config struct {
	ClaudeEnabled bool
	ClaudeSource  string // auto | web | oauth

	CodexEnabled  bool
	CodexProfiles []CodexProfile

	AntigravityEnabled           bool
	AntigravitySource            string // auto | app | cli
	AntigravityUseProxy          bool
	AntigravityAllowCLIExecution bool

	GeminiEnabled  bool
	GeminiSource   string // cli | web
	GeminiUseProxy bool

	CursorEnabled  bool
	CursorSource   string // app | manual
	CursorPlanMode string // auto | legacy | unified
	CursorUseProxy bool

	ZaiEnabled bool
	ZaiToken   string

	Proxy          Proxy
	ClaudeUseProxy bool
	CodexUseProxy  bool
	ZaiUseProxy    bool

	CustomProviders []CustomProvider

	// Path is where the config was read from; Found is false when the file did
	// not exist and defaults were used instead.
	Path  string
	Found bool
}

// Default mirrors QuotaList's fresh-install state: Claude and Codex on, all
// optional channels off until configured.
func Default() Config {
	return Config{
		ClaudeEnabled:     true,
		ClaudeSource:      "auto",
		CodexEnabled:      true,
		CodexProfiles:     []CodexProfile{DefaultCodexProfile()},
		AntigravitySource: "auto",
		GeminiSource:      "cli",
		CursorSource:      "app",
		CursorPlanMode:    "auto",
		Proxy:             Proxy{Type: ProxyNone},
	}
}

// raw decodes with every key optional so partial or older config files (and
// files written by a newer QuotaList) still load.
type raw struct {
	ClaudeEnabled                *bool            `json:"claudeEnabled"`
	ClaudeSource                 *string          `json:"claudeSource"`
	CodexEnabled                 *bool            `json:"codexEnabled"`
	CodexProfiles                *[]CodexProfile  `json:"codexProfiles"`
	AntigravityEnabled           *bool            `json:"antigravityEnabled"`
	AntigravitySource            *string          `json:"antigravitySource"`
	AntigravityUseProxy          *bool            `json:"antigravityUseProxy"`
	AntigravityAllowCLIExecution *bool            `json:"antigravityAllowCLIExecution"`
	GeminiEnabled                *bool            `json:"geminiEnabled"`
	GeminiSource                 *string          `json:"geminiSource"`
	GeminiUseProxy               *bool            `json:"geminiUseProxy"`
	CursorEnabled                *bool            `json:"cursorEnabled"`
	CursorSource                 *string          `json:"cursorSource"`
	CursorPlanMode               *string          `json:"cursorPlanMode"`
	CursorUseProxy               *bool            `json:"cursorUseProxy"`
	ZaiEnabled                   *bool            `json:"zaiEnabled"`
	ZaiToken                     *string          `json:"zaiToken"`
	Proxy                        *Proxy           `json:"proxy"`
	ClaudeUseProxy               *bool            `json:"claudeUseProxy"`
	CodexUseProxy                *bool            `json:"codexUseProxy"`
	ZaiUseProxy                  *bool            `json:"zaiUseProxy"`
	CustomProviders              []CustomProvider `json:"customProviders"`
}

// Load reads the config at `path`. A missing file is not an error: it yields
// the defaults, so the tool works on a machine that has never run the app.
func Load(path string) (Config, error) {
	cfg := Default()
	cfg.Path = path
	if path == "" {
		return cfg, errors.New("无法确定配置文件路径（HOME 未设置？）")
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("读取配置失败 %s: %w", path, err)
	}

	var r raw
	if err := json.Unmarshal(data, &r); err != nil {
		return cfg, fmt.Errorf("解析配置失败 %s: %w", path, err)
	}
	cfg.Found = true

	if r.ClaudeEnabled != nil {
		cfg.ClaudeEnabled = *r.ClaudeEnabled
	}
	if r.ClaudeSource != nil && strings.TrimSpace(*r.ClaudeSource) != "" {
		cfg.ClaudeSource = strings.TrimSpace(*r.ClaudeSource)
	}
	if r.CodexEnabled != nil {
		cfg.CodexEnabled = *r.CodexEnabled
	}
	if r.CodexProfiles != nil {
		cfg.CodexProfiles = normalizeCodexProfiles(*r.CodexProfiles)
	}
	if r.AntigravityEnabled != nil {
		cfg.AntigravityEnabled = *r.AntigravityEnabled
	}
	if r.AntigravitySource != nil && strings.TrimSpace(*r.AntigravitySource) != "" {
		cfg.AntigravitySource = strings.TrimSpace(*r.AntigravitySource)
	}
	if r.AntigravityUseProxy != nil {
		cfg.AntigravityUseProxy = *r.AntigravityUseProxy
	}
	if r.AntigravityAllowCLIExecution != nil {
		cfg.AntigravityAllowCLIExecution = *r.AntigravityAllowCLIExecution
	}
	if r.GeminiEnabled != nil {
		cfg.GeminiEnabled = *r.GeminiEnabled
	}
	if r.GeminiSource != nil && strings.TrimSpace(*r.GeminiSource) != "" {
		cfg.GeminiSource = strings.TrimSpace(*r.GeminiSource)
	}
	if r.GeminiUseProxy != nil {
		cfg.GeminiUseProxy = *r.GeminiUseProxy
	}
	if r.CursorEnabled != nil {
		cfg.CursorEnabled = *r.CursorEnabled
	}
	if r.CursorSource != nil && strings.TrimSpace(*r.CursorSource) != "" {
		cfg.CursorSource = strings.TrimSpace(*r.CursorSource)
	}
	if r.CursorPlanMode != nil && strings.TrimSpace(*r.CursorPlanMode) != "" {
		cfg.CursorPlanMode = strings.TrimSpace(*r.CursorPlanMode)
	}
	if r.CursorUseProxy != nil {
		cfg.CursorUseProxy = *r.CursorUseProxy
	}
	if r.ZaiEnabled != nil {
		cfg.ZaiEnabled = *r.ZaiEnabled
	}
	if r.ZaiToken != nil {
		cfg.ZaiToken = *r.ZaiToken
	}
	if r.Proxy != nil {
		cfg.Proxy = *r.Proxy
	}
	if r.ClaudeUseProxy != nil {
		cfg.ClaudeUseProxy = *r.ClaudeUseProxy
	}
	if r.CodexUseProxy != nil {
		cfg.CodexUseProxy = *r.CodexUseProxy
	}
	if r.ZaiUseProxy != nil {
		cfg.ZaiUseProxy = *r.ZaiUseProxy
	}
	cfg.CustomProviders = r.CustomProviders
	return cfg, nil
}

func normalizeCodexProfiles(in []CodexProfile) []CodexProfile {
	out := make([]CodexProfile, 0, len(in))
	for i, p := range in {
		p.ID = strings.TrimSpace(p.ID)
		if p.ID == "" {
			p.ID = fmt.Sprintf("profile-%d", i+1)
		}
		p.Label = strings.TrimSpace(p.Label)
		if p.HomePath != nil {
			cleaned := strings.TrimSpace(*p.HomePath)
			if cleaned == "" {
				p.HomePath = nil
			} else {
				p.HomePath = &cleaned
			}
		}
		out = append(out, p)
	}
	return out
}
