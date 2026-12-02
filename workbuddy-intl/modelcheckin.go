package main

// International "check-in": claim the daily activity credits.
//
// WHAT THE UPSTREAM ACTUALLY OFFERS. www.workbuddy.ai has no working
// `/v2/billing/meter/daily-checkin` for a plain account — it answers
// 10001 「签到活动未开启或已过期」 — but it does expose the activity's state at
// `/v2/billing/meter/checkin-activity-status`:
//
//	{"active":true/false,"today_checked_in":…,"daily_credit":…,
//	 "streak_days":…,"week_progress":[…],"action_button":{"show":…,"action":…}}
//
// `active` is the activity window. When it is false the region simply is not
// running the campaign, and no amount of usage produces a grant — verified
// 2026-12-02 by making real billed model calls (balance moved 84.13 → 84.11) on
// four accounts and watching every one stay active=false with no new package.
// So this file does NOT pretend that using a model mints credits.
//
// WHAT IT DOES INSTEAD, in order:
//
//  1. read the activity state and show it (window, streak, week progress);
//  2. if the day is already claimed, say so;
//  3. if the activity is open, claim it through daily-checkin;
//  4. if it is not open but upstream advertises an `action_button` (the app's
//     "go use it" affordance), run the tiny model turn it asks for, then claim;
//  5. if it is not open and there is no action button, run the model turn anyway
//     because the caller asked for it, and report the state honestly rather than
//     claiming success.
//
// The model turn is one fixed "1+1=?" completion with the account's own
// credential: cheap, and the only lever the region gives us.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/LiuJiaCheng11/cli-proxy/internal/billing"
)

// checkinPrompt is the fixed turn. Small on purpose: the grant is for activity,
// not for output, so the cheapest possible exchange is the right one.
const checkinPrompt = "1+1=?"

// checkinMaxTokens caps the answer.
//
// Every model this gateway offers is reasoning-first (onlyReasoning:true), so
// the budget has to cover the thinking before the one-character answer. 32 was
// measured to be too small: the response came back finish_reason=length with an
// empty content and the panel showed a blank reply.
const checkinMaxTokens = 256

// checkinOutcome classifies an attempt.
type checkinOutcome string

const (
	// outcomeGranted means credits were added by this call.
	outcomeGranted checkinOutcome = "granted"
	// outcomeAlready means today is already claimed.
	outcomeAlready checkinOutcome = "already"
	// outcomeInactive means the activity is not running for this account.
	outcomeInactive checkinOutcome = "inactive"
	// outcomeFailed means the call itself did not land.
	outcomeFailed checkinOutcome = "failed"
)

// activityButton is upstream's "go use it" affordance.
type activityButton struct {
	Show   bool   `json:"show"`
	Text   string `json:"text"`
	Action string `json:"action"`
}

// checkinStatus is the activity state as the panel shows it.
type checkinStatus struct {
	Active          bool           `json:"active"`
	TodayCheckedIn  bool           `json:"today_checked_in"`
	StreakDays      int            `json:"streak_days"`
	DailyCredit     float64        `json:"daily_credit"`
	TodayCredit     float64        `json:"today_credit"`
	WeekCheckinDays int            `json:"week_checkin_days"`
	WeekProgress    []bool         `json:"week_progress"`
	TotalCredits    float64        `json:"total_credits"`
	ActivityName    string         `json:"activity_name"`
	ClaimButtonText string         `json:"claim_button_text"`
	ActionButton    activityButton `json:"action_button"`
	StartTime       string         `json:"start_time"`
	EndTime         string         `json:"end_time"`
}

// checkinResult is what one attempt produced, shaped for the panel.
type checkinResult struct {
	Outcome checkinOutcome `json:"outcome"`
	// Status is the activity state read before the attempt.
	Status *checkinStatus `json:"status,omitempty"`
	// Model is the model used for the activity turn, when one ran.
	Model string `json:"model,omitempty"`
	// Granted is the credit this call added, when known.
	Granted float64 `json:"granted,omitempty"`
	// BalanceBefore / BalanceAfter bracket the attempt.
	BalanceBefore *float64 `json:"balance_before,omitempty"`
	BalanceAfter  *float64 `json:"balance_after,omitempty"`
	BalanceDelta  *float64 `json:"balance_delta,omitempty"`
	// Reply is the model's answer, trimmed.
	Reply   string    `json:"reply,omitempty"`
	Message string    `json:"message,omitempty"`
	At      time.Time `json:"at"`
}

