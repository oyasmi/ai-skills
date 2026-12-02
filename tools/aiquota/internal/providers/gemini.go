package providers

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/oyasmi/ai-skills/tools/aiquota/internal/config"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/httpjson"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/jsonpath"
	"github.com/oyasmi/ai-skills/tools/aiquota/internal/quota"
)

const (
	geminiDefaultTokenURL       = "https://oauth2.googleapis.com/token"
	geminiDefaultCodeAssistURL  = "https://cloudcode-pa.googleapis.com/v1internal:loadCodeAssist"
	geminiDefaultQuotaURL       = "https://cloudcode-pa.googleapis.com/v1internal:retrieveUserQuota"
	geminiTokenSafetyWindow     = 60 * time.Second
	geminiDefaultCooldown       = 60 * time.Second
	geminiCodeAssistMetaPayload = `{"metadata":{"ideType":"GEMINI_CLI","pluginType":"GEMINI"}}`
)

// Gemini queries Google Gemini CLI quota strictly read-only from
// ~/.gemini/oauth_creds.json. Expired tokens are refreshed in memory only
// (never written back to disk). Web Cookie mode relies on macOS Keychain and
// is not silently mixed with CLI credentials.
type Gemini struct {
	source        string
	client        *httpjson.Client
	homeDir       string
	getenv        func(string) string
	tokenURL      string
	codeAssistURL string
	quotaURL      string
	now           func() time.Time
}

func NewGemini(cfg config.Config) *Gemini {
	home, _ := os.UserHomeDir()
	src := strings.ToLower(strings.TrimSpace(cfg.GeminiSource))
	if src == "" {
		src = "cli"
	}
	return &Gemini{
		source:        src,
		client:        httpjson.New(cfg.Proxy, cfg.GeminiUseProxy, 12*time.Second),
		homeDir:       home,
		getenv:        os.Getenv,
		tokenURL:      geminiDefaultTokenURL,
		codeAssistURL: geminiDefaultCodeAssistURL,
		quotaURL:      geminiDefaultQuotaURL,
		now:           time.Now,
	}
}

func (p *Gemini) ID() string      { return "gemini" }
func (p *Gemini) BrandID() string { return "gemini" }
func (p *Gemini) Name() string    { return "Gemini" }

func (p *Gemini) CacheKey() string {
	return "gemini:" + p.source
}

