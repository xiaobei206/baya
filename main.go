package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultWebAddr  = "0.0.0.0:12320"
	defaultEndpoint = "http://www.jssz12320.cn/hrs/register_loadTimeList"
	defaultScheduleEndpoint = "http://www.jssz12320.cn/hrs/load_doc_schedule"
	appointmentURL  = "http://www.jssz12320.cn/hrs/step01"
	maxResponseSize = 2 << 20
	maxDiagnosticRunes = 4096
	maxNoticeRunes = 1200
)

var (
	errSessionExpired = errors.New("会话已失效：服务端要求重新登录")
	errUnexpectedBody = errors.New("响应结构无法识别；本轮结果作废，不按无号处理")
	curlHeaderRE      = regexp.MustCompile(`(?is)(?:-H|--header)\s+(?:"([^"]*)"|'([^']*)'|([^\s]+))`)
	curlCookieRE      = regexp.MustCompile(`(?is)(?:-b|--cookie)\s+(?:"([^"]*)"|'([^']*)'|([^\s]+))`)
	htmlScriptStyleRE = regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script\s*>|<style\b[^>]*>.*?</style\s*>`)
	htmlCommentRE     = regexp.MustCompile(`(?s)<!--.*?-->`)
	htmlTagRE         = regexp.MustCompile(`(?s)<[^>]*>`)
)

type Config struct {
	ConfigVersion     int        `json:"config_version,omitempty"`
	WebAddr           string     `json:"web_addr"`
	Endpoint          string     `json:"endpoint"`
	ScheduleEndpoint  string     `json:"schedule_endpoint"`
	AllowInsecureHTTP bool       `json:"allow_insecure_http"`
	Cookie            string     `json:"cookie"`
	CookieUpdated     string     `json:"cookie_updated_at,omitempty"`
	IntervalMinSec    int        `json:"interval_min_sec"`
	IntervalMaxSec    int        `json:"interval_max_sec"`
	RequestGapMs      int        `json:"request_gap_ms"`
	DaysAhead         int        `json:"days_ahead"`
	QuietMode         string     `json:"quiet_mode"`
	QuietStart        string     `json:"quiet_start"`
	QuietEnd          string     `json:"quiet_end"`
	QuietIntervalSec  int        `json:"quiet_interval_sec"`
	QuietJitterSec    int        `json:"quiet_jitter_sec"`
	Tasks             []Task     `json:"tasks"`
	SMTP              SMTPConfig `json:"smtp"`
	BarkURL           string     `json:"bark_url"`
}

type Task struct {
	HospName    string   `json:"hosp_name"`
	DepartName  string   `json:"depart_name"`
	DoctorName  string   `json:"doctor_name"`
	RegType     int      `json:"reg_type"`
	ScheduleDeptQuery string `json:"schedule_dept_query"`
	ClinicFee   string   `json:"clinic_fee"`
	RegisterFee string   `json:"register_fee"`
	ExpertFee   string   `json:"expert_fee"`
}

type SMTPConfig struct {
	Enabled  bool     `json:"enabled"`
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Username string   `json:"username"`
	AuthCode string   `json:"auth_code"`
	To       []string `json:"to"`
}

type AvailableSlot struct {
	Key        string
	HospName   string
	DepartName string
	DoctorName string
	WorkDate   string
	WorkType   string
	StartTime  string
	EndTime    string
	Booked     int
	Total      int
	Remain     int
	Available  bool
	Status     string
}

type Snapshot struct {
	Paused      bool
	Status      string
	CookieTime  string
	CookieAge   string
	LastCheck   string
	LastSummary string
	Logs        []string
	Tasks       []string
	CookieSet   bool
}

type App struct {
	configMu        sync.Mutex
	mu              sync.RWMutex
	cfgPath         string
	cfg             Config
	paused          bool
	status          string
	cookieUpdatedAt time.Time
	lastCheckAt     time.Time
	lastSummary     string
	logs            []string
	wakeCh          chan struct{}
	client          *http.Client
	scanMu          sync.Mutex
	lastSlots       []AvailableSlot
	lastSlotsManual bool
	uiMessage       string
}

func defaultConfig() Config {
	return Config{
		WebAddr:        defaultWebAddr,
		Endpoint:         defaultEndpoint,
		ScheduleEndpoint: defaultScheduleEndpoint,
		IntervalMinSec: 300,
		IntervalMaxSec: 420,
		RequestGapMs:   1200,
		DaysAhead:      14,
		QuietMode:      "hourly",
		QuietStart:     "23:00",
		QuietEnd:       "07:00",
		QuietIntervalSec: 900,
		QuietJitterSec:   150,
		ConfigVersion:    2,
		AllowInsecureHTTP: true,
		Tasks:          []Task{},
		SMTP:           SMTPConfig{Host: "smtp.qq.com", Port: 465},
	}
}

func loadConfig(path string) (Config, error) {
	cfg := defaultConfig()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := saveConfig(path, cfg); err != nil {
			return Config{}, fmt.Errorf("创建默认配置失败: %w", err)
		}
		return cfg, nil
	}
	if err != nil {
		return Config{}, err
	}
	// A missing version marks a legacy config so one-time migrations can be persisted.
	cfg.ConfigVersion = 0
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("解析配置失败: %w", err)
	}
	needsMigration := cfg.ConfigVersion < 2
	applyDefaults(&cfg)
	if err := validateConfig(cfg); err != nil {
		return Config{}, err
	}
	if needsMigration {
		if err := saveConfig(path, cfg); err != nil {
			return Config{}, fmt.Errorf("保存配置迁移失败: %w", err)
		}
	}
	return cfg, nil
}

func applyDefaults(cfg *Config) {
	// Migrate the previous default panel port without overriding custom binds.
	if cfg.WebAddr == "127.0.0.1:8080" || cfg.WebAddr == "127.0.0.1:12320" || cfg.WebAddr == "localhost:12320" {
		cfg.WebAddr = defaultWebAddr
	}
	if cfg.WebAddr == "" {
		cfg.WebAddr = defaultWebAddr
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = defaultEndpoint
	}
	if cfg.ScheduleEndpoint == "" {
		cfg.ScheduleEndpoint = defaultScheduleEndpoint
	}
	for i := range cfg.Tasks {
		if cfg.Tasks[i].RegType == 0 {
			cfg.Tasks[i].RegType = 2
		}
	}
	if cfg.IntervalMinSec < 180 {
		cfg.IntervalMinSec = 300
	}
	if cfg.IntervalMaxSec < cfg.IntervalMinSec {
		cfg.IntervalMaxSec = cfg.IntervalMinSec + 120
	}
	if cfg.RequestGapMs < 1000 {
		cfg.RequestGapMs = 1200
	}
	if cfg.DaysAhead < 1 {
		cfg.DaysAhead = 14
	}
	if cfg.DaysAhead > 60 {
		cfg.DaysAhead = 60
	}
	if cfg.QuietMode == "" { cfg.QuietMode = "hourly" }
	if cfg.QuietStart == "" { cfg.QuietStart = "23:00" }
	if cfg.QuietEnd == "" { cfg.QuietEnd = "07:00" }
	if cfg.QuietIntervalSec < 180 { cfg.QuietIntervalSec = 900 }
	if cfg.ConfigVersion < 1 {
		// Migrate unversioned legacy configs from the original hourly default.
		if cfg.QuietMode == "hourly" && cfg.QuietIntervalSec == 3600 {
			cfg.QuietIntervalSec = 900
		}
		cfg.ConfigVersion = 1
	}
	if cfg.ConfigVersion < 2 {
		// Version 2 adds configurable random jitter around the night interval.
		// QuietJitterSec is initialized from defaults, so legacy configs without
		// the field receive ±150 seconds while explicit zero remains fixed.
		cfg.ConfigVersion = 2
	}
	if cfg.SMTP.Host == "" {
		cfg.SMTP.Host = "smtp.qq.com"
	}
	if cfg.SMTP.Port == 0 {
		cfg.SMTP.Port = 465
	}
}

func validate12320Endpoint(raw, expectedPath string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() != "www.jssz12320.cn" || u.Path != expectedPath || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("仅允许 www.jssz12320.cn%s，避免把 Cookie 发往其他地址", expectedPath)
	}
	if u.Port() != "" && !((u.Scheme == "http" && u.Port() == "80") || (u.Scheme == "https" && u.Port() == "443")) {
		return errors.New("不允许自定义端口")
	}
	return nil
}

func validateConfig(cfg Config) error {
	if !validListenAddr(cfg.WebAddr) {
		return fmt.Errorf("web_addr 格式无效，请使用 host:port 格式，例如 %s", defaultWebAddr)
	}
	if err := validate12320Endpoint(cfg.ScheduleEndpoint, "/hrs/load_doc_schedule"); err != nil {
		return fmt.Errorf("schedule_endpoint: %w", err)
	}
	if err := validate12320Endpoint(cfg.Endpoint, "/hrs/register_loadTimeList"); err != nil {
		return fmt.Errorf("endpoint: %w", err)
	}
	if cfg.IntervalMinSec < 180 || cfg.IntervalMaxSec < cfg.IntervalMinSec || cfg.RequestGapMs < 1000 {
		return errors.New("轮询间隔至少 180 秒，请求间隔至少 1000 毫秒")
	}
	if cfg.DaysAhead < 1 || cfg.DaysAhead > 60 {
		return errors.New("days_ahead 必须在 1 到 60 之间")
	}
	if cfg.QuietMode != "off" && cfg.QuietMode != "pause" && cfg.QuietMode != "hourly" { return errors.New("quiet_mode 只能是 off、pause 或 hourly") }
	if _, err := parseClockMinutes(cfg.QuietStart); err != nil { return fmt.Errorf("quiet_start 无效：%w", err) }
	if _, err := parseClockMinutes(cfg.QuietEnd); err != nil { return fmt.Errorf("quiet_end 无效：%w", err) }
	if cfg.QuietIntervalSec < 180 || cfg.QuietIntervalSec > 86400 { return errors.New("quiet_interval_sec 必须在 180 到 86400 秒之间") }
	if cfg.QuietJitterSec < 0 || cfg.QuietJitterSec > 600 {
		return errors.New("quiet_jitter_sec 必须在 0 到 600 秒之间")
	}
	for i, task := range cfg.Tasks {
		if strings.TrimSpace(task.HospName) == "" || strings.TrimSpace(task.DepartName) == "" || strings.TrimSpace(task.DoctorName) == "" {
			return fmt.Errorf("tasks[%d] 缺少医院、科室或医生名称", i)
		}
	}
	return nil
}

func validListenAddr(addr string) bool {
	_, port, err := net.SplitHostPort(addr)
	if err != nil { return false }
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

func saveConfig(path string, cfg Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func newApp(path string, cfg Config) *App {
	app := &App{
		cfgPath: path,
		cfg:     cfg,
		wakeCh:  make(chan struct{}, 1),
		client: &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				// Do not forward a Cookie header to a redirected URL.
				return http.ErrUseLastResponse
			},
		},
	}
	if cfg.CookieUpdated != "" {
		app.cookieUpdatedAt, _ = time.Parse(time.RFC3339, cfg.CookieUpdated)
	}
	if strings.TrimSpace(cfg.Cookie) == "" {
		app.paused = true
		app.status = "等待导入登录 Cookie"
	} else if len(cfg.Tasks) == 0 {
		app.paused = true
		app.status = "尚未配置监控任务"
	} else {
		app.status = "已加载配置，等待首次巡检"
	}
	return app
}

func (a *App) addLog(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	// Never pass Cookie/cURL contents to this method.
	log.Println(msg)
	line := formatChinaTime(time.Now(), "01-02 15:04:05") + " " + msg
	a.mu.Lock()
	defer a.mu.Unlock()
	a.logs = append(a.logs, line)
	if len(a.logs) > 60 {
		a.logs = append([]string(nil), a.logs[len(a.logs)-60:]...)
	}
}

func (a *App) wake() {
	select {
	case a.wakeCh <- struct{}{}:
	default:
	}
}

func (a *App) snapshot() Snapshot {
	a.mu.RLock()
	defer a.mu.RUnlock()
	s := Snapshot{
		Paused:      a.paused,
		Status:      a.status,
		LastSummary: a.lastSummary,
		Logs:        append([]string(nil), a.logs...),
		CookieSet:   strings.TrimSpace(a.cfg.Cookie) != "",
	}
	if !a.cookieUpdatedAt.IsZero() {
		s.CookieTime = formatChinaTime(a.cookieUpdatedAt, "2006-01-02 15:04:05")
		s.CookieAge = time.Since(a.cookieUpdatedAt).Truncate(time.Second).String()
	} else {
		s.CookieTime = "未知/旧配置"
		s.CookieAge = "未知"
	}
	if !a.lastCheckAt.IsZero() {
		s.LastCheck = formatChinaTime(a.lastCheckAt, "2006-01-02 15:04:05")
	} else {
		s.LastCheck = "尚未巡检"
	}
	for _, task := range a.cfg.Tasks {
		s.Tasks = append(s.Tasks, task.HospName+" / "+task.DoctorName)
	}
	return s
}

func (a *App) updateCookie(raw string) error {
	cookie, err := extractCookie(raw)
	if err != nil {
		return err
	}
	a.configMu.Lock()
	defer a.configMu.Unlock()
	a.mu.RLock()
	cfgCopy := a.cfg
	a.mu.RUnlock()
	newTime := time.Now()
	cfgCopy.Cookie = cookie
	cfgCopy.CookieUpdated = newTime.In(chinaLocation()).Format(time.RFC3339)
	if err := validateConfig(cfgCopy); err != nil {
		return err
	}
	if err := saveConfig(a.cfgPath, cfgCopy); err != nil {
		return fmt.Errorf("保存本地配置失败，监控未恢复: %w", err)
	}

	a.mu.Lock()
	a.cfg = cfgCopy
	a.cookieUpdatedAt = newTime
	a.paused = len(a.cfg.Tasks) == 0
	if a.paused {
		a.status = "Cookie 已保存；请先配置 tasks"
	} else {
		a.status = "Cookie 已更新，等待验证巡检"
	}
	a.mu.Unlock()
	a.addLog("登录 Cookie 已更新（仅记录长度 %d 字节，不记录凭证内容）", len(cookie))
	a.wake()
	return nil
}


// extractCookie accepts a Cookie header/value or a Chrome "Copy as cURL" command.
// It preserves the original header value, including duplicate cookie names.
func extractCookie(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("内容为空")
	}
		if strings.HasPrefix(strings.ToLower(s), "cookie:") {
		candidate := strings.TrimSpace(s[len("cookie:"):])
		if validCookieHeader(candidate) {
			return candidate, nil
		}
		return "", errors.New("Cookie 格式无效")
	}
	if !strings.Contains(strings.ToLower(s), "curl ") && !strings.HasPrefix(strings.ToLower(s), "curl\n") && validCookieHeader(s) {
		return strings.Trim(s, "\"' "), nil
	}

	// Chrome on Windows may use caret-escaped quotes and line continuations.
	s = strings.ReplaceAll(s, "^\r\n", " ")
	s = strings.ReplaceAll(s, "^\n", " ")
	s = strings.ReplaceAll(s, "\\\r\n", " ")
	s = strings.ReplaceAll(s, "\\\n", " ")
	s = strings.ReplaceAll(s, "^\"", "\"")
	s = strings.ReplaceAll(s, "^%", "%")
	s = strings.ReplaceAll(s, "^&", "&")

	for _, re := range []*regexp.Regexp{curlHeaderRE, curlCookieRE} {
		matches := re.FindAllStringSubmatch(s, -1)
		for _, m := range matches {
			value := firstNonEmpty(m[1], m[2], m[3])
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(value)), "cookie:") {
				value = strings.TrimSpace(value[strings.Index(value, ":")+1:])
			}
			if validCookieHeader(value) {
				return value, nil
			}
		}
	}
	return "", errors.New("未找到有效 Cookie；请粘贴 Cookie 请求头，或 Chrome 的 Copy as cURL（bash/cmd）")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func validCookieHeader(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, "\r\n\x00") {
		return false
	}
	parts := strings.Split(s, ";")
	valid := 0
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		idx := strings.IndexByte(part, '=')
		if idx <= 0 {
			return false
		}
		name := strings.TrimSpace(part[:idx])
		if name == "" || strings.ContainsAny(name, " \t\"()<>@,;:\\[]?={}") {
			return false
		}
		valid++
	}
	return valid > 0
}

func chinaLocation() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err == nil {
		return loc
	}
	return time.FixedZone("Asia/Shanghai", 8*60*60)
}

// formatChinaTime keeps dashboard and log timestamps independent of the
// host's time.Local configuration (BusyBox / OpenWrt may expose TZ differently).
func formatChinaTime(value time.Time, layout string) string {
	return value.In(chinaLocation()).Format(layout)
}

type ScheduleCandidate struct {
	HospName    string
	DepartName  string
	DoctorName  string
	WorkType    string
	WorkDate    string
	ClinicFee   string
	RegisterFee string
	ExpertFee   string
	Remark      string
}

// ScanWarning records one schedule whose detail response could not be parsed.
// The candidate is skipped without treating it as a no-slot result.
type ScanWarning struct {
	Candidate ScheduleCandidate
	Message   string
	Response  string
}

// SlotResponseError keeps the raw server response available for diagnostics.
type SlotResponseError struct {
	Cause    error
	Response string
}

func (e *SlotResponseError) Error() string {
	if e.Cause == nil {
		return errUnexpectedBody.Error()
	}
	return e.Cause.Error()
}

func (e *SlotResponseError) Unwrap() error { return e.Cause }

func limitDiagnosticResponse(body string) string {
	runes := []rune(body)
	if len(runes) <= maxDiagnosticRunes {
		return body
	}
	return string(runes[:maxDiagnosticRunes]) + "\n……（响应过长，后续内容已截断）"
}

func scheduleCandidateKey(candidate ScheduleCandidate) string {
	return strings.Join([]string{
		candidate.HospName, candidate.DepartName, candidate.DoctorName,
		candidate.WorkDate, candidate.WorkType,
	}, "|")
}

func slotCandidateKey(slot AvailableSlot) string {
	return strings.Join([]string{
		slot.HospName, slot.DepartName, slot.DoctorName,
		slot.WorkDate, slot.WorkType,
	}, "|")
}

func formatScanWarnings(warnings []ScanWarning) string {
	if len(warnings) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "本轮有 %d 个时段未能核实，已跳过；这些时段不按无号处理。\n", len(warnings))
	for i, warning := range warnings {
		c := warning.Candidate
		fmt.Fprintf(&b, "\n[%d] %s / %s / %s / %s：%s\n",
			i+1, c.DoctorName, c.WorkDate, c.WorkType, c.DepartName, warning.Message)
		if warning.Response != "" {
			b.WriteString("服务器原始响应：\n")
			b.WriteString(warning.Response)
			if !strings.HasSuffix(warning.Response, "\n") {
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}

var (
	inputTagRE     = regexp.MustCompile("(?is)<input\\b[^>]*>")
	attrValueRE    = regexp.MustCompile("(?is)\\b([a-zA-Z_:][-a-zA-Z0-9_:.]*)\\s*=\\s*(?:\"([^\"]*)\"|'([^']*)'|([^\\s>]+))")
	loadCallRE     = regexp.MustCompile("(?is)loadTimeList\\s*\\((.*)\\)")
	upMessageRE    = regexp.MustCompile("(?i)upMessage\\s*\\(\\s*['\"]([^'\"]+)['\"]\\s*,\\s*['\"]([^'\"]+)['\"]\\s*,\\s*['\"]?(\\d+)['\"]?\\s*,\\s*['\"]?(\\d+)['\"]?\\s*\\)")
	slotClockRE   = regexp.MustCompile(`\b(\d{1,2}):([0-5]\d)(?::([0-5]\d))?\b`)
	totalPagesRE   = regexp.MustCompile("(?is)共\\s*<span[^>]*>\\s*(\\d+)\\s*</span>\\s*页")
	pipetableRE    = regexp.MustCompile("(?is)<table\\b[^>]*\\bid\\s*=\\s*['\"]pipetable['\"][^>]*>")
)

func htmlAttribute(tag, wanted string) string {
	for _, m := range attrValueRE.FindAllStringSubmatch(tag, -1) {
		if strings.EqualFold(m[1], wanted) {
			return html.UnescapeString(firstNonEmpty(m[2], m[3], m[4]))
		}
	}
	return ""
}

func splitJSArguments(s string) ([]string, error) {
	var args []string
	start := 0
	var quote byte
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		if ch == ',' {
			args = append(args, strings.TrimSpace(s[start:i]))
			start = i + 1
		}
	}
	if quote != 0 {
		return nil, errors.New("onclick 参数引号未闭合")
	}
	args = append(args, strings.TrimSpace(s[start:]))
	return args, nil
}

func unquoteJSArgument(value string) (string, error) {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && ((value[0] == '\'' && value[len(value)-1] == '\'') || (value[0] == '"' && value[len(value)-1] == '"')) {
		quote := value[0]
		inner := value[1 : len(value)-1]
		var b strings.Builder
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\\' && i+1 < len(inner) {
				i++
				switch inner[i] {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case '\\', '\'', '"':
					b.WriteByte(inner[i])
				default:
					b.WriteByte(inner[i])
				}
				continue
			}
			if inner[i] == quote {
				return "", errors.New("onclick 字符串包含未转义引号")
			}
			b.WriteByte(inner[i])
		}
		return html.UnescapeString(b.String()), nil
	}
	return html.UnescapeString(value), nil
}

func parseLoadTimeListCall(onclick string) (ScheduleCandidate, error) {
	var result ScheduleCandidate
	match := loadCallRE.FindStringSubmatch(onclick)
	if len(match) != 2 {
		return result, errors.New("没有找到 loadTimeList 调用")
	}
	args, err := splitJSArguments(match[1])
	if err != nil {
		return result, err
	}
	if len(args) < 10 {
		return result, fmt.Errorf("loadTimeList 参数不足：得到 %d 项，预期至少 10 项", len(args))
	}
	values := make([]string, 9)
	for i := 1; i <= 9; i++ {
		values[i-1], err = unquoteJSArgument(args[i])
		if err != nil {
			return result, fmt.Errorf("解析 loadTimeList 第 %d 项参数：%w", i+1, err)
		}
	}
	result = ScheduleCandidate{
		HospName: values[0], DepartName: values[1], DoctorName: values[2],
		WorkType: values[3], WorkDate: values[4], ClinicFee: values[5],
		RegisterFee: values[6], ExpertFee: values[7], Remark: values[8],
	}
	if result.HospName == "" || result.DoctorName == "" || result.WorkDate == "" {
		return ScheduleCandidate{}, errors.New("loadTimeList 调用缺少医院、医生或日期")
	}
	if result.WorkType != "上午" && result.WorkType != "下午" {
		return ScheduleCandidate{}, fmt.Errorf("未知时段：%q", result.WorkType)
	}
	if _, err := time.ParseInLocation("2006/01/02", result.WorkDate, chinaLocation()); err != nil {
		return ScheduleCandidate{}, fmt.Errorf("排班日期无效：%q", result.WorkDate)
	}
	return result, nil
}

func parseSchedulePage(body string, task Task) ([]ScheduleCandidate, int, error) {
	if strings.Contains(body, "请重新登录") || strings.Contains(body, "无效操作") {
		return nil, 0, errSessionExpired
	}
	if !pipetableRE.MatchString(body) {
		return nil, 0, errUnexpectedBody
	}
	totalPages := 1
	if m := totalPagesRE.FindStringSubmatch(body); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 && n <= 100 {
			totalPages = n
		}
	}
	candidates := make([]ScheduleCandidate, 0)
	seen := make(map[string]bool)
	for _, tag := range inputTagRE.FindAllString(body, -1) {
		onclick := htmlAttribute(tag, "onclick")
		if onclick == "" || !strings.Contains(strings.ToLower(onclick), "loadtimelist") {
			continue
		}
		candidate, err := parseLoadTimeListCall(onclick)
		if err != nil {
			return nil, totalPages, fmt.Errorf("解析排班按钮失败：%w", err)
		}
		if candidate.HospName != task.HospName || candidate.DoctorName != task.DoctorName {
			continue
		}
		if task.DepartName != "" && candidate.DepartName != task.DepartName {
			continue
		}
		key := strings.Join([]string{candidate.HospName, candidate.DepartName, candidate.DoctorName, candidate.WorkDate, candidate.WorkType}, "|")
		if seen[key] {
			continue
		}
		seen[key] = true
		candidates = append(candidates, candidate)
	}
	return candidates, totalPages, nil
}

func (a *App) querySchedulePage(cookie string, task Task, weekth, pageNum int) ([]ScheduleCandidate, int, error) {
	form := url.Values{}
	form.Set("docName", task.DoctorName)
	form.Set("deptName", task.ScheduleDeptQuery)
	form.Set("hospName", task.HospName)
	form.Set("regType", strconv.Itoa(task.RegType))
	form.Set("weekth", strconv.Itoa(weekth))
	form.Set("page.pageNum", strconv.Itoa(pageNum))

	a.mu.RLock()
	endpoint := a.cfg.ScheduleEndpoint
	a.mu.RUnlock()
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, err
	}
	target, _ := url.Parse(endpoint)
	origin := target.Scheme + "://" + target.Host
	req.Header.Set("Accept", "text/html, */*; q=0.01")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	req.Header.Set("Origin", origin)
	req.Header.Set("Referer", origin+"/hrs/step03.action")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/158.0.0.0 Safari/537.36")
	req.Header.Set("Cookie", cookie)
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return nil, 0, err
	}
	if len(body) > maxResponseSize {
		return nil, 0, errors.New("排班页面响应超过 2 MiB")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("排班查询返回 HTTP %d", resp.StatusCode)
	}
	return parseSchedulePage(string(body), task)
}

func normalizeSlotTime(value string) (string, error) {
	match := slotClockRE.FindStringSubmatch(strings.TrimSpace(value))
	if len(match) < 3 {
		return "", fmt.Errorf("排班时间格式无法识别：%q", value)
	}
	hour, err := strconv.Atoi(match[1])
	if err != nil || hour > 23 {
		return "", fmt.Errorf("排班小时无效：%q", value)
	}
	minute, err := strconv.Atoi(match[2])
	if err != nil || minute > 59 {
		return "", fmt.Errorf("排班分钟无效：%q", value)
	}
	return fmt.Sprintf("%02d:%02d", hour, minute), nil
}

// extractVisibleHTMLText provides a generic fallback for HTML responses whose
// layout is unknown. It strips scripts, styles, comments, and markup; decodes
// HTML entities; and returns visible text without hard-coded status keywords.
func extractVisibleHTMLText(body string) string {
	body = htmlScriptStyleRE.ReplaceAllString(body, " ")
	body = htmlCommentRE.ReplaceAllString(body, " ")
	body = htmlTagRE.ReplaceAllString(body, " ")
	body = html.UnescapeString(body)
	text := strings.Join(strings.Fields(body), " ")
	runes := []rune(text)
	if len(runes) > maxNoticeRunes {
		text = string(runes[:maxNoticeRunes]) + "……（页面文字过长，已截断）"
	}
	return text
}

func websiteNoticeSlot(body string, candidate ScheduleCandidate) ([]AvailableSlot, int, bool) {
	visibleText := extractVisibleHTMLText(body)
	if visibleText == "" {
		return nil, 0, false
	}
	key := strings.Join([]string{
		candidate.HospName, candidate.DepartName, candidate.DoctorName,
		candidate.WorkDate, candidate.WorkType, "website-notice",
	}, "|")
	return []AvailableSlot{{
		Key: key, HospName: candidate.HospName, DepartName: candidate.DepartName,
		DoctorName: candidate.DoctorName, WorkDate: candidate.WorkDate,
		WorkType: candidate.WorkType, Status: "网站提示：" + visibleText,
	}}, 1, true
}

func parseSlots(body string, candidate ScheduleCandidate) ([]AvailableSlot, int, error) {
	if strings.Contains(body, "请重新登录") || strings.Contains(body, "无效操作") {
		return nil, 0, errSessionExpired
	}
	if !strings.Contains(body, "tc_box") {
		if slots, count, ok := websiteNoticeSlot(body, candidate); ok {
			return slots, count, nil
		}
		return nil, 0, errUnexpectedBody
	}
	matches := upMessageRE.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		if slots, count, ok := websiteNoticeSlot(body, candidate); ok {
			return slots, count, nil
		}
		return nil, 0, errUnexpectedBody
	}
	slots := make([]AvailableSlot, 0, len(matches))
	for _, m := range matches {
		totalNum, err1 := strconv.Atoi(m[3])
		num, err2 := strconv.Atoi(m[4])
		if err1 != nil || err2 != nil || totalNum < 0 || num < 0 {
			return nil, 0, fmt.Errorf("排班人数数据异常：totalNum=%q num=%q", m[3], m[4])
		}
		startTime, err := normalizeSlotTime(m[1])
		if err != nil {
			return nil, 0, err
		}
		endTime, err := normalizeSlotTime(m[2])
		if err != nil {
			return nil, 0, err
		}
		available := num < totalNum
		key := strings.Join([]string{candidate.HospName, candidate.DepartName, candidate.DoctorName, candidate.WorkDate, candidate.WorkType, startTime, endTime}, "|")
		slots = append(slots, AvailableSlot{
			Key: key, HospName: candidate.HospName, DepartName: candidate.DepartName, DoctorName: candidate.DoctorName,
			WorkDate: candidate.WorkDate, WorkType: candidate.WorkType, StartTime: startTime, EndTime: endTime,
			Booked: num, Total: totalNum, Remain: totalNum - num, Available: available,
		})
	}
	return slots, len(matches), nil
}

func (a *App) querySlots(cookie string, candidate ScheduleCandidate) ([]AvailableSlot, int, error) {
	form := url.Values{}
	form.Set("t", "0")
	form.Set("methodType", "0")
	form.Set("hospName", candidate.HospName)
	form.Set("doctorName", candidate.DoctorName)
	form.Set("departName", candidate.DepartName)
	form.Set("workType", candidate.WorkType)
	form.Set("workDate", candidate.WorkDate)
	form.Set("clinicFee", candidate.ClinicFee)
	form.Set("registerFee", candidate.RegisterFee)
	form.Set("expertFee", candidate.ExpertFee)
	form.Set("remark", candidate.Remark)

	a.mu.RLock()
	endpoint := a.cfg.Endpoint
	a.mu.RUnlock()
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "text/html, */*; q=0.01")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	target, _ := url.Parse(endpoint)
	origin := target.Scheme + "://" + target.Host
	req.Header.Set("Origin", origin)
	req.Header.Set("Referer", origin+"/hrs/step03.action")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/158.0.0.0 Safari/537.36")
	req.Header.Set("Cookie", cookie)

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return nil, 0, err
	}
	if len(bodyBytes) > maxResponseSize {
		return nil, 0, errors.New("号源明细响应超过 2 MiB，拒绝解析")
	}
	if resp.StatusCode != http.StatusOK {
		cause := fmt.Errorf("号源明细返回 HTTP %d", resp.StatusCode)
		return nil, 0, &SlotResponseError{Cause: cause, Response: limitDiagnosticResponse(string(bodyBytes))}
	}
	slots, count, parseErr := parseSlots(string(bodyBytes), candidate)
	if parseErr != nil {
		return nil, 0, &SlotResponseError{Cause: parseErr, Response: limitDiagnosticResponse(string(bodyBytes))}
	}
	return slots, count, nil
}

func (a *App) runRound(cookie string, tasks []Task, daysAhead, gapMs int) (map[string]AvailableSlot, int, []ScanWarning, error) {
	current := make(map[string]AvailableSlot)
	requestCount := 0
	warnings := make([]ScanWarning, 0)
	loc := chinaLocation()
	now := time.Now().In(loc)
	startDate := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	endDate := startDate.AddDate(0, 0, daysAhead)

	for _, task := range tasks {
		weekCount := (daysAhead + 6) / 7
		if weekCount < 1 {
			weekCount = 1
		}
		for weekOffset := 0; weekOffset < weekCount; weekOffset++ {
			weekth := 1 + weekOffset
			for pageNum := 1; pageNum <= 100; pageNum++ {
				candidates, totalPages, err := a.querySchedulePage(cookie, task, weekth, pageNum)
				requestCount++
				if err != nil {
					return nil, requestCount, warnings, fmt.Errorf("%s / weekth=%d / page=%d: %w", task.DoctorName, weekth, pageNum, err)
				}
				for _, candidate := range candidates {
					d, _ := time.ParseInLocation("2006/01/02", candidate.WorkDate, chinaLocation())
					if d.Before(startDate) || d.After(endDate) {
						continue
					}
					slots, _, slotErr := a.querySlots(cookie, candidate)
					requestCount++
					if slotErr != nil {
						// An expired session invalidates the whole round. Other detail
						// failures are isolated to this candidate so later dates continue.
						if errors.Is(slotErr, errSessionExpired) {
							return nil, requestCount, warnings, fmt.Errorf("%s / %s / %s: %w", candidate.DoctorName, candidate.WorkDate, candidate.WorkType, slotErr)
						}
						warning := ScanWarning{
							Candidate: candidate,
							Message:   slotErr.Error(),
						}
						var responseErr *SlotResponseError
						if errors.As(slotErr, &responseErr) {
							warning.Response = responseErr.Response
						}
						warnings = append(warnings, warning)
					} else {
						for _, slot := range slots {
							current[slot.Key] = slot
						}
					}
					if gapMs > 0 {
						time.Sleep(time.Duration(gapMs) * time.Millisecond)
					}
				}
				if pageNum >= totalPages {
					break
				}
				if gapMs > 0 {
					time.Sleep(time.Duration(gapMs) * time.Millisecond)
				}
			}
			if gapMs > 0 {
				time.Sleep(time.Duration(gapMs) * time.Millisecond)
			}
		}
	}
	return current, requestCount, warnings, nil
}

func (a *App) currentConfig() Config {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg
}

func parseClockMinutes(value string) (int, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(value))
	if err != nil { return 0, errors.New("请使用 HH:MM 格式") }
	return t.Hour()*60 + t.Minute(), nil
}

func isQuietTime(now time.Time, start, end string) bool {
	startMinute, err1 := parseClockMinutes(start)
	endMinute, err2 := parseClockMinutes(end)
	if err1 != nil || err2 != nil || startMinute == endMinute { return false }
	minute := now.Hour()*60 + now.Minute()
	if startMinute < endMinute { return minute >= startMinute && minute < endMinute }
	return minute >= startMinute || minute < endMinute
}

func nextQuietBoundary(now time.Time, start, end string) (time.Time, bool) {
	startMinute, err1 := parseClockMinutes(start)
	endMinute, err2 := parseClockMinutes(end)
	if err1 != nil || err2 != nil || startMinute == endMinute { return time.Time{}, false }
	quiet := isQuietTime(now, start, end)
	target := endMinute
	if !quiet { target = startMinute }
	hour, minute := target/60, target%60
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	candidate := day.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute)
	if quiet && startMinute > endMinute && now.Hour()*60+now.Minute() >= startMinute {
		candidate = candidate.AddDate(0, 0, 1)
	} else if !quiet && !candidate.After(now) {
		candidate = candidate.AddDate(0, 0, 1)
	}
	return candidate, true
}

func randomizedIntervalSeconds(baseSeconds, jitterSeconds, minimumSeconds, maximumSeconds int) int {
	if minimumSeconds < 1 {
		minimumSeconds = 1
	}
	if maximumSeconds < minimumSeconds {
		maximumSeconds = minimumSeconds
	}
	if baseSeconds < minimumSeconds {
		baseSeconds = minimumSeconds
	}
	if baseSeconds > maximumSeconds {
		baseSeconds = maximumSeconds
	}
	if jitterSeconds < 0 {
		jitterSeconds = 0
	}
	minimum := baseSeconds - jitterSeconds
	if minimum < minimumSeconds {
		minimum = minimumSeconds
	}
	maximum := baseSeconds + jitterSeconds
	if maximum > maximumSeconds {
		maximum = maximumSeconds
	}
	if maximum <= minimum {
		return minimum
	}
	return minimum + rand.Intn(maximum-minimum+1)
}

func plannedWait(cfg Config, now time.Time) time.Duration {
	seconds := cfg.IntervalMinSec
	if seconds < 180 { seconds = 300 }
	maximum := cfg.IntervalMaxSec
	if maximum < seconds { maximum = seconds }
	if maximum > seconds { seconds += rand.Intn(maximum-seconds+1) }
	wait := time.Duration(seconds) * time.Second

	if cfg.QuietMode == "off" { return wait }
	quiet := isQuietTime(now, cfg.QuietStart, cfg.QuietEnd)
	boundary, hasBoundary := nextQuietBoundary(now, cfg.QuietStart, cfg.QuietEnd)
	if quiet {
		if cfg.QuietMode == "pause" {
			if hasBoundary { return boundary.Sub(now) }
			return wait
		}
		if cfg.QuietMode == "hourly" && cfg.QuietIntervalSec >= 180 {
			seconds = randomizedIntervalSeconds(cfg.QuietIntervalSec, cfg.QuietJitterSec, 180, 86400)
			wait = time.Duration(seconds) * time.Second
		}
	}
	if hasBoundary {
		until := boundary.Sub(now)
		if until > 0 && until < wait { wait = until }
	}
	return wait
}

func sortedSlotSlice(slots []AvailableSlot) []AvailableSlot {
	out := append([]AvailableSlot(nil), slots...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].WorkDate != out[j].WorkDate { return out[i].WorkDate < out[j].WorkDate }
		if out[i].WorkType != out[j].WorkType {
			if out[i].WorkType == "上午" { return true }
			if out[j].WorkType == "上午" { return false }
			return out[i].WorkType < out[j].WorkType
		}
		return out[i].StartTime < out[j].StartTime
	})
	return out
}

func sortedSlots(slots map[string]AvailableSlot) []AvailableSlot {
	out := make([]AvailableSlot, 0, len(slots))
	for _, slot := range slots { out = append(out, slot) }
	return sortedSlotSlice(out)
}

func countAvailable(slots []AvailableSlot) int {
	count := 0
	for _, slot := range slots { if slot.Available { count++ } }
	return count
}

func countAppointmentSlots(slots []AvailableSlot) int {
	count := 0
	for _, slot := range slots {
		if slot.Status == "" {
			count++
		}
	}
	return count
}

func countWebsiteNotices(slots []AvailableSlot) int {
	count := 0
	for _, slot := range slots {
		if slot.Status != "" {
			count++
		}
	}
	return count
}

func availableMailSubject(slot AvailableSlot) string {
	return fmt.Sprintf("[12320%s有号]%s %s %s %s-%s", slot.DoctorName, slot.HospName, slot.DepartName, slot.WorkDate, slot.StartTime, slot.EndTime)
}

func (a *App) monitor(ctx context.Context) {
	known := make(map[string]bool)
	knownCandidates := make(map[string]string)
	baselineSet := false
	consecutiveErrors := 0
	netAlertSent := false
	for {
		if !baselineSet {
			a.mu.RLock()
			initialSlots := append([]AvailableSlot(nil), a.lastSlots...)
			a.mu.RUnlock()
			if len(initialSlots) > 0 {
				for _, slot := range initialSlots {
					if slot.Available {
						known[slot.Key] = true
						knownCandidates[slot.Key] = slotCandidateKey(slot)
					}
				}
				baselineSet = true
			}
		}
		a.mu.RLock()
		paused := a.paused
		cookie := a.cfg.Cookie
		tasks := append([]Task(nil), a.cfg.Tasks...)
		daysAhead, gap := a.cfg.DaysAhead, a.cfg.RequestGapMs
		cookieTime := a.cookieUpdatedAt
		smtpCfg, barkURL := a.cfg.SMTP, a.cfg.BarkURL
		a.mu.RUnlock()

		if paused || cookie == "" || len(tasks) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-a.wakeCh:
				continue
			}
		}

		cfgForSchedule := a.currentConfig()
		nowForSchedule := time.Now().In(chinaLocation())
		if cfgForSchedule.QuietMode == "pause" && isQuietTime(nowForSchedule, cfgForSchedule.QuietStart, cfgForSchedule.QuietEnd) {
			waitUntilMorning := plannedWait(cfgForSchedule, nowForSchedule)
			boundary, ok := nextQuietBoundary(nowForSchedule, cfgForSchedule.QuietStart, cfgForSchedule.QuietEnd)
			if ok { waitUntilMorning = boundary.Sub(nowForSchedule) }
			a.mu.Lock()
			a.status = "夜间暂停巡检，等待恢复时间"
			a.mu.Unlock()
			timer := time.NewTimer(waitUntilMorning)
			select {
			case <-ctx.Done():
				if !timer.Stop() { select { case <-timer.C: default: } }
				return
			case <-a.wakeCh:
				if !timer.Stop() { select { case <-timer.C: default: } }
			case <-timer.C:
			}
			continue
		}

		a.scanMu.Lock()
		current, scanned, warnings, err := a.runRound(cookie, tasks, daysAhead, gap)
		a.scanMu.Unlock()
		a.mu.RLock()
		currentCookie := a.cfg.Cookie
		pausedDuringRound := a.paused
		a.mu.RUnlock()
		if currentCookie != cookie {
			a.addLog("巡检期间 Cookie 已更新，丢弃旧会话结果并使用新 Cookie")
			continue
		}
		if pausedDuringRound && !errors.Is(err, errSessionExpired) {
			a.addLog("巡检期间收到暂停指令，本轮结果已丢弃")
			continue
		}
		if errors.Is(err, errSessionExpired) {
			lived := "未知（无法确认真实登录时间）"
			if !cookieTime.IsZero() {
				lived = time.Since(cookieTime).Truncate(time.Second).String() + "（从导入到失效的观察时长，并非服务端真实 Session 年龄）"
			}
			a.mu.Lock()
			a.paused = true
			a.status = "会话失效，已暂停；请重新登录并更新 Cookie"
			a.lastCheckAt = time.Now()
			a.lastSummary = "服务端正文命中“无效操作/请重新登录”"
			a.mu.Unlock()
			a.addLog("检测到会话失效，监控已暂停；Cookie 导入后观察时长：%s", lived)
			a.notify(smtpCfg, barkURL, "【苏州12320】登录状态失效", "监控已自动暂停，未继续请求。\n观察时长："+lived+"\n请在本机重新登录 12320，然后复制任意同域请求的 Cookie/cURL，在本机面板更新。\n面板地址：http://"+defaultWebAddr)
			continue
		}
		if err != nil {
			consecutiveErrors++
			a.mu.Lock()
			a.status = "巡检异常；未更新号源基线"
			a.lastCheckAt = time.Now()
			a.lastSummary = err.Error()
			a.mu.Unlock()
			a.addLog("巡检失败（本轮已完成 %d 次接口请求），本轮不用于判断有号/无号：%v", scanned, err)
			if consecutiveErrors >= 3 && !netAlertSent {
				a.notify(smtpCfg, barkURL, "【苏州12320】监控连续异常", "连续 3 轮巡检未能完整完成，已停止更新号源判断，避免把网络/页面异常误报为无号。\n最近错误："+err.Error())
				netAlertSent = true
			}
		} else {
			consecutiveErrors = 0
			netAlertSent = false
			a.mu.RLock()
			manualBaseline := a.lastSlotsManual
			manualKeys := make(map[string]bool)
			if manualBaseline {
				for _, previous := range a.lastSlots { if previous.Available { manualKeys[previous.Key] = true } }
			}
			a.mu.RUnlock()
			newSlots := make([]AvailableSlot, 0)
			knownNow := make(map[string]bool)
			knownCandidatesNow := make(map[string]string)
			unverifiedCandidates := make(map[string]bool)
			for _, warning := range warnings {
				unverifiedCandidates[scheduleCandidateKey(warning.Candidate)] = true
			}
			availableCount := 0
			for key, slot := range current {
				if slot.Available {
					availableCount++
					knownNow[key] = true
					knownCandidatesNow[key] = slotCandidateKey(slot)
					if (!baselineSet || !known[key]) && !manualKeys[key] { newSlots = append(newSlots, slot) }
				}
			}
			// Preserve the previous availability baseline for candidates skipped
			// this round; otherwise a temporary unknown response could create a
			// false "new slot" alert when that candidate becomes readable again.
			for key := range known {
				candidateKey := knownCandidates[key]
				if unverifiedCandidates[candidateKey] {
					knownNow[key] = true
					knownCandidatesNow[key] = candidateKey
				}
			}
			known = knownNow
			knownCandidates = knownCandidatesNow
			baselineSet = true
			allSlots := sortedSlots(current)
			summary := fmt.Sprintf("已完成 %d 次接口请求，查询到 %d 个时段，可预约 %d 个", scanned, countAppointmentSlots(allSlots), availableCount)
			if noticeCount := countWebsiteNotices(allSlots); noticeCount > 0 {
				summary += fmt.Sprintf("；另有 %d 条网站提示", noticeCount)
			}
			if len(warnings) > 0 {
				summary += fmt.Sprintf("；另有 %d 个时段未核实，已跳过", len(warnings))
			}
			status := "运行中"
			if len(warnings) > 0 {
				status = "部分完成（有时段未核实）"
				a.addLog("本轮存在未核实时段；已跳过并继续查询其他日期。\n%s", formatScanWarnings(warnings))
			}
			a.mu.Lock()
			a.status = status
			a.lastCheckAt = time.Now()
			a.lastSummary = summary
			a.lastSlots = allSlots
			a.lastSlotsManual = false
			a.mu.Unlock()
			if len(newSlots) > 0 {
				newSlots = sortedSlotSlice(newSlots)
				a.addLog("发现 %d 个新开放时段", len(newSlots))
				notificationBody := formatSlots(newSlots)
				if len(warnings) > 0 {
					notificationBody += "\n\n" + formatScanWarnings(warnings)
				}
				a.notify(smtpCfg, barkURL, availableMailSubject(newSlots[0]), notificationBody)
			} else if len(warnings) > 0 {
				a.addLog("巡检部分完成：%s；本轮不宣称无新增号源", summary)
			} else {
				a.addLog("巡检完成：%s；无新增号源", summary)
			}
		}

		wait := plannedWait(a.currentConfig(), time.Now().In(chinaLocation()))
		if wait < time.Second { wait = time.Second }
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-a.wakeCh:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
	}
}

func formatSlots(slots []AvailableSlot) string {
	var b strings.Builder
	slots = sortedSlotSlice(slots)
	fmt.Fprintf(&b, "苏州 12320 排班巡检结果\n共查询到 %d 个时段，可预约 %d 个。\n\n", countAppointmentSlots(slots), countAvailable(slots))
	for _, slot := range slots {
		if slot.Status != "" {
			fmt.Fprintf(&b, "%s %s  %s\n", slot.WorkDate, slot.WorkType, slot.Status)
			continue
		}
		state := "已满"
		if slot.Available { state = fmt.Sprintf("有号（余 %d）", slot.Remain) }
		fmt.Fprintf(&b, "%s %s %s-%s  %d/%d  %s\n", slot.WorkDate, slot.WorkType, slot.StartTime, slot.EndTime, slot.Booked, slot.Total, state)
	}
	if countAppointmentSlots(slots) == 0 { b.WriteString("没有查询到可展示的预约时段。\n") }
	if len(slots) > 0 {
		fmt.Fprintf(&b, "\n医院：%s\n科室：%s\n医生：%s\n", slots[0].HospName, slots[0].DepartName, slots[0].DoctorName)
	}
	b.WriteString("官方预约入口：" + appointmentURL + "\n本程序只监控和提醒，不会自动提交预约。")
	return b.String()
}

func (a *App) notify(smtpCfg SMTPConfig, barkURL, subject, body string) {
	if smtpCfg.Enabled {
		if err := sendEmail(smtpCfg, subject, body); err != nil {
			a.addLog("QQ 邮箱发送失败：%v", err)
		} else {
			a.addLog("提醒邮件已发送：%s", subject)
		}
	}
	if barkURL != "" {
		payload, _ := json.Marshal(map[string]string{"title": subject, "body": body, "sound": "alarm"})
		client := &http.Client{Timeout: 8 * time.Second}
		resp, err := client.Post(barkURL, "application/json", bytes.NewReader(payload))
		if err != nil {
			a.addLog("Bark 推送失败：%v", err)
			return
		}
		_ = resp.Body.Close()
	}
}

func sendEmail(cfg SMTPConfig, subject, body string) error {
	if !cfg.Enabled || cfg.Username == "" || cfg.AuthCode == "" || len(cfg.To) == 0 {
		return errors.New("QQ 邮箱配置不完整")
	}
	if strings.ContainsAny(cfg.Username+subject, "\r\n") {
		return errors.New("邮件头包含非法换行符")
	}
	from, err := mail.ParseAddress(cfg.Username)
	if err != nil {
		return fmt.Errorf("发件邮箱地址无效: %w", err)
	}
	for _, recipient := range cfg.To {
		if strings.ContainsAny(recipient, "\r\n") {
			return errors.New("收件邮箱包含非法换行符")
		}
		if _, err := mail.ParseAddress(recipient); err != nil {
			return fmt.Errorf("收件邮箱地址无效: %w", err)
		}
	}
	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	encodedSubject := "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(subject)) + "?="
	var msg bytes.Buffer
	fmt.Fprintf(&msg, "From: %s\r\n", from.Address)
	fmt.Fprintf(&msg, "To: %s\r\n", strings.Join(cfg.To, ","))
	fmt.Fprintf(&msg, "Subject: %s\r\n", encodedSubject)
	msg.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n")
	msg.WriteString(body)
	auth := smtp.PlainAuth("", cfg.Username, cfg.AuthCode, cfg.Host)
	if cfg.Port == 465 {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", addr, &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12})
		if err != nil {
			return err
		}
		defer conn.Close()
		c, err := smtp.NewClient(conn, cfg.Host)
		if err != nil {
			return err
		}
		defer c.Close()
		if err := c.Auth(auth); err != nil {
			return err
		}
		if err := c.Mail(from.Address); err != nil {
			return err
		}
		for _, recipient := range cfg.To {
			to, _ := mail.ParseAddress(recipient)
			if err := c.Rcpt(to.Address); err != nil {
				return err
			}
		}
		w, err := c.Data()
		if err != nil {
			return err
		}
		if _, err := w.Write(msg.Bytes()); err != nil {
			return err
		}
		return w.Close()
	}
	return smtp.SendMail(addr, auth, from.Address, cfg.To, msg.Bytes())
}

func splitRecipients(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' || r == '\n' || r == '\r' })
	out := make([]string, 0, len(parts))
	for _, part := range parts { if part = strings.TrimSpace(part); part != "" { out = append(out, part) } }
	return out
}

func (a *App) replaceConfig(update func(*Config) error) error {
	a.configMu.Lock()
	defer a.configMu.Unlock()
	a.mu.RLock()
	cfgCopy := a.cfg
	a.mu.RUnlock()
	if err := update(&cfgCopy); err != nil { return err }
	applyDefaults(&cfgCopy)
	if err := validateConfig(cfgCopy); err != nil { return err }
	if err := saveConfig(a.cfgPath, cfgCopy); err != nil { return fmt.Errorf("保存设置失败：%w", err) }
	a.mu.Lock()
	a.cfg = cfgCopy
	a.mu.Unlock()
	return nil
}

func (a *App) updateTask(task Task) error {
	a.mu.RLock()
	manuallyPaused := a.paused && a.status == "已手动暂停"
	a.mu.RUnlock()
	err := a.replaceConfig(func(cfg *Config) error {
		if strings.TrimSpace(task.HospName) == "" || strings.TrimSpace(task.DepartName) == "" || strings.TrimSpace(task.DoctorName) == "" {
			return errors.New("医院、科室、医生都要填写")
		}
		cfg.Tasks = []Task{task}
		return nil
	})
	if err == nil {
		a.mu.Lock()
		if !manuallyPaused {
			a.paused = strings.TrimSpace(a.cfg.Cookie) == ""
			if a.paused { a.status = "等待导入登录 Cookie" } else { a.status = "监控任务已保存" }
		}
		a.mu.Unlock()
	}
	return err
}

func (a *App) updateSMTP(values url.Values) error {
	return a.replaceConfig(func(cfg *Config) error {
		from := strings.TrimSpace(values.Get("from"))
		to := splitRecipients(values.Get("to"))
		authCode := strings.TrimSpace(values.Get("auth_code"))
		if from == "" { return errors.New("请填写发件人邮箱") }
		if _, err := mail.ParseAddress(from); err != nil { return fmt.Errorf("发件人邮箱格式不正确：%w", err) }
		if len(to) == 0 { return errors.New("请填写收件人邮箱") }
		for _, address := range to {
			if _, err := mail.ParseAddress(address); err != nil { return fmt.Errorf("收件人邮箱格式不正确：%s", address) }
		}
		if authCode != "" { cfg.SMTP.AuthCode = authCode }
		if cfg.SMTP.AuthCode == "" { return errors.New("请填写 QQ 邮箱 SMTP 授权码") }
		cfg.SMTP.Username, cfg.SMTP.To, cfg.SMTP.Enabled = from, to, true
		if cfg.SMTP.Host == "" { cfg.SMTP.Host = "smtp.qq.com" }
		if cfg.SMTP.Port == 0 { cfg.SMTP.Port = 465 }
		return nil
	})
}

func (a *App) updateSchedule(values url.Values) error {
	err := a.replaceConfig(func(cfg *Config) error {
		minMinutes, err := strconv.Atoi(values.Get("day_min_minutes"))
		if err != nil { return errors.New("白天间隔请填写分钟数") }
		maxMinutes, err := strconv.Atoi(values.Get("day_max_minutes"))
		if err != nil { return errors.New("白天最大间隔请填写分钟数") }
		quietMinutes, err := strconv.Atoi(values.Get("quiet_interval_minutes"))
		if err != nil { return errors.New("夜间间隔请填写分钟数") }
		quietJitterSeconds := cfg.QuietJitterSec
		if raw := strings.TrimSpace(values.Get("quiet_jitter_sec")); raw != "" {
			quietJitterSeconds, err = strconv.Atoi(raw)
			if err != nil { return errors.New("夜间随机浮动范围无效") }
		}
		days, err := strconv.Atoi(values.Get("days_ahead"))
		if err != nil { return errors.New("扫描天数必须是数字") }
		if minMinutes < 3 || maxMinutes < minMinutes || maxMinutes > 1440 { return errors.New("白天间隔需至少 3 分钟，最大间隔不得小于最小间隔且不超过 1440 分钟") }
		if quietMinutes < 3 || quietMinutes > 1440 { return errors.New("夜间间隔需在 3 到 1440 分钟之间") }
		if quietJitterSeconds < 0 || quietJitterSeconds > 600 { return errors.New("夜间随机浮动范围需在固定间隔至 ±10 分钟之间") }
		cfg.IntervalMinSec, cfg.IntervalMaxSec = minMinutes*60, maxMinutes*60
		cfg.QuietIntervalSec = quietMinutes*60
		cfg.QuietJitterSec = quietJitterSeconds
		cfg.QuietMode = values.Get("quiet_mode")
		cfg.QuietStart = strings.TrimSpace(values.Get("quiet_start"))
		cfg.QuietEnd = strings.TrimSpace(values.Get("quiet_end"))
		cfg.DaysAhead = days
		return nil
	})
	if err == nil { a.wake() }
	return err
}

func (a *App) setUIMessage(message string) {
	a.mu.Lock()
	a.uiMessage = message
	a.mu.Unlock()
}

func (a *App) sendTestEmail() error {
	cfg := a.currentConfig()
	cfg.SMTP.Enabled = true
	return sendEmail(cfg.SMTP, "【苏州12320】邮件配置测试", "这是一封苏州12320号源雷达的测试邮件。\n如果收到，说明邮件配置有效。")
}

func (a *App) runManualCheck(values url.Values) string {
	cfg := a.currentConfig()
	hospital, department, doctor := strings.TrimSpace(values.Get("hospital")), strings.TrimSpace(values.Get("department")), strings.TrimSpace(values.Get("doctor"))
	if hospital != "" || department != "" || doctor != "" {
		if err := a.updateTask(Task{HospName:hospital, DepartName:department, DoctorName:doctor, RegType:2, ClinicFee:"0.0", RegisterFee:"0.0", ExpertFee:"0.0"}); err != nil {
			a.setUIMessage(err.Error())
			return err.Error()
		}
		cfg = a.currentConfig()
	}
	if len(cfg.Tasks) == 0 {
		err := "请先填写医院、科室和医生"
		a.setUIMessage(err)
		return err
	}
	if strings.TrimSpace(cfg.Cookie) == "" {
		err := "尚未导入 12320 Cookie，请先粘贴登录请求的 Cookie/cURL"
		a.setUIMessage(err)
		return err
	}

	a.scanMu.Lock()
	current, requestCount, warnings, scanErr := a.runRound(cfg.Cookie, cfg.Tasks, cfg.DaysAhead, cfg.RequestGapMs)
	a.scanMu.Unlock()
	if scanErr != nil {
		message := "手动巡检未完成：" + scanErr.Error()
		a.mu.Lock()
		a.status, a.lastCheckAt, a.lastSummary = "巡检异常", time.Now(), scanErr.Error()
		if errors.Is(scanErr, errSessionExpired) { a.paused, a.status = true, "Cookie 已失效，请重新登录" }
		a.mu.Unlock()
		if cfg.SMTP.Enabled && cfg.SMTP.AuthCode != "" {
			_ = sendEmail(cfg.SMTP, "[12320手动巡检异常]"+cfg.Tasks[0].DoctorName, message+"\n未把查询异常当作无号。")
		}
		a.setUIMessage(message)
		a.addLog("%s", message)
		a.wake()
		return message
	}

	slots := sortedSlots(current)
	available := countAvailable(slots)
	summary := fmt.Sprintf("手动巡检完成：%d 次接口请求，查询到 %d 个时段，其中可预约 %d 个", requestCount, countAppointmentSlots(slots), available)
	if noticeCount := countWebsiteNotices(slots); noticeCount > 0 {
		summary += fmt.Sprintf("；另有 %d 条网站提示", noticeCount)
	}
	status := "手动巡检完成"
	if len(warnings) > 0 {
		summary += fmt.Sprintf("；另有 %d 个时段未核实，已跳过", len(warnings))
		status = "手动巡检部分完成（有时段未核实）"
	}
	a.mu.Lock()
	a.lastSlots, a.lastCheckAt, a.lastSummary = slots, time.Now(), summary
	a.lastSlotsManual = true
	a.status, a.uiMessage = status, summary
	a.mu.Unlock()
	a.addLog("%s", summary)
	if len(warnings) > 0 {
		a.addLog("未核实时段已跳过，服务器原始响应如下：\n%s", formatScanWarnings(warnings))
	}
	a.wake()

	subject := fmt.Sprintf("[12320手动巡检]%s %s %s", cfg.Tasks[0].HospName, cfg.Tasks[0].DepartName, time.Now().In(chinaLocation()).Format("2006/01/02"))
	if available > 0 {
		for _, slot := range slots { if slot.Available { subject = availableMailSubject(slot); break } }
	}
	body := formatSlots(slots)
	if len(warnings) > 0 {
		body = "本次手动巡检部分完成。以下时段未能核实，已跳过，不按无号处理。\n\n" + body + "\n\n" + formatScanWarnings(warnings)
	} else if available == 0 {
		body = "本次手动巡检已完整完成，没有可预约时段。\n\n" + body
	}
	if cfg.SMTP.Enabled && cfg.SMTP.Username != "" && cfg.SMTP.AuthCode != "" && len(cfg.SMTP.To) > 0 {
		if mailErr := sendEmail(cfg.SMTP, subject, body); mailErr != nil {
			a.addLog("手动巡检邮件发送失败：%v", mailErr)
			a.setUIMessage(summary + "；邮件发送失败：" + mailErr.Error())
		} else {
			a.addLog("手动巡检报告已发送")
			a.setUIMessage(summary + "；邮件已发送")
		}
	} else {
		a.addLog("手动巡检完成，但邮件尚未配置")
		a.setUIMessage(summary + "；邮件尚未配置")
	}
	return summary
}

const pageHTML = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="Cache-Control" content="no-store"><title>苏州12320号源雷达</title>
<style>
:root{font-family:system-ui,"Microsoft YaHei",sans-serif;color:#20242b;background:#f4f6f8}body{max-width:980px;margin:24px auto;padding:0 14px}
.card{background:#fff;border:1px solid #e4e7ec;border-radius:12px;padding:18px 20px;margin:0 0 14px;box-shadow:0 2px 8px #1018280a}
h1{font-size:23px;margin:0 0 5px}h2{font-size:18px;margin:0 0 12px}.muted{color:#667085;font-size:13px}.topbar{display:flex;align-items:flex-start;justify-content:space-between;gap:14px}.headertools{display:flex;align-items:center;gap:8px;flex-shrink:0}.versiontag{display:inline-block;padding:5px 9px;border:1px solid #d0d5dd;border-radius:7px;background:#f9fafb;color:#344054;font-size:12px;font-weight:700;white-space:nowrap}.settingsmenu{position:relative}.settingsmenu>summary{list-style:none;cursor:pointer;border:1px solid #cbd2dc;border-radius:8px;padding:7px 11px;font-size:14px;font-weight:600;background:#fff;white-space:nowrap}.settingsmenu>summary::-webkit-details-marker{display:none}.settingspanel{position:absolute;right:0;top:40px;width:min(350px,calc(100vw - 44px));z-index:20;background:#fff;border:1px solid #d0d5dd;border-radius:12px;padding:14px;box-shadow:0 12px 32px #10182824}.settingspanel p{margin:6px 0 8px;line-height:1.5}.settingspanel hr{border:0;border-top:1px solid #eaecf0;margin:14px 0}.settingspanel button{width:100%;margin:6px 0 0}.settingspanel input[type=file]{font-size:12px;padding:8px}.status{display:inline-block;padding:4px 10px;border-radius:20px;background:#eef2f6;font-size:13px;font-weight:600}.ok{background:#e6f4ea;color:#137333}.bad{background:#fce8e6;color:#b3261e}
input,select{box-sizing:border-box;width:100%;padding:10px 11px;border:1px solid #cbd2dc;border-radius:8px;font-size:15px;background:white}
label{display:block;font-size:13px;font-weight:600;margin:9px 0 5px}.grid{display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:10px}.grid.two{grid-template-columns:repeat(2,minmax(0,1fr))}.grid.four{grid-template-columns:repeat(4,minmax(0,1fr))}
button{border:0;border-radius:8px;background:#175cd3;color:white;padding:10px 15px;font-size:14px;cursor:pointer;margin:10px 8px 0 0}button.secondary{background:#475467}button.danger{background:#b42318}
textarea{box-sizing:border-box;width:100%;min-height:110px;resize:vertical;padding:10px;border:1px solid #cbd2dc;border-radius:8px;font:12px ui-monospace,monospace}
.notice{background:#fffaeb;border:1px solid #fedf89;padding:10px 12px;border-radius:8px;color:#854a0e;font-size:13px;line-height:1.6}.message{padding:10px 12px;background:#eef4ff;border-radius:8px;margin:12px 0;color:#1849a9}
.tablewrap{overflow-x:auto}table{width:100%;border-collapse:collapse;font-size:14px}th,td{text-align:left;padding:10px 8px;border-bottom:1px solid #eaecf0;white-space:nowrap}th{color:#667085;font-weight:600}
.full{color:#b42318;font-weight:700}.available{color:#137333;font-weight:700}.actions{display:flex;gap:8px;flex-wrap:wrap}.inline{display:flex;gap:10px;align-items:center}.inline input[type=checkbox]{width:auto}
@media(max-width:680px){.grid,.grid.two,.grid.four{grid-template-columns:1fr 1fr}body{margin:12px auto}.card{padding:15px}}
</style></head><body>
<div class="card">
<div class="topbar"><div><h1>苏州 12320 号源雷达</h1>
<div class="muted">只读排班查询 · 发现有号提醒 · 最终由你在官方页面手动预约</div></div>
<div class="headertools"><span class="versiontag">v{{.Version}}</span><details class="settingsmenu"><summary>⚙ 设置</summary><div class="settingspanel">
<strong>程序更新</strong><p class="muted">当前版本 v{{.Version}}。检查 GitHub 最新版本，有更新时自动下载、校验并重启。</p>
<form method="POST" action="/update/check"><button type="submit">检查更新</button></form>
<hr><strong>上传更新</strong><p class="muted">上传从 GitHub Release 下载的当前设备程序文件。N1 请选择 baya-linux-arm64，Windows 请选择 baya-windows-amd64.exe。</p>
<form method="POST" action="/update/upload" enctype="multipart/form-data"><input type="file" name="update_file" required accept=".exe,.bin,application/octet-stream"><button class="secondary" type="submit">上传更新文件</button></form>
<p class="muted">更新前自动备份当前程序；仅接受与本设备系统和 CPU 架构匹配的二进制文件。</p>
</div></details></div></div>
<p>运行状态：<span class="status {{if .Paused}}bad{{else}}ok{{end}}">{{.Status}}</span>
<span class="muted">　Cookie：{{if .CookieSet}}已导入{{else}}未导入{{end}}　最后查询：{{.LastCheck}}</span></p>
<div class="muted">{{.LastSummary}}</div>
{{if .Message}}<div class="message">{{.Message}}</div>{{end}}
<div class="actions">
<form method="POST" action="/resume"><button class="secondary" type="submit">恢复自动巡检</button></form>
<form method="POST" action="/pause"><button class="danger" type="submit">暂停自动巡检</button></form>
</div>
</div>

<div class="card">
<h2>① 查询医生排班</h2>
<p class="muted">填写医院、科室和医生，点击立即巡检。程序会保存这条监控任务并查询未来设置天数内的全部时段。</p>
<form method="POST" action="/check">
<div class="grid">
<div><label>医院</label><input name="hospital" required value="{{.Hospital}}" placeholder="例如：苏州市华夏口腔医院"></div>
<div><label>科室</label><input name="department" required value="{{.Department}}" placeholder="例如：口腔颌面外科专家门诊"></div>
<div><label>医生</label><input name="doctor" required value="{{.Doctor}}" placeholder="例如：桑磊"></div>
</div>
<button type="submit">立即巡检并显示排班</button>
</form>
<h2 style="margin-top:22px">查询结果</h2>
{{if .Slots}}
<div class="muted">共 {{.SlotCount}} 个时段，可预约 {{.AvailableCount}} 个。红色为已满，绿色为有号。</div>
<div class="tablewrap"><table><thead><tr><th>日期</th><th>时段</th><th>时间</th><th>已约/总号</th><th>结果</th></tr></thead><tbody>
{{range .Slots}}<tr><td>{{.WorkDate}}</td><td>{{.WorkType}}</td>{{if .Status}}<td colspan="3">{{.Status}}</td>{{else}}<td>{{.StartTime}}–{{.EndTime}}</td><td>{{.Booked}}/{{.Total}}</td><td>{{if .Available}}<span class="available">有号 · 余 {{.Remain}}</span>{{else}}<span class="full">已满</span>{{end}}</td>{{end}}</tr>{{end}}
</tbody></table></div>
{{else}}<p class="muted">暂无查询结果。填写上方信息并点击“立即巡检”。如果医生未来扫描范围没有排班，结果表为空。</p>{{end}}
</div>

<div class="card">
<h2>② 登录 Cookie</h2>
<p class="muted">Chrome 开发者工具 Network → 目标请求 → Copy as cURL，整段粘贴即可。Cookie 只保存在本机配置中。</p>
<form method="POST" action="/cookie">
<textarea name="raw" required autocomplete="off" spellcheck="false" placeholder="粘贴 Cookie: 请求头或完整 curl 命令"></textarea>
<button type="submit">保存 Cookie</button>
</form>
<div class="muted">Cookie 更新时间：{{.CookieTime}}　导入后观察时长：{{.CookieAge}}</div>
</div>

<div class="card">
<h2>③ 邮件提醒设置</h2>
<p class="muted">QQ 邮箱 SMTP_SSL（smtp.qq.com，端口 465）。授权码不是 QQ 登录密码。</p>
<form method="POST" action="/email">
<div class="grid two">
<div><label>发件人邮箱</label><input name="from" type="email" required value="{{.SMTPFrom}}" placeholder="your@qq.com"></div>
<div><label>收件人邮箱</label><input name="to" required value="{{.SMTPTo}}" placeholder="可填多个，用逗号或分号分隔"></div>
</div>
<label>SMTP 授权码 / KEY</label>
<input name="auth_code" type="password" autocomplete="new-password" placeholder="{{if .MailSaved}}已保存；留空表示不修改{{else}}填写 QQ 邮箱 SMTP 授权码{{end}}">
<div class="muted" style="margin-top:8px">发件服务：smtp.qq.com:465　配置状态：{{if .MailSaved}}已保存{{else}}尚未保存{{end}}（授权码不回显）</div>
<button type="submit">保存邮件设置</button>
</form>
<form method="POST" action="/email-test"><button class="secondary" type="submit">测试发送邮件</button></form>
</div>

<div class="card">
<h2>④ 自动巡检频次</h2>
<form method="POST" action="/settings">
<div class="grid four">
<div><label>白天最短间隔（分钟）</label><input type="number" min="3" max="1440" name="day_min_minutes" value="{{.DayMinMinutes}}"></div>
<div><label>白天最长间隔（分钟）</label><input type="number" min="3" max="1440" name="day_max_minutes" value="{{.DayMaxMinutes}}"></div>
<div><label>扫描未来天数</label><input type="number" min="1" max="60" name="days_ahead" value="{{.DaysAhead}}"></div>
<div><label>夜间模式</label><select name="quiet_mode"><option value="hourly" {{if eq .QuietMode "hourly"}}selected{{end}}>夜间低频巡检</option><option value="pause" {{if eq .QuietMode "pause"}}selected{{end}}>夜间暂停巡检</option><option value="off" {{if eq .QuietMode "off"}}selected{{end}}>全天按白天频次</option></select></div>
</div>
<div class="grid four">
<div><label>夜间开始</label><input type="time" name="quiet_start" value="{{.QuietStart}}"></div>
<div><label>夜间结束</label><input type="time" name="quiet_end" value="{{.QuietEnd}}"></div>
<div><label>夜间巡检间隔（分钟）</label><input type="number" min="3" max="1440" name="quiet_interval_minutes" value="{{.QuietIntervalMinutes}}"></div>
<div><label>夜间随机浮动范围</label><select name="quiet_jitter_sec">
<option value="0" {{if eq .QuietJitterSec 0}}selected{{end}}>固定间隔（不随机）</option>
<option value="60" {{if eq .QuietJitterSec 60}}selected{{end}}>±1 分钟（总范围 2 分钟）</option>
<option value="150" {{if eq .QuietJitterSec 150}}selected{{end}}>±2.5 分钟（总范围 5 分钟）</option>
<option value="300" {{if eq .QuietJitterSec 300}}selected{{end}}>±5 分钟（总范围 10 分钟）</option>
<option value="600" {{if eq .QuietJitterSec 600}}selected{{end}}>±10 分钟（总范围 20 分钟）</option>
</select></div>
<div><label>请求间隔</label><input type="text" value="1.2 秒（默认）" disabled></div>
</div>
<p class="muted">白天继续随机 5–7 分钟；夜间按所选基准间隔随机浮动。例如 15 分钟 + ±2.5 分钟，即每轮等待 12.5–17.5 分钟。夜间暂停模式会在结束时间自动恢复。</p>
<button type="submit">保存巡检计划</button>
</form>
</div>

<div class="notice">注意：苏州 12320 当前接口使用 HTTP，Cookie 在到服务器途中不加密；只在可信网络使用。管理面板监听 0.0.0.0:12320 且没有登录认证，请勿暴露到公网。本程序只读排班并提醒，不会自动挂号。</div>
<div class="card"><h2>最近日志</h2><pre>{{.LogsText}}</pre></div>
</body></html>`

type dashboardData struct {
	Version string
	Paused bool
	Status string
	CookieSet bool
	CookieTime string
	CookieAge string
	LastCheck string
	LastSummary string
	Message string
	Hospital string
	Department string
	Doctor string
	Slots []AvailableSlot
	SlotCount int
	AvailableCount int
	SMTPFrom string
	SMTPTo string
	MailSaved bool
	DayMinMinutes int
	DayMaxMinutes int
	DaysAhead int
	QuietMode string
	QuietStart string
	QuietEnd string
	QuietIntervalMinutes int
	QuietJitterSec int
	LogsText string
}

func (a *App) webHandler() (http.Handler, error) {
	tmpl, err := template.New("index").Parse(pageHTML)
	if err != nil { return nil, err }
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		cfg := a.currentConfig()
		a.mu.RLock()
		logsCopy := append([]string(nil), a.logs...)
		message := a.uiMessage
		slots := append([]AvailableSlot(nil), a.lastSlots...)
		paused, status, lastSummary, lastCheck := a.paused, a.status, a.lastSummary, a.lastCheckAt
		cookieTime := a.cookieUpdatedAt
		a.mu.RUnlock()
		logs := make([]string, len(logsCopy))
		for i := range logsCopy { logs[len(logsCopy)-1-i] = logsCopy[i] }
		task := Task{}
		if len(cfg.Tasks) > 0 { task = cfg.Tasks[0] }
		cookieUpdated, cookieAge := "未知/旧配置", "未知"
		if !cookieTime.IsZero() {
			cookieUpdated = formatChinaTime(cookieTime, "2006-01-02 15:04:05")
			cookieAge = time.Since(cookieTime).Truncate(time.Second).String()
		}
		lastCheckText := "尚未巡检"
		if !lastCheck.IsZero() { lastCheckText = formatChinaTime(lastCheck, "2006-01-02 15:04:05") }
		data := dashboardData{
			Version: appVersion, Paused: paused, Status: status, CookieSet: strings.TrimSpace(cfg.Cookie) != "",
			CookieTime: cookieUpdated, CookieAge: cookieAge, LastCheck: lastCheckText, LastSummary: lastSummary, Message: message,
			Hospital: task.HospName, Department: task.DepartName, Doctor: task.DoctorName,
			Slots: slots, SlotCount: countAppointmentSlots(slots), AvailableCount: countAvailable(slots),
			SMTPFrom: cfg.SMTP.Username, SMTPTo: strings.Join(cfg.SMTP.To, ", "),
			MailSaved: cfg.SMTP.Enabled && cfg.SMTP.Username != "" && cfg.SMTP.AuthCode != "" && len(cfg.SMTP.To) > 0,
			DayMinMinutes: cfg.IntervalMinSec/60, DayMaxMinutes: cfg.IntervalMaxSec/60, DaysAhead: cfg.DaysAhead,
			QuietMode: cfg.QuietMode, QuietStart: cfg.QuietStart, QuietEnd: cfg.QuietEnd, QuietIntervalMinutes: cfg.QuietIntervalSec/60,
			QuietJitterSec: cfg.QuietJitterSec,
			LogsText: strings.Join(logs, "\n"),
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		setSecurityHeaders(w)
		_ = tmpl.Execute(w, data)
	})
	mux.HandleFunc("/update/check", a.handleUpdateCheck)
	mux.HandleFunc("/update/upload", a.handleUpdateUpload)
	mux.HandleFunc("/cookie", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil { http.Error(w, "表单无效", http.StatusBadRequest); return }
		if err := a.updateCookie(r.FormValue("raw")); err != nil { a.setUIMessage(err.Error()) } else { a.setUIMessage("Cookie 已保存；监控将按计划运行") }
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("/check", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		a.runManualCheck(r.Form)
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("/email", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil { a.setUIMessage("邮件设置表单无效") } else if err := a.updateSMTP(r.Form); err != nil { a.setUIMessage(err.Error()) } else { a.setUIMessage("邮件配置已保存；授权码不会在页面显示") }
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("/email-test", func(w http.ResponseWriter, r *http.Request) {
		if err := a.sendTestEmail(); err != nil { a.setUIMessage("测试邮件发送失败：" + err.Error()) } else { a.setUIMessage("测试邮件发送成功，请检查收件箱") }
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("/settings", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil { a.setUIMessage("巡检计划表单无效") } else if err := a.updateSchedule(r.Form); err != nil { a.setUIMessage(err.Error()) } else { a.setUIMessage("巡检计划已保存") }
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("/pause", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.paused, a.status = true, "已手动暂停"
		a.uiMessage = "自动巡检已暂停；手动巡检仍可使用"
		a.mu.Unlock()
		a.addLog("用户手动暂停自动巡检")
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("/resume", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.paused = strings.TrimSpace(a.cfg.Cookie) == "" || len(a.cfg.Tasks) == 0
		if a.paused { a.status = "请先设置任务并导入 Cookie" } else { a.status = "自动巡检已恢复" }
		a.uiMessage = a.status
		a.mu.Unlock()
		a.wake()
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	return mux, nil
}

func (a *App) startWeb() error {
	handler, err := a.webHandler()
	if err != nil { return err }
	a.addLog("管理面板已启动，监听地址：%s（不限制来源 IP、Origin 或请求方法）", a.cfg.WebAddr)
	server := &http.Server{Addr: a.cfg.WebAddr, Handler: handler,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 5 * time.Minute,
		WriteTimeout: 5 * time.Minute, IdleTimeout: 60 * time.Second}
	return server.ListenAndServe()
}

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
}

func main() {
	cfgPath := "config.json"
	if len(os.Args) > 1 {
		cfgPath = os.Args[1]
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		log.Fatalf("配置错误：%v", err)
	}
	app := newApp(cfgPath, cfg)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go app.monitor(ctx)
	go func() {
		if err := app.startWeb(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			app.addLog("管理面板启动失败：%v", err)
			log.Printf("管理面板启动失败：%v", err)
			stop()
		}
	}()
	app.addLog("程序启动；如首次使用，请编辑 config.json 配置 tasks 和 QQ 邮箱")
	<-ctx.Done()
	app.addLog("程序收到退出信号")
}
