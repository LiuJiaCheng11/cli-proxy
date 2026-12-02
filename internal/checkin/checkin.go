// Package checkin performs the WorkBuddy daily check-in (每日签到) and reads the
// one-off compensation grant that rides the same billing service.
//
// WHY IT IS NOT JUST ONE POST. The check-in endpoint's success and its "you
// already did this" answer differ by HTTP STATUS, not just by body:
//
//	first call of the day  -> 200 {"code":0,"data":{"credit":100,"streak_days":48}}
//	any later call         -> 400 {"code":10001,"msg":"今天已签到，请明天再来"}
//
// A caller that only inspects the status reads the second case as a failure and
// tells the user check-in is broken, once a day, every day. Both shapes are
// therefore decoded the same way here, and 10001 is reported as AlreadyDone —
// an expected, successful no-op.
//
// ONLY THE DOMESTIC REGION HAS THE ACTIVITY. www.workbuddy.ai (international)
// answers 「签到活动未开启或已过期」 for every call, so this package refuses to
// run against it rather than letting a user hammer a dead endpoint.
package checkin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/LiuJiaCheng11/cli-proxy/internal/billing"
)

// Outcome classifies a check-in attempt.
type Outcome string

const (
	// OutcomeOK means credits were granted by this call.
	OutcomeOK Outcome = "ok"
	// OutcomeAlready means the account had already checked in today. This is a
	// success from the user's point of view: nothing is owed and nothing failed.
	OutcomeAlready Outcome = "already"
	// OutcomeDisabled means the region has no check-in activity at all.
	OutcomeDisabled Outcome = "disabled"
	// OutcomeFailed means the attempt genuinely failed (network, auth, unknown).
	OutcomeFailed Outcome = "failed"
)

// Result is what one check-in attempt produced.
type Result struct {
	Outcome Outcome `json:"outcome"`
	// Credit is the number of credits granted, when the upstream says.
	Credit float64 `json:"credit,omitempty"`
	// StreakDays is the consecutive-day counter the upstream reports.
	StreakDays int `json:"streak_days,omitempty"`
	// Message is the upstream's own wording, for display.
	Message string `json:"message,omitempty"`
	// BalanceBefore / BalanceAfter bracket the call when both could be read.
	BalanceBefore *float64 `json:"balance_before,omitempty"`
	BalanceAfter  *float64 `json:"balance_after,omitempty"`
	// BalanceDelta is After-Before, i.e. what this check-in actually added.
	BalanceDelta *float64 `json:"balance_delta,omitempty"`
	// At is when the attempt ran.
	At time.Time `json:"at"`
}

// alreadyCode is the upstream's "今天已签到" marker.
const alreadyCode = 10001

func checkinURL(domain string) string {
	return billingURL(domain, "/v2/billing/meter/daily-checkin")
}

func billingURL(domain, path string) string {
	domain = strings.TrimSpace(domain)
	if domain == "" {
		domain = "copilot.tencent.com"
	}
	if !strings.Contains(domain, "://") {
		domain = "https://" + domain
	}
	return strings.TrimRight(domain, "/") + path
}

// Domains the metering service answers for. Anything else is treated as the
// international region, which has no check-in activity.
var domesticDomains = map[string]bool{
	"copilot.tencent.com": true,
	"www.codebuddy.cn":    true,
	"codebuddy.cn":        true,
	"www.workbuddy.cn":    true,
	"workbuddy.cn":        true,
}

// IsDomestic reports whether a credential's domain can check in.
func IsDomestic(domain string) bool {
	d := strings.ToLower(strings.TrimSpace(domain))
	d = strings.TrimPrefix(strings.TrimPrefix(d, "https://"), "http://")
	d = strings.TrimRight(d, "/")
	if i := strings.IndexByte(d, '/'); i >= 0 {
		d = d[:i]
	}
	return domesticDomains[d]
}

// Run performs one check-in for the account.
//
// It reads the balance before and after so the panel can show what the
// check-in was actually worth — the grant amount the upstream reports and the
// balance movement are two different claims, and when they disagree the balance
// is the one that is true.
func Run(ctx context.Context, client *http.Client, acct billing.Account) (Result, error) {
	res := Result{At: time.Now()}
	if !IsDomestic(acct.Domain) {
		res.Outcome = OutcomeDisabled
		res.Message = "国际版（" + strings.TrimSpace(acct.Domain) + "）没有签到活动，仅国内版可签到"
		return res, nil
	}
	if strings.TrimSpace(acct.AccessToken) == "" {
		return res, fmt.Errorf("no access token")
	}
	if client == nil {
		client = http.DefaultClient
	}

	if snap, err := billing.Fetch(ctx, client, acct); err == nil {
		v := snap.Total
		res.BalanceBefore = &v
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, checkinURL(acct.Domain), bytes.NewReader([]byte("{}")))
	if err != nil {
		return res, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Authorization", "Bearer "+acct.AccessToken)
	req.Header.Set("X-User-Id", acct.UID)
	req.Header.Set("User-Agent", billing.UserAgent)

	resp, err := client.Do(req)
	if err != nil {
		res.Outcome = OutcomeFailed
		res.Message = "请求失败: " + err.Error()
		return res, nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var payload struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Credit     float64 `json:"credit"`
			CreditAlt  float64 `json:"creditAmount"`
			Amount     float64 `json:"amount"`
			StreakDays int     `json:"streak_days"`
		} `json:"data"`
	}
	decoded := json.Unmarshal(body, &payload) == nil
	res.Message = strings.TrimSpace(payload.Msg)

	switch {
	case decoded && payload.Code == alreadyCode:
		// The expected answer on the second attempt of a day. Not a failure.
		res.Outcome = OutcomeAlready
	case resp.StatusCode < 400 && (!decoded || payload.Code == 0):
		res.Outcome = OutcomeOK
		res.Credit = firstPositive(payload.Data.Credit, payload.Data.CreditAlt, payload.Data.Amount)
		res.StreakDays = payload.Data.StreakDays
		// A 200 with a "已签到" message and no credit is the already-done case
		// reported politely; honour the wording rather than counting a no-op
		// as a fresh grant.
		if res.Credit == 0 && strings.Contains(res.Message, "已签到") {
			res.Outcome = OutcomeAlready
		}
	case !decoded && resp.StatusCode >= 400:
		res.Outcome = OutcomeFailed
		res.Message = fmt.Sprintf("HTTP %d（非 JSON 响应）", resp.StatusCode)
	default:
		res.Outcome = OutcomeFailed
		if res.Message == "" {
			res.Message = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
	}

	if snap, err := billing.Fetch(ctx, client, acct); err == nil {
		v := snap.Total
		res.BalanceAfter = &v
		if res.BalanceBefore != nil {
			d := round2(v - *res.BalanceBefore)
			res.BalanceDelta = &d
		}
	}
	return res, nil
}

func firstPositive(vals ...float64) float64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func round2(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }
