package main

// Management panel: credit balance (查额度) and daily check-in (签到).
//
// WHY THIS LIVES IN THE PLUGIN. CPA's Management API can say what a request
// cost, but only the plugin holds a WorkBuddy credential, so only the plugin can
// ask WorkBuddy how many credits are left. CPA's plugin ABI gives a plugin two
// ways to expose that:
//
//   - ManagementRoute registers an authenticated route under /v0/management/;
//   - ResourceRoute registers a browser-navigable page under
//     /v0/resource/plugins/<pluginID>/ and, when Menu is set, lists it in the
//     plugin's "menus" array so the control panel grows a clickable entry.
//
// THE RESOURCE NAMESPACE IS THE ONLY ONE THAT IS PER-PLUGIN. ManagementRoute
// paths are exact paths under /v0/management/ with NO plugin prefix, so this
// plugin's "/credits.json" and workbuddy-intl's "/credits.json" are the SAME
// route. The host does not merge them — it keeps the higher-priority plugin and
// drops the other with
//
//	pluginhost: plugin workbuddy-intl management route GET /v0/management/credits.json
//	conflicts with a higher-priority plugin and was skipped
//
// which is invisible from the plugin side and leaves the international panel's
// JSON endpoint permanently 404. Every page therefore lives under Resources,
// where the host namespaces by plugin ID; only the POST 签到 route stays on the
// Management API (it spends a real upstream action, so it must require the
// management key) and it is namespaced by hand: /workbuddy/checkin.
//
// Today's panel is one click away at:
//
//	GET  /v0/resource/plugins/workbuddy/credits        HTML page (menu entry)
//	GET  /v0/resource/plugins/workbuddy/credits.json   same data as JSON
//	POST /v0/management/workbuddy/checkin              check-in (needs the key)
//
// CREDENTIAL DISCOVERY. The panel must not need the user to paste a token: it
// asks the host which workbuddy auths it has (host.auth.list), then reads each
// one's storage JSON (host.auth.get). If those RPCs are unavailable — an older
// host, or a unit test — it falls back to the auth records the host already
// handed us through registry/auth RPCs, so the panel degrades instead of dying.

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LiuJiaCheng11/cli-proxy/internal/billing"
	"github.com/LiuJiaCheng11/cli-proxy/internal/panelui"
	"github.com/LiuJiaCheng11/cli-proxy/internal/checkin"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

const (
	// menuPath is the resource route the panel lists as this plugin's menu
	// entry. The host rewrites it to /v0/resource/plugins/<pluginID>/<path>.
	menuPath = "/credits"
	// jsonPath is the same data as JSON, also under the resource namespace so a
	// browser or script can read it without a management key.
	jsonPath = "/credits.json"
	// checkinPath is POST-only and stays on the authenticated Management API:
	// it spends a real upstream action, so it must require the management key.
	// It carries the plugin name because management paths are not namespaced —
	// a bare "/checkin" would collide with workbuddy-intl's.
	checkinPath = "/" + providerName + "/checkin"

	// upstreamTimeout bounds one metering or check-in call. The billing backend
	// answers in well under a second; this only stops a hung socket from
	// pinning the panel request forever.
	upstreamTimeout = 20 * time.Second
)

// pluginManagement implements pluginapi.ManagementAPI.
type pluginManagement struct{}

// RegisterManagement declares the panel's routes.
//
// NOTE ON Handler. pluginapi.ManagementRoute carries a ManagementHandler
// interface, and this plugin is reached over the HTTP RPC transport: the host
// decodes our answer into its own struct, so a non-nil Handler becomes an
// object where it expects an interface and fails the ENTIRE registration with
//
//	decode plugin result management.register: json: cannot unmarshal object into
//	Go struct field ManagementRoute.routes.Handler of type
//	pluginapi.ManagementHandler
//
// The host fills Handler in for every route itself (rpcPluginAdapter.
// RegisterManagement does `route.Handler = a`), so the plugin must leave it
// nil. Our own dispatch is by PATH in handleManagementHandle, which is the
// contract that actually holds for an out-of-process plugin. The failure mode
// is silent from the plugin's side — registration just returns 404s — so this
// is verified against a live host, not assumed.
func (pluginManagement) RegisterManagement(_ context.Context, _ pluginapi.ManagementRegistrationRequest) (pluginapi.ManagementRegistrationResponse, error) {
	return pluginapi.ManagementRegistrationResponse{
		// Pages go under Resources: that namespace is namespaced by plugin ID,
		// so workbuddy and workbuddy-intl can both serve "/credits" without
		// fighting over one route. See the package comment for the collision
		// this avoids.
		Resources: []pluginapi.ResourceRoute{
			{
				Path:        menuPath,
				Menu:        "查额度（国内版）",
				Description: "查询 WorkBuddy 剩余积分，并支持每日签到",
			},
			{
				Path:        jsonPath,
				Description: "查额度的 JSON 版本，供脚本读取",
			},
		},
		Routes: []pluginapi.ManagementRoute{
			{Method: "POST", Path: checkinPath},
		},
	}, nil
}

