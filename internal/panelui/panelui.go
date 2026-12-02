// Package panelui is the shared look of the WorkBuddy credit panels.
//
// WHY IT IS A PACKAGE. The domestic and international plugins render the same
// page against the same billing data; only the region-specific bits differ. The
// stylesheet and the theme toggle used to be copy-pasted into both panel.go
// files, which meant every visual fix had to be made twice and the two copies
// silently drifted. They live here now.
//
// THEME. The CPA management panel is light by default, and a page that opens
// inside it painted #0f1216 read as broken rather than as "dark mode". So the
// page is LIGHT unless the user flips the toggle, and the choice is remembered
// in localStorage.
//
// It deliberately does NOT follow prefers-color-scheme: the page has to match
// the panel it is embedded in, and the panel's theme is not the OS's. Following
// the OS would paint a black page inside a light panel for every user whose
// desktop happens to be dark — which is exactly the bug this replaced.
package panelui

import (
	"sort"
	"strconv"
	"strings"

	"github.com/LiuJiaCheng11/cli-proxy/internal/billing"
)

// ThemeToggle is the button plus the script that applies the theme.
//
// It is inlined rather than served as a file because the resource route only
// answers the exact paths it registered; a /credits.css sibling would need its
// own route for every asset. The whole page stays one request.
func ThemeToggle() string {
	return `<button class="theme" id="theme-toggle" type="button" aria-label="切换深浅色" title="切换深浅色"></button>` +
		`<script>(function(){` +
		`var K="wb-panel-theme";` +
		`function apply(t){document.documentElement.setAttribute("data-theme",t);` +
		`try{localStorage.setItem(K,t)}catch(e){}}` +
		`var saved=null;try{saved=localStorage.getItem(K)}catch(e){}` +
		`apply(saved==="dark"?"dark":"light");` +
		`var b=document.getElementById("theme-toggle");` +
		`if(b){b.addEventListener("click",function(){` +
		`var cur=document.documentElement.getAttribute("data-theme");` +
		`apply(cur==="dark"?"light":"dark")})}` +
		`})();</script>`
}