func (p *Gemini) Fetch(ctx context.Context) quota.Snapshot {
	if p.source == "web" {
		return quota.Fail(p.ID(), p.Name(), quota.StateNoData, "Gemini Web 模式依赖桌面端钥匙链 Cookie，CLI 仅支持本机 Gemini CLI OAuth（请将 geminiSource 设为 cli）")
	}

	cred, state, msg := p.loadCLICredential()
	if state != "" {
		return quota.Fail(p.ID(), p.Name(), state, msg)
	}

	rejectedDiskToken := false
	for attempt := 0; attempt <= 1; attempt++ {
		accessToken, idToken, errSnap := p.resolveCLIAccessToken(ctx, cred, rejectedDiskToken)
		if errSnap != nil {
			return *errSnap
		}

		claims := decodeGeminiJWTClaims(idToken)
		domain := firstNonEmpty(claims.hostedDomain, cred.hostedDomain)
		if cred.subject != "" && claims.subject != "" && cred.subject != claims.subject {
			return quota.Fail(p.ID(), p.Name(), quota.StateError, "刷新后的 Gemini 身份与本机登录态不一致，请检查当前账号。")
		}

		assist := geminiCodeAssistStatus{}
		// Optional metadata call (short cap so quota request always keeps budget).
		assistCtx, assistCancel := context.WithTimeout(ctx, 3*time.Second)
		assistRes := p.client.Fetch(assistCtx, "POST", p.codeAssistURL, map[string]string{
			"Authorization": "Bearer " + accessToken,
			"Content-Type":  "application/json",
			"Accept":        "application/json",
		}, []byte(geminiCodeAssistMetaPayload))
		assistCancel()

		switch assistRes.Kind {
		case httpjson.KindSuccess:
			if parsed, ok := parseGeminiCodeAssistStatus(assistRes.Body, domain); ok {
				assist = parsed
			}
		case httpjson.KindStatus:
			if assistRes.StatusCode == 401 {
				if attempt == 0 && !rejectedDiskToken && cred.refreshToken != "" {
					rejectedDiskToken = true
					continue
				}
				return quota.Fail(p.ID(), p.Name(), quota.StateError, "Gemini CLI 登录已过期，请在终端运行 gemini 重新登录。")
			}
			if assistRes.StatusCode == 429 {
				return p.rateLimitSnap(assistRes.RetryAfter)
			}
			if domain == "" && isGeminiUnsupportedClientBody(assistRes.RawBody) {
				assist.isConsumerClientUnsupported = true
			}
		}

		quotaPayload := []byte("{}")
		if assist.projectID != "" {
			if encoded, err := json.Marshal(map[string]string{"project": assist.projectID}); err == nil {
				quotaPayload = encoded
			}
		}

		qRes := p.client.Fetch(ctx, "POST", p.quotaURL, map[string]string{
			"Authorization": "Bearer " + accessToken,
			"Content-Type":  "application/json",
			"Accept":        "application/json",
		}, quotaPayload)

		switch qRes.Kind {
		case httpjson.KindSuccess:
			windows, parseErr := parseGeminiCLIQuotaResponse(qRes.Body, qRes.RawBody, assist, domain)
			if parseErr == "consumer_deprecated" {
				return quota.Fail(p.ID(), p.Name(), quota.StateError, "服务端明确返回当前 Gemini CLI 客户端不受支持；可尝试 Antigravity 渠道，或切换为 Gemini 网页 Cookie。")
			}
			if parseErr == "no_buckets" {
				return quota.Fail(p.ID(), p.Name(), quota.StateError, "当前 Google 账号未返回 Gemini CLI 额度窗口。")
			}
			if parseErr != "" {
				return quota.Fail(p.ID(), p.Name(), quota.StateError, "Gemini 用量响应无法解析。")
			}
			account := firstNonEmpty(claims.email, cred.email, domain, claims.subject, cred.subject)
			return quota.Snapshot{
				ID: p.ID(), BrandID: p.BrandID(), Name: p.Name(),
				Account: account,
				Plan:    resolveGeminiCLIPlanName(assist, domain),
				State:   quota.StateOK, Source: "gemini_cli_oauth",
				Windows: windows, FetchedAt: p.now(),
			}
		case httpjson.KindStatus:
			if qRes.StatusCode == 401 {
				if attempt == 0 && !rejectedDiskToken && cred.refreshToken != "" {
					rejectedDiskToken = true
					continue
				}
				return quota.Fail(p.ID(), p.Name(), quota.StateError, "Gemini CLI 登录已过期，请在终端运行 gemini 重新登录。")
			}
			if qRes.StatusCode == 403 {
				if isGeminiUnsupportedAccount(assist, domain, qRes.RawBody) {
					return quota.Fail(p.ID(), p.Name(), quota.StateError, "服务端明确返回当前 Gemini CLI 客户端不受支持；可尝试 Antigravity 渠道，或切换为 Gemini 网页 Cookie。")
				}
				return quota.Fail(p.ID(), p.Name(), quota.StateError, "Gemini 拒绝访问：请检查账号资格、Code Assist 授权与项目权限。")
			}
			if qRes.StatusCode == 429 {
				return p.rateLimitSnap(qRes.RetryAfter)
			}
			if qRes.StatusCode >= 400 && qRes.StatusCode < 500 &&
				isGeminiUnsupportedClientBody(qRes.RawBody) &&
				isGeminiUnsupportedAccount(assist, domain, qRes.RawBody) {
				return quota.Fail(p.ID(), p.Name(), quota.StateError, "服务端明确返回当前 Gemini CLI 客户端不受支持；可尝试 Antigravity 渠道，或切换为 Gemini 网页 Cookie。")
			}
			return quota.Fail(p.ID(), p.Name(), quota.StateError, "网络暂不可用，请稍后重试。")
		case httpjson.KindTooLarge, httpjson.KindNotJSON:
			return quota.Fail(p.ID(), p.Name(), quota.StateError, "Gemini 用量响应无法解析。")
		default:
			return quota.Fail(p.ID(), p.Name(), quota.StateError, "网络暂不可用，请稍后重试。")
		}
	}

	return quota.Fail(p.ID(), p.Name(), quota.StateError, "Gemini CLI 登录已过期，请在终端运行 gemini 重新登录。")
}

