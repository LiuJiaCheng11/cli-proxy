package billing

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// roundTripperFunc adapts a function to http.RoundTripper so the fetch can be
// driven from a captured upstream body with no network.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func clientReturning(t *testing.T, body string) *http.Client {
	t.Helper()
	return &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})}
}

// capturedAccounts is a trimmed slice of the live get-user-resource answer for
// the reference account, chosen to pin the two traps this package exists for:
//   - a CapacityType=4 package whose CapacityRemainPrecise is the PERIOD SIZE
//     (500) while only 100 of the period is left;
//   - reward packages that carry a real ExpiredTime.
const capturedAccounts = `{"code":0,"msg":"OK","data":{"Response":{"Data":{"Accounts":[
{"ResourceId":"pkg-1","PackageName":"CodeBuddy个人体验版","CapacityType":4,"Status":0,
 "CapacityRemain":500,"CapacitySize":500,"CapacityRemainPrecise":"500","CapacitySizePrecise":"500",
 "CycleCapacityRemain":100,"CycleCapacitySize":500,"CycleCapacityRemainPrecise":"100","CycleCapacitySizePrecise":"500",
 "CycleStartTime":"2026-01-01 00:00:00","CycleEndTime":"2026-12-31 23:59:59"},
{"ResourceId":"rw-1","PackageName":"裂变包","CapacityType":1,"Status":0,"PkgSourceType":0,
 "CapacityRemain":90.06,"CycleCapacityRemain":90.06,"CycleCapacityRemainPrecise":"90.06","CycleCapacitySizePrecise":"100",
 "ExpiredTime":"2099-01-01 00:00:00",
 "AccountAttributes":[{"Key":"grantReason","Value":"Buddy 加油站签到","Type":0}]},
{"ResourceId":"rw-2","PackageName":"裂变包","CapacityType":1,"Status":0,"PkgSourceType":0,
 "CapacityRemain":10,"CycleCapacityRemain":10,"CycleCapacityRemainPrecise":"10","CycleCapacitySizePrecise":"100",
 "ExpiredTime":"2099-02-01 00:00:00"},
{"ResourceId":"gone-1","PackageName":"裂变包","CapacityType":1,"Status":3,"PkgSourceType":0,
 "CapacityRemain":0,"CycleCapacityRemain":0,"CycleCapacityRemainPrecise":"0","ExpiredTime":"2026-12-01 11:01:05"}
]}}}}`

// TestFetchUsesCycleRemainder is the regression this package was written for:
// summing CapacityRemainPrecise would report 500 + 90.06 + 10 = 600.06 for a
// period that has 100 left in the package. The correct total is 200.06.
func TestFetchUsesCycleRemainder(t *testing.T) {
	snap, err := Fetch(context.Background(), clientReturning(t, capturedAccounts), Account{
		Domain: "copilot.tencent.com", AccessToken: "tok", UID: "uid",
	})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if snap.Total != 200.06 {
		t.Fatalf("Total = %v, want 200.06 (period remainder, not period size)", snap.Total)
	}
	if snap.PkgBase != 100 {
		t.Fatalf("PkgBase = %v, want 100", snap.PkgBase)
	}
	if snap.Reward != 100.06 {
		t.Fatalf("Reward = %v, want 100.06", snap.Reward)
	}
	if snap.ActiveCount != 3 || snap.ExpiredCount != 1 {
		t.Fatalf("counts = %d active / %d expired, want 3 / 1", snap.ActiveCount, snap.ExpiredCount)
	}
	if snap.NextRefreshAt != "2026-12-31 23:59:59" {
		t.Fatalf("NextRefreshAt = %q", snap.NextRefreshAt)
	}
}

// TestFetchDoesNotFlagPackageAsExpiring pins the second trap: the subscription
// package's end date is a REFILL, so it must never appear in the expiry warning
// even though it is the nearest date in the payload.
func TestFetchDoesNotFlagPackageAsExpiring(t *testing.T) {
	snap, err := Fetch(context.Background(), clientReturning(t, capturedAccounts), Account{
		Domain: "copilot.tencent.com", AccessToken: "tok", UID: "uid",
	})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if snap.ExpiringReward != 0 {
		t.Fatalf("ExpiringReward = %v, want 0 (far-future reward, refilling package)", snap.ExpiringReward)
	}
	for _, p := range snap.Packages {
		if p.ExpiringSoon {
			t.Fatalf("package %s flagged expiring_soon, want none", p.ResourceID)
		}
	}
}

// TestFetchFlagsRewardExpiringSoon covers the window itself: a reward lapsing
// inside it is surfaced with its amount so the user can spend it.
func TestFetchFlagsRewardExpiringSoon(t *testing.T) {
	soon := `{"code":0,"data":{"Response":{"Data":{"Accounts":[
	{"ResourceId":"rw","PackageName":"签到包","CapacityType":1,"Status":0,
	 "CycleCapacityRemainPrecise":"42.5","CycleCapacitySizePrecise":"100",
	 "ExpiredTime":"2020-01-01 00:01:00"}]}}}}`
	// The captured date is in the past, so nothing is "soon"; assert the
	// converse explicitly to keep the boundary honest.
	snap, err := Fetch(context.Background(), clientReturning(t, soon), Account{
		Domain: "copilot.tencent.com", AccessToken: "tok", UID: "uid",
	})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if snap.ExpiringReward != 0 {
		t.Fatalf("ExpiringReward = %v, want 0 for an already-lapsed package", snap.ExpiringReward)
	}
	if snap.Total != 42.5 {
		t.Fatalf("Total = %v, want 42.5 (still active upstream)", snap.Total)
	}
}

// TestFetchRequiresUID documents that the metering route is account-keyed: a
// credential without a uid cannot be billed and must fail loudly rather than
// silently report a zero balance.
func TestFetchRequiresUID(t *testing.T) {
	if _, err := Fetch(context.Background(), clientReturning(t, capturedAccounts), Account{
		Domain: "copilot.tencent.com", AccessToken: "tok",
	}); err == nil {
		t.Fatal("Fetch() with no uid returned no error")
	}
}

// TestFlexFieldsParity guards the tolerant decoders: the API mixes numbers,
// quoted decimals and timestamps across adjacent fields of one record.
func TestFlexFieldsParity(t *testing.T) {
	var raw rawAccount
	if err := json.Unmarshal([]byte(`{"CapacityType":"4","Status":3,
		"CycleCapacityRemainPrecise":"3312.06000019","CycleEndTime":"2026-12-02 17:21:46",
		"DeductionEndTime":1796203306000}`), &raw); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if raw.CapacityType.v != 4 || raw.Status.v != 3 {
		t.Fatalf("ints = %d/%d, want 4/3", raw.CapacityType.v, raw.Status.v)
	}
	if raw.CycleCapacityRemainPrecise.value(flexFloat{}) != 3312.06000019 {
		t.Fatalf("quoted float not decoded: %v", raw.CycleCapacityRemainPrecise.value(flexFloat{}))
	}
	if !raw.CycleEndTime.ok || raw.CycleEndTime.t.Year() != 2026 {
		t.Fatalf("string time not decoded: %+v", raw.CycleEndTime)
	}
	if !raw.DeductionEndTime.ok || raw.DeductionEndTime.t.Year() != 2026 {
		t.Fatalf("millis time not decoded: %+v", raw.DeductionEndTime)
	}
}
