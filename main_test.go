package main

import (
	"errors"
	"testing"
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
	task := Task{HospName: "医院", DepartName: "科室", DoctorName: "医生"}
	body := `<div id="tc_box"></div><script>upMsg('08:00','08:30','3','1');upMsg('08:30','09:00','2','2');</script>`
	slots, count, err := parseSlots(body, task, "2026/12/08", "上午")
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 || len(slots) != 1 || slots[0].Remain != 2 {
		t.Fatalf("unexpected parse: count=%d slots=%+v", count, slots)
	}
	_, _, err = parseSlots(`<div>请重新登录</div>`, task, "2026/12/08", "上午")
	if !errors.Is(err, errSessionExpired) {
		t.Fatalf("expected session expired, got %v", err)
	}
}

func TestParseSlotsUnknownIsNotNoSlots(t *testing.T) {
	task := Task{HospName: "医院", DepartName: "科室", DoctorName: "医生"}
	_, _, err := parseSlots(`<html>unexpected login page</html>`, task, "2026/12/08", "上午")
	if !errors.Is(err, errUnexpectedBody) {
		t.Fatalf("expected unknown response error, got %v", err)
	}
}

func TestValidateConfigRequiresLoopbackAndGentlePolling(t *testing.T) {
	cfg := defaultConfig()
	cfg.WebAddr = ":8080"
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
	for _, addr := range []string{"127.0.0.1:8080", "[::1]:8080", "localhost:8080"} {
		if !isLoopbackListenAddr(addr) {
			t.Errorf("expected %q to be loopback", addr)
		}
	}
	for _, addr := range []string{":8080", "0.0.0.0:8080", "192.168.1.20:8080"} {
		if isLoopbackListenAddr(addr) {
			t.Errorf("expected %q to be rejected", addr)
		}
	}
}

func TestValidateConfigRequiresExplicitHTTPOptIn(t *testing.T) {
	cfg := defaultConfig()
	cfg.Tasks = []Task{{HospName: "医院", DepartName: "科室", DoctorName: "医生", WorkTypes: []string{"上午"}}}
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

func TestParseSlotsTcBoxWithoutUpMsgIsUnknown(t *testing.T) {
	task := Task{HospName: "医院", DepartName: "科室", DoctorName: "医生"}
	_, _, err := parseSlots(`<div id="tc_box"></div>`, task, "2026/12/08", "上午")
	if !errors.Is(err, errUnexpectedBody) {
		t.Fatalf("expected ambiguous empty body to be unknown, got %v", err)
	}
}