func (p *Gemini) rateLimitSnap(retryAfter *time.Time) quota.Snapshot {
	snap := quota.Fail(p.ID(), p.Name(), quota.StateError, "Gemini 请求过于频繁，请稍后再试。")
	if retryAfter != nil && retryAfter.After(p.now()) {
		snap.RetryAfter = retryAfter
	} else {
		until := p.now().Add(geminiDefaultCooldown)
		snap.RetryAfter = &until
	}
	return snap
}

type geminiCLICred struct {
	accessToken  string
	refreshToken string
	idToken      string
	expiryDate   *time.Time
	email        string
	subject      string
	hostedDomain string
}

type geminiJWTClaims struct {
	email        string
	subject      string
	hostedDomain string
}

func (p *Gemini) loadCLICredential() (geminiCLICred, quota.State, string) {
	home := p.homeDir
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	geminiDir := filepath.Join(home, ".gemini")
	if authType := readGeminiSelectedAuthType(filepath.Join(geminiDir, "settings.json")); authType != "" {
		switch authType {
		case "api-key", "gemini-api-key":
			return geminiCLICred{}, quota.StateError, "当前 Gemini CLI 使用 API Key 认证（按量计费，无订阅配额窗口）。"
		case "vertex-ai":
			return geminiCLICred{}, quota.StateError, "当前 Gemini CLI 使用 Vertex AI 认证（GCP 项目计费，无订阅配额窗口）。"
		}
	}

	credsPath := filepath.Join(geminiDir, "oauth_creds.json")
	info, err := os.Stat(credsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return geminiCLICred{}, quota.StateNoData, "未检测到 Gemini CLI 登录态（~/.gemini/oauth_creds.json）。"
		}
		return geminiCLICred{}, quota.StateError, "本机 Gemini CLI 凭据文件无效或无法解析。"
	}
	if info.Size() <= 0 || info.Size() > 256*1024 {
		return geminiCLICred{}, quota.StateError, "本机 Gemini CLI 凭据文件无效或无法解析。"
	}
	data, err := os.ReadFile(credsPath)
	if err != nil {
		return geminiCLICred{}, quota.StateError, "本机 Gemini CLI 凭据文件无效或无法解析。"
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return geminiCLICred{}, quota.StateError, "本机 Gemini CLI 凭据文件无效或无法解析。"
	}

	accessToken, _ := stringField(doc, "access_token")
	refreshToken, _ := stringField(doc, "refresh_token")
	idToken, _ := stringField(doc, "id_token")
	accessToken = strings.TrimSpace(accessToken)
	refreshToken = strings.TrimSpace(refreshToken)
	idToken = strings.TrimSpace(idToken)

	if accessToken == "" && refreshToken == "" {
		return geminiCLICred{}, quota.StateNoData, "未检测到 Gemini CLI 登录态（~/.gemini/oauth_creds.json）。"
	}

	var expiry *time.Time
	if rawExp, ok := jsonpath.Number(doc["expiry_date"]); ok && rawExp > 0 {
		var t time.Time
		if rawExp > 100_000_000_000 {
			t = time.UnixMilli(int64(rawExp))
		} else {
			t = time.Unix(int64(rawExp), 0)
		}
		expiry = &t
	}

	claims := decodeGeminiJWTClaims(idToken)
	email := claims.email
	if email == "" {
		email = readGeminiActiveGoogleEmail(filepath.Join(geminiDir, "google_accounts.json"))
	}

	return geminiCLICred{
		accessToken:  accessToken,
		refreshToken: refreshToken,
		idToken:      idToken,
		expiryDate:   expiry,
		email:        email,
		subject:      claims.subject,
		hostedDomain: claims.hostedDomain,
	}, "", ""
}

func (p *Gemini) resolveCLIAccessToken(ctx context.Context, cred geminiCLICred, forceRefresh bool) (string, string, *quota.Snapshot) {
	now := p.now()
	diskValid := false
	if !forceRefresh && cred.accessToken != "" {
		if cred.expiryDate == nil {
			diskValid = cred.refreshToken == ""
		} else {
			diskValid = cred.expiryDate.Sub(now) > geminiTokenSafetyWindow
		}
	}
	if diskValid {
		return cred.accessToken, cred.idToken, nil
	}

	if cred.refreshToken == "" {
		s := quota.Fail(p.ID(), p.Name(), quota.StateError, "Gemini CLI 登录已过期，请在终端运行 gemini 重新登录。")
		return "", "", &s
	}

	oauthClient, ok := resolveGeminiOAuthClient(p.homeDir, p.getenv)
	if !ok {
		s := quota.Fail(p.ID(), p.Name(), quota.StateError, "Gemini CLI 令牌已过期，且未找到本机 @google/gemini-cli 的 OAuth 配置以静默刷新；请运行 gemini 重新登录。")
		return "", "", &s
	}

	form := url.Values{}
	form.Set("client_id", oauthClient.clientID)
	form.Set("client_secret", oauthClient.clientSecret)
	form.Set("refresh_token", cred.refreshToken)
	form.Set("grant_type", "refresh_token")

	res := p.client.Fetch(ctx, "POST", p.tokenURL, map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Accept":       "application/json",
	}, []byte(form.Encode()))

	switch res.Kind {
	case httpjson.KindSuccess:
		body, ok := res.Body.(map[string]any)
		if !ok {
			s := quota.Fail(p.ID(), p.Name(), quota.StateError, "Gemini 用量响应无法解析。")
			return "", "", &s
		}
		tok, _ := stringField(body, "access_token")
		tok = strings.TrimSpace(tok)
		if tok == "" {
			s := quota.Fail(p.ID(), p.Name(), quota.StateError, "Gemini 用量响应无法解析。")
			return "", "", &s
		}
		newIDToken, _ := stringField(body, "id_token")
		if strings.TrimSpace(newIDToken) == "" {
			newIDToken = cred.idToken
		}
		return tok, strings.TrimSpace(newIDToken), nil
	case httpjson.KindStatus:
		if res.StatusCode == 429 {
			s := p.rateLimitSnap(res.RetryAfter)
			return "", "", &s
		}
		if res.StatusCode == 403 {
			s := quota.Fail(p.ID(), p.Name(), quota.StateError, "Gemini 拒绝访问：请检查账号资格、Code Assist 授权与项目权限。")
			return "", "", &s
		}
		if res.StatusCode == 400 || res.StatusCode == 401 {
			code := geminiOAuthErrorCode(res.RawBody)
			msg := "Gemini 令牌刷新请求被拒绝，请检查 CLI 授权与 OAuth 配置。"
			switch code {
			case "invalid_grant":
				msg = "Gemini CLI 登录已过期，请在终端运行 gemini 重新登录。"
			case "invalid_client":
				msg = "Gemini OAuth 客户端配置被拒绝，请更新 Gemini CLI 或检查 OAuth Client ID / Secret。"
			default:
				if res.StatusCode == 401 {
					msg = "Gemini CLI 登录已过期，请在终端运行 gemini 重新登录。"
				}
			}
			s := quota.Fail(p.ID(), p.Name(), quota.StateError, msg)
			return "", "", &s
		}
		s := quota.Fail(p.ID(), p.Name(), quota.StateError, "网络暂不可用，请稍后重试。")
		return "", "", &s
	case httpjson.KindTooLarge, httpjson.KindNotJSON:
		s := quota.Fail(p.ID(), p.Name(), quota.StateError, "Gemini 用量响应无法解析。")
		return "", "", &s
	default:
		s := quota.Fail(p.ID(), p.Name(), quota.StateError, "网络暂不可用，请稍后重试。")
		return "", "", &s
	}
}

type geminiCodeAssistStatus struct {
	tier                        string
	projectID                   string
	paidTierName                string
	isConsumerClientUnsupported bool
	hasPaidTier                 bool
}

