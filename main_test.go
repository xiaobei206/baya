package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestExtractCookieDirectAndHeader(t *testing.T) {
	cases := []string{
		"JSESSIONID=abc; JSESSIONID=def; route=x=y",
		"Cookie: JSESSIONID=abc; other=value",
	}
	for _, input := range cases {
		got, err := extractCookie(input)
		if err != nil {
			t.Fatalf("extractCookie(%q): %v", input, err)
		}
		if got == "" {
			t.Fatalf("extractCookie(%q) returned empty", input)
		}
	}
}

func TestExtractCookieCurlBashAndCmd(t *testing.T) {
	cases := []string{
		`curl 'http://www.jssz12320.cn/hrs/register_loadTimeList' -H 'accept: */*' -H 'cookie: JSESSIONID=one; JSESSIONID=two; other=three'`,
		"curl http://www.jssz12320.cn/hrs/register_loadTimeList -H ^\"cookie: JSESSIONID=one; JSESSIONID=two^\" ^\r\n -H ^\"accept: */*^\"",
	}
	for _, input := range cases {
		got, err := extractCookie(input)
		if err != nil {
			t.Fatalf("extractCookie cURL: %v", err)
		}
		if got != "JSESSIONID=one; JSESSIONID=two; other=three" && got != "JSESSIONID=one; JSESSIONID=two" {
			t.Fatalf("unexpected cookie value: %q", got)
		}
	}
}

func TestExtractCookieRejectsInvalidAndOversized(t *testing.T) {
	if _, err := extractCookie("not-a-cookie"); err == nil {
		t.Fatal("expected invalid cookie error")
	}
	if _, err := extractCookie("JSESSIONID=x\r\nInjected: yes"); err == nil {
		t.Fatal("expected CRLF to be rejected")
	}
	if _, err := extractCookie(string(make([]byte, 65*1024))); err == nil {
		t.Fatal("expected oversized input to be rejected")
	}
}

func TestParseSlotsAvailabilityAndSessionExpiry(t *testing.T) {
	candidate := ScheduleCandidate{HospName: "医院", DepartName: "科室", DoctorName: "医生", WorkDate: "2026/12/08", WorkType: "上午"}
	body := `<div class="tc_box"><img onmouseover="upMessage('08:00','08:30','4','1')"/><img onmouseover="upMessage('08:30','09:00','3','3')"/></div>`
	slots, count, err := parseSlots(body, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 || len(slots) != 1 || slots[0].Remain != 3 || slots[0].Booked != 1 {
		t.Fatalf("unexpected parse: count=%d slots=%+v", count, slots)
	}
	_, _, err = parseSlots(`<div>请重新登录</div>`, candidate)
	if !errors.Is(err, errSessionExpired) {
		t.Fatalf("expected session expired, got %v", err)
	}
}

func TestParseSlotsOnsiteOverbookingRemainsRed(t *testing.T) {
	candidate := ScheduleCandidate{HospName: "医院", DepartName: "科室", DoctorName: "医生", WorkDate: "2026/12/08", WorkType: "上午"}
	body := `<div class="tc_box"><img onmouseover="upMessage('08:30','09:00','3','5')"/></div>`
	slots, count, err := parseSlots(body, candidate)
	if err != nil {
		t.Fatalf("over-capacity booked count is red/full, not a parser failure: %v", err)
	}
	if count != 1 || len(slots) != 0 {
		t.Fatalf("5/3 must not be classified as available: count=%d slots=%+v", count, slots)
	}
}

func TestParseSlotsUnknownIsNotNoSlots(t *testing.T) {
	candidate := ScheduleCandidate{HospName: "医院", DepartName: "科室", DoctorName: "医生", WorkDate: "2026/12/08", WorkType: "上午"}
	_, _, err := parseSlots(`<html>unexpected login page</html>`, candidate)
	if !errors.Is(err, errUnexpectedBody) {
		t.Fatalf("expected unknown response error, got %v", err)
	}
}

func TestValidateConfigRequiresLoopbackAndGentlePolling(t *testing.T) {
	cfg := defaultConfig()
	cfg.WebAddr = ":12320"
	if err := validateConfig(cfg); err == nil {
		t.Fatal("expected wildcard web bind to be rejected")
	}
	cfg.WebAddr = defaultWebAddr
	cfg.IntervalMinSec = 30
	if err := validateConfig(cfg); err == nil {
		t.Fatal("expected aggressive polling to be rejected")
	}
}

func TestIsLoopbackListenAddr(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:12320", "[::1]:12320", "localhost:12320"} {
		if !isLoopbackListenAddr(addr) {
			t.Errorf("expected %q to be loopback", addr)
		}
	}
	for _, addr := range []string{":12320", "0.0.0.0:12320", "192.168.1.20:12320"} {
		if isLoopbackListenAddr(addr) {
			t.Errorf("expected %q to be rejected", addr)
		}
	}
}

