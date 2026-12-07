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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultWebAddr  = "127.0.0.1:12320"
	defaultEndpoint = "http://www.jssz12320.cn/hrs/register_loadTimeList"
	defaultScheduleEndpoint = "http://www.jssz12320.cn/hrs/load_doc_schedule"
	appointmentURL  = "http://www.jssz12320.cn/hrs/step01"
	maxResponseSize = 2 << 20
)

var (
	errSessionExpired = errors.New("会话已失效：服务端要求重新登录")
	errUnexpectedBody = errors.New("响应结构无法识别；本轮结果作废，不按无号处理")
	curlHeaderRE      = regexp.MustCompile(`(?is)(?:-H|--header)\s+(?:"([^"]*)"|'([^']*)'|([^\s]+))`)
	curlCookieRE      = regexp.MustCompile(`(?is)(?:-b|--cookie)\s+(?:"([^"]*)"|'([^']*)'|([^\s]+))`)
)

type Config struct {
	WebAddr           string     `json:"web_addr"`
	AllowLAN          bool       `json:"allow_lan"`
	Endpoint          string     `json:"endpoint"`
	ScheduleEndpoint  string     `json:"schedule_endpoint"`
	AllowInsecureHTTP bool       `json:"allow_insecure_http"`
	Cookie            string     `json:"cookie"`
	CookieUpdated     string     `json:"cookie_updated_at,omitempty"`
	IntervalMinSec    int        `json:"interval_min_sec"`
	IntervalMaxSec    int        `json:"interval_max_sec"`
	RequestGapMs      int        `json:"request_gap_ms"`
	DaysAhead         int        `json:"days_ahead"`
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
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("解析配置失败: %w", err)
	}
	applyDefaults(&cfg)
	if err := validateConfig(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func applyDefaults(cfg *Config) {
	// Migrate the previous default panel port without overriding custom binds.
	if cfg.WebAddr == "127.0.0.1:8080" {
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
	if !isAllowedListenAddr(cfg.WebAddr, cfg.AllowLAN) {
		return fmt.Errorf("web_addr 不被允许；本机模式使用 %s，局域网模式请设置 allow_lan=true 并绑定 0.0.0.0 或私有局域网 IP", defaultWebAddr)
	}
	if err := validate12320Endpoint(cfg.ScheduleEndpoint, "/hrs/load_doc_schedule"); err != nil {
		return fmt.Errorf("schedule_endpoint: %w", err)
	}
	if err := validate12320Endpoint(cfg.Endpoint, "/hrs/register_loadTimeList"); err != nil {
		return fmt.Errorf("endpoint: %w", err)
	}
	scheduleURL, _ := url.Parse(cfg.ScheduleEndpoint)
	detailURL, _ := url.Parse(cfg.Endpoint)
	if (scheduleURL.Scheme == "http" || detailURL.Scheme == "http") && !cfg.AllowInsecureHTTP && (cfg.Cookie != "" || len(cfg.Tasks) > 0) {
		return errors.New("当前接口使用 HTTP，Cookie 会明文传输；确认网站没有 HTTPS 接口并接受风险后，在 config.json 中显式设置 allow_insecure_http=true")
	}
	if cfg.IntervalMinSec < 180 || cfg.IntervalMaxSec < cfg.IntervalMinSec || cfg.RequestGapMs < 1000 {
		return errors.New("轮询间隔至少 180 秒，请求间隔至少 1000 毫秒")
	}
	if cfg.DaysAhead < 1 || cfg.DaysAhead > 60 {
		return errors.New("days_ahead 必须在 1 到 60 之间")
	}
	for i, task := range cfg.Tasks {
		if strings.TrimSpace(task.HospName) == "" || strings.TrimSpace(task.DepartName) == "" || strings.TrimSpace(task.DoctorName) == "" {
			return fmt.Errorf("tasks[%d] 缺少医院、科室或医生名称", i)
		}
	}
	return nil
}

func splitHostPortOrHost(raw string) (string, string) {
	if host, port, err := net.SplitHostPort(raw); err == nil {
		return strings.Trim(host, "[]"), port
	}
	return strings.Trim(raw, "[]"), ""
}

func isPrivateOrLoopbackIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.IsPrivate()
	}
	return ip.IsPrivate()
}

