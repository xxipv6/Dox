package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/xxipv6/Dox/internal/store"
)

const (
	aiPollInterval = 5 * time.Minute
	aiTimeout      = 20 * time.Second
)

type aiUsageResult struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Provider          string   `json:"provider"`
	OK                bool     `json:"ok"`
	Error             string   `json:"error,omitempty"`
	Membership        string   `json:"membership,omitempty"`
	WeeklyUsed        *float64 `json:"weeklyUsed,omitempty"`
	WeeklyRemaining   *float64 `json:"weeklyRemaining,omitempty"`
	WeeklyReset       string   `json:"weeklyReset,omitempty"`
	MonthlyUsed       *float64 `json:"monthlyUsed,omitempty"`
	MonthlyRemaining  *float64 `json:"monthlyRemaining,omitempty"`
	MonthlyReset      string   `json:"monthlyReset,omitempty"`
	FiveHourUsed      *float64 `json:"fiveHourUsed,omitempty"`
	FiveHourRemaining *float64 `json:"fiveHourRemaining,omitempty"`
	FiveHourReset     string   `json:"fiveHourReset,omitempty"`
	Currency          string   `json:"currency,omitempty"`
	TotalBalance      *float64 `json:"totalBalance,omitempty"`
	GrantedBalance    *float64 `json:"grantedBalance,omitempty"`
	ToppedUpBalance   *float64 `json:"toppedUpBalance,omitempty"`
	IsAvailable       *bool    `json:"isAvailable,omitempty"`
	MCPUsed           *float64 `json:"mcpUsed,omitempty"`
	MCPLimit          *float64 `json:"mcpLimit,omitempty"`
	MCPRemaining      *float64 `json:"mcpRemaining,omitempty"`
}

type aiUsageSnapshot struct {
	FetchedAt string          `json:"fetchedAt"`
	Accounts  []aiUsageResult `json:"accounts"`
}

type aiUsageService struct {
	st   *store.Dir
	emit func(aiUsageSnapshot)

	mu        sync.Mutex
	snapshot  *aiUsageSnapshot
	querying  bool
	stopCh    chan struct{}
	closeOnce sync.Once
}

func aiBaseURL(provider string) string {
	switch provider {
	case "kimi":
		if v := os.Getenv("DOX_AIUSAGE_URL_KIMI"); v != "" {
			return v
		}
		return "https://api.kimi.com/coding/v1/usages"
	case "deepseek":
		if v := os.Getenv("DOX_AIUSAGE_URL_DEEPSEEK"); v != "" {
			return v
		}
		return "https://api.deepseek.com/user/balance"
	case "glm":
		if v := os.Getenv("DOX_AIUSAGE_URL_GLM"); v != "" {
			return v
		}
		return "https://open.bigmodel.cn/api/monitor/usage/quota/limit"
	}
	return ""
}

