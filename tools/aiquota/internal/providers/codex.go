package providers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/config"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/httpjson"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/jsonpath"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/quota"
)

const codexDefaultAPIURL = "https://chatgpt.com/backend-api/wham/usage"

// Codex reads one Codex profile's usage the same way QuotaList does: prefer
// the live ChatGPT usage API, falling back to the most recent local session
// file's `rate_limits` (marked `stale` when API failed). Plan, account and
// expiry come from `auth.json` and the API response.
type Codex struct {
	id           string
	name         string
	profileLabel string
	homePath     string
	homeErr      string
	client       *httpjson.Client
	apiURL       string
}

func NewCodex(cfg config.Config) *Codex {
	return NewCodexProfile(config.DefaultCodexProfile(), cfg, "", os.Getenv)
}

func NewCodexProfile(profile config.CodexProfile, cfg config.Config, userHome string, getenv func(string) string) *Codex {
	if userHome == "" {
		userHome, _ = os.UserHomeDir()
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	resolved, err := resolveCodexHome(profile, userHome, getenv)
	p := &Codex{
		id:           profile.ProviderID(),
		name:         profile.DisplayName(),
		profileLabel: strings.TrimSpace(profile.Label),
		client:       httpjson.New(cfg.Proxy, cfg.CodexUseProxy, 15*time.Second),
		apiURL:       codexDefaultAPIURL,
	}
	if err != nil {
		p.homeErr = err.Error()
	} else {
		p.homePath = resolved
	}
	return p
}

func (p *Codex) ID() string      { return p.id }
func (p *Codex) BrandID() string { return "codex" }
func (p *Codex) Name() string    { return p.name }

func (p *Codex) CacheKey() string {
	if p.homePath != "" {
		return p.id + "|" + p.homePath
	}
	return p.id
}

// resolveCodexHome mirrors QuotaList's CodexHomeResolver:
//   - Explicit profile.HomePath must exist and be a readable directory.
//   - Default profile with nil HomePath checks $CODEX_HOME (must exist if set),
//     then falls back to ~/.codex (missing default ~/.codex is allowed so first
//     run yields a friendly no_data state).
func resolveCodexHome(profile config.CodexProfile, userHome string, getenv func(string) string) (string, error) {
	if raw := profile.CleanedHomePath(); raw != "" {
		return validateCodexPath(raw, userHome, true)
	}
	if !profile.IsDefault() {
		return "", errors.New("请指定 CODEX_HOME 目录")
	}
	if ambient := strings.TrimSpace(getenv("CODEX_HOME")); ambient != "" {
		return validateCodexPath(ambient, userHome, true)
	}
	if userHome == "" {
		return "", errors.New("无法确定用户主目录")
	}
	return validateCodexPath(filepath.Join(userHome, ".codex"), userHome, false)
}

func validateCodexPath(raw, userHome string, requireExists bool) (string, error) {
	path := strings.TrimSpace(raw)
	if path == "" {
		return "", errors.New("请指定 CODEX_HOME 目录")
	}
	if path == "~" {
		path = userHome
	} else if strings.HasPrefix(path, "~/") {
		path = filepath.Join(userHome, path[2:])
	} else if strings.HasPrefix(path, "~") {
		return "", errors.New("仅支持 ~ 或 ~/ 开头的当前用户目录")
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("CODEX_HOME 必须是绝对路径")
	}
	clean := filepath.Clean(path)
	info, err := os.Stat(clean)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if requireExists {
				return "", errors.New("CODEX_HOME 目录不存在")
			}
			return clean, nil
		}
		return "", errors.New("CODEX_HOME 目录不可读")
	}
	if !info.IsDir() {
		return "", errors.New("CODEX_HOME 路径不是目录")
	}
	f, err := os.Open(clean)
	if err != nil {
		return "", errors.New("CODEX_HOME 目录不可读")
	}
	f.Close()
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved, nil
	}
	return clean, nil
}

