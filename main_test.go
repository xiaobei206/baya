package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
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
	if count != 2 || len(slots) != 2 || slots[0].Remain != 3 || slots[0].Booked != 1 || !slots[0].Available || slots[1].Available {
		t.Fatalf("unexpected parse: count=%d slots=%+v", count, slots)
	}
	_, _, err = parseSlots(`<div>请重新登录</div>`, candidate)
	if !errors.Is(err, errSessionExpired) {
		t.Fatalf("expected session expired, got %v", err)
	}
}

func TestParseSlotsDisplaysGenericVisibleTextWithoutStatusKeywords(t *testing.T) {
	candidate := ScheduleCandidate{
		HospName: "医院", DepartName: "科室", DoctorName: "医生",
		WorkDate: "2026/12/12", WorkType: "下午",
	}
	cases := []string{
		"此排班已停诊",
		"医生临时调整，开放时间请留意后续通知",
		"当前预约规则已更新，请查看医院公告",
	}
	for _, message := range cases {
		body := `<html><head><base href="/hrs/"><script>var hidden = "script text";</script><style>.x{color:red}</style></head><body><table><tr><td>` + message + `</td></tr></table></body></html>`
		slots, count, err := parseSlots(body, candidate)
		if err != nil {
			t.Fatalf("visible message %q should be displayed generically: %v", message, err)
		}
		if count != 1 || len(slots) != 1 {
			t.Fatalf("expected one notice row for %q, got count=%d slots=%+v", message, count, slots)
		}
		if !strings.Contains(slots[0].Status, message) {
			t.Fatalf("notice must preserve arbitrary visible text %q, got %q", message, slots[0].Status)
		}
		if strings.Contains(slots[0].Status, "script text") || strings.Contains(slots[0].Status, "color:red") {
			t.Fatalf("scripts/styles must not be shown as visible text: %q", slots[0].Status)
		}
	}
	report := formatSlots([]AvailableSlot{{
		WorkDate: candidate.WorkDate, WorkType: candidate.WorkType, Status: "网站提示：此排班已停诊",
	}})
	if !strings.Contains(report, "2026/12/12 下午  网站提示：此排班已停诊") {
		t.Fatalf("manual report should include visible server text, got %q", report)
	}
}