func toNum(v any) (float64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, false
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return x, true
	case json.Number:
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case int:
		return float64(x), true
	case string:
		var f float64
		_, err := fmt.Sscanf(strings.TrimSpace(x), "%g", &f)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

func numPtr(v float64, ok bool) *float64 {
	if !ok {
		return nil
	}
	x := v
	return &x
}

func quotaFields(quota map[string]any) (used *float64, remaining *float64) {
	u, uok := toNum(quota["used"])
	l, lok := toNum(quota["limit"])
	r, rok := toNum(quota["remaining"])
	if !rok && uok && lok {
		r, rok = l-u, true
	}
	if !uok && lok && rok {
		u, uok = l-r, true
	}
	return numPtr(u, uok), numPtr(r, rok)
}

func isoFromMs(v any) string {
	ms, ok := toNum(v)
	if !ok {
		return ""
	}
	return time.UnixMilli(int64(ms)).UTC().Format("2006-01-02T15:04:05.000Z")
}

func windowMinutes(win any) (float64, bool) {
	w, ok := win.(map[string]any)
	if !ok {
		return 0, false
	}
	d, _ := toNum(w["duration"])
	switch w["timeUnit"] {
	case "TIME_UNIT_MINUTE":
		return d, true
	case "TIME_UNIT_HOUR":
		return d * 60, true
	case "TIME_UNIT_DAY":
		return d * 1440, true
	}
	return 0, false
}

func strVal(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func parseKimi(acc store.AIAccountSummary, data map[string]any) aiUsageResult {
	out := aiUsageResult{ID: acc.ID, Name: acc.Name, Provider: "kimi", OK: true}
	if user, ok := data["user"].(map[string]any); ok {
		if mem, ok := user["membership"].(map[string]any); ok {
			if lvl := strVal(mem["level"]); lvl != "" {
				out.Membership = lvl
			}
		}
	}
	// Kimi 新配额只有 5h（limit_5h）和月额度（limit_month_code / limit_month_total），
	// 已无周额度；顶层遗留的 usage 字段不再使用，避免显示出残留的「周额度」。
	usages, _ := data["usages"].(map[string]any)
	// usages 里的 used_ratio（0~1 小数）转成已用/剩余百分比。
	ratioQuota := func(key string) (used, remaining *float64, reset string) {
		m, _ := usages[key].(map[string]any)
		if m == nil {
			return nil, nil, ""
		}
		r, ok := toNum(m["used_ratio"])
		if !ok {
			return nil, nil, ""
		}
		u := r * 100
		rem := 100 - u
		if rem < 0 {
			rem = 0
		}
		return &u, &rem, strVal(m["reset_time"])
	}
	mUsed, mRem, mReset := ratioQuota("limit_month_code")
	if mUsed == nil {
		mUsed, mRem, mReset = ratioQuota("limit_month_total")
	}
	if mUsed != nil {
		out.MonthlyUsed = mUsed
		out.MonthlyRemaining = mRem
		out.MonthlyReset = mReset
	}
	limits, _ := data["limits"].([]any)
	var five map[string]any
	for _, item := range limits {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if mins, ok := windowMinutes(m["window"]); ok && mins == 300 {
			five = m
			break
		}
	}
	if five != nil {
		detail, _ := five["detail"].(map[string]any)
		if detail == nil {
			detail = map[string]any{}
		}
		fUsed, fRemaining := quotaFields(detail)
		if fUsed == nil && fRemaining == nil && len(detail) == 0 {
			zero, hundred := 0.0, 100.0
			fUsed, fRemaining = &zero, &hundred
		}
		out.FiveHourUsed = fUsed
		out.FiveHourRemaining = fRemaining
		if rt := strVal(detail["resetTime"]); rt != "" {
			out.FiveHourReset = rt
		}
	} else {
		zero, hundred := 0.0, 100.0
		out.FiveHourUsed, out.FiveHourRemaining = &zero, &hundred
	}
	if u, rem, rt := ratioQuota("limit_5h"); u != nil {
		out.FiveHourUsed, out.FiveHourRemaining = u, rem
		if rt != "" {
			out.FiveHourReset = rt
		}
	}
	return out
}

func parseDeepseek(acc store.AIAccountSummary, data map[string]any) (aiUsageResult, error) {
	if _, ok := data["balance_infos"]; !ok {
		return aiUsageResult{}, errors.New("接口返回格式异常")
	}
	out := aiUsageResult{ID: acc.ID, Name: acc.Name, Provider: "deepseek", OK: true}
	if avail, ok := data["is_available"].(bool); ok {
		v := avail
		out.IsAvailable = &v
	}
	if infos, ok := data["balance_infos"].([]any); ok && len(infos) > 0 {
		if info, ok := infos[0].(map[string]any); ok {
			if cur := strVal(info["currency"]); cur != "" {
				out.Currency = cur
			}
			out.TotalBalance = numPtr(toNum(info["total_balance"]))
			out.GrantedBalance = numPtr(toNum(info["granted_balance"]))
			out.ToppedUpBalance = numPtr(toNum(info["topped_up_balance"]))
		}
	}
	return out, nil
}

func parseGlm(acc store.AIAccountSummary, data map[string]any) (aiUsageResult, error) {
	if success, ok := data["success"].(bool); ok && !success {
		msg := strVal(data["msg"])
		if msg == "" {
			msg = "未知错误"
		}
		return aiUsageResult{}, fmt.Errorf("接口返回：%s", msg)
	}
	if code, ok := toNum(data["code"]); ok && code != 200 {
		msg := strVal(data["msg"])
		if msg == "" {
			msg = "未知错误"
		}
		return aiUsageResult{}, fmt.Errorf("接口返回：%s", msg)
	}
	payload, ok := data["data"].(map[string]any)
	if !ok {
		return aiUsageResult{}, errors.New("接口返回格式异常")
	}
	out := aiUsageResult{ID: acc.ID, Name: acc.Name, Provider: "glm", OK: true}
	if lvl := strVal(payload["level"]); lvl != "" {
		out.Membership = strings.ToUpper(lvl)
	}
	limits, _ := payload["limits"].([]any)
	var tokenLimits []map[string]any
	for _, item := range limits {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := m["type"].(string); t == "TOKENS_LIMIT" || t == "CREDIT_LIMIT" {
			tokenLimits = append(tokenLimits, m)
		}
	}
	var five, weekly map[string]any
	for _, m := range tokenLimits {
		if u, _ := toNum(m["unit"]); u == 3 {
			five = m
		} else if u == 6 {
			weekly = m
		}
	}
	if five == nil && len(tokenLimits) > 0 {
		ordered := append([]map[string]any(nil), tokenLimits...)
		sortByReset := func(a, b map[string]any) bool {
			av, _ := toNum(a["nextResetTime"])
			bv, _ := toNum(b["nextResetTime"])
			return av < bv
		}
		for i := 1; i < len(ordered); i++ {
			for j := i; j > 0 && sortByReset(ordered[j], ordered[j-1]); j-- {
				ordered[j], ordered[j-1] = ordered[j-1], ordered[j]
			}
		}
		five = ordered[0]
		if weekly == nil && len(ordered) > 1 {
			weekly = ordered[1]
		}
	}
	setPct := func(m map[string]any, used, remaining **float64, reset *string) {
		if pct, ok := toNum(m["percentage"]); ok {
			p := pct
			r := 100 - pct
			if r < 0 {
				r = 0
			}
			*used, *remaining = &p, &r
		}
		if iso := isoFromMs(m["nextResetTime"]); iso != "" {
			*reset = iso
		}
	}
	if five != nil {
		setPct(five, &out.FiveHourUsed, &out.FiveHourRemaining, &out.FiveHourReset)
	}
	if weekly != nil {
		setPct(weekly, &out.WeeklyUsed, &out.WeeklyRemaining, &out.WeeklyReset)
	}
	for _, item := range limits {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := m["type"].(string); t == "TIME_LIMIT" {
			used, usedOK := toNum(m["currentValue"])
			limit, limitOK := toNum(m["usage"])
			rem, remOK := toNum(m["remaining"])
			if !remOK && usedOK && limitOK {
				rem, remOK = limit-used, true
			}
			out.MCPUsed = numPtr(used, usedOK)
			out.MCPLimit = numPtr(limit, limitOK)
			out.MCPRemaining = numPtr(rem, remOK)
			break
		}
	}
	return out, nil
}

func aiHTTPGetJSON(url, apiKey string, bearer bool) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), aiTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	auth := apiKey
	if bearer {
		auth = "Bearer " + apiKey
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Dox/1.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
			return nil, errors.New("网络请求超时")
		}
		return nil, errors.New("网络请求失败，请检查网络连接")
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return nil, fmt.Errorf("Key 无效或已过期（HTTP %d）", resp.StatusCode)
	}
	if resp.StatusCode == 429 {
		return nil, errors.New("请求过于频繁（HTTP 429），请稍后再试")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("接口返回 HTTP %d", resp.StatusCode)
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 8*1024*1024))
	dec.UseNumber()
	var data map[string]any
	if err := dec.Decode(&data); err != nil && !errors.Is(err, io.EOF) {
		return nil, errors.New("接口返回格式异常")
	}
	if data == nil {
		return nil, errors.New("接口返回格式异常")
	}
	return data, nil
}