// defaultCheckinModel picks the cheapest model that is likely to work.
//
// Free-tier ids first (a "1+1" turn on them costs nothing at all), then the
// cheapest paid flash models. Falling back to the first catalog entry keeps the
// button usable on a plan that offers none of the preferred ids.
func defaultCheckinModel(models []string) string {
	preferred := []string{"deepseek-v4.1-flash", "glm-5.3-flash", "hy4flash", "hy4flash-free", "quick-answer"}
	have := map[string]bool{}
	for _, m := range models {
		have[m] = true
	}
	for _, p := range preferred {
		if have[p] {
			return p
		}
	}
	if len(models) > 0 {
		return models[0]
	}
	return ""
}

// checkinModelIDs lists the models the panel offers in the picker.
func checkinModelIDs() []string {
	models := wbModels()
	out := make([]string, 0, len(models))
	for _, m := range models {
		if strings.TrimSpace(m.ID) != "" {
			out = append(out, m.ID)
		}
	}
	return out
}

// billingAccountOf is the metering credential view of one stored auth.
func billingAccountOf(sa *storedAuth, label string) billing.Account {
	return billing.Account{
		Domain:      sa.Auth.Domain,
		AccessToken: sa.Auth.AccessToken,
		UID:         sa.Account.UID,
		Label:       label,
	}
}

// meterPost posts an empty JSON body to a metering route and returns the
// decoded `data` member plus the upstream code and message.
func meterPost(sa *storedAuth, path string) (json.RawMessage, int, string, error) {
	req, err := http.NewRequest(http.MethodPost, upstreamBase+path, bytes.NewReader([]byte("{}")))
	if err != nil {
		return nil, 0, "", err
	}
	backendHeaders(req, sa)
	resp, err := sharedHTTPClient().Do(req)
	if err != nil {
		return nil, 0, "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, resp.StatusCode, "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(raw), 160))
	}
	return env.Data, env.Code, env.Msg, nil
}

// fetchCheckinStatus reads the activity state. A failure is returned, not
// swallowed: the panel must be able to say "查不到活动状态" rather than imply
// the activity is off.
func fetchCheckinStatus(sa *storedAuth) (checkinStatus, error) {
	data, code, msg, err := meterPost(sa, "/v2/billing/meter/checkin-activity-status")
	if err != nil {
		return checkinStatus{}, err
	}
	if code != 0 {
		return checkinStatus{}, fmt.Errorf("code=%d msg=%s", code, msg)
	}
	var st checkinStatus
	if err := json.Unmarshal(data, &st); err != nil {
		return checkinStatus{}, err
	}
	return st, nil
}

// claimDailyCheckin posts the actual sign-in.
//
// 10001 is 「签到活动未开启或已过期」 — a state, not a failure, and the caller
// needs to see it as such rather than as a red error.
func claimDailyCheckin(sa *storedAuth) (credit float64, msg string, inactive bool, err error) {
	data, code, text, err := meterPost(sa, "/v2/billing/meter/daily-checkin")
	if err != nil {
		return 0, "", false, err
	}
	switch code {
	case 0:
		var d struct {
			Credit    float64 `json:"credit"`
			CreditAlt float64 `json:"creditAmount"`
			Amount    float64 `json:"amount"`
		}
		_ = json.Unmarshal(data, &d)
		return firstPositive(d.Credit, d.CreditAlt, d.Amount), text, false, nil
	case 10001:
		return 0, text, true, nil
	default:
		return 0, text, false, fmt.Errorf("code=%d msg=%s", code, text)
	}
}