func parseGeminiCodeAssistStatus(body any, hostedDomain string) (geminiCodeAssistStatus, bool) {
	doc, ok := body.(map[string]any)
	if !ok {
		return geminiCodeAssistStatus{}, false
	}
	var st geminiCodeAssistStatus
	if cur, ok := doc["currentTier"].(map[string]any); ok {
		if id, ok := stringField(cur, "id"); ok {
			st.tier = strings.TrimSpace(id)
		}
	}
	if paid, ok := doc["paidTier"].(map[string]any); ok {
		st.hasPaidTier = true
		if name, ok := stringField(paid, "name"); ok {
			st.paidTierName = strings.TrimSpace(name)
		} else if id, ok := stringField(paid, "id"); ok {
			st.paidTierName = strings.TrimSpace(id)
		}
	}
	switch proj := doc["cloudaicompanionProject"].(type) {
	case string:
		st.projectID = strings.TrimSpace(proj)
	case map[string]any:
		if id, ok := stringField(proj, "id"); ok {
			st.projectID = strings.TrimSpace(id)
		} else if pid, ok := stringField(proj, "projectId"); ok {
			st.projectID = strings.TrimSpace(pid)
		}
	}
	hasUnsupported := false
	if list, ok := doc["ineligibleTiers"].([]any); ok {
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				if rc, ok := stringField(m, "reasonCode"); ok && strings.EqualFold(rc, "UNSUPPORTED_CLIENT") {
					hasUnsupported = true
					break
				}
			}
		}
	}
	st.isConsumerClientUnsupported = !st.hasPaidTier && hostedDomain == "" && hasUnsupported
	return st, true
}

func parseGeminiCLIQuotaResponse(body any, raw []byte, assist geminiCodeAssistStatus, hostedDomain string) ([]quota.Window, string) {
	doc, ok := body.(map[string]any)
	if !ok {
		return nil, "invalid_json"
	}
	buckets, _ := doc["buckets"].([]any)
	byLabel := map[string]quota.Window{}

	for _, item := range buckets {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		model, ok := stringField(m, "modelId")
		if !ok {
			continue
		}
		model = strings.ToLower(strings.TrimSpace(model))
		if model == "" || strings.HasSuffix(model, "_vertex") {
			continue
		}
		if _, isBool := m["remainingFraction"].(bool); isBool {
			continue
		}
		rem, ok := jsonpath.Number(m["remainingFraction"])
		if !ok {
			continue
		}
		if rem < 0 {
			rem = 0
		} else if rem > 1 {
			rem = 1
		}
		dim, _ := stringField(m, "tokenType")
		dim = strings.ToUpper(strings.TrimSpace(dim))
		label := model
		if dim != "" {
			label = model + " · " + dim
		}
		var resetAt *time.Time
		if rs, ok := stringField(m, "resetTime"); ok {
			if t, ok := jsonpath.Date(rs); ok {
				resetAt = &t
			}
		}
		win := quota.NewWindow(geminiWindowKey(model, dim), label, (1-rem)*100, resetAt)
		if prev, exists := byLabel[label]; exists {
			if shouldReplaceGeminiWindow(prev, win) {
				byLabel[label] = win
			}
		} else {
			byLabel[label] = win
		}
	}

	if len(byLabel) == 0 {
		if len(buckets) == 0 && isGeminiUnsupportedAccount(assist, hostedDomain, raw) {
			return nil, "consumer_deprecated"
		}
		return nil, "no_buckets"
	}

	out := make([]quota.Window, 0, len(byLabel))
	for _, w := range byLabel {
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := geminiModelRank(out[i].Label), geminiModelRank(out[j].Label)
		if ri != rj {
			return ri < rj
		}
		return out[i].Label < out[j].Label
	})
	return out, ""
}

func shouldReplaceGeminiWindow(prev, next quota.Window) bool {
	if next.UsedPercent > prev.UsedPercent {
		return true
	}
	if next.UsedPercent < prev.UsedPercent {
		return false
	}
	if next.ResetAt == nil {
		return false
	}
	if prev.ResetAt == nil {
		return true
	}
	return next.ResetAt.Before(*prev.ResetAt)
}

func geminiModelRank(label string) int {
	l := strings.ToLower(label)
	if strings.Contains(l, "flash-lite") {
		return 2
	}
	if strings.Contains(l, "flash") {
		return 1
	}
	if strings.Contains(l, "pro") {
		return 0
	}
	return 3
}