func (s *aiUsageService) queryOne(acc store.AIAccountSummary) aiUsageResult {
	fail := func(msg string) aiUsageResult {
		return aiUsageResult{ID: acc.ID, Name: acc.Name, Provider: acc.Provider, OK: false, Error: msg}
	}
	provider, key, err := s.st.ResolveAIKey(acc.ID)
	if err != nil {
		if msg := err.Error(); msg != "" {
			return fail(msg)
		}
		return fail("缺少 API Key")
	}
	if provider != "" {
		acc.Provider = provider
	}
	base := aiBaseURL(acc.Provider)
	if base == "" {
		return fail("不支持的 AI 平台")
	}
	data, err := aiHTTPGetJSON(base, key, acc.Provider != "glm")
	if err != nil {
		return fail(err.Error())
	}
	switch acc.Provider {
	case "deepseek":
		res, err := parseDeepseek(acc, data)
		if err != nil {
			return fail(err.Error())
		}
		return res
	case "glm":
		res, err := parseGlm(acc, data)
		if err != nil {
			return fail(err.Error())
		}
		return res
	default:
		return parseKimi(acc, data)
	}
}

func (s *aiUsageService) Get() *aiUsageSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snapshot == nil {
		return nil
	}
	cp := *s.snapshot
	cp.Accounts = append([]aiUsageResult(nil), s.snapshot.Accounts...)
	return &cp
}