// runIntlCheckin performs one claim attempt for an account.
//
// It never returns an error for an upstream refusal: a closed activity or a
// model the plan cannot reach is a result the panel must show, not an exception
// that blanks the page.
func runIntlCheckin(sa *storedAuth, label, model string) checkinResult {
	res := checkinResult{Model: model, At: time.Now()}
	if sa == nil {
		res.Outcome = outcomeFailed
		res.Message = "没有可用的凭据"
		return res
	}

	client := sharedHTTPClient()
	acct := billingAccountOf(sa, label)

	var before billing.Snapshot
	if snap, err := billing.Fetch(context.Background(), client, acct); err == nil {
		before = snap
		v := snap.Total
		res.BalanceBefore = &v
	}

	st, err := fetchCheckinStatus(sa)
	if err != nil {
		res.Outcome = outcomeFailed
		res.Message = "查不到活动状态: " + err.Error()
		return res
	}
	res.Status = &st

	// 1. Already done today: nothing to claim, and saying so is the whole answer.
	if st.TodayCheckedIn {
		res.Outcome = outcomeAlready
		res.Message = "今天已经签过了，明天再来"
		res.finish(client, acct, before)
		return res
	}

	// 2. Activity open: claim directly.
	if st.Active {
		credit, msg, inactive, errClaim := claimDailyCheckin(sa)
		switch {
		case errClaim != nil:
			res.Outcome = outcomeFailed
			res.Message = errClaim.Error()
		case inactive:
			res.Outcome = outcomeInactive
			res.Message = firstNonEmpty(msg, "签到活动未开启或已过期")
		case credit > 0:
			res.Outcome = outcomeGranted
			res.Granted = credit
			res.Message = firstNonEmpty(msg, "签到成功")
		default:
			// A 200 with no credit and no complaint: treat as already claimed
			// rather than inventing a grant.
			res.Outcome = outcomeAlready
			res.Message = firstNonEmpty(msg, "已签到，但没有新增积分")
		}
		res.finish(client, acct, before)
		return res
	}

	// 3. Not open. Run the activity turn anyway — that is what the caller asked
	// for — then re-read the state and claim if it opened up.
	res.Model = firstNonEmpty(strings.TrimSpace(model), defaultCheckinModel(checkinModelIDs()))
	reply, turnErr := runActivityTurn(sa, res.Model)
	res.Reply = reply
	if turnErr != nil {
		res.Outcome = outcomeFailed
		res.Message = "活动未开启，且模型调用失败: " + turnErr.Error()
		res.finish(client, acct, before)
		return res
	}

	// Give the backend a moment: the activity flag is evaluated server-side
	// after the usage is booked.
	time.Sleep(1500 * time.Millisecond)

	if st2, err := fetchCheckinStatus(sa); err == nil {
		res.Status = &st2
		if st2.TodayCheckedIn {
			res.Outcome = outcomeAlready
			res.Message = "模型调用成功，今天已经签过了"
			res.finish(client, acct, before)
			return res
		}
		if st2.Active {
			if credit, msg, inactive, errClaim := claimDailyCheckin(sa); errClaim == nil && !inactive && credit > 0 {
				res.Outcome = outcomeGranted
				res.Granted = credit
				res.Message = firstNonEmpty(msg, "签到成功")
				res.finish(client, acct, before)
				return res
			}
		}
	}

	res.Outcome = outcomeInactive
	res.Message = "模型调用成功（账号可用），但没有积分产生——国际版的积分来自「官方活动发放」，" +
		"不是签到也不是用量换的；活动开关当前为 active=false"
	res.finish(client, acct, before)
	return res
}

// finish fills the after-balance and the delta, and upgrades an inactive result
// to granted when a new package is visible anyway.
func (r *checkinResult) finish(client *http.Client, acct billing.Account, before billing.Snapshot) {
	snap, err := billing.Fetch(context.Background(), client, acct)
	if err != nil {
		return
	}
	v := snap.Total
	r.BalanceAfter = &v
	if r.BalanceBefore != nil {
		d := float64(int64((v-*r.BalanceBefore)*100+0.5)) / 100
		r.BalanceDelta = &d
	}
	if granted := newPackageCredit(before, snap); granted > 0 && r.Outcome != outcomeGranted {
		// A package appeared even though the status endpoint said the activity
		// was closed: trust the credits over the flag.
		r.Outcome = outcomeGranted
		r.Granted = granted
		r.Message = "检测到新增积分包"
	}
}

// runActivityTurn sends the fixed 1+1 prompt with the account's credential and
// returns the model's answer.
func runActivityTurn(sa *storedAuth, model string) (string, error) {
	if strings.TrimSpace(model) == "" {
		return "", fmt.Errorf("没有可用的模型")
	}
	body, err := json.Marshal(map[string]any{
		"model":      model,
		"stream":     true,
		"max_tokens": checkinMaxTokens,
		"messages":   []map[string]string{{"role": "user", "content": checkinPrompt}},
	})
	if err != nil {
		return "", err
	}
	// The gateway refuses non-stream requests (11101), so the turn is streamed
	// and folded — the same path a normal client request takes, including the
	// channel-gate ladder.
	result, err := openChatStream(prepareBody(body, nil), sa)
	if err != nil {
		return "", err
	}
	if result.resp == nil {
		return "", fmt.Errorf("%s", result.describe())
	}
	// A watchdog on the body, not a context: the shared client deliberately has
	// no overall timeout so live streams are never cut short. Closing the body
	// unblocks the reader if the upstream stalls.
	timer := time.AfterFunc(90*time.Second, func() { result.resp.Body.Close() })
	completion, aggErr := aggregateCompletion(result.resp.Body, model)
	timer.Stop()
	result.resp.Body.Close()
	if aggErr != nil {
		return "", fmt.Errorf("读回答失败: %w", aggErr)
	}
	return replyText(completion), nil
}