func geminiWindowKey(model, tokenType string) string {
	k := "gemini_" + strings.ToLower(model)
	if tokenType != "" {
		k += "_" + strings.ToLower(tokenType)
	}
	return strings.NewReplacer(" ", "_", "/", "_", ":", "_").Replace(k)
}

func resolveGeminiCLIPlanName(assist geminiCodeAssistStatus, hostedDomain string) string {
	if assist.paidTierName != "" {
		switch strings.ToLower(assist.paidTierName) {
		case "ultra", "google ai ultra":
			return "Google AI Ultra"
		case "pro", "google ai pro", "gemini advanced":
			return "Google AI Pro"
		case "standard-tier":
			return "Standard"
		default:
			return assist.paidTierName
		}
	}
	switch assist.tier {
	case "standard-tier":
		return "Paid"
	case "free-tier":
		if hostedDomain == "" {
			return "Free"
		}
		return "Workspace"
	case "legacy-tier":
		return "Legacy"
	default:
		if hostedDomain != "" {
			return "Workspace"
		}
		return ""
	}
}

func isGeminiUnsupportedAccount(assist geminiCodeAssistStatus, hostedDomain string, errBody []byte) bool {
	if hostedDomain != "" || assist.hasPaidTier || assist.paidTierName != "" {
		return false
	}
	return assist.isConsumerClientUnsupported || isGeminiUnsupportedClientBody(errBody)
}

func isGeminiUnsupportedClientBody(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false
	}
	var items []map[string]any
	if errObj, ok := doc["error"].(map[string]any); ok {
		items = append(items, errObj)
		if details, ok := errObj["details"].([]any); ok {
			for _, d := range details {
				if m, ok := d.(map[string]any); ok {
					items = append(items, m)
				}
			}
		}
	}
	if ineligible, ok := doc["ineligibleTiers"].([]any); ok {
		for _, item := range ineligible {
			if m, ok := item.(map[string]any); ok {
				items = append(items, m)
			}
		}
	}
	for _, m := range items {
		for _, key := range []string{"reasonCode", "reason"} {
			if val, ok := stringField(m, key); ok && strings.EqualFold(val, "UNSUPPORTED_CLIENT") {
				return true
			}
		}
	}
	return false
}

func geminiOAuthErrorCode(raw []byte) string {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ""
	}
	s, _ := stringField(doc, "error")
	return s
}

func decodeGeminiJWTClaims(token string) geminiJWTClaims {
	if token == "" {
		return geminiJWTClaims{}
	}
	claims, ok := parseJWT(token)
	if !ok {
		return geminiJWTClaims{}
	}
	var out geminiJWTClaims
	if s, ok := stringField(claims, "email"); ok {
		out.email = strings.ToLower(strings.TrimSpace(s))
	}
	if s, ok := stringField(claims, "sub"); ok {
		out.subject = strings.TrimSpace(s)
	}
	if s, ok := stringField(claims, "hd"); ok {
		out.hostedDomain = strings.ToLower(strings.TrimSpace(s))
	}
	return out
}

func readGeminiSelectedAuthType(path string) string {
	info, err := os.Stat(path)
	if err != nil || info.Size() <= 0 || info.Size() > 256*1024 {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return ""
	}
	if sec, ok := doc["security"].(map[string]any); ok {
		if auth, ok := sec["auth"].(map[string]any); ok {
			if s, ok := stringField(auth, "selectedType"); ok {
				return strings.ToLower(strings.TrimSpace(s))
			}
		}
	}
	if s, ok := stringField(doc, "selectedAuthType"); ok {
		return strings.ToLower(strings.TrimSpace(s))
	}
	return ""
}

func readGeminiActiveGoogleEmail(path string) string {
	info, err := os.Stat(path)
	if err != nil || info.Size() <= 0 || info.Size() > 256*1024 {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return ""
	}
	if s, ok := stringField(doc, "active"); ok {
		return strings.ToLower(strings.TrimSpace(s))
	}
	return ""
}

// --- Pure read-only OAuth Client extractor (zero subprocesses) ---

type geminiOAuthClient struct {
	clientID     string
	clientSecret string
}

