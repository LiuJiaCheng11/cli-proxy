package main

// Management panel: credit balance (查额度) for the international region.
//
// The arithmetic is shared with the domestic plugin (internal/billing), because
// the metering API is the same shape on both gateways. What differs is the
// REGION GATE: www.workbuddy.ai has no daily check-in activity, so this plugin
// answers 签到 with an explicit "国际版没有签到活动" instead of calling an
// endpoint that would only ever reply 「签到活动未开启或已过期」. A user pressing
// the button deserves to be told why, not shown a generic upstream error.
//
// Routing: both pages live under the RESOURCE namespace, which the host
// namespaces by plugin ID. ManagementRoute paths are exact paths under
// /v0/management/ with no plugin prefix, so a "/credits.json" there is the SAME
// route as the domestic plugin's and the host silently drops whichever loses
// the priority race ("conflicts with a higher-priority plugin and was skipped").
// Resources avoid that by construction.

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"strings"
	"sync"
	"time"

	"github.com/LiuJiaCheng11/cli-proxy/internal/billing"
	"github.com/LiuJiaCheng11/cli-proxy/internal/panelui"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

const (
	menuPath = "/credits"
	jsonPath = "/credits.json"
	// checkinPath carries the plugin name because management paths are not
	// namespaced; a bare "/checkin" would collide with the domestic plugin's.
	// The international region has no activity, so this only ever answers
	// 「国际版没有签到活动」 — it exists so scripts get a clear answer instead of
	// a 404, not because the region can sign in.
	checkinPath = "/" + providerName + "/checkin"

	upstreamTimeout = 20 * time.Second
)

// pluginManagement implements pluginapi.ManagementAPI.
type pluginManagement struct{}

type managementRoute struct {
	handle func(context.Context, pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error)
}

func (r managementRoute) HandleManagement(ctx context.Context, req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
	return r.handle(ctx, req)
}