// -----------------------------------------------------------------------------
// credential discovery
// -----------------------------------------------------------------------------

// hostAuthList asks the host which credentials exist.
func hostAuthList() ([]pluginapi.HostAuthFileEntry, error) {
	raw, err := hostCall(pluginabi.MethodHostAuthList, []byte(`{}`))
	if err != nil {
		return nil, err
	}
	var env struct {
		OK     *bool `json:"ok"`
		Result struct {
			Files []pluginapi.HostAuthFileEntry `json:"files"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	return env.Result.Files, nil
}

// hostAuthGet reads one credential's stored JSON by auth index.
func hostAuthGet(authIndex string) ([]byte, string, error) {
	if strings.TrimSpace(authIndex) == "" {
		return nil, "", fmt.Errorf("empty auth index")
	}
	req, _ := json.Marshal(map[string]string{"auth_index": authIndex})
	raw, err := hostCall(pluginabi.MethodHostAuthGet, req)
	if err != nil {
		return nil, "", err
	}
	var env struct {
		OK     *bool `json:"ok"`
		Result struct {
			Name string          `json:"name"`
			JSON json.RawMessage `json:"json"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, "", err
	}
	return env.Result.JSON, env.Result.Name, nil
}

// authRef is one usable credential for the panel.
type authRef struct {
	AuthIndex string
	Label     string
	SA        *storedAuth
}

// discoverAuths returns every enabled credential of this provider.
//
// Order: the host's own credential list first (authoritative, includes the
// disabled flag), then anything the host pushed to us through auth parsing as a
// fallback. De-duplicated by UID so one account cannot appear twice.
func discoverAuths() ([]authRef, error) {
	var out []authRef
	seen := map[string]bool{}

	add := func(index, label string, sa *storedAuth) {
		if sa == nil || strings.TrimSpace(sa.Auth.AccessToken) == "" {
			return
		}
		key := firstNonEmpty(strings.TrimSpace(sa.Account.UID), index, label)
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		if label == "" {
			label = firstNonEmpty(sa.Account.Nickname, shortID(sa.Account.UID))
		}
		out = append(out, authRef{AuthIndex: index, Label: label, SA: sa})
	}

	listErr := error(nil)
	if files, err := hostAuthList(); err == nil {
		for _, f := range files {
			if f.Disabled {
				continue
			}
			if p := strings.TrimSpace(f.Provider); p != "" && !strings.EqualFold(p, providerName) {
				continue
			}
			if t := strings.TrimSpace(f.Type); t != "" && !strings.EqualFold(t, providerName) {
				continue
			}
			raw, _, errGet := hostAuthGet(f.AuthIndex)
			if errGet != nil {
				continue
			}
			sa, errParse := parseStored(raw)
			if errParse != nil {
				continue
			}
			// The panel is often the first thing opened after a long idle
			// stretch, which is exactly when the access token has gone stale.
			// Refreshing here keeps the page from reporting 401 for a credential
			// that a single refresh would have fixed.
			ensureFreshAuth(sa)
			add(f.AuthIndex, firstNonEmpty(f.Label, f.Email, f.Account, f.Name), sa)
		}
	} else {
		listErr = err
	}

	// Fallback / union: credentials the host parsed into us.
	hostAuthCache.mu.Lock()
	for index, entry := range hostAuthCache.byIndex {
		add(index, entry.label, entry.sa)
	}
	hostAuthCache.mu.Unlock()

	if len(out) == 0 {
		if listErr != nil {
			return nil, fmt.Errorf("没有可用的 workbuddy 凭据（host.auth.list 失败: %v），请先在面板添加并登录账号", listErr)
		}
		return nil, fmt.Errorf("没有可用的 workbuddy 凭据，请先在面板添加并登录账号")
	}
	return out, nil
}

// authCache remembers credentials the host handed us during auth RPCs, so the
// panel can still answer when the host's credential RPCs are unavailable.
type authCacheT struct {
	mu      sync.Mutex
	byIndex map[string]cachedAuth
}

type cachedAuth struct {
	label string
	sa    *storedAuth
}

var hostAuthCache = &authCacheT{byIndex: map[string]cachedAuth{}}

func rememberAuth(authID, label string, sa *storedAuth) {
	if sa == nil {
		return
	}
	key := strings.TrimSpace(authID)
	if key == "" {
		key = strings.TrimSpace(sa.Account.UID)
	}
	if key == "" {
		return
	}
	hostAuthCache.mu.Lock()
	hostAuthCache.byIndex[key] = cachedAuth{label: label, sa: sa}
	hostAuthCache.mu.Unlock()
}

// -----------------------------------------------------------------------------
// balance responses
// -----------------------------------------------------------------------------

// accountBalance is one account's row in the response.
type accountBalance struct {
	Label   string            `json:"label,omitempty"`
	UID     string            `json:"uid,omitempty"`
	Domain  string            `json:"domain,omitempty"`
	OK      bool              `json:"ok"`
	Error   string            `json:"error,omitempty"`
	Balance *billing.Snapshot `json:"balance,omitempty"`
	// Checkin is filled only when the caller asked to check in.
	Checkin *checkin.Result `json:"checkin,omitempty"`
	// CanCheckin reports whether this region has the daily activity at all.
	CanCheckin bool `json:"can_checkin"`
}

// creditsResponse is the panel's JSON contract.
type creditsResponse struct {
	Provider string    `json:"provider"`
	Region   string    `json:"region"`
	At       time.Time `json:"at"`
	// Total sums every account's spendable balance.
	Total    float64          `json:"total"`
	Accounts []accountBalance `json:"accounts"`
}

func collectBalances(ctx context.Context, doCheckin bool, onlyIndex string) (creditsResponse, error) {
	refs, err := discoverAuths()
	if err != nil {
		return creditsResponse{}, err
	}
	if onlyIndex != "" {
		var filtered []authRef
		for _, r := range refs {
			if r.AuthIndex == onlyIndex || strings.EqualFold(r.Label, onlyIndex) {
				filtered = append(filtered, r)
			}
		}
		if len(filtered) == 0 {
			return creditsResponse{}, fmt.Errorf("找不到凭据 %q", onlyIndex)
		}
		refs = filtered
	}

	resp := creditsResponse{Provider: providerName, Region: "domestic", At: time.Now(), Accounts: []accountBalance{}}
	client := sharedHTTPClient()

	for _, ref := range refs {
		row := accountBalance{
			Label:      ref.Label,
			UID:        ref.SA.Account.UID,
			Domain:     ref.SA.Auth.Domain,
			CanCheckin: checkin.IsDomestic(ref.SA.Auth.Domain),
		}
		acct := billing.Account{
			Domain:      ref.SA.Auth.Domain,
			AccessToken: ref.SA.Auth.AccessToken,
			UID:         ref.SA.Account.UID,
			Label:       ref.Label,
		}

		callCtx, cancel := context.WithTimeout(ctx, upstreamTimeout)
		snap, errFetch := billing.Fetch(callCtx, client, acct)
		if errFetch != nil {
			row.Error = errFetch.Error()
			cancel()
			resp.Accounts = append(resp.Accounts, row)
			continue
		}
		row.OK = true
		row.Balance = &snap
		resp.Total += snap.Total

		if doCheckin && row.CanCheckin {
			res, errRun := checkin.Run(callCtx, client, acct)
			cancel()
			if errRun != nil {
				row.Error = errRun.Error()
			} else {
				row.Checkin = &res
				if res.BalanceAfter != nil {
					// The check-in already refetched the balance; prefer the
					// newer snapshot so the panel shows the post-grant number.
					row.Balance.Total = *res.BalanceAfter
				}
			}
		} else {
			cancel()
		}
		resp.Accounts = append(resp.Accounts, row)
	}
	resp.Total = roundMoney(resp.Total)
	return resp, nil
}

func roundMoney(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }

func handleCreditsJSON(ctx context.Context, req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
	resp, err := collectBalances(ctx, false, strings.TrimSpace(req.Query.Get("auth_index")))
	if err != nil {
		return jsonError(err), nil
	}
	body, _ := json.Marshal(resp)
	return jsonOK(body), nil
}

func handleCheckin(ctx context.Context, req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
	target := strings.TrimSpace(req.Query.Get("auth_index"))
	if len(req.Body) > 0 {
		var body struct {
			AuthIndex string `json:"auth_index"`
		}
		if json.Unmarshal(req.Body, &body) == nil && strings.TrimSpace(body.AuthIndex) != "" {
			target = strings.TrimSpace(body.AuthIndex)
		}
	}
	resp, err := collectBalances(ctx, true, target)
	if err != nil {
		return jsonError(err), nil
	}
	body, _ := json.Marshal(resp)
	return jsonOK(body), nil
}

func jsonOK(body []byte) pluginapi.ManagementResponse {
	h := map[string][]string{}
	h["Content-Type"] = []string{"application/json; charset=utf-8"}
	h["Cache-Control"] = []string{"no-store"}
	return pluginapi.ManagementResponse{StatusCode: 200, Headers: h, Body: body}
}

func jsonError(err error) pluginapi.ManagementResponse {
	body, _ := json.Marshal(map[string]string{"error": err.Error()})
	h := map[string][]string{}
	h["Content-Type"] = []string{"application/json; charset=utf-8"}
	h["Cache-Control"] = []string{"no-store"}
	return pluginapi.ManagementResponse{StatusCode: 200, Headers: h, Body: body}
}

// -----------------------------------------------------------------------------
// HTML page
// -----------------------------------------------------------------------------

// handleCreditsPage renders the menu entry as a self-contained page.
//
// The page has to work when opened directly in a browser, where no management
// key is available, so it renders server-side and posts 签到 back to the
// same resource path (GET-only per the ABI) by re-submitting with ?checkin=1.
func handleCreditsPage(ctx context.Context, req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
	q := req.Query
	wantCheckin := q.Get("checkin") == "1" || q.Get("checkin") == "true"

	resp, err := collectBalances(ctx, wantCheckin, strings.TrimSpace(q.Get("auth_index")))
	page := renderCreditsPage(resp, err, wantCheckin, q.Get("auth_index"))

	h := map[string][]string{}
	h["Content-Type"] = []string{"text/html; charset=utf-8"}
	h["Cache-Control"] = []string{"no-store"}
	return pluginapi.ManagementResponse{StatusCode: 200, Headers: h, Body: []byte(page)}, nil
}

func renderCreditsPage(resp creditsResponse, fetchErr error, didCheckin bool, authIndex string) string {
	var b strings.Builder
	b.WriteString(panelui.Head("WorkBuddy 查额度"))
	b.WriteString(`<h1>WorkBuddy 查额度</h1>`)
	b.WriteString(`<div class="sub">国内版 · copilot.tencent.com · 数据直接取自官方积分接口</div>`)

	if fetchErr != nil {
		b.WriteString(`<div class="err"><b>查不到额度：</b>`)
		b.WriteString(html.EscapeString(fetchErr.Error()))
		b.WriteString(`</div>`)
		b.WriteString(`<div class="note">先确认已在 CPA 面板添加 workbuddy 账号并完成登录；token 过期时插件会自动刷新。</div>`)
		b.WriteString(panelui.Foot())
		return b.String()
	}

	// Hero: the number the user opened this page for.
	b.WriteString(`<div class="hero"><div class="big">`)
	b.WriteString(formatMoney(resp.Total))
	b.WriteString(`<small>积分可用</small></div><div class="split">`)
	// Summed across accounts: one pair per account would read as if each were
	// a separate total rather than a breakdown of the number above.
	var pkgSum, rewardSum float64
	for _, acc := range resp.Accounts {
		if acc.Balance == nil {
			continue
		}
		pkgSum += acc.Balance.PkgBase
		rewardSum += acc.Balance.Reward
	}
	b.WriteString(`<div>套餐 <b>`)
	b.WriteString(formatMoney(pkgSum))
	b.WriteString(`</b></div><div>奖励 <b>`)
	b.WriteString(formatMoney(rewardSum))
	b.WriteString(`</b></div>`)
	b.WriteString(`</div></div>`)

	// Cards: what is about to be lost, what is about to refill.
	var expiring, refreshAt string
	var refreshSize float64
	for _, acc := range resp.Accounts {
		if acc.Balance == nil {
			continue
		}
		expiring = formatMoney(acc.Balance.ExpiringReward)
		if refreshAt == "" && acc.Balance.NextRefreshAt != "" {
			refreshAt = acc.Balance.NextRefreshAt
			refreshSize = acc.Balance.NextRefreshSize
		}
	}
	b.WriteString(`<div class="cards">`)
	b.WriteString(card("7 天内到期", expiring, expiring != "0" && expiring != "0.00"))
	b.WriteString(card("下次刷新", firstNonEmpty(refreshAt, "—")+ternary(refreshSize > 0, fmt.Sprintf(" (+%s)", formatMoney(refreshSize)), ""), false))
	b.WriteString(card("账号数", fmt.Sprintf("%d", len(resp.Accounts)), false))
	b.WriteString(`</div>`)

	// The check-in outcome, if this load was a check-in.
	for _, acc := range resp.Accounts {
		if acc.Checkin == nil {
			continue
		}
		b.WriteString(renderCheckinResult(acc))
	}

	// Per-account detail.
	for _, acc := range resp.Accounts {
		b.WriteString(`<div class="acc"><h2>`)
		b.WriteString(html.EscapeString(firstNonEmpty(acc.Label, acc.UID, "账号")))
		if acc.Balance != nil {
			b.WriteString(` <span class="tag pos">`)
			b.WriteString(formatMoney(acc.Balance.Total))
			b.WriteString(` 可用</span>`)
		}
		if !acc.CanCheckin {
			b.WriteString(` <span class="tag">国际版无签到</span>`)
		}
		b.WriteString(`</h2><div class="meta">`)
		parts := []string{}
		if acc.Domain != "" {
			parts = append(parts, "域名 "+acc.Domain)
		}
		if acc.UID != "" {
			parts = append(parts, "uid "+acc.UID)
		}
		if acc.Balance != nil {
			parts = append(parts, fmt.Sprintf("积分包 有效 %d / 已过期 %d", acc.Balance.ActiveCount, acc.Balance.ExpiredCount))
			if acc.Balance.Purchased > 0 {
				parts = append(parts, "购买 "+formatMoney(acc.Balance.Purchased))
			}
		}
		b.WriteString(html.EscapeString(strings.Join(parts, " · ")))
		b.WriteString(`</div>`)

		if acc.Balance != nil {
			if src := panelui.RenderSourceLine(acc.Balance.Packages); src != "" {
				b.WriteString(`<div class="meta">积分来源：`)
				b.WriteString(html.EscapeString(src))
				b.WriteString(`</div>`)
			}
		}

		if acc.Error != "" {
			b.WriteString(`<div class="err">`)
			b.WriteString(html.EscapeString(acc.Error))
			b.WriteString(`</div>`)
			b.WriteString(`</div>`)
			continue
		}

		// Check-in action.
		if acc.CanCheckin {
			b.WriteString(`<a class="btn" href="?checkin=1`)
			if authIndex != "" {
				b.WriteString(`&auth_index=`)
				b.WriteString(url.QueryEscape(authIndex))
			}
			if didCheckin {
				b.WriteString(`">再签一次</a>`)
			} else {
				b.WriteString(`">立即签到</a>`)
			}
			b.WriteString(` <a class="btn alt" href="?">刷新余额</a>`)
		}

		if acc.Balance != nil && len(acc.Balance.Packages) > 0 {
			b.WriteString(`<table><thead><tr><th>积分包</th><th>来源</th><th class="num">剩余</th><th class="num">总量</th><th>到期 / 刷新</th></tr></thead><tbody>`)
			shown := 0
			for _, p := range acc.Balance.Packages {
				// Collapse the long tail: the list is sorted by urgency, so the
				// first rows are the ones that answer "do I lose anything".
				if shown >= 15 && !p.ExpiringSoon {
					continue
				}
				shown++
				rowClass := ""
				if p.ExpiringSoon {
					rowClass = ` class="soon"`
				}
				b.WriteString(`<tr`)
				b.WriteString(rowClass)
				b.WriteString(`><td>`)
				b.WriteString(html.EscapeString(p.Name))
				if p.Status != 0 {
					b.WriteString(` <span class="tag">已过期</span>`)
				} else if p.ExpiringSoon {
					b.WriteString(` <span class="tag soon">即将到期</span>`)
				}
				b.WriteString(`</td><td>`)
				reason := panelui.SourceLabel(p.GrantReason, p.CapacityType)
				b.WriteString(html.EscapeString(reason))
				b.WriteString(`</td><td class="num">`)
				b.WriteString(formatMoney(p.Remain))
				b.WriteString(`</td><td class="num">`)
				b.WriteString(formatMoney(p.Size))
				b.WriteString(`</td><td>`)
				b.WriteString(html.EscapeString(firstNonEmpty(p.End, "—")))
				b.WriteString(`</td></tr>`)
			}
			b.WriteString(`</tbody></table>`)
			if remaining := len(acc.Balance.Packages) - shown; remaining > 0 {
				// Relative on purpose: this page is served from
				// /v0/resource/plugins/<id>/credits, so "credits.json" resolves
				// beside it. An absolute "/credits.json" would escape the
				// plugin's resource prefix and 404.
				b.WriteString(fmt.Sprintf(`<div class="note">另有 %d 个积分包未列出（按紧迫程度排序，仅显示最需要的 15 个）。完整数据见 <a href="%s">credits.json</a>。</div>`, remaining, strings.TrimPrefix(jsonPath, "/")))
			}
		}
		b.WriteString(`</div>`)
	}

	b.WriteString(`<div class="note"><b>口径说明：</b>可用积分取每个积分包<b>本周期的剩余量</b>（CycleCapacityRemain），`)
	b.WriteString(`而不是包总量——套餐类积分包的总量恒为周期满额，用它加总会把已花掉的部分算成余额。`)
	b.WriteString(`套餐积分按周期刷新、不作废；只有奖励/签到类积分到期才会真正清零，因此“即将到期”只统计后者。</div>`)
	b.WriteString(panelui.Foot())
	return b.String()
}

func renderCheckinResult(acc accountBalance) string {
	r := acc.Checkin
	label := html.EscapeString(firstNonEmpty(acc.Label, acc.UID, "账号"))
	switch r.Outcome {
	case checkin.OutcomeOK:
		detail := fmt.Sprintf("签到成功 +%s", formatMoney(r.Credit))
		if r.StreakDays > 0 {
			detail += fmt.Sprintf("，连续 %d 天", r.StreakDays)
		}
		if r.BalanceDelta != nil && *r.BalanceDelta > 0 {
			detail += fmt.Sprintf("，余额 +%s", formatMoney(*r.BalanceDelta))
		}
		return `<div class="msg">` + label + `：` + html.EscapeString(detail) + `</div>`
	case checkin.OutcomeAlready:
		return `<div class="msg alt">` + label + `：今天已经签过了，明天再来</div>`
	case checkin.OutcomeDisabled:
		return `<div class="msg alt">` + label + `：` + html.EscapeString(r.Message) + `</div>`
	default:
		return `<div class="msg bad">` + label + `：签到失败 — ` + html.EscapeString(r.Message) + `</div>`
	}
}

func card(k, v string, warn bool) string {
	class := "v"
	if warn {
		class = "v warn"
	}
	return `<div class="card"><div class="k">` + html.EscapeString(k) + `</div><div class="` + class + `">` + html.EscapeString(v) + `</div></div>`
}

func ternary(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

// formatMoney prints at most two decimals, dropping the ".00" tail so the big
// number stays readable (3312, not 3312.00) while cents survive.
func formatMoney(v float64) string {
	if v == float64(int64(v)) {
		return fmt.Sprintf("%d", int64(v))
	}
	s := fmt.Sprintf("%.2f", v)
	return strings.TrimRight(strings.TrimRight(s, "0"), ".")
}

// sortAuths keeps the panel's account order stable across requests.
func sortAuths(refs []authRef) {
	sort.SliceStable(refs, func(i, j int) bool { return refs[i].Label < refs[j].Label })
}
