// Package billing reads the WorkBuddy credit (积分) balance from the upstream
// metering API and renders it the way the desktop app's 积分明细 page does.
//
// WHY THIS PACKAGE EXISTS. CPA can show what a request COST (its own token
// counters) but not what is LEFT. CodeBuddy bills in credits, and the only
// place that knows the remaining balance is the metering endpoint
// POST /v2/billing/meter/get-user-resource. Both the domestic and the
// international plugin expose it; the arithmetic is identical, so it lives
// here rather than twice in two main packages.
//
// THE ONE RULE THAT MATTERS, and the reason a naive `sum(CapacityRemain)` is
// wrong: a package with CapacityType=4 (套餐类, e.g. 「CodeBuddy个人体验版」)
// reports CapacityRemainPrecise as the PERIOD TOTAL, not what is left — it
// answers "how big was this refill", never "how much have you spent". Only the
// CycleCapacity* triplet reflects the current period. Summing the wrong field
// shows a full 500 credits on an account that has spent 400 of them.
package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// capacityTypePackage marks a subscription package: it REFILLS at CycleEndTime
// instead of expiring, so its end date is a refresh, not a deadline, and the
// credits are never actually lost.
const capacityTypePackage = 4

// statusActive is the metering Status of a package that can still be spent.
// Status 3 means already expired (the endpoint still lists it, with the
// remainder zeroed out).
const statusActive = 0

// maxPackages bounds what we ship to the panel. A heavy check-in user
// accumulates one package per day; the payload should not grow without limit.
const maxPackages = 200

// Account is the credential subset the metering API needs.
type Account struct {
	// Domain is the host that issued the token. The domestic and international
	// gateways are different hosts, and the metering call must go to the one
	// that minted the bearer.
	Domain string
	// AccessToken is the bearer.
	AccessToken string
	// UID is the X-User-Id header value; the gateway keys metering on it.
	UID string
	// Label is the human-readable account name for display, never sent upstream.
	Label string
}

// Package is one credit package (积分包) after normalization.
type Package struct {
	ResourceID   string  `json:"resource_id"`
	Name         string  `json:"name"`
	CapacityType int     `json:"capacity_type"`
	Remain       float64 `json:"remain"`
	Size         float64 `json:"size"`
	// Status is the raw upstream status: 0 active, 3 expired, others unknown.
	Status int `json:"status"`
	// End is the moment the credits go away (rewards) or refill (packages),
	// formatted for display; empty when upstream gave no timestamp.
	End string `json:"end,omitempty"`
	// GrantReason is the upstream's own wording for why this包 exists, e.g.
	// 「Buddy 加油站签到」 or 「每日签到」. It is what lets the panel rank the
	// packages that expire soonest against what they were earned by.
	GrantReason string `json:"grant_reason,omitempty"`
	// ExpiringSoon marks a reward package that lapses within the warning
	// window. Subscription packages never carry it: they refill, they do not
	// expire, so calling them "expiring" would be a lie that costs a user a
	// useless panic.
	ExpiringSoon bool `json:"expiring_soon,omitempty"`
}

// Snapshot is the full answer for one account.
type Snapshot struct {
	Label string `json:"label,omitempty"`
	UID   string `json:"uid,omitempty"`
	// Total is the spendable balance: the sum of active packages' current
	// period remainder. This is the number the app shows as 「当前可用积分」.
	Total float64 `json:"total"`
	// PkgBase is the subscription-package share of Total.
	PkgBase float64 `json:"package_base"`
	// Reward is the check-in / bonus share of Total — the part that genuinely
	// expires if it is not spent.
	Reward float64 `json:"reward"`
	// Purchased is the paid share of Total. Kept separate because it is the
	// only share that cost money.
	Purchased float64 `json:"purchased"`

	ActiveCount  int `json:"active_count"`
	ExpiredCount int `json:"expired_count"`

	// ExpiringReward is how much of Reward lapses inside ExpiringWindow.
	ExpiringReward float64 `json:"expiring_reward"`
	// ExpiringWindowDays is the window that number was computed over.
	ExpiringWindowDays int `json:"expiring_window_days"`
	// NextRefreshAt / NextRefreshSize describe the subscription refill.
	NextRefreshAt   string  `json:"next_refresh_at,omitempty"`
	NextRefreshSize float64 `json:"next_refresh_size,omitempty"`

	Packages []Package `json:"packages"`
	// FetchedAt is when this snapshot was read.
	FetchedAt time.Time `json:"fetched_at"`
}

// expireWindow is how far ahead "soon" reaches. Seven days matches the app's
// own reminder copy and the reference script's default.
const expireWindow = 7 * 24 * time.Hour

// endpointResource is the metering read. It answers with a nested
// {data:{Response:{Data:{Accounts:[...]}}}} envelope, which is the Tencent
// Cloud billing shape rather than CodeBuddy's own {code,msg,data}.
func resourceURL(domain string) string {
	domain = strings.TrimSpace(domain)
	if domain == "" {
		domain = "copilot.tencent.com"
	}
	if !strings.Contains(domain, "://") {
		domain = "https://" + domain
	}
	return strings.TrimRight(domain, "/") + "/v2/billing/meter/get-user-resource"
}