var (
	reGeminiClientID     = regexp.MustCompile(`(?:const|let|var)?\s*OAUTH_CLIENT_ID\s*=\s*['"]([\w\-\.]+)['"]\s*;?`)
	reGeminiClientSecret = regexp.MustCompile(`(?:const|let|var)?\s*OAUTH_CLIENT_SECRET\s*=\s*['"]([\w\-]+)['"]\s*;?`)
)

func parseGeminiOAuthCredentials(content string) (geminiOAuthClient, bool) {
	idMatch := reGeminiClientID.FindStringSubmatch(content)
	secMatch := reGeminiClientSecret.FindStringSubmatch(content)
	if len(idMatch) < 2 || len(secMatch) < 2 || idMatch[1] == "" || secMatch[1] == "" {
		return geminiOAuthClient{}, false
	}
	return geminiOAuthClient{clientID: idMatch[1], clientSecret: secMatch[1]}, true
}

func resolveGeminiOAuthClient(home string, getenv func(string) string) (geminiOAuthClient, bool) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if id := strings.TrimSpace(getenv("GEMINI_OAUTH_CLIENT_ID")); id != "" {
		if sec := strings.TrimSpace(getenv("GEMINI_OAUTH_CLIENT_SECRET")); sec != "" {
			return geminiOAuthClient{clientID: id, clientSecret: sec}, true
		}
	}
	if p := strings.TrimSpace(getenv("GEMINI_OAUTH2_JS_PATH")); p != "" {
		if text, ok := readBoundedFile(p, 2*1024*1024); ok {
			if c, ok := parseGeminiOAuthCredentials(text); ok {
				return c, true
			}
		}
	}

	var candidateBins []string
	if rawPath := getenv("PATH"); rawPath != "" {
		for _, dir := range filepath.SplitList(rawPath) {
			if dir != "" {
				candidateBins = append(candidateBins, filepath.Join(dir, "gemini"))
			}
		}
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	candidateBins = append(candidateBins,
		"/opt/homebrew/bin/gemini",
		"/usr/local/bin/gemini",
		filepath.Join(home, ".local", "bin", "gemini"),
		filepath.Join(home, ".volta", "bin", "gemini"),
		filepath.Join(home, ".bun", "bin", "gemini"),
		filepath.Join(home, ".npm-global", "bin", "gemini"),
	)

	checkedRoots := map[string]bool{}
	for _, bin := range candidateBins {
		if _, err := os.Stat(bin); err != nil {
			continue
		}
		realPath, err := filepath.EvalSymlinks(bin)
		if err != nil {
			realPath = bin
		}
		if root := findGeminiCLIPackageRoot(realPath); root != "" && !checkedRoots[root] {
			checkedRoots[root] = true
			if c, ok := extractGeminiFromPackageRoot(root); ok {
				return c, true
			}
		}
		if c, ok := extractGeminiFromLegacyPaths(realPath); ok {
			return c, true
		}
	}

	directRoots := []string{
		"/opt/homebrew/lib/node_modules/@google/gemini-cli",
		"/opt/homebrew/opt/gemini-cli/libexec/lib/node_modules/@google/gemini-cli",
		"/usr/local/lib/node_modules/@google/gemini-cli",
		filepath.Join(home, ".bun", "install", "global", "node_modules", "@google", "gemini-cli"),
	}
	directRoots = append(directRoots, geminiNVMAndFNMRoots(home)...)
	for _, root := range directRoots {
		if checkedRoots[root] {
			continue
		}
		checkedRoots[root] = true
		if c, ok := extractGeminiFromPackageRoot(root); ok {
			return c, true
		}
	}
	return geminiOAuthClient{}, false
}