func (p *Codex) Fetch(ctx context.Context) quota.Snapshot {
	if p.homeErr != "" {
		return quota.FailWithBrand(p.ID(), p.BrandID(), p.Name(), quota.StateError, p.homeErr)
	}

	auth := codexAuthInfo(p.homePath)

	var windows []quota.Window
	source := ""
	apiFailed := false
	usedLocalFallback := false
	apiFailureMsg := ""
	var retryAfter *time.Time
	apiEmail := ""

	if auth.accessToken != "" {
		var w []quota.Window
		w, apiEmail, apiFailureMsg, retryAfter = p.fetchAPIWindows(ctx, auth.accessToken, auth.accountID)
		if len(w) > 0 {
			windows = w
			source = "usage_api"
		} else {
			apiFailed = true
		}
	}
	if len(windows) == 0 {
		if w := codexLatestWindows(p.homePath); len(w) > 0 {
			windows = w
			source = "session_file"
			usedLocalFallback = true
		}
	}

	account := firstNonEmpty(apiEmail, auth.email, auth.accountID, p.profileLabel)

	if len(windows) == 0 {
		if auth.plan == "" && auth.validUntil == nil && auth.email == "" {
			return quota.FailWithBrand(p.ID(), p.BrandID(), p.Name(), quota.StateNoData, "未找到 Codex 登录信息（先运行 `codex` 登录）")
		}
		errMsg := apiFailureMsg
		if errMsg == "" {
			errMsg = "额度接口暂不可用"
		}
		return quota.Snapshot{
			ID: p.ID(), BrandID: p.BrandID(), Name: p.Name(),
			Account: account, Plan: auth.plan,
			State: quota.StateError, Error: errMsg,
			FetchedAt: time.Now(), ValidUntil: auth.validUntil,
			RetryAfter: retryAfter,
		}
	}

	state := quota.StateOK
	staleMsg := ""
	if apiFailed && usedLocalFallback {
		state = quota.StateStale
		if apiFailureMsg != "" {
			staleMsg = apiFailureMsg
		} else {
			staleMsg = "本地数据 · API 暂不可用"
		}
	}

	return quota.Snapshot{
		ID: p.ID(), BrandID: p.BrandID(), Name: p.Name(),
		Account: account, Plan: auth.plan,
		State: state, Error: staleMsg, Source: source,
		Windows: windows, FetchedAt: time.Now(), ValidUntil: auth.validUntil,
	}
}

func (p *Codex) fetchAPIWindows(ctx context.Context, accessToken, accountID string) ([]quota.Window, string, string, *time.Time) {
	headers := map[string]string{
		"Authorization": "Bearer " + accessToken,
		"Accept":        "application/json",
		"User-Agent":    "aiquota",
	}
	if accountID != "" {
		headers["ChatGPT-Account-Id"] = accountID
	}
	res := p.client.Fetch(ctx, "GET", p.apiURL, headers, nil)
	switch res.Kind {
	case httpjson.KindStatus:
		switch res.StatusCode {
		case 401, 403:
			return nil, "", "Codex 登录可能已过期，请在终端重新 codex login", nil
		case 429:
			until := res.RetryAfter
			if until == nil {
				t := time.Now().Add(60 * time.Second)
				until = &t
			}
			return nil, "", "Codex 用量接口限流中，稍后自动重试", until
		default:
			return nil, "", "", nil
		}
	case httpjson.KindSuccess:
	default:
		return nil, "", "", nil
	}

	body, ok := res.Body.(map[string]any)
	if !ok {
		return nil, "", "", nil
	}
	rateLimit, ok := body["rate_limit"].(map[string]any)
	if !ok {
		return nil, "", "", nil
	}
	email := ""
	if s, ok := stringField(body, "email"); ok {
		email = strings.ToLower(strings.TrimSpace(s))
	}

	var windows []quota.Window
	if w := codexWindowUsedPercent(rateLimit, "primary_window", "5h", "5小时", "reset_at", "limit_window_seconds", 1); w != nil {
		windows = append(windows, *w)
	}
	if w := codexWindowUsedPercent(rateLimit, "secondary_window", "7d", "一周", "reset_at", "limit_window_seconds", 1); w != nil {
		windows = append(windows, *w)
	}
	return windows, email, "", nil
}

