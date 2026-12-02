package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/config"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/httpjson"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/jsonpath"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/quota"
)

const (
	claudeFiveHourSeconds int64 = 5 * 3600
	claudeWeeklySeconds   int64 = 7 * 86400
	claudeDefaultAPIURL         = "https://api.anthropic.com/api/oauth/usage"
)

// Claude reads Claude Code's local OAuth credential and calls the same usage
// API the CLI itself uses. Unlike QuotaList there is no Web-cookie / Keychain
// path here: CLI stays strictly cross-platform and read-only on local files.
type Claude struct {
	source  string
	client  *httpjson.Client
	homeDir string
	apiURL  string
}

func NewClaude(cfg config.Config) *Claude {
	home, _ := os.UserHomeDir()
	return &Claude{
		source:  strings.ToLower(strings.TrimSpace(cfg.ClaudeSource)),
		client:  httpjson.New(cfg.Proxy, cfg.ClaudeUseProxy, 15*time.Second),
		homeDir: home,
		apiURL:  claudeDefaultAPIURL,
	}
}

func (p *Claude) ID() string      { return "claude" }
func (p *Claude) BrandID() string { return "claude" }
func (p *Claude) Name() string    { return "Claude" }

func (p *Claude) CacheKey() string {
	src := p.source
	if src == "" {
		src = "auto"
	}
	return "claude:" + src
}

func (p *Claude) Fetch(ctx context.Context) quota.Snapshot {
	if p.source == "web" {
		return quota.Fail(p.ID(), p.Name(), quota.StateNoData, "Claude Web 模式依赖桌面端钥匙链 Cookie，CLI 仅支持本机 Claude Code OAuth（请使用 auto 或 oauth）")
	}

	cred, err := claudeCredentialFrom(p.homeDir)
	if err != nil {
		return quota.Fail(p.ID(), p.Name(), quota.StateNoData, "未找到 Claude Code 登录凭据（先运行 `claude` 登录）")
	}
	if cred.expiresAt > 0 && time.Now().Unix() >= cred.expiresAt-60 {
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "Claude Code 登录凭据已过期，运行一次 `claude` 命令即可自动刷新；仍不行再重新登录")
	}

	res := p.client.Fetch(ctx, "GET", p.apiURL, map[string]string{
		"Authorization":  "Bearer " + cred.token,
		"Accept":         "application/json",
		"Content-Type":   "application/json",
		"anthropic-beta": "oauth-2025-04-20",
		"User-Agent":     "claude-code/2.1.0",
	}, nil)

	switch res.Kind {
	case httpjson.KindTransport:
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "网络请求失败")
	case httpjson.KindTooLarge:
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "Claude 响应数据过大")
	case httpjson.KindNotJSON:
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "响应解析失败")
	case httpjson.KindStatus:
		snap := quota.Fail(p.ID(), p.Name(), quota.StateError, claudeStatusMessage(res))
		if res.StatusCode == 429 {
			until := res.RetryAfter
			if until == nil {
				t := time.Now().Add(60 * time.Second)
				until = &t
			}
			snap.RetryAfter = until
		}
		return snap
	}

	body, ok := res.Body.(map[string]any)
	if !ok {
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "响应解析失败")
	}

	var windows []quota.Window
	if w := claudeWindow(body, "five_hour", "5h", "5小时", claudeFiveHourSeconds); w != nil {
		windows = append(windows, *w)
	}
	if w := claudeWindow(body, "seven_day", "7d", "一周", claudeWeeklySeconds); w != nil {
		windows = append(windows, *w)
	}
	if w := claudeWindow(body, "seven_day_sonnet", "7d_sonnet", "Sonnet", claudeWeeklySeconds); w != nil {
		windows = append(windows, *w)
	}
	if w := claudeWindow(body, "seven_day_opus", "7d_opus", "Opus", claudeWeeklySeconds); w != nil {
		windows = append(windows, *w)
	}
	if len(windows) == 0 {
		return quota.Fail(p.ID(), p.Name(), quota.StateError, "未识别到 Claude 额度字段")
	}

	account := cred.account
	if account == "" {
		account = quota.MaskCredential(cred.token)
	}

	return quota.Snapshot{
		ID: p.ID(), BrandID: p.BrandID(), Name: p.Name(),
		Account: account, Plan: "Claude Code",
		State: quota.StateOK, Source: "oauth_usage_api",
		Windows: windows, FetchedAt: time.Now(),
		ValidUntil: claudeValidUntil(body),
	}
}

func claudeStatusMessage(res httpjson.Result) string {
	switch res.StatusCode {
	case 401, 403:
		return "Claude 登录已失效，请重新登录"
	case 429:
		if res.RetryAfter != nil {
			return fmt.Sprintf("Claude 请求过于频繁，%s 后再试", quota.FormatLocal(*res.RetryAfter))
		}
		return "Claude 请求过于频繁，稍后再试"
	default:
		return fmt.Sprintf("Claude 接口异常 HTTP %d", res.StatusCode)
	}
}

func claudeWindow(body map[string]any, key, windowKey, label string, durationSeconds int64) *quota.Window {
	dict, ok := body[key].(map[string]any)
	if !ok {
		return nil
	}
	util, ok := jsonpath.Number(dict["utilization"])
	if !ok {
		util, ok = jsonpath.Number(dict["percent"])
	}
	if !ok {
		return nil
	}
	var resetAt *time.Time
	if t, ok := jsonpath.Date(dict["resets_at"]); ok {
		resetAt = &t
	}
	w := quota.NewWindow(windowKey, label, util, resetAt).WithDuration(durationSeconds)
	return &w
}

var claudeValidUntilKeys = map[string]bool{
	"subscription_active_until": true, "subscriptionActiveUntil": true,
	"current_period_end": true, "currentPeriodEnd": true,
	"next_billing_date": true, "nextBillingDate": true,
	"renewal_date": true, "renewalDate": true,
	"expires_at": true, "expiresAt": true,
	"expiration": true, "expires": true,
	"active_until": true, "activeUntil": true,
	"valid_until": true, "validUntil": true,
}

func claudeValidUntil(v any) *time.Time {
	queue := []any{v}
	for len(queue) > 0 {
		var next []any
		for _, node := range queue {
			switch t := node.(type) {
			case map[string]any:
				for k, val := range t {
					if claudeValidUntilKeys[k] {
						if d, ok := jsonpath.Date(val); ok {
							return &d
						}
					}
				}
				for _, val := range t {
					next = append(next, val)
				}
			case []any:
				next = append(next, t...)
			}
		}
		queue = next
	}
	return nil
}

type claudeCred struct {
	token     string
	expiresAt int64 // unix seconds
	account   string
}

func claudeCredentialFrom(home string) (claudeCred, error) {
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return claudeCred{}, err
		}
	}
	path := filepath.Join(home, ".claude", ".credentials.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return claudeCred{}, err
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return claudeCred{}, err
	}
	oauth, ok := root["claudeAiOauth"].(map[string]any)
	if !ok {
		return claudeCred{}, fmt.Errorf("missing claudeAiOauth in %s", path)
	}
	token, _ := stringField(oauth, "accessToken")
	if token == "" {
		return claudeCred{}, fmt.Errorf("no access token in %s", path)
	}
	expMs, _ := jsonpath.Number(oauth["expiresAt"])
	account := extractClaudeAccount(oauth, root)
	if account == "" {
		account = readClaudeConfigAccount(home)
	}
	return claudeCred{
		token:     token,
		expiresAt: int64(expMs / 1000),
		account:   account,
	}, nil
}

func extractClaudeAccount(dicts ...map[string]any) string {
	for _, d := range dicts {
		for _, key := range []string{"emailAddress", "email_address", "email", "account", "displayName"} {
			if val, ok := stringField(d, key); ok {
				val = strings.TrimSpace(val)
				if val != "" {
					if strings.Contains(val, "@") {
						return strings.ToLower(val)
					}
					return val
				}
			}
		}
	}
	return ""
}

func readClaudeConfigAccount(home string) string {
	path := filepath.Join(home, ".claude.json")
	info, err := os.Stat(path)
	if err != nil || info.Size() <= 0 || info.Size() > 512*1024 {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return ""
	}
	oauthAccount, ok := root["oauthAccount"].(map[string]any)
	if !ok {
		return ""
	}
	if email, ok := stringField(oauthAccount, "emailAddress"); ok {
		if trimmed := strings.TrimSpace(email); trimmed != "" {
			return strings.ToLower(trimmed)
		}
	}
	if name, ok := stringField(oauthAccount, "displayName"); ok {
		return strings.TrimSpace(name)
	}
	return ""
}