func TestValidateConfigRequiresExplicitHTTPOptIn(t *testing.T) {
	cfg := defaultConfig()
	cfg.Tasks = []Task{{HospName: "医院", DepartName: "科室", DoctorName: "医生"}}
	if err := validateConfig(cfg); err == nil {
		t.Fatal("expected HTTP cookie transport to require explicit opt-in")
	}
	cfg.AllowInsecureHTTP = true
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("explicit opt-in should permit configured HTTP endpoint: %v", err)
	}
}

func TestExtractCookiePreservesDuplicateJSessionID(t *testing.T) {
	want := "JSESSIONID=first; JSESSIONID=second; route=abc"
	got, err := extractCookie("Cookie: " + want)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("cookie was modified: got %q want %q", got, want)
	}
}

func TestParseSlotsTcBoxWithoutUpMessageIsUnknown(t *testing.T) {
	candidate := ScheduleCandidate{HospName: "医院", DepartName: "科室", DoctorName: "医生", WorkDate: "2026/12/08", WorkType: "上午"}
	_, _, err := parseSlots(`<div class="tc_box"></div>`, candidate)
	if !errors.Is(err, errUnexpectedBody) {
		t.Fatalf("expected ambiguous empty body to be unknown, got %v", err)
	}
}

func TestParseLoadTimeListCall(t *testing.T) {
	onclick := `loadTimeList(this,'测试医院','测试科室','测试医生','上午','2026/12/19','0.0','0.0','15.0','院方说明,含逗号')`
	got, err := parseLoadTimeListCall(onclick)
	if err != nil {
		t.Fatal(err)
	}
	if got.DoctorName != "测试医生" || got.WorkDate != "2026/12/19" || got.WorkType != "上午" || got.Remark != "院方说明,含逗号" {
		t.Fatalf("unexpected candidate: %+v", got)
	}
}

func TestParseSchedulePageExtractsActualButtons(t *testing.T) {
	task := Task{HospName: "测试医院", DoctorName: "测试医生", DepartName: "测试科室"}
	body := `<table id="pipetable"><tr><th><div class="fontRed1">2026-12-19</div></th></tr>
<tr class="trtr"><td>测试医生</td><td>测试科室</td><td>上午</td>
<td><input class="btnUnfull" onclick="loadTimeList(this,'测试医院','测试科室','测试医生','上午','2026/12/19','0.0','0.0','15.0','')"/></td></tr>
<tr class="trtr2"><td>下午</td><td><input class="btnUnfull" onclick="loadTimeList(this,'测试医院','测试科室','测试医生','下午','2026/12/19','0.0','0.0','15.0','')"/></td></tr>
</table><span>共 <span>1</span> 页</span>`
	candidates, pages, err := parseSchedulePage(body, task)
	if err != nil {
		t.Fatal(err)
	}
	if pages != 1 || len(candidates) != 2 || candidates[0].WorkDate != "2026/12/19" {
		t.Fatalf("unexpected schedule candidates: pages=%d candidates=%+v", pages, candidates)
	}
}