func (s *aiUsageService) Refresh() aiUsageSnapshot {
	s.mu.Lock()
	if s.querying {
		if s.snapshot != nil {
			cp := *s.snapshot
			s.mu.Unlock()
			return cp
		}
		s.mu.Unlock()
		return aiUsageSnapshot{FetchedAt: time.Now().UTC().Format(time.RFC3339Nano), Accounts: []aiUsageResult{}}
	}
	s.querying = true
	s.mu.Unlock()
	accounts, err := s.st.ListAIAccounts()
	results := make([]aiUsageResult, len(accounts))
	if err != nil {
		results = []aiUsageResult{}
	} else {
		var wg sync.WaitGroup
		for i, acc := range accounts {
			wg.Add(1)
			go func(i int, acc store.AIAccountSummary) {
				defer wg.Done()
				results[i] = s.queryOne(acc)
			}(i, acc)
		}
		wg.Wait()
	}
	snap := aiUsageSnapshot{FetchedAt: time.Now().UTC().Format(time.RFC3339Nano), Accounts: results}
	s.mu.Lock()
	s.snapshot = &snap
	s.querying = false
	s.mu.Unlock()
	if s.emit != nil {
		s.emit(snap)
	}
	return snap
}

func (s *aiUsageService) RefreshAsync() {
	go s.Refresh()
}

func (s *aiUsageService) start() {
	s.stopCh = make(chan struct{})
	go func() {
		s.Refresh()
		ticker := time.NewTicker(aiPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-s.stopCh:
				return
			case <-ticker.C:
				s.Refresh()
			}
		}
	}()
}

func (s *aiUsageService) Close() {
	s.closeOnce.Do(func() {
		if s.stopCh != nil {
			close(s.stopCh)
		}
	})
}

func (b *DoxBridge) aiUsageRefresh() (string, error) {
	snap := b.ai.Refresh()
	return jsonString(snap)
}

func (b *DoxBridge) aiUsageGet() (string, error) {
	snap := b.ai.Get()
	if snap == nil {
		return "null", nil
	}
	return jsonString(snap)
}