// rawAccount is the subset of one package entry we read. Numbers arrive as
// strings when they are precise ("3312.06") and as JSON numbers otherwise, so
// every numeric field is decoded through a tolerant type.
type rawAccount struct {
	ResourceID                 string `json:"ResourceId"`
	PackageName                string `json:"PackageName"`
	CapacityType               flexInt
	Status                     flexInt
	CapacityRemain             flexFloat
	CapacitySize               flexFloat
	CapacityRemainPrecise      flexFloat
	CapacitySizePrecise        flexFloat
	CycleCapacityRemain        flexFloat
	CycleCapacitySize          flexFloat
	CycleCapacityRemainPrecise flexFloat
	CycleCapacitySizePrecise   flexFloat
	CycleStartTime             flexTime
	CycleEndTime               flexTime
	ExpiredTime                flexTime
	DeductionEndTime           flexTime
	PkgSourceType              flexInt
	AccountAttributes          []struct {
		Key   string `json:"Key"`
		Value string `json:"Value"`
	} `json:"AccountAttributes"`
}

// flexFloat accepts a JSON number, a quoted numeric string, or "" / null.
func (f *flexFloat) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" {
		return nil
	}
	s = strings.Trim(s, `"`)
	if s == "" {
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		// A malformed figure must not fail the whole snapshot: one bad package
		// should cost that package's precision, not the account's balance.
		return nil
	}
	f.v = v
	f.ok = true
	return nil
}

func (f flexFloat) value(fallback flexFloat) float64 {
	if f.ok {
		return f.v
	}
	if fallback.ok {
		return fallback.v
	}
	return 0
}

type flexFloat struct {
	v  float64
	ok bool
}

// flexInt accepts a JSON number or a quoted integer.
type flexInt struct {
	v int
}

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		return nil
	}
	if v, err := strconv.Atoi(s); err == nil {
		f.v = v
		return nil
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		f.v = int(v)
	}
	return nil
}

// flexTime accepts either an epoch-millisecond integer or a
// "YYYY-MM-DD HH:MM:SS" string. The metering API uses both on adjacent fields
// of the same record (CycleEndTime is a string, DeductionEndTime is millis).
type flexTime struct {
	t  time.Time
	ok bool
}

func (f *flexTime) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" {
		return nil
	}
	if len(s) > 1 && s[0] == '"' {
		s = strings.Trim(s, `"`)
		if s == "" {
			return nil
		}
		for _, layout := range []string{"2006-01-02 15:04:05", "2006/01/02 15:04:05"} {
			if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
				f.t, f.ok = t, true
				return nil
			}
		}
		return nil
	}
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil && ms > 0 {
		f.t, f.ok = time.UnixMilli(ms), true
	}
	return nil
}