// StyleSheet is the page CSS.
//
// Every colour goes through a custom property declared on :root (light) and
// overridden under [data-theme="dark"], so a single attribute flip repaints the
// whole page and no rule has to be written twice.
func StyleSheet() string {
	return `
:root{
color-scheme:light;
--bg:#f6f7f9;--panel:#ffffff;--panel-2:#fbfcfd;--border:#e4e8ee;--border-soft:#eef1f5;
--text:#1f2328;--muted:#697386;--faint:#8c95a5;
--accent:#0b6bcb;--accent-soft:#e8f1fc;
--ok:#1a7f37;--ok-soft:#e7f6ec;--ok-border:#b7e2c4;
--warn:#9a6700;--warn-soft:#fff6e5;--warn-border:#f2d9a8;
--bad:#cf222e;--bad-soft:#fdeced;--bad-border:#f5c2c6;
--hero:linear-gradient(135deg,#eef3fa,#ffffff);
--shadow:0 1px 2px rgba(16,24,40,.04),0 1px 3px rgba(16,24,40,.06);
--btn:#0b6bcb;--btn-text:#ffffff;--btn-border:#0b6bcb;
--btn2:#ffffff;--btn2-text:#1f2328;--btn2-border:#d6dce5;
}
[data-theme="dark"]{
color-scheme:dark;
--bg:#0f1216;--panel:#161b22;--panel-2:#11161c;--border:#21262d;--border-soft:#1c2128;
--text:#e6edf3;--muted:#8b949e;--faint:#6e7681;
--accent:#58a6ff;--accent-soft:#12243a;
--ok:#3fb950;--ok-soft:#12261c;--ok-border:#2ea043;
--warn:#f0883e;--warn-soft:#2a1f10;--warn-border:#6b4a1d;
--bad:#f85149;--bad-soft:#2d1418;--bad-border:#6e2635;
--hero:linear-gradient(135deg,#1b2735,#11151b);
--shadow:none;
--btn:#238636;--btn-text:#ffffff;--btn-border:#2ea043;
--btn2:#21262d;--btn2-text:#e6edf3;--btn2-border:#30363d;
}
*{box-sizing:border-box}
body{margin:0;padding:28px 24px 40px;font:14px/1.6 -apple-system,BlinkMacSystemFont,"Segoe UI","Microsoft YaHei",sans-serif;
background:var(--bg);color:var(--text);-webkit-font-smoothing:antialiased}
.wrap{max-width:920px;margin:0 auto;position:relative}
h1{font-size:20px;margin:0 0 4px;letter-spacing:-.01em}
.sub{color:var(--muted);font-size:12px;margin-bottom:20px}
/* Drawn with a gradient rather than a glyph: half-circle characters render at
different sizes across the CJK fonts this page falls back to, and a 15px "◐"
came out as a solid blob. */
.theme{position:absolute;top:2px;right:0;width:28px;height:28px;border-radius:50%;cursor:pointer;
border:1px solid var(--faint);padding:0;
background:linear-gradient(90deg,var(--muted) 0 50%,transparent 50% 100%);
transition:border-color .15s,opacity .15s;opacity:.75}
.theme:hover{opacity:1;border-color:var(--text)}
.hero{display:flex;align-items:flex-end;gap:16px;flex-wrap:wrap;padding:20px 22px;border-radius:12px;
background:var(--hero);border:1px solid var(--border);box-shadow:var(--shadow);margin-bottom:14px}
.big{font-size:40px;font-weight:700;line-height:1;letter-spacing:-.02em}
.big small{font-size:14px;font-weight:400;color:var(--muted);margin-left:6px;letter-spacing:0}
.split{display:flex;gap:18px;flex-wrap:wrap;color:var(--muted);font-size:12px;padding-bottom:6px}
.split b{color:var(--text);font-size:14px}
.cards{display:grid;grid-template-columns:repeat(auto-fit,minmax(200px,1fr));gap:12px;margin-bottom:14px}
.card{padding:14px 16px;border-radius:10px;background:var(--panel);border:1px solid var(--border);box-shadow:var(--shadow)}
.card .k{color:var(--muted);font-size:12px}
.card .v{font-size:20px;font-weight:600;margin-top:2px;font-variant-numeric:tabular-nums}
.warn{color:var(--warn)}
.ok{color:var(--ok)}
.bad{color:var(--bad)}
.acc{padding:16px 18px;border-radius:10px;background:var(--panel);border:1px solid var(--border);
box-shadow:var(--shadow);margin-bottom:12px}
.acc h2{font-size:15px;margin:0 0 2px;display:flex;gap:8px;align-items:center;flex-wrap:wrap}
.meta{color:var(--muted);font-size:12px;margin-bottom:10px;word-break:break-all}
table{width:100%;border-collapse:collapse;font-size:12.5px}
th,td{text-align:left;padding:7px 8px;border-bottom:1px solid var(--border-soft)}
th{color:var(--muted);font-weight:500}
tbody tr:last-child td{border-bottom:none}
td.num{text-align:right;font-variant-numeric:tabular-nums}
tr.soon td{color:var(--warn)}
.tag{display:inline-block;padding:1px 7px;border-radius:999px;font-size:11px;line-height:1.7;
border:1px solid var(--border);color:var(--muted);background:var(--panel-2);white-space:nowrap}
.tag.soon{border-color:var(--warn-border);color:var(--warn);background:var(--warn-soft)}
.tag.pos{border-color:var(--ok-border);color:var(--ok);background:var(--ok-soft)}
.btn{display:inline-block;padding:8px 18px;border-radius:8px;background:var(--btn);color:var(--btn-text);
text-decoration:none;font-size:13px;font-weight:600;border:1px solid var(--btn-border);cursor:pointer;
font-family:inherit;line-height:1.4}
.btn:hover{filter:brightness(1.06)}
.btn.alt{background:var(--btn2);border-color:var(--btn2-border);color:var(--btn2-text)}
.btn.off{opacity:.5;pointer-events:none}
.actions{display:flex;gap:8px;align-items:center;flex-wrap:wrap;margin:2px 0 12px}
select{padding:7px 10px;border-radius:8px;border:1px solid var(--btn2-border);background:var(--btn2);
color:var(--btn2-text);font:inherit;font-size:13px;max-width:260px}
.note{margin-top:14px;padding:12px 14px;border-radius:10px;background:var(--panel-2);
border:1px solid var(--border);color:var(--muted);font-size:12px;line-height:1.7}
.note b{color:var(--text)}
.note a{color:var(--accent)}
.err{padding:14px;border-radius:10px;background:var(--bad-soft);border:1px solid var(--bad-border);color:var(--bad);font-size:13px}
.msg{margin:10px 0;padding:10px 14px;border-radius:8px;font-size:13px;
background:var(--ok-soft);border:1px solid var(--ok-border);color:var(--ok)}
.msg.alt{background:var(--panel-2);border-color:var(--border);color:var(--muted)}
.msg.bad{background:var(--bad-soft);border-color:var(--bad-border);color:var(--bad)}
`
}