func codexWindowUsedPercent(m map[string]any, key, fallbackKey, fallbackLabel, resetField, durationField string, durationUnitSeconds float64) *quota.Window {
	dict, ok := m[key].(map[string]any)
	if !ok {
		return nil
	}
	used, ok := jsonpath.Number(dict["used_percent"])
	if !ok {
		return nil
	}
	var resetAt *time.Time
	if t, ok := jsonpath.Date(dict[resetField]); ok {
		resetAt = &t
	}
	var durSecs float64
	hasDur := false
	if rawDur, ok := jsonpath.Number(dict[durationField]); ok && rawDur > 0 {
		durSecs = rawDur * durationUnitSeconds
		hasDur = true
	}
	winKey := codexWindowKey(durSecs, hasDur, fallbackKey)
	winLabel := codexWindowLabel(durSecs, hasDur, fallbackLabel)
	w := quota.NewWindow(winKey, winLabel, used, resetAt)
	if hasDur {
		w = w.WithDuration(int64(math.Round(durSecs)))
	}
	return &w
}

// codexWindowLabel names a window by its real length so weekly-only plans
// reporting one slot under "primary" aren't mislabeled as "5小时".
func codexWindowLabel(seconds float64, ok bool, fallback string) string {
	if !ok || seconds <= 0 {
		return fallback
	}
	if math.Abs(seconds-5*3600) <= 1800 {
		return "5小时"
	}
	if math.Abs(seconds-7*86400) <= 86400 {
		return "一周"
	}
	if seconds < 86400 {
		h := int(math.Round(seconds / 3600))
		if h < 1 {
			h = 1
		}
		return fmt.Sprintf("%d小时", h)
	}
	return fmt.Sprintf("%d天", int(math.Round(seconds/86400)))
}

func codexWindowKey(seconds float64, ok bool, fallback string) string {
	if !ok || seconds <= 0 {
		return fallback
	}
	if math.Abs(seconds-5*3600) <= 1800 {
		return "5h"
	}
	if math.Abs(seconds-7*86400) <= 86400 {
		return "7d"
	}
	if seconds < 86400 {
		h := int(math.Round(seconds / 3600))
		if h < 1 {
			h = 1
		}
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dd", int(math.Round(seconds/86400)))
}

// codexLatestWindows reads `token_count.rate_limits` from the newest line of
// the most recently modified session JSONL file under homePath/sessions.
func codexLatestWindows(homePath string) []quota.Window {
	if homePath == "" {
		return nil
	}
	root := filepath.Join(homePath, "sessions")
	latest := latestJSONL(root)
	if latest == "" {
		return nil
	}
	text := tailFile(latest, 512*1024)
	if text == "" {
		return nil
	}

	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			continue
		}
		payload, ok := obj["payload"].(map[string]any)
		if !ok || payload["type"] != "token_count" {
			continue
		}
		rateLimits, ok := payload["rate_limits"].(map[string]any)
		if !ok {
			continue
		}
		var windows []quota.Window
		if w := codexWindowUsedPercent(rateLimits, "primary", "5h", "5小时", "resets_at", "window_minutes", 60); w != nil {
			windows = append(windows, *w)
		}
		if w := codexWindowUsedPercent(rateLimits, "secondary", "7d", "一周", "resets_at", "window_minutes", 60); w != nil {
			windows = append(windows, *w)
		}
		return windows
	}
	return nil
}

func latestJSONL(root string) string {
	if fast := latestJSONLInNewestBranches(root, 0); fast != "" {
		return fast
	}
	var latestPath string
	var latestMod time.Time
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".jsonl" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.ModTime().After(latestMod) {
			latestMod = info.ModTime()
			latestPath = path
		}
		return nil
	})
	return latestPath
}