// Fetch reads and normalizes one account's credit packages.
//
// The caller owns timeout policy: ctx is honored by the request, so a panel
// refresh cannot hang on a slow billing backend.
func Fetch(ctx context.Context, client *http.Client, acct Account) (Snapshot, error) {
	snap := Snapshot{
		Label:              acct.Label,
		UID:                acct.UID,
		ExpiringWindowDays: int(expireWindow.Hours() / 24),
		Packages:           []Package{},
	}
	if strings.TrimSpace(acct.AccessToken) == "" {
		return snap, fmt.Errorf("no access token")
	}
	if strings.TrimSpace(acct.UID) == "" {
		return snap, fmt.Errorf("no account uid")
	}
	if client == nil {
		client = http.DefaultClient
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resourceURL(acct.Domain), bytes.NewReader([]byte("{}")))
	if err != nil {
		return snap, err
	}
	// Exactly what the desktop client sends on this route. X-User-Id is
	// required: without it the metering gateway has no account to bill.
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Authorization", "Bearer "+acct.AccessToken)
	req.Header.Set("X-User-Id", acct.UID)
	req.Header.Set("User-Agent", UserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return snap, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		return snap, fmt.Errorf("upstream HTTP %d: %s", resp.StatusCode, truncate(string(body), 200))
	}

	var envelope struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Response struct {
				Data struct {
					Accounts []rawAccount `json:"Accounts"`
				} `json:"Data"`
			} `json:"Response"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return snap, fmt.Errorf("decode failed: %w", err)
	}
	if envelope.Code != 0 {
		return snap, fmt.Errorf("code=%d msg=%s", envelope.Code, envelope.Msg)
	}

	accounts := envelope.Data.Response.Data.Accounts
	now := time.Now()
	var soonTotal float64
	var nextRefresh time.Time

	for _, raw := range accounts {
		// The spendable figure is the CURRENT PERIOD remainder. See the package
		// comment: CapacityRemainPrecise is the period size for CapacityType=4.
		remain := raw.CycleCapacityRemainPrecise.value(raw.CycleCapacityRemain)
		size := raw.CycleCapacitySizePrecise.value(raw.CycleCapacitySize)

		p := Package{
			ResourceID:   raw.ResourceID,
			Name:         raw.PackageName,
			CapacityType: raw.CapacityType.v,
			Remain:       round2(remain),
			Size:         round2(size),
			Status:       raw.Status.v,
			GrantReason:  grantReason(raw.AccountAttributes),
		}
		if p.Name == "" {
			p.Name = "积分包"
		}

		if p.Status != statusActive {
			if p.Status == 3 {
				snap.ExpiredCount++
			}
			// An expired package's remainder is already zeroed upstream, so it
			// carries no balance — but it still tells the user when the last
			// one lapsed, which is why it is kept at all.
			if end := expireAt(raw); end.ok {
				p.End = end.t.Format("2006-01-02 15:04:05")
			}
			snap.Packages = append(snap.Packages, p)
			continue
		}

		snap.ActiveCount++
		snap.Total += remain

		if isPackage(raw) {
			snap.PkgBase += remain
			if raw.CycleEndTime.ok {
				p.End = raw.CycleEndTime.t.Format("2006-01-02 15:04:05")
				// The subscription refills rather than expires; the earliest
				// refill is the one worth naming.
				if nextRefresh.IsZero() || raw.CycleEndTime.t.Before(nextRefresh) {
					nextRefresh = raw.CycleEndTime.t
					snap.NextRefreshAt = p.End
					snap.NextRefreshSize = round2(size)
				}
			}
		} else {
			if isPurchased(raw) {
				snap.Purchased += remain
			} else {
				snap.Reward += remain
			}
			if end := expireAt(raw); end.ok {
				p.End = end.t.Format("2006-01-02 15:04:05")
				// Only rewards lapse. A package's End is a refill and must never
				// be counted as lost credits.
				if left := end.t.Sub(now); left >= 0 && left <= expireWindow {
					p.ExpiringSoon = true
					soonTotal += remain
				}
			}
		}
		snap.Packages = append(snap.Packages, p)
	}

	snap.Total = round2(snap.Total)
	snap.PkgBase = round2(snap.PkgBase)
	snap.Reward = round2(snap.Reward)
	snap.Purchased = round2(snap.Purchased)
	snap.ExpiringReward = round2(soonTotal)
	snap.FetchedAt = now

	// Most urgent first: what lapses soonest, then what is biggest. The panel
	// exists to answer "do I need to use these up", so the answer belongs at
	// the top of the list rather than buried under 40 unspent daily packages.
	sort.SliceStable(snap.Packages, func(i, j int) bool {
		a, b := snap.Packages[i], snap.Packages[j]
		if a.ExpiringSoon != b.ExpiringSoon {
			return a.ExpiringSoon
		}
		if (a.Status == statusActive) != (b.Status == statusActive) {
			return a.Status == statusActive
		}
		if a.End != b.End {
			if a.End == "" {
				return false
			}
			if b.End == "" {
				return true
			}
			return a.End < b.End
		}
		return a.Remain > b.Remain
	})
	if len(snap.Packages) > maxPackages {
		snap.Packages = snap.Packages[:maxPackages]
	}
	return snap, nil
}

// isPackage reports whether the entry is a subscription package (refills).
func isPackage(raw rawAccount) bool { return raw.CapacityType.v == capacityTypePackage }

// isPurchased reports whether the entry was paid for outright. PkgSourceType
// distinguishes purchased credit from granted credit; everything not flagged
// as a purchase and not a subscription is a reward, because that is the only
// kind that actually expires and therefore the only kind worth warning about.
func isPurchased(raw rawAccount) bool {
	return raw.PkgSourceType.v == 1
}

// expireAt resolves when a reward package's credits are actually lost.
//
// ExpiredTime is authoritative when present. Otherwise DeductionEndTime bounds
// the spending window, but for subscription packages it points far into the
// future while CycleEndTime is imminent — take whichever comes first so the
// answer is never later than reality.
func expireAt(raw rawAccount) flexTime {
	if raw.ExpiredTime.ok {
		return raw.ExpiredTime
	}
	if raw.DeductionEndTime.ok {
		if raw.CycleEndTime.ok && raw.CycleEndTime.t.Before(raw.DeductionEndTime.t) {
			return raw.CycleEndTime
		}
		return raw.DeductionEndTime
	}
	return raw.CycleEndTime
}

// grantReason extracts the upstream's own explanation for the package, e.g.
// 「Buddy 加油站签到」. It is display-only and best effort.
func grantReason(attrs []struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}) string {
	for _, a := range attrs {
		if strings.EqualFold(a.Key, "grantReason") && strings.TrimSpace(a.Value) != "" {
			return a.Value
		}
	}
	return ""
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// UserAgent is the desktop client UA the billing routes expect. Kept here so
// both plugins authenticate the metering call identically.
const UserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) WorkBuddy/5.3.8 Chrome/120.0.0.0 Electron/28.0.0 Safari/537.36"
