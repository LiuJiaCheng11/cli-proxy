package checkin

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/LiuJiaCheng11/cli-proxy/internal/billing"
)

// AccountFor builds a test credential for the given domain.
func AccountFor(t *testing.T, domain string) billing.Account {
	t.Helper()
	return billing.Account{Domain: domain, AccessToken: "tok", UID: "uid"}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// newClient answers the metering read with a fixed balance and the check-in
// POST with the given status/body, so the classifier can be tested without
// touching the network.
func newClient(status int, body string) *http.Client {
	return &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "get-user-resource") {
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(
					`{"code":0,"data":{"Response":{"Data":{"Accounts":[
					{"ResourceId":"p1","PackageName":"包","CapacityType":1,"Status":0,
					 "CycleCapacityRemainPrecise":"100","CycleCapacitySizePrecise":"100"}]}}}}`)),
				Request: r,
			}, nil
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})}
}

// TestRunSuccess decodes a real first-call-of-the-day answer.
func TestRunSuccess(t *testing.T) {
	res, err := Run(context.Background(),
		newClient(200, `{"code":0,"msg":"OK","data":{"credit":100,"streak_days":48}}`),
		AccountFor(t, "copilot.tencent.com"))
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if res.Outcome != OutcomeOK || res.Credit != 100 || res.StreakDays != 48 {
		t.Fatalf("result = %+v, want ok +100 streak 48", res)
	}
	if res.BalanceBefore == nil || *res.BalanceBefore != 100 {
		t.Fatalf("BalanceBefore = %v, want 100", res.BalanceBefore)
	}
}

// TestRunAlreadyDoneIsNotFailure is the case the Go port exists to get right:
// the upstream reports "already checked in" as HTTP 400 + code 10001, and a
// status-only classifier would call a healthy account broken once a day.
func TestRunAlreadyDoneIsNotFailure(t *testing.T) {
	res, err := Run(context.Background(),
		newClient(400, `{"code":10001,"msg":"今天已签到，请明天再来"}`),
		AccountFor(t, "copilot.tencent.com"))
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if res.Outcome != OutcomeAlready {
		t.Fatalf("Outcome = %q, want %q (400 + code 10001 is the normal second call)", res.Outcome, OutcomeAlready)
	}
}

// TestRunFailsOnRealError keeps genuine failures distinct from the above.
func TestRunFailsOnRealError(t *testing.T) {
	res, err := Run(context.Background(),
		newClient(400, `{"code":10000,"msg":"参数错误"}`),
		AccountFor(t, "copilot.tencent.com"))
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if res.Outcome != OutcomeFailed {
		t.Fatalf("Outcome = %q, want %q", res.Outcome, OutcomeFailed)
	}
}

// TestRunRefusesInternational pins the region gate: the international gateway
// has no activity, so the call must not be attempted at all.
func TestRunRefusesInternational(t *testing.T) {
	res, err := Run(context.Background(),
		newClient(200, `{"code":0,"data":{"credit":100}}`),
		AccountFor(t, "www.workbuddy.ai"))
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if res.Outcome != OutcomeDisabled {
		t.Fatalf("Outcome = %q, want %q", res.Outcome, OutcomeDisabled)
	}
	if res.Credit != 0 {
		t.Fatalf("Credit = %v, want 0: no request should have been made", res.Credit)
	}
}

func TestIsDomestic(t *testing.T) {
	for domain, want := range map[string]bool{
		"copilot.tencent.com":      true,
		"www.codebuddy.cn":         true,
		"https://www.workbuddy.cn": true,
		"www.workbuddy.ai":         false,
		"www.codebuddy.ai":         false,
		"":                         false,
	} {
		if got := IsDomestic(domain); got != want {
			t.Fatalf("IsDomestic(%q) = %v, want %v", domain, got, want)
		}
	}
}