// latestJSONLInNewestBranches mirrors QuotaList's fast YYYY/MM/DD branch walk,
// checking the newest 3 subdirectories per level (up to depth 4) instead of
// stat'ing the entire lifetime archive.
func latestJSONLInNewestBranches(dir string, depth int) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var bestFile string
	var bestMod time.Time
	var subdirs []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		full := filepath.Join(dir, name)
		if e.IsDir() {
			subdirs = append(subdirs, name)
			continue
		}
		if filepath.Ext(name) != ".jsonl" {
			continue
		}
		if info, err := e.Info(); err == nil {
			if bestFile == "" || info.ModTime().After(bestMod) {
				bestMod = info.ModTime()
				bestFile = full
			}
		}
	}
	if bestFile != "" {
		return bestFile
	}
	if depth >= 4 || len(subdirs) == 0 {
		return ""
	}
	sort.Slice(subdirs, func(i, j int) bool { return subdirs[i] > subdirs[j] })
	limit := 3
	if len(subdirs) < limit {
		limit = len(subdirs)
	}
	for _, name := range subdirs[:limit] {
		if found := latestJSONLInNewestBranches(filepath.Join(dir, name), depth+1); found != "" {
			return found
		}
	}
	return ""
}

func tailFile(path string, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return ""
	}
	start := int64(0)
	if info.Size() > maxBytes {
		start = info.Size() - maxBytes
	}
	if _, err := f.Seek(start, 0); err != nil {
		return ""
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	if start > 0 {
		if idx := strings.IndexByte(string(data), '\n'); idx >= 0 {
			return string(data[idx+1:])
		}
	}
	return string(data)
}

type codexAuth struct {
	plan        string
	validUntil  *time.Time
	accessToken string
	accountID   string
	email       string
}

func codexAuthInfo(homePath string) codexAuth {
	if homePath == "" {
		return codexAuth{}
	}
	data, err := os.ReadFile(filepath.Join(homePath, "auth.json"))
	if err != nil {
		return codexAuth{}
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return codexAuth{}
	}

	var info codexAuth
	tokens, _ := doc["tokens"].(map[string]any)
	if s, ok := stringField(tokens, "access_token"); ok {
		info.accessToken = s
	} else if s, ok := stringField(doc, "access_token"); ok {
		info.accessToken = s
	}
	if s, ok := stringField(tokens, "account_id"); ok {
		info.accountID = s
	} else if s, ok := stringField(doc, "account_id"); ok {
		info.accountID = s
	}

	idToken, _ := stringField(tokens, "id_token")
	if idToken == "" {
		idToken, _ = stringField(doc, "id_token")
	}
	if idToken != "" {
		if claims, ok := parseJWT(idToken); ok {
			if auth, ok := claims["https://api.openai.com/auth"].(map[string]any); ok {
				if plan, ok := auth["chatgpt_plan_type"].(string); ok && plan != "" {
					info.plan = strings.ToUpper(plan[:1]) + plan[1:]
				}
				info.validUntil = codexNonExpired(auth["chatgpt_subscription_active_until"])
				if info.accountID == "" {
					if aid, ok := stringField(auth, "chatgpt_account_id"); ok {
						info.accountID = aid
					}
				}
			}
			info.email = extractCodexEmail(claims)
		}
	}
	if info.email == "" && info.accessToken != "" {
		if claims, ok := parseJWT(info.accessToken); ok {
			info.email = extractCodexEmail(claims)
		}
	}
	if info.email == "" {
		if rawEmail, ok := stringField(doc, "email"); ok {
			info.email = strings.ToLower(strings.TrimSpace(rawEmail))
		}
	}
	return info
}

func extractCodexEmail(claims map[string]any) string {
	if s, ok := stringField(claims, "email"); ok {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			return strings.ToLower(trimmed)
		}
	}
	if prof, ok := claims["https://api.openai.com/profile"].(map[string]any); ok {
		if s, ok := stringField(prof, "email"); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				return strings.ToLower(trimmed)
			}
		}
	}
	for _, key := range []string{"preferred_username", "name"} {
		if s, ok := stringField(claims, key); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func codexNonExpired(v any) *time.Time {
	t, ok := jsonpath.Date(v)
	if !ok || !t.After(time.Now()) {
		return nil
	}
	return &t
}

func parseJWT(token string) (map[string]any, bool) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil, false
	}
	seg := parts[1]
	if m := len(seg) % 4; m != 0 {
		seg += strings.Repeat("=", 4-m)
	}
	data, err := base64.URLEncoding.DecodeString(seg)
	if err != nil {
		return nil, false
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, false
	}
	return out, true
}

func stringField(m map[string]any, key string) (string, bool) {
	if m == nil {
		return "", false
	}
	s, ok := m[key].(string)
	return s, ok && s != ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