func TestRunRoundSkipsUnknownSlotResponseAndContinues(t *testing.T) {
	today := time.Now().In(chinaLocation())
	date1 := today.AddDate(0, 0, 1).Format("2006/01/02")
	date2 := today.AddDate(0, 0, 3).Format("2006/01/02")
	stopBody := `<html><head><script>var hiddenState = "not visible";</script><style>.hidden{display:none}</style></head><body><!-- no visible text --></body></html>`
	scheduleBody := strings.ReplaceAll(`<table id="pipetable">
<tr><td><input onclick="loadTimeList(this,'测试医院','测试科室','测试医生','下午','DATE1','0.0','0.0','15.0','')"/></td></tr>
<tr><td><input onclick="loadTimeList(this,'测试医院','测试科室','测试医生','下午','DATE2','0.0','0.0','15.0','')"/></td></tr>
</table>`, "DATE1", date1)
	scheduleBody = strings.ReplaceAll(scheduleBody, "DATE2", date2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/schedule":
			w.Header().Set("Content-Type", "text/html; charset=UTF-8")
			_, _ = w.Write([]byte(scheduleBody))
		case "/detail":
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse detail form: %v", err)
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=UTF-8")
			if r.Form.Get("workDate") == date1 {
				_, _ = w.Write([]byte(stopBody))
				return
			}
			_, _ = w.Write([]byte(`<div class="tc_box"><img onmouseover="upMessage('14:00','14:30','4','1')"/></div>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := defaultConfig()
	cfg.ScheduleEndpoint = server.URL + "/schedule"
	cfg.Endpoint = server.URL + "/detail"
	app := newApp(t.TempDir()+"/config.json", cfg)
	task := Task{HospName: "测试医院", DepartName: "测试科室", DoctorName: "测试医生", RegType: 2}

	slots, requests, warnings, err := app.runRound("JSESSIONID=test", []Task{task}, 7, 0)
	if err != nil {
		t.Fatalf("runRound should continue after one unknown detail response: %v", err)
	}
	if requests != 3 {
		t.Fatalf("expected schedule + two detail requests, got %d", requests)
	}
	if len(warnings) != 1 {
		t.Fatalf("expected one isolated warning, got %+v", warnings)
	}
	if warnings[0].Candidate.WorkDate != date1 || warnings[0].Candidate.WorkType != "下午" {
		t.Fatalf("warning should identify the skipped candidate: %+v", warnings[0])
	}
	if warnings[0].Response != stopBody {
		t.Fatalf("expected original unknown response in warning, got %q", warnings[0].Response)
	}
	if len(slots) != 1 {
		t.Fatalf("valid later date should still be collected: %+v", slots)
	}
	for _, slot := range slots {
		if slot.WorkDate != date2 || !slot.Available {
			t.Fatalf("unexpected surviving slot: %+v", slot)
		}
	}
	if !strings.Contains(formatScanWarnings(warnings), stopBody) {
		t.Fatal("formatted warning must include the server's original response")
	}
}

func TestRunRoundStillStopsWhenSessionExpires(t *testing.T) {
	tomorrow := time.Now().In(chinaLocation()).AddDate(0, 0, 1).Format("2006/01/02")
	scheduleBody := strings.ReplaceAll(`<table id="pipetable"><tr><td><input onclick="loadTimeList(this,'测试医院','测试科室','测试医生','下午','DATE','0.0','0.0','15.0','')"/></td></tr></table>`, "DATE", tomorrow)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/schedule" {
			_, _ = w.Write([]byte(scheduleBody))
			return
		}
		_, _ = w.Write([]byte("<div>请重新登录</div>"))
	}))
	defer server.Close()

	cfg := defaultConfig()
	cfg.ScheduleEndpoint = server.URL + "/schedule"
	cfg.Endpoint = server.URL + "/detail"
	app := newApp(t.TempDir()+"/config.json", cfg)
	task := Task{HospName: "测试医院", DepartName: "测试科室", DoctorName: "测试医生", RegType: 2}
	_, _, _, err := app.runRound("JSESSIONID=test", []Task{task}, 7, 0)
	if !errors.Is(err, errSessionExpired) {
		t.Fatalf("session expiry must still abort the round, got %v", err)
	}
}

func TestParseSlotsNormalizesJavascriptDateTimeStrings(t *testing.T) {
	candidate := ScheduleCandidate{HospName: "医院", DepartName: "科室", DoctorName: "医生", WorkDate: "2026/12/07", WorkType: "下午"}
	body := `<div class="tc_box"><img onmouseover="upMessage('Thu Jan 01 13:30:00 CST 1970','Thu Jan 01 14:00:00 CST 1970','4','4')"/></div>`
	slots, count, err := parseSlots(body, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 || len(slots) != 1 {
		t.Fatalf("unexpected result count=%d slots=%+v", count, slots)
	}
	if slots[0].StartTime != "13:30" || slots[0].EndTime != "14:00" {
		t.Fatalf("expected normalized clock time 13:30-14:00, got %q-%q", slots[0].StartTime, slots[0].EndTime)
	}
	if strings.Contains(slots[0].StartTime, "1970") || strings.Contains(slots[0].EndTime, "CST") {
		t.Fatalf("raw JavaScript date leaked into slot time: %+v", slots[0])
	}
}

func TestNormalizeAndCompareSemanticVersions(t *testing.T) {
	got, err := normalizeVersion("v1.0.0")
	if err != nil || got != "1.0.0" {
		t.Fatalf("normalizeVersion: got %q err=%v", got, err)
	}
	for _, tc := range []struct {
		left, right string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.0.1", "1.0.0", 1},
		{"1.0.0", "1.0.1", -1},
		{"1.10.0", "1.9.9", 1},
	} {
		got, err := compareVersions(tc.left, tc.right)
		if err != nil || got != tc.want {
			t.Errorf("compareVersions(%q, %q) = %d, %v; want %d", tc.left, tc.right, got, err, tc.want)
		}
	}
	if _, err := normalizeVersion("baya-bdd9649"); err == nil {
		t.Fatal("expected hash-based tag to be rejected as a semantic version")
	}
}

func TestReleaseVersionUsesSemanticTagOrReleaseName(t *testing.T) {
	for _, tc := range []struct {
		release githubReleaseInfo
		want string
	}{
		{githubReleaseInfo{TagName: "v1.0.0", Name: "baya v1.0.0"}, "1.0.0"},
		{githubReleaseInfo{TagName: "baya-bdd9649bed1731de6a7a59586b235a7dcc18b8db", Name: "baya v1.0.0"}, "1.0.0"},
	} {
		got, err := releaseVersion(tc.release)
		if err != nil || got != tc.want {
			t.Errorf("releaseVersion(%+v) = %q, %v; want %q", tc.release, got, err, tc.want)
		}
	}
	if _, err := releaseVersion(githubReleaseInfo{TagName: "baya-bdd9649", Name: "baya build baya-bdd9649"}); err == nil {
		t.Fatal("expected unversioned release to be rejected")
	}
}

func TestDashboardShowsVersionAndUpdateSettings(t *testing.T) {
	cfg := defaultConfig()
	app := newApp(t.TempDir()+"/config.json", cfg)
	handler, err := app.webHandler()
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://localhost:12320/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("dashboard status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, expected := range []string{"v" + appVersion, "设置", "/update/check", "/update/upload", "multipart/form-data"} {
		if !strings.Contains(body, expected) {
			t.Errorf("dashboard missing %q", expected)
		}
	}
}

func TestUpdateBinaryRejectsInvalidContent(t *testing.T) {
	if err := validateUpdateBinary([]byte("not an executable file")); err == nil {
		t.Fatal("expected invalid update file to be rejected")
	}
}

func TestParseSlotsOnsiteOverbookingRemainsRed(t *testing.T) {
	candidate := ScheduleCandidate{HospName: "医院", DepartName: "科室", DoctorName: "医生", WorkDate: "2026/12/08", WorkType: "上午"}
	body := `<div class="tc_box"><img onmouseover="upMessage('08:30','09:00','3','5')"/></div>`
	slots, count, err := parseSlots(body, candidate)
	if err != nil {
		t.Fatalf("over-capacity booked count is red/full, not a parser failure: %v", err)
	}
	if count != 1 || len(slots) != 1 || slots[0].Available || slots[0].Booked != 5 || slots[0].Total != 3 {
		t.Fatalf("5/3 must remain visible as full: count=%d slots=%+v", count, slots)
	}
}

func TestParseSlotsUnknownIsNotNoSlots(t *testing.T) {
	candidate := ScheduleCandidate{HospName: "医院", DepartName: "科室", DoctorName: "医生", WorkDate: "2026/12/08", WorkType: "上午"}
	_, _, err := parseSlots(`<html><head><script>var hidden = "not visible";</script><style>.x{display:none}</style></head><body><!-- no visible text --></body></html>`, candidate)
	if !errors.Is(err, errUnexpectedBody) {
		t.Fatalf("expected unknown response error, got %v", err)
	}
}

func TestValidateConfigAllowsAllListenInterfacesAndGentlePolling(t *testing.T) {
	cfg := defaultConfig()
	for _, addr := range []string{":12320", "0.0.0.0:12320", "192.168.60.179:12320", "203.0.113.8:12320", "127.0.0.1:12320"} {
		cfg.WebAddr = addr
		if err := validateConfig(cfg); err != nil { t.Errorf("listen address %q should be accepted: %v", addr, err) }
	}
	cfg.WebAddr = defaultWebAddr
	cfg.IntervalMinSec = 30
	if err := validateConfig(cfg); err == nil { t.Fatal("expected aggressive polling to be rejected") }
}

func TestValidListenAddrOnlyChecksSyntax(t *testing.T) {
	for _, addr := range []string{":12320", "0.0.0.0:12320", "192.168.1.20:12320", "203.0.113.8:12320", "127.0.0.1:12320"} {
		if !validListenAddr(addr) { t.Errorf("expected %q to pass syntax validation", addr) }
	}
	for _, addr := range []string{"", "12320", ":bad", ":0", ":65536"} {
		if validListenAddr(addr) { t.Errorf("expected malformed address %q to be rejected", addr) }
	}
}

func TestValidateConfigDefaultsToTheKnownHTTP12320Endpoints(t *testing.T) {
	cfg := defaultConfig()
	cfg.Tasks = []Task{{HospName: "医院", DepartName: "科室", DoctorName: "医生"}}
	cfg.AllowInsecureHTTP = false
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("known 12320 HTTP endpoints should not require config edits: %v", err)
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


func TestWebHandlerHasNoSourceOriginOrMethodGate(t *testing.T) {
	cfg := defaultConfig()
	cfg.AllowInsecureHTTP = true
	cfg.WebAddr = "0.0.0.0:12320"
	app := newApp(t.TempDir()+"/config.json", cfg)
	handler, err := app.webHandler()
	if err != nil { t.Fatal(err) }
	cases := []struct{ method, path, body string }{
		{http.MethodGet, "/", ""},
		{http.MethodPut, "/", ""},
		{http.MethodGet, "/check", ""},
		{http.MethodDelete, "/pause", ""},
		{http.MethodPut, "/cookie", "raw=Cookie%3A+JSESSIONID%3Dtest"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, "http://foreign.example:12320"+tc.path, strings.NewReader(tc.body))
		req.Host = "foreign.example:12320"
		req.RemoteAddr = "203.0.113.44:45678"
		req.Header.Set("Origin", "https://unrelated.example")
		if tc.body != "" { req.Header.Set("Content-Type", "application/x-www-form-urlencoded") }
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code == http.StatusForbidden || rec.Code == http.StatusMethodNotAllowed {
			t.Fatalf("%s %s blocked: status=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestApplyDefaultsOpensWildcardPort12320(t *testing.T) {
	cfg := Config{WebAddr: "127.0.0.1:12320"}
	applyDefaults(&cfg)
	if cfg.WebAddr != "0.0.0.0:12320" { t.Fatalf("expected wildcard port 12320, got %q", cfg.WebAddr) }
}

func TestQuietSchedulePauseAndQuarterHourly(t *testing.T) {
	loc := chinaLocation()
	night := time.Date(2026, 12, 8, 1, 0, 0, 0, loc)
	day := time.Date(2026, 12, 8, 12, 0, 0, 0, loc)
	cfg := defaultConfig()
	cfg.QuietMode, cfg.QuietStart, cfg.QuietEnd = "pause", "23:00", "07:00"
	if !isQuietTime(night, cfg.QuietStart, cfg.QuietEnd) || isQuietTime(day, cfg.QuietStart, cfg.QuietEnd) {
		t.Fatal("overnight quiet window was not identified correctly")
	}
	wait := plannedWait(cfg, night)
	if wait < 5*time.Hour || wait > 7*time.Hour { t.Fatalf("pause should wait until morning, got %v", wait) }
	cfg.QuietMode, cfg.QuietIntervalSec = "hourly", 900
	cfg.QuietJitterSec = 0 // This test checks fixed-interval behavior; jitter has its own range test.
	wait = plannedWait(cfg, night)
	if wait != 15*time.Minute { t.Fatalf("zero-jitter night mode should wait exactly 15 minutes, got %v", wait) }
}

func TestParseClockMinutes(t *testing.T) {
	got, err := parseClockMinutes("23:30")
	if err != nil || got != 1410 { t.Fatalf("unexpected parse: %d %v", got, err) }
	if _, err := parseClockMinutes("25:00"); err == nil { t.Fatal("invalid time should fail") }
}

func TestSplitRecipients(t *testing.T) {
	got := splitRecipients("a@example.com; b@example.com, c@example.com")
	if len(got) != 3 || got[2] != "c@example.com" { t.Fatalf("unexpected recipients: %#v", got) }
}

func TestFormatSlotsIncludesFullAndAvailableSlots(t *testing.T) {
	slots := []AvailableSlot{
		{WorkDate:"2026/12/11", WorkType:"上午", StartTime:"08:00", EndTime:"08:30", Booked:3, Total:3},
		{WorkDate:"2026/12/11", WorkType:"上午", StartTime:"09:30", EndTime:"10:00", Booked:3, Total:4, Remain:1, Available:true},
	}
	got := formatSlots(slots)
	for _, part := range []string{"08:00-08:30", "3/3", "09:30-10:00", "3/4", "有号"} {
		if !strings.Contains(got, part) { t.Fatalf("report missing %q: %s", part, got) }
	}
}


func TestFormatChinaTimeAlwaysUsesShanghai(t *testing.T) {
	instant := time.Date(2026, 12, 8, 13, 55, 9, 0, time.UTC)
	got := formatChinaTime(instant, "2006-01-02 15:04:05")
	want := "2026-12-08 21:55:09"
	if got != want {
		t.Fatalf("formatChinaTime() = %q, want %q", got, want)
	}
}

func TestLegacyHourlyConfigMigratesTo15MinutesAndPersists(t *testing.T) {
	legacy := defaultConfig()
	legacy.ConfigVersion = 0
	legacy.QuietIntervalSec = 3600
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir() + "/config.json"
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	loaded, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.QuietIntervalSec != 900 {
		t.Fatalf("legacy interval = %d, want 900", loaded.QuietIntervalSec)
	}
	if loaded.ConfigVersion != 2 {
		t.Fatalf("config version = %d, want 2", loaded.ConfigVersion)
	}

	persisted, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved Config
	if err := json.Unmarshal(persisted, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.QuietIntervalSec != 900 || saved.ConfigVersion != 2 || saved.QuietJitterSec != 150 {
		t.Fatalf("migration was not persisted: version=%d interval=%d jitter=%d", saved.ConfigVersion, saved.QuietIntervalSec, saved.QuietJitterSec)
	}
}

func TestCustomNightIntervalSurvivesConfigMigration(t *testing.T) {
	cfg := Config{QuietMode: "hourly", QuietIntervalSec: 1800}
	applyDefaults(&cfg)
	if cfg.QuietIntervalSec != 1800 {
		t.Fatalf("custom interval = %d, want 1800", cfg.QuietIntervalSec)
	}
}


func TestNightIntervalJitterUsesConfiguredRange(t *testing.T) {
	now := time.Date(2026, 12, 9, 1, 0, 0, 0, chinaLocation())
	cfg := defaultConfig()
	cfg.QuietMode = "hourly"
	cfg.QuietIntervalSec = 15 * 60
	cfg.QuietJitterSec = 150

	for i := 0; i < 500; i++ {
		got := plannedWait(cfg, now)
		if got < 12*time.Minute+30*time.Second || got > 17*time.Minute+30*time.Second {
			t.Fatalf("night interval %v is outside 12.5–17.5 minutes", got)
		}
	}

	cfg.QuietJitterSec = 0
	if got := plannedWait(cfg, now); got != 15*time.Minute {
		t.Fatalf("zero jitter should remain fixed at 15 minutes, got %v", got)
	}
}

func TestUpdateScheduleSavesJitterOption(t *testing.T) {
	path := t.TempDir() + "/config.json"
	cfg := defaultConfig()
	if err := saveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	app := newApp(path, cfg)
	values := url.Values{
		"day_min_minutes": {"5"},
		"day_max_minutes": {"7"},
		"days_ahead": {"14"},
		"quiet_mode": {"hourly"},
		"quiet_start": {"23:00"},
		"quiet_end": {"07:00"},
		"quiet_interval_minutes": {"15"},
		"quiet_jitter_sec": {"150"},
	}
	if err := app.updateSchedule(values); err != nil {
		t.Fatal(err)
	}
	got := app.currentConfig()
	if got.QuietIntervalSec != 900 || got.QuietJitterSec != 150 {
		t.Fatalf("saved night settings = interval %d jitter %d; want 900/150", got.QuietIntervalSec, got.QuietJitterSec)
	}
}

func TestLegacyV1ConfigWithoutJitterMigratesToV2(t *testing.T) {
	path := t.TempDir() + "/config.json"
	legacyJSON := `{"config_version":1,"web_addr":"0.0.0.0:12320","endpoint":"http://www.jssz12320.cn/hrs/register_loadTimeList","schedule_endpoint":"http://www.jssz12320.cn/hrs/load_doc_schedule","allow_insecure_http":true,"cookie":"","interval_min_sec":300,"interval_max_sec":420,"request_gap_ms":1200,"days_ahead":14,"quiet_mode":"hourly","quiet_start":"23:00","quiet_end":"07:00","quiet_interval_sec":900,"tasks":[],"smtp":{"host":"smtp.qq.com","port":465}}`
	if err := os.WriteFile(path, []byte(legacyJSON), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConfigVersion != 2 || cfg.QuietJitterSec != 150 {
		t.Fatalf("legacy config migrated to version=%d jitter=%d; want version=2 jitter=150", cfg.ConfigVersion, cfg.QuietJitterSec)
	}
}


func TestUpdatePendingPageAutoRefreshesAndEscapesMessage(t *testing.T) {
	rec := httptest.NewRecorder()
	writeUpdatePendingPage(rec, "正在更新 <v" + appVersion + ">")
	if rec.Code != http.StatusOK {
		t.Fatalf("pending page status = %d", rec.Code)
	}
	if rec.Header().Get("Refresh") != "6; url=/" {
		t.Fatalf("Refresh header = %q, want automatic return to panel", rec.Header().Get("Refresh"))
	}
	body := rec.Body.String()
	if !strings.Contains(body, "content=\"6;url=/\"") || !strings.Contains(body, "&lt;v"+appVersion+"&gt;") {
		t.Fatalf("pending page missing auto-refresh or escaped message: %s", body)
	}
}

func TestCurlUpdateFallbackRejectsNonHTTPSURL(t *testing.T) {
	_, err := downloadURLWithCurl("http://127.0.0.1:1/file", "", "baya-test", 1024)
	if err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("expected non-HTTPS URL to be rejected before curl, got %v", err)
	}
}