func isAllowedListenAddr(addr string, allowLAN bool) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	return allowLAN && (ip.IsPrivate() || ip.IsUnspecified())
}

// Retained for tests that need the strict, loopback-only policy.
func isLoopbackListenAddr(addr string) bool {
	return isAllowedListenAddr(addr, false)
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
	line := time.Now().Format("01-02 15:04:05") + " " + msg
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
		s.CookieTime = a.cookieUpdatedAt.Format("2006-01-02 15:04:05")
		s.CookieAge = time.Since(a.cookieUpdatedAt).Truncate(time.Second).String()
	} else {
		s.CookieTime = "未知/旧配置"
		s.CookieAge = "未知"
	}
	if !a.lastCheckAt.IsZero() {
		s.LastCheck = a.lastCheckAt.Format("2006-01-02 15:04:05")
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
	cfgCopy.CookieUpdated = newTime.Format(time.RFC3339)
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
	if len(s) > 64*1024 {
		return "", errors.New("输入超过 64 KiB，拒绝处理")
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

var (
	inputTagRE     = regexp.MustCompile("(?is)<input\\b[^>]*>")
	attrValueRE    = regexp.MustCompile("(?is)\\b([a-zA-Z_:][-a-zA-Z0-9_:.]*)\\s*=\\s*(?:\"([^\"]*)\"|'([^']*)'|([^\\s>]+))")
	loadCallRE     = regexp.MustCompile("(?is)loadTimeList\\s*\\((.*)\\)")
	upMessageRE    = regexp.MustCompile("(?i)upMessage\\s*\\(\\s*['\"]([^'\"]+)['\"]\\s*,\\s*['\"]([^'\"]+)['\"]\\s*,\\s*['\"]?(\\d+)['\"]?\\s*,\\s*['\"]?(\\d+)['\"]?\\s*\\)")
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

func parseSlots(body string, candidate ScheduleCandidate) ([]AvailableSlot, int, error) {
	if strings.Contains(body, "请重新登录") || strings.Contains(body, "无效操作") {
		return nil, 0, errSessionExpired
	}
	if !strings.Contains(body, "tc_box") {
		return nil, 0, errUnexpectedBody
	}
	matches := upMessageRE.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		return nil, 0, errUnexpectedBody
	}
	available := make([]AvailableSlot, 0, len(matches))
	for _, m := range matches {
		totalNum, err1 := strconv.Atoi(m[3])
		num, err2 := strconv.Atoi(m[4])
		if err1 != nil || err2 != nil || totalNum < 0 || num < 0 {
			return nil, 0, fmt.Errorf("排班人数数据异常：totalNum=%q num=%q", m[3], m[4])
		}
		// Follow the page's own upMessage(startTime,endTime,totalNum,num):
		// num >= totalNum is red/full, including on-site overbooking (e.g. 5/3).
		// Never clamp or reinterpret an over-capacity count as available.
		if num < totalNum {
			key := strings.Join([]string{candidate.HospName, candidate.DepartName, candidate.DoctorName, candidate.WorkDate, candidate.WorkType, m[1], m[2]}, "|")
			available = append(available, AvailableSlot{
				Key: key, HospName: candidate.HospName, DepartName: candidate.DepartName, DoctorName: candidate.DoctorName,
				WorkDate: candidate.WorkDate, WorkType: candidate.WorkType, StartTime: m[1], EndTime: m[2],
				Booked: num, Total: totalNum, Remain: totalNum - num,
			})
		}
	}
	return available, len(matches), nil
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
		return nil, 0, fmt.Errorf("号源明细返回 HTTP %d", resp.StatusCode)
	}
	return parseSlots(string(bodyBytes), candidate)
}

func (a *App) runRound(cookie string, tasks []Task, daysAhead, gapMs int) (map[string]AvailableSlot, int, error) {
	current := make(map[string]AvailableSlot)
	requestCount := 0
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
				if err != nil {
					return nil, requestCount, fmt.Errorf("%s / weekth=%d / page=%d: %w", task.DoctorName, weekth, pageNum, err)
				}
				requestCount++
				for _, candidate := range candidates {
					d, _ := time.ParseInLocation("2006/01/02", candidate.WorkDate, chinaLocation())
					if d.Before(startDate) || d.After(endDate) {
						continue
					}
					slots, _, err := a.querySlots(cookie, candidate)
					if err != nil {
						return nil, requestCount, fmt.Errorf("%s / %s / %s: %w", candidate.DoctorName, candidate.WorkDate, candidate.WorkType, err)
					}
					requestCount++
					for _, slot := range slots {
						current[slot.Key] = slot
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
	return current, requestCount, nil
}

func (a *App) monitor(ctx context.Context) {
	known := make(map[string]bool)
	baselineSet := false
	consecutiveErrors := 0
	netAlertSent := false
	for {
		a.mu.RLock()
		paused := a.paused
		cookie := a.cfg.Cookie
		tasks := append([]Task(nil), a.cfg.Tasks...)
		daysAhead, gap := a.cfg.DaysAhead, a.cfg.RequestGapMs
		minSec, maxSec := a.cfg.IntervalMinSec, a.cfg.IntervalMaxSec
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

		current, scanned, err := a.runRound(cookie, tasks, daysAhead, gap)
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
			newSlots := make([]AvailableSlot, 0)
			for key, slot := range current {
				if !baselineSet || !known[key] {
					newSlots = append(newSlots, slot)
				}
			}
			known = make(map[string]bool, len(current))
			for key := range current {
				known[key] = true
			}
			baselineSet = true
			summary := fmt.Sprintf("已完成 %d 次接口请求，当前可预约 %d 个时段", scanned, len(current))
			a.mu.Lock()
			a.status = "运行中"
			a.lastCheckAt = time.Now()
			a.lastSummary = summary
			a.mu.Unlock()
			if len(newSlots) > 0 {
				body := formatSlots(newSlots)
				a.addLog("发现 %d 个当前可预约时段", len(newSlots))
				a.notify(smtpCfg, barkURL, fmt.Sprintf("【有号了】苏州12320发现 %d 个可预约时段", len(newSlots)), body)
			} else {
				a.addLog("巡检完成：%s；无新增号源", summary)
			}
		}

		wait := minSec
		if maxSec > minSec {
			wait += rand.Intn(maxSec - minSec + 1)
		}
		timer := time.NewTimer(time.Duration(wait) * time.Second)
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
	b.WriteString("发现可预约时段，请尽快打开官方页面手动核对并挂号。\n\n")
	for _, s := range slots {
		fmt.Fprintf(&b, "医院：%s\n科室：%s\n医生：%s\n日期：%s %s\n时段：%s-%s\n余号估算：%d（已约 %d/%d）\n\n",
			s.HospName, s.DepartName, s.DoctorName, s.WorkDate, s.WorkType, s.StartTime, s.EndTime, s.Remain, s.Booked, s.Total)
	}
	b.WriteString("官方预约入口：" + appointmentURL + "\n此程序只监控和提醒，不会自动提交预约。")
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

const pageHTML = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="Cache-Control" content="no-store"><title>苏州12320号源雷达</title>
<style>
:root{font-family:system-ui,"Microsoft YaHei",sans-serif;color:#20242b;background:#f4f6f8}body{max-width:820px;margin:28px auto;padding:0 16px}
.card{background:#fff;border:1px solid #e4e7ec;border-radius:12px;padding:18px 20px;margin:0 0 14px;box-shadow:0 2px 8px #1018280a}
h1{font-size:22px;margin:0 0 6px}.muted{color:#667085;font-size:13px}.status{display:inline-block;padding:4px 10px;border-radius:20px;background:#eef2f6;font-size:13px;font-weight:600}.ok{background:#e6f4ea;color:#137333}.bad{background:#fce8e6;color:#b3261e}
textarea{box-sizing:border-box;width:100%;min-height:126px;resize:vertical;padding:10px;border:1px solid #cbd2dc;border-radius:8px;font:12px ui-monospace,monospace}button{border:0;border-radius:8px;background:#175cd3;color:white;padding:9px 14px;font-size:14px;cursor:pointer;margin:8px 8px 0 0}button.secondary{background:#475467}button.danger{background:#b42318}
pre{white-space:pre-wrap;overflow-wrap:anywhere;background:#101828;color:#e4e7ec;border-radius:8px;padding:12px;max-height:300px;overflow:auto;font-size:12px}.row{display:flex;gap:12px;flex-wrap:wrap}.row span{min-width:180px}.notice{background:#fffaeb;border:1px solid #fedf89;padding:10px 12px;border-radius:8px;color:#854a0e;font-size:13px;line-height:1.6}
</style></head><body>
<div class="card"><h1>苏州 12320 号源雷达</h1><div class="muted">本机管理面板 · 只读监控 · 人工完成最终挂号</div><p>当前状态：<span class="status {{if .Paused}}bad{{else}}ok{{end}}">{{.Status}}</span></p>
<div class="row"><span class="muted">Cookie 更新时间：{{.CookieTime}}</span><span class="muted">导入后观察时长：{{.CookieAge}}</span><span class="muted">最近巡检：{{.LastCheck}}</span></div><p class="muted">{{.LastSummary}}</p>
<form method="POST" action="/check"><button class="secondary" type="submit">立即巡检</button></form>
<form method="POST" action="/pause"><button class="danger" type="submit">暂停监控</button></form>
</div>
<div class="card"><h2>更新登录 Cookie</h2><p class="muted">可粘贴 Cookie 请求头，也可粘贴 Chrome「Copy as cURL」整段命令。程序只提取 Cookie，不保存整段 cURL，也不会在日志中显示凭证。</p>
<form method="POST" action="/cookie"><textarea name="raw" required autocomplete="off" spellcheck="false" placeholder="Cookie: JSESSIONID=...; 其他Cookie=...\n\n或粘贴完整 curl 命令"></textarea><br><button type="submit">保存 Cookie 并恢复监控</button></form>
<p class="muted">本页面仅监听 127.0.0.1。不要将面板转发到公网，不要把真实 Cookie 发到聊天或提交到 GitHub。</p></div>
<div class="card"><h2>监控任务</h2>{{if .Tasks}}<ul>{{range .Tasks}}<li>{{.}}</li>{{end}}</ul>{{else}}<p class="muted">尚未配置任务。编辑本地 config.json 的 tasks 后重启程序。</p>{{end}}</div>
<div class="card"><h2>最近日志</h2><pre>{{.LogsText}}</pre></div>
<div class="notice">安全提示：当前配置中的接口地址为 HTTP。HTTP 不加密传输 Cookie，只有在你确认网站没有 HTTPS 接口、且使用可信网络时才运行；不要在公共 Wi-Fi 下使用。程序不会自动提交预约，也不会尝试绕过图形/短信验证码。</div>
</body></html>`

func (a *App) startWeb() error {
	tmpl, err := template.New("index").Parse(pageHTML)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !isAllowedPanelRequest(r, a.cfg.AllowLAN) {
			http.Error(w, "仅允许本机 GET", http.StatusForbidden)
			return
		}
		setSecurityHeaders(w)
		s := a.snapshot()
		logs := make([]string, len(s.Logs))
		for i := range s.Logs {
			logs[len(s.Logs)-1-i] = s.Logs[i]
		}
		data := map[string]any{"Paused": s.Paused, "Status": s.Status, "CookieTime": s.CookieTime, "CookieAge": s.CookieAge,
			"LastCheck": s.LastCheck, "LastSummary": s.LastSummary, "LogsText": strings.Join(logs, "\n"), "Tasks": s.Tasks}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = tmpl.Execute(w, data)
	})
	mux.HandleFunc("/cookie", func(w http.ResponseWriter, r *http.Request) {
		if !allowPanelPost(w, r, a.cfg.AllowLAN) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "表单无效或超过 64 KiB", http.StatusBadRequest)
			return
		}
		if err := a.updateCookie(r.FormValue("raw")); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("/check", func(w http.ResponseWriter, r *http.Request) {
		if !allowPanelPost(w, r, a.cfg.AllowLAN) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		a.wake()
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("/pause", func(w http.ResponseWriter, r *http.Request) {
		if !allowPanelPost(w, r, a.cfg.AllowLAN) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		a.mu.Lock()
		a.paused = true
		a.status = "已手动暂停"
		a.mu.Unlock()
		a.addLog("用户手动暂停监控")
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	server := &http.Server{Addr: a.cfg.WebAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	a.addLog("管理面板已启动，监听地址：%s；局域网访问：%t", a.cfg.WebAddr, a.cfg.AllowLAN)
	return server.ListenAndServe()
}

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
}

func panelHost(raw string, allowLAN bool) (host, port string, loopback, ok bool) {
	host, port = splitHostPortOrHost(raw)
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" {
		return host, port, true, true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return "", "", false, false
	}
	loopback = ip.IsLoopback()
	if !loopback && !(allowLAN && ip.IsPrivate()) {
		return "", "", false, false
	}
	return host, port, loopback, true
}

func panelPort(port, scheme string) string {
	if port != "" {
		return port
	}
	if strings.EqualFold(scheme, "https") {
		return "443"
	}
	return "80"
}

func isAllowedPanelRequest(r *http.Request, allowLAN bool) bool {
	if r.Host == "" {
		return false
	}
	if _, _, _, ok := panelHost(r.Host, allowLAN); !ok {
		return false
	}
	remoteHost, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	remoteIP := net.ParseIP(remoteHost)
	if remoteIP == nil {
		return false
	}
	if remoteIP.IsLoopback() {
		return true
	}
	return allowLAN && remoteIP.IsPrivate()
}

func samePanelOrigin(r *http.Request, rawOrigin string, allowLAN bool) bool {
	u, err := url.Parse(rawOrigin)
	if err != nil || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return false
	}
	requestScheme := "http"
	if r.TLS != nil {
		requestScheme = "https"
	}
	if !strings.EqualFold(u.Scheme, requestScheme) {
		return false
	}
	reqHost, reqPort, reqLoopback, reqOK := panelHost(r.Host, allowLAN)
	originHost, originPort, originLoopback, originOK := panelHost(u.Host, allowLAN)
	if !reqOK || !originOK || panelPort(reqPort, requestScheme) != panelPort(originPort, requestScheme) {
		return false
	}
	// On the same machine, localhost/127.0.0.1/::1 are interchangeable.
	if reqLoopback && originLoopback {
		return true
	}
	// For LAN access, require the same private address to avoid accepting a
	// cross-origin form from an unrelated device on the same subnet.
	return strings.EqualFold(reqHost, originHost)
}

func allowPanelPost(w http.ResponseWriter, r *http.Request, allowLAN bool) bool {
	// Access is controlled by the TCP peer address and the panel bind policy.
	// Do not compare Origin: browsers can legitimately report a different
	// private-IP alias, mDNS name, or reverse-proxy hostname for the same LAN panel.
	if !isAllowedPanelRequest(r, allowLAN) {
		http.Error(w, "仅允许本机或已启用的私有局域网访问", http.StatusForbidden)
		return false
	}
	setSecurityHeaders(w)
	return true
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
		}
	}()
	app.addLog("程序启动；如首次使用，请编辑 config.json 配置 tasks 和 QQ 邮箱")
	<-ctx.Done()
	app.addLog("程序收到退出信号")
}