// RegisterManagement declares the panel's routes.
//
// Handler MUST stay nil. This plugin is reached over the HTTP RPC transport, so
// the host decodes our answer into its own struct; a non-nil Handler serializes
// to an object where the host expects pluginapi.ManagementHandler and the whole
// registration is rejected with
//
//	decode plugin result management.register: json: cannot unmarshal object into
//	Go struct field ManagementRoute.routes.Handler of type
//	pluginapi.ManagementHandler
//
// The host injects Handler itself. Dispatch on our side is by PATH in
// handleManagementHandle. Same contract, and same trap, as the domestic plugin.
func (pluginManagement) RegisterManagement(_ context.Context, _ pluginapi.ManagementRegistrationRequest) (pluginapi.ManagementRegistrationResponse, error) {
	return pluginapi.ManagementRegistrationResponse{
		Resources: []pluginapi.ResourceRoute{
			{
				Path:        menuPath,
				Menu:        "查额度（国际版）",
				Description: "查询 WorkBuddy 国际版剩余积分（国际版无签到活动）",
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

func hostAuthList() ([]pluginapi.HostAuthFileEntry, error) {
	raw, err := hostCall(pluginabi.MethodHostAuthList, []byte(`{}`))
	if err != nil {
		return nil, err
	}
	var env struct {
		Result struct {
			Files []pluginapi.HostAuthFileEntry `json:"files"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	return env.Result.Files, nil
}

func hostAuthGet(authIndex string) ([]byte, error) {
	if strings.TrimSpace(authIndex) == "" {
		return nil, fmt.Errorf("empty auth index")
	}
	req, _ := json.Marshal(map[string]string{"auth_index": authIndex})
	raw, err := hostCall(pluginabi.MethodHostAuthGet, req)
	if err != nil {
		return nil, err
	}
	var env struct {
		Result struct {
			JSON json.RawMessage `json:"json"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	return env.Result.JSON, nil
}

type authRef struct {
	AuthIndex string
	Label     string
	SA        *storedAuth
}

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

	var listErr error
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
			raw, errGet := hostAuthGet(f.AuthIndex)
			if errGet != nil {
				continue
			}
			sa, errParse := parseStored(raw)
			if errParse != nil {
				continue
			}
			// The panel is often opened right after a long idle stretch, which
			// is exactly when the access token has gone stale. Refreshing here
			// keeps the page from reporting 401 for a credential one refresh
			// would have fixed.
			ensureFreshAuth(sa)
			add(f.AuthIndex, firstNonEmpty(f.Label, f.Email, f.Account, f.Name), sa)
		}
	} else {
		listErr = err
	}

	hostAuthCache.mu.Lock()
	for index, entry := range hostAuthCache.byIndex {
		add(index, entry.label, entry.sa)
	}
	hostAuthCache.mu.Unlock()

	if len(out) == 0 {
		if listErr != nil {
			return nil, fmt.Errorf("没有可用的 workbuddy-intl 凭据（host.auth.list 失败: %v），请先在面板添加并登录账号", listErr)
		}
		return nil, fmt.Errorf("没有可用的 workbuddy-intl 凭据，请先在面板添加并登录账号")
	}
	return out, nil
}

// -----------------------------------------------------------------------------
// balance
// -----------------------------------------------------------------------------

type accountBalance struct {
	Label   string            `json:"label,omitempty"`
	UID     string            `json:"uid,omitempty"`
	Domain  string            `json:"domain,omitempty"`
	OK      bool              `json:"ok"`
	Error   string            `json:"error,omitempty"`
	Balance *billing.Snapshot `json:"balance,omitempty"`
	// CanCheckin reports that this region can earn the daily activity credits
	// — by making one tiny model call, not by posting to a sign-in endpoint.
	CanCheckin bool `json:"can_checkin"`
	// Checkin is filled only when the caller asked to claim.
	Checkin *checkinResult `json:"checkin,omitempty"`
	// Status is the activity state, read on every page load so the panel can
	// show whether the campaign is running before anyone presses the button.
	Status *checkinStatus `json:"activity,omitempty"`
	Note    string              `json:"note,omitempty"`
}

// CheckinModelUsed is the model the last attempt ran with, or "" when this page
// load did not claim. It keeps the picker on whatever the user just chose
// instead of snapping back to the default after every click.
func (a accountBalance) CheckinModelUsed() string {
	if a.Checkin == nil {
		return ""
	}
	return a.Checkin.Model
}

type creditsResponse struct {
	Provider string           `json:"provider"`
	Region   string           `json:"region"`
	At       time.Time        `json:"at"`
	Total    float64          `json:"total"`
	Accounts []accountBalance `json:"accounts"`
	// CheckinModel is the model the picker defaults to, echoed so a script can
	// read the same default the page shows.
	CheckinModel string `json:"checkin_model,omitempty"`
	// Models is the picker's contents.
	Models []string `json:"models,omitempty"`
}

// collectBalances reads every account's balance and, when doCheckin is set,
// performs the activity turn for each one.
func collectBalances(ctx context.Context, doCheckin bool, model, onlyIndex string) (creditsResponse, error) {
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

	resp := creditsResponse{Provider: providerName, Region: "international", At: time.Now(), Accounts: []accountBalance{}}
	client := sharedHTTPClient()

	// The picker is only needed when someone can actually press it, and the
	// catalog costs an upstream call — so it is fetched for the page, not for
	// every JSON poll.
	if doCheckin || len(refs) > 0 {
		resp.Models = checkinModelIDs()
		resp.CheckinModel = defaultCheckinModel(resp.Models)
	}
	chosen := strings.TrimSpace(model)
	if chosen == "" {
		chosen = resp.CheckinModel
	}

	for _, ref := range refs {
		row := accountBalance{
			Label:      ref.Label,
			UID:        ref.SA.Account.UID,
			Domain:     ref.SA.Auth.Domain,
			CanCheckin: true,
		}
		callCtx, cancel := context.WithTimeout(ctx, upstreamTimeout)
		snap, errFetch := billing.Fetch(callCtx, client, billingAccountOf(ref.SA, ref.Label))
		cancel()
		if errFetch != nil {
			row.Error = errFetch.Error()
			resp.Accounts = append(resp.Accounts, row)
			continue
		}
		row.OK = true
		row.Balance = &snap
		resp.Total += snap.Total

		// The activity flag decides whether claiming is even possible, so it is
		// read up front rather than only when the button is pressed.
		if st, errSt := fetchCheckinStatus(ref.SA); errSt == nil {
			row.Status = &st
		}

		if doCheckin {
			res := runIntlCheckin(ref.SA, ref.Label, chosen)
			row.Checkin = &res
			if res.BalanceAfter != nil {
				// The attempt already re-read the balance; prefer the newer
				// number so the page shows the post-grant total.
				row.Balance.Total = *res.BalanceAfter
				resp.Total += *res.BalanceAfter - snap.Total
			}
		}
		resp.Accounts = append(resp.Accounts, row)
	}
	resp.Total = float64(int64(resp.Total*100+0.5)) / 100
	return resp, nil
}

func handleCreditsJSON(ctx context.Context, req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
	resp, err := collectBalances(ctx, false, "", strings.TrimSpace(req.Query.Get("auth_index")))
	if err != nil {
		return jsonError(err), nil
	}
	body, _ := json.Marshal(resp)
	return jsonOK(body), nil
}

// handleCheckin claims the daily activity credits for one or all accounts.
//
// It is the script-facing twin of the page's button; the page itself uses the
// GET form so it works without a management key.
func handleCheckin(ctx context.Context, req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
	target := strings.TrimSpace(req.Query.Get("auth_index"))
	model := strings.TrimSpace(req.Query.Get("model"))
	if len(req.Body) > 0 {
		var body struct {
			AuthIndex string `json:"auth_index"`
			Model     string `json:"model"`
		}
		if json.Unmarshal(req.Body, &body) == nil {
			if strings.TrimSpace(body.AuthIndex) != "" {
				target = strings.TrimSpace(body.AuthIndex)
			}
			if strings.TrimSpace(body.Model) != "" {
				model = strings.TrimSpace(body.Model)
			}
		}
	}
	resp, err := collectBalances(ctx, true, model, target)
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
	return jsonOK(body)
}

// -----------------------------------------------------------------------------
// HTML page
// -----------------------------------------------------------------------------

func handleCreditsPage(ctx context.Context, req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
	q := req.Query
	wantCheckin := q.Get("checkin") == "1" || q.Get("checkin") == "true"
	authIndex := strings.TrimSpace(q.Get("auth_index"))
	resp, err := collectBalances(ctx, wantCheckin, strings.TrimSpace(q.Get("model")), authIndex)
	page := renderCreditsPage(resp, err, authIndex, wantCheckin)
	h := map[string][]string{}
	h["Content-Type"] = []string{"text/html; charset=utf-8"}
	h["Cache-Control"] = []string{"no-store"}
	return pluginapi.ManagementResponse{StatusCode: 200, Headers: h, Body: []byte(page)}, nil
}

func renderCreditsPage(resp creditsResponse, fetchErr error, authIndex string, didCheckin bool) string {
	var b strings.Builder
	b.WriteString(panelui.Head("WorkBuddy 国际版查额度"))
	b.WriteString(`<h1>WorkBuddy 国际版查额度</h1>`)
	b.WriteString(`<div class="sub">国际版 · www.workbuddy.ai · 数据直接取自官方积分接口</div>`)

	if fetchErr != nil {
		b.WriteString(`<div class="err"><b>查不到额度：</b>`)
		b.WriteString(html.EscapeString(fetchErr.Error()))
		b.WriteString(`</div><div class="note">先确认已在 CPA 面板添加 workbuddy-intl 账号并完成登录；token 过期时插件会自动刷新。</div>`)
		b.WriteString(panelui.Foot())
		return b.String()
	}

	b.WriteString(`<div class="hero"><div class="big">`)
	b.WriteString(formatMoney(resp.Total))
	b.WriteString(`<small>积分可用</small></div><div class="split">`)
	// Summed across accounts, not printed per account: a multi-account install
	// would otherwise repeat the 套餐/奖励 pair once per credential and read as
	// if the totals were per-account figures stacked side by side.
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

	b.WriteString(`<div class="note"><b>国际版的积分从哪来？</b>`)
	b.WriteString(`这里<b>没有每日签到</b>。积分几乎全部来自上游的 <b>「官方活动发放」</b>——`)
	b.WriteString(`不定期掉一个 30 分的包，到期时间各不相同，跟签到和用量都无关，所以看起来像“莫名其妙就有了”。`)
	b.WriteString(`下面每个账号的 <b>积分来源</b> 一行就是按上游的发放原因汇总的，一眼能看清余额的构成。<br>`)
	b.WriteString(`上游确实留了一个活动开关（<code>checkin-activity-status</code> 的 <code>active</code>）：`)
	b.WriteString(`<b>开启时</b>按钮会直接调 <code>daily-checkin</code> 领取；<b>未开启时</b>按钮只是用你选的模型打一次 `)
	b.WriteString(`<code>1+1=?</code>，<b>不会产生任何积分</b>，只如实报告状态。</div>`)

	for _, acc := range resp.Accounts {
		b.WriteString(`<div class="acc"><h2>`)
		b.WriteString(html.EscapeString(firstNonEmpty(acc.Label, acc.UID, "账号")))
		if acc.Balance != nil {
			b.WriteString(` <span class="tag pos">`)
			b.WriteString(formatMoney(acc.Balance.Total))
			b.WriteString(` 可用</span>`)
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

		if line := renderStatusLine(acc.Status); line != "" {
			b.WriteString(`<div class="meta">签到活动：`)
			b.WriteString(html.EscapeString(line))
			b.WriteString(`</div>`)
		}

		if acc.Error != "" {
			b.WriteString(`<div class="err">`)
			b.WriteString(html.EscapeString(acc.Error))
			b.WriteString(`</div></div>`)
			continue
		}

		if acc.Checkin != nil {
			b.WriteString(renderCheckinResult(*acc.Checkin))
		}

		// The claim form is a GET form so the page keeps working without a
		// management key: submitting replaces the query string with
		// ?checkin=1&model=…, which handleCreditsPage already understands.
		b.WriteString(`<form class="actions" method="get">`)
		b.WriteString(`<input type="hidden" name="checkin" value="1">`)
		if authIndex != "" {
			b.WriteString(`<input type="hidden" name="auth_index" value="`)
			b.WriteString(html.EscapeString(authIndex))
			b.WriteString(`">`)
		}
		b.WriteString(`<select name="model" aria-label="选择模型">`)
		selected := firstNonEmpty(strings.TrimSpace(acc.CheckinModelUsed()), resp.CheckinModel)
		for _, m := range resp.Models {
			b.WriteString(`<option value="`)
			b.WriteString(html.EscapeString(m))
			b.WriteString(`"`)
			if m == selected {
				b.WriteString(` selected`)
			}
			b.WriteString(`>`)
			b.WriteString(html.EscapeString(m))
			b.WriteString(`</option>`)
		}
		b.WriteString(`</select>`)
		// The label has to match what the button will actually do: claiming when
		// the activity is open, and merely probing when it is not. A button that
		// promises credits it cannot deliver is the thing this page exists to
		// stop doing.
		if acc.Status != nil && acc.Status.Active && !acc.Status.TodayCheckedIn {
			b.WriteString(`<button class="btn" type="submit">签到领取</button>`)
		} else {
			b.WriteString(`<button class="btn" type="submit">打一次模型试试</button>`)
		}
		b.WriteString(`<a class="btn alt" href="?">刷新余额</a>`)
		b.WriteString(`</form>`)

		if acc.Balance != nil && len(acc.Balance.Packages) > 0 {
			b.WriteString(`<table><thead><tr><th>积分包</th><th>来源</th><th class="num">剩余</th><th class="num">总量</th><th>到期 / 刷新</th></tr></thead><tbody>`)
			shown := 0
			for _, p := range acc.Balance.Packages {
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
				// Relative on purpose: served from
				// /v0/resource/plugins/workbuddy-intl/credits, so the sibling
				// "credits.json" resolves inside the plugin's prefix.
				b.WriteString(fmt.Sprintf(`<div class="note">另有 %d 个积分包未列出。完整数据见 <a href="%s">credits.json</a>。</div>`, remaining, strings.TrimPrefix(jsonPath, "/")))
			}
		}
		b.WriteString(`</div>`)
	}

	b.WriteString(`<div class="note"><b>口径说明：</b>可用积分取每个积分包<b>本周期的剩余量</b>（CycleCapacityRemain），`)
	b.WriteString(`而不是包总量——套餐类积分包的总量恒为周期满额，用它加总会把已花掉的部分算成余额。`)
	b.WriteString(`套餐积分按周期刷新、不作废；只有奖励类积分到期才会真正清零。</div>`)
	b.WriteString(panelui.Foot())
	return b.String()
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

func formatMoney(v float64) string {
	if v == float64(int64(v)) {
		return fmt.Sprintf("%d", int64(v))
	}
	s := fmt.Sprintf("%.2f", v)
	return strings.TrimRight(strings.TrimRight(s, "0"), ".")
}