// firstPositive returns the first value above zero. The upstream reports the
// granted credit under three different key names depending on the route, and
// only one of them is ever populated.
func firstPositive(vals ...float64) float64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

// newPackageCredit returns the total size of packages present after but not
// before.
// Size, not remainder: the grant has just landed untouched, and a package that
// appears with 30 total is the 30-credit grant regardless of how much of it has
// been spent by the time the snapshot is read.
func newPackageCredit(before, after billing.Snapshot) float64 {
	seen := make(map[string]bool, len(before.Packages))
	for _, p := range before.Packages {
		seen[p.ResourceID] = true
	}
	var total float64
	for _, p := range after.Packages {
		if p.ResourceID == "" || seen[p.ResourceID] {
			continue
		}
		if p.Size > 0 {
			total += p.Size
		}
	}
	return float64(int64(total*100+0.5)) / 100
}

// replyText pulls choices[0].message.content out of an aggregated completion.
func replyText(completion []byte) string {
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(completion, &out); err != nil || len(out.Choices) == 0 {
		return ""
	}
	text := strings.TrimSpace(out.Choices[0].Message.Content)
	text = strings.Join(strings.Fields(text), " ")
	if r := []rune(text); len(r) > 80 {
		text = string(r[:80]) + "…"
	}
	return text
}

// renderCheckinResult paints one attempt's outcome above the claim form.
//
// The balance movement is shown alongside the grant on purpose: when the two
// disagree the user should see the numbers rather than a cheerful claim that
// everything worked.
func renderCheckinResult(r checkinResult) string {
	var detail []string
	if r.BalanceBefore != nil && r.BalanceAfter != nil {
		detail = append(detail, fmt.Sprintf("余额 %s → %s", formatMoney(*r.BalanceBefore), formatMoney(*r.BalanceAfter)))
	}
	if r.BalanceDelta != nil && *r.BalanceDelta != 0 {
		sign := "+"
		if *r.BalanceDelta < 0 {
			sign = ""
		}
		detail = append(detail, fmt.Sprintf("净变化 %s%s", sign, formatMoney(*r.BalanceDelta)))
	}
	if r.Model != "" {
		detail = append(detail, "模型 "+r.Model)
	}
	if r.Reply != "" {
		detail = append(detail, "回答："+r.Reply)
	}
	tail := ""
	if len(detail) > 0 {
		tail = `<div class="meta" style="margin:6px 0 0">` + html.EscapeString(strings.Join(detail, " · ")) + `</div>`
	}

	switch r.Outcome {
	case outcomeGranted:
		return `<div class="msg">` + html.EscapeString(fmt.Sprintf("已领取 +%s 积分", formatMoney(r.Granted))) + tail + `</div>`
	case outcomeAlready, outcomeInactive:
		return `<div class="msg alt">` + html.EscapeString(r.Message) + tail + `</div>`
	default:
		return `<div class="msg bad">` + html.EscapeString("领取失败："+r.Message) + tail + `</div>`
	}
}

// renderStatusLine is the one-line activity summary shown under the account name.
func renderStatusLine(st *checkinStatus) string {
	if st == nil {
		return ""
	}
	var parts []string
	if st.ActivityName != "" {
		parts = append(parts, st.ActivityName)
	}
	if !st.Active {
		// Upstream still reports daily_credit on a closed activity, which reads
		// as "you could be earning 100/day" when in fact nothing is being
		// granted. Say only what is true, and stop here: streak/week numbers are
		// meaningless while the activity is closed.
		parts = append(parts, "未开启，当前不发放积分")
		return strings.Join(parts, " · ")
	}
	parts = append(parts, "活动进行中")
	if st.TodayCheckedIn {
		parts = append(parts, "今天已签")
	}
	if st.DailyCredit > 0 {
		parts = append(parts, fmt.Sprintf("每日 %s 积分", formatMoney(st.DailyCredit)))
	}
	if st.StreakDays > 0 {
		parts = append(parts, fmt.Sprintf("连续 %d 天", st.StreakDays))
	}
	if st.WeekCheckinDays > 0 {
		parts = append(parts, fmt.Sprintf("本周 %d 天", st.WeekCheckinDays))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}