// Head writes the document head up to (not including) <body>.
//
// Callers pass the already-escaped title; it lands in <title> only, so the
// heading stays under the caller's control.
func Head(title string) string {
	var b strings.Builder
	b.WriteString(`<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">`)
	b.WriteString(`<meta name="viewport" content="width=device-width,initial-scale=1">`)
	b.WriteString(`<title>`)
	b.WriteString(title)
	b.WriteString(`</title><style>`)
	b.WriteString(StyleSheet())
	b.WriteString(`</style></head><body><div class="wrap">`)
	b.WriteString(ThemeToggle())
	return b.String()
}

// Foot closes the document opened by Head.
func Foot() string { return `</div></body></html>` }

// -----------------------------------------------------------------------------
// credit sources
// -----------------------------------------------------------------------------

// SourceLabel turns upstream's own grant wording into a short Chinese label.
//
// The upstream `grantReason` is the only field that says WHY a package exists,
// and it arrives in whichever language/product the grant came from:
//
//	"Buddy 加油站签到"                     domestic daily check-in
//	"Campaign gift"                        international official campaign
//	"DeepSeek-V4.1-Flash 折扣差额返还"       price-difference refund
//
// Leaving it raw is what made the balance look arbitrary — the panel showed a
// pile of packages with no answer to "where did these come from".
func SourceLabel(reason string, capacityType int) string {
	r := strings.TrimSpace(reason)
	lower := strings.ToLower(r)
	switch {
	case r == "" && capacityType == 4:
		return "套餐周期"
	case r == "":
		return "赠送"
	case strings.Contains(r, "签到"):
		return "签到"
	case strings.Contains(lower, "campaign"), strings.Contains(lower, "活动"):
		return "官方活动发放"
	case strings.Contains(r, "返还"), strings.Contains(lower, "refund"):
		return "折扣返还"
	case strings.Contains(r, "补偿"), strings.Contains(lower, "compensation"):
		return "补偿"
	case strings.Contains(r, "赠送"), strings.Contains(lower, "gift"):
		return "赠送"
	}
	return r
}

// SourceTotal is one row of the breakdown.
type SourceTotal struct {
	Label  string
	Remain float64
	Count  int
	// Expiring counts how many packages in this group lapse within the window.
	Expiring int
}

// SourceTotals groups active packages by label, biggest first.
//
// Only active packages count: an expired one contributes nothing to the balance,
// so including it would make the breakdown disagree with the total above it.
func SourceTotals(pkgs []billing.Package) []SourceTotal {
	byLabel := map[string]*SourceTotal{}
	var order []string
	for _, p := range pkgs {
		if p.Status != 0 || p.Remain <= 0 {
			continue
		}
		label := SourceLabel(p.GrantReason, p.CapacityType)
		row, ok := byLabel[label]
		if !ok {
			row = &SourceTotal{Label: label}
			byLabel[label] = row
			order = append(order, label)
		}
		row.Remain += p.Remain
		row.Count++
		if p.ExpiringSoon {
			row.Expiring++
		}
	}
	out := make([]SourceTotal, 0, len(order))
	for _, l := range order {
		r := byLabel[l]
		r.Remain = float64(int64(r.Remain*100+0.5)) / 100
		out = append(out, *r)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Remain > out[j].Remain })
	return out
}

// Money prints at most two decimals, dropping a ".00" tail so the big number
// stays readable (3312, not 3312.00) while cents survive.
func Money(v float64) string {
	if v == float64(int64(v)) {
		return strconv.FormatInt(int64(v), 10)
	}
	s := strconv.FormatFloat(v, 'f', 2, 64)
	return strings.TrimRight(strings.TrimRight(s, "0"), ".")
}

// RenderSourceLine is the "积分来源：套餐周期 500 · 官方活动发放 332.59" line.
func RenderSourceLine(pkgs []billing.Package) string {
	totals := SourceTotals(pkgs)
	if len(totals) == 0 {
		return ""
	}
	parts := make([]string, 0, len(totals))
	for _, t := range totals {
		parts = append(parts, t.Label+" "+Money(t.Remain))
	}
	return strings.Join(parts, " · ")
}