func findGeminiCLIPackageRoot(startPath string) string {
	cur := filepath.Clean(startPath)
	if info, err := os.Stat(cur); err != nil || !info.IsDir() {
		cur = filepath.Dir(cur)
	}
	for i := 0; i <= 8; i++ {
		if isGeminiCLIPackage(cur) {
			return cur
		}
		if g := filepath.Join(cur, "lib", "node_modules", "@google", "gemini-cli"); isGeminiCLIPackage(g) {
			return g
		}
		if b := filepath.Join(cur, "libexec", "lib", "node_modules", "@google", "gemini-cli"); isGeminiCLIPackage(b) {
			return b
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
}

func isGeminiCLIPackage(dir string) bool {
	raw, ok := readBoundedFile(filepath.Join(dir, "package.json"), 128*1024)
	if !ok {
		return false
	}
	var pkg map[string]any
	if err := json.Unmarshal([]byte(raw), &pkg); err != nil {
		return false
	}
	name, _ := stringField(pkg, "name")
	return name == "@google/gemini-cli"
}

func extractGeminiFromPackageRoot(root string) (geminiOAuthClient, bool) {
	oauthSub := filepath.Join("dist", "src", "code_assist", "oauth2.js")
	candidates := []string{
		filepath.Join(root, oauthSub),
		filepath.Join(root, "node_modules", "@google", "gemini-cli-core", oauthSub),
		filepath.Join(root, "..", "gemini-cli-core", oauthSub),
	}
	for _, cand := range candidates {
		if text, ok := readBoundedFile(cand, 2*1024*1024); ok {
			if c, ok := parseGeminiOAuthCredentials(text); ok {
				return c, true
			}
		}
	}

	bundleDir := filepath.Join(root, "bundle")
	entries, err := os.ReadDir(bundleDir)
	if err != nil {
		return geminiOAuthClient{}, false
	}
	var jsFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".js") && !strings.HasPrefix(e.Name(), ".") {
			jsFiles = append(jsFiles, e.Name())
		}
	}
	sort.Slice(jsFiles, func(i, j int) bool {
		if jsFiles[i] == "gemini.js" {
			return true
		}
		if jsFiles[j] == "gemini.js" {
			return false
		}
		return jsFiles[i] < jsFiles[j]
	})
	if len(jsFiles) > 24 {
		jsFiles = jsFiles[:24]
	}
	for _, name := range jsFiles {
		if text, ok := readBoundedFile(filepath.Join(bundleDir, name), 12*1024*1024); ok {
			if c, ok := parseGeminiOAuthCredentials(text); ok {
				return c, true
			}
		}
	}
	return geminiOAuthClient{}, false
}

func extractGeminiFromLegacyPaths(realGeminiPath string) (geminiOAuthClient, bool) {
	baseDir := filepath.Dir(filepath.Dir(realGeminiPath))
	oauthSub := filepath.Join("node_modules", "@google", "gemini-cli", "node_modules", "@google", "gemini-cli-core", "dist", "src", "code_assist", "oauth2.js")
	nixSub := filepath.Join("share", "gemini-cli", "node_modules", "@google", "gemini-cli-core", "dist", "src", "code_assist", "oauth2.js")
	for _, cand := range []string{
		filepath.Join(baseDir, "libexec", "lib", oauthSub),
		filepath.Join(baseDir, "lib", oauthSub),
		filepath.Join(baseDir, nixSub),
	} {
		if text, ok := readBoundedFile(cand, 2*1024*1024); ok {
			if c, ok := parseGeminiOAuthCredentials(text); ok {
				return c, true
			}
		}
	}
	return geminiOAuthClient{}, false
}

func geminiNVMAndFNMRoots(home string) []string {
	var roots []string
	if entries, err := os.ReadDir(filepath.Join(home, ".nvm", "versions", "node")); err == nil {
		var names []string
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				names = append(names, e.Name())
			}
		}
		sort.Slice(names, func(i, j int) bool { return names[i] > names[j] })
		if len(names) > 6 {
			names = names[:6]
		}
		for _, v := range names {
			roots = append(roots, filepath.Join(home, ".nvm", "versions", "node", v, "lib", "node_modules", "@google", "gemini-cli"))
		}
	}
	fnmBases := []string{
		filepath.Join(home, "Library", "Application Support", "fnm", "node-versions"),
		filepath.Join(home, ".local", "share", "fnm", "node-versions"),
	}
	for _, base := range fnmBases {
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		var names []string
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				names = append(names, e.Name())
			}
		}
		sort.Slice(names, func(i, j int) bool { return names[i] > names[j] })
		if len(names) > 6 {
			names = names[:6]
		}
		for _, v := range names {
			roots = append(roots, filepath.Join(base, v, "installation", "lib", "node_modules", "@google", "gemini-cli"))
		}
	}
	return roots
}

func readBoundedFile(path string, maxBytes int64) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > maxBytes {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(data), true
}