func TestValidateScheduleEndpoint(t *testing.T) {
	if err := validate12320Endpoint(defaultScheduleEndpoint, "/hrs/load_doc_schedule"); err != nil {
		t.Fatal(err)
	}
	if err := validate12320Endpoint("http://evil.example/hrs/load_doc_schedule", "/hrs/load_doc_schedule"); err == nil {
		t.Fatal("foreign endpoint must be rejected")
	}
}

func TestChinaDayStartIsLocalMidnight(t *testing.T) {
	loc := chinaLocation()
	now := time.Date(2026, 12, 7, 18, 45, 0, 0, loc)
	startDate := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	if startDate.Hour() != 0 || startDate.Minute() != 0 || startDate.Location() != loc {
		t.Fatalf("expected Shanghai local midnight, got %s", startDate.Format(time.RFC3339))
	}
	if startDate.Format("2006/01/02") != "2026/12/07" {
		t.Fatalf("unexpected day start: %s", startDate)
	}
}

func TestLANListenPolicyAndPanelRequest(t *testing.T) {
	if !isAllowedListenAddr("0.0.0.0:12320", true) {
		t.Fatal("allow_lan should permit wildcard bind")
	}
	if !isAllowedListenAddr("192.168.60.179:12320", true) {
		t.Fatal("allow_lan should permit private IPv4 bind")
	}
	if isAllowedListenAddr("0.0.0.0:12320", false) {
		t.Fatal("wildcard bind must remain disabled without allow_lan")
	}
	if isAllowedListenAddr("8.8.8.8:12320", true) {
		t.Fatal("public address must never be accepted as a LAN bind")
	}

	req := httptest.NewRequest(http.MethodPost, "http://192.168.60.179:12320/cookie", nil)
	req.Host = "192.168.60.179:12320"
	req.RemoteAddr = "192.168.60.20:54321"
	req.Header.Set("Origin", "http://192.168.60.179:12320")
	if !isAllowedPanelRequest(req, true) || !samePanelOrigin(req, req.Header.Get("Origin"), true) {
		t.Fatal("same-origin private LAN request should be accepted")
	}
	if isAllowedPanelRequest(req, false) {
		t.Fatal("LAN request must be rejected when allow_lan is false")
	}

	// Origin may legitimately differ due to an IP alias, mDNS name or proxy.
	// The explicit LAN mode uses the peer's private IP as the access boundary.
	for _, origin := range []string{
		"http://192.168.60.21:12320",
		"http://n1.local:12320",
		"https://panel.example.internal",
		"https://another-origin.example",
	} {
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		if !allowPanelPost(rec, req, true) {
			t.Fatalf("LAN POST should not be blocked by Origin %q: %s", origin, rec.Body.String())
		}
	}
}

func TestLoopbackOriginAliasesAndPort(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:12320/cookie", nil)
	req.Host = "127.0.0.1:12320"
	req.RemoteAddr = "127.0.0.1:54321"
	if !samePanelOrigin(req, "http://localhost:12320", false) {
		t.Fatal("localhost and 127.0.0.1 aliases should be accepted")
	}
	if samePanelOrigin(req, "http://localhost:18080", false) {
		t.Fatal("different port must be rejected")
	}
}

func TestApplyDefaultsMigratesPreviousDefaultPort(t *testing.T) {
	cfg := Config{WebAddr: "127.0.0.1:8080"}
	applyDefaults(&cfg)
	if cfg.WebAddr != "127.0.0.1:12320" {
		t.Fatalf("old default port should migrate to 12320, got %q", cfg.WebAddr)
	}
}

func TestAllowPanelPostStillRejectsNonLANPeer(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "http://192.168.60.179:12320/cookie", nil)
	req.Host = "192.168.60.179:12320"
	req.RemoteAddr = "203.0.113.25:54321"
	req.Header.Set("Origin", "https://anywhere.example")
	rec := httptest.NewRecorder()
	if allowPanelPost(rec, req, true) {
		t.Fatal("non-private remote peer must not be accepted")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec.Code)
	}
}
