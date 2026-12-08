package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"debug/elf"
	"debug/pe"
)

const (
	appVersion = "1.0.1"
	githubRepo = "xiaobei206/baya"
	maxUpdateBytes int64 = 128 << 20
)

var (
	semanticVersionRE = regexp.MustCompile("^v?(\\d+)\\.(\\d+)\\.(\\d+)$")
	versionInNameRE = regexp.MustCompile("(?i)(?:^|[^0-9])v?(\\d+\\.\\d+\\.\\d+)(?:$|[^0-9])")
	sha256RE = regexp.MustCompile("(?i)^[0-9a-f]{64}$")
)

type githubReleaseInfo struct {
	TagName string `json:"tag_name"`
	Name    string `json:"name"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

func normalizeVersion(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	match := semanticVersionRE.FindStringSubmatch(raw)
	if len(match) != 4 {
		return "", fmt.Errorf("版本号 %q 不是 x.y.z 格式", raw)
	}
	parts := make([]string, 3)
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(match[i+1])
		if err != nil || n < 0 {
			return "", fmt.Errorf("版本号 %q 无效", raw)
		}
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, "."), nil
}

func releaseVersion(release githubReleaseInfo) (string, error) {
	if version, err := normalizeVersion(release.TagName); err == nil {
		return version, nil
	}
	match := versionInNameRE.FindStringSubmatch(strings.TrimSpace(release.Name))
	if len(match) == 2 {
		return normalizeVersion(match[1])
	}
	return "", fmt.Errorf("GitHub 最新 Release 没有规范的 x.y.z 版本号（tag=%q，名称=%q）", release.TagName, release.Name)
}

func compareVersions(left, right string) (int, error) {
	leftVersion, err := normalizeVersion(left)
	if err != nil {
		return 0, err
	}
	rightVersion, err := normalizeVersion(right)
	if err != nil {
		return 0, err
	}
	leftParts := semanticVersionRE.FindStringSubmatch(leftVersion)
	rightParts := semanticVersionRE.FindStringSubmatch(rightVersion)
	for i := 1; i <= 3; i++ {
		l, _ := strconv.Atoi(leftParts[i])
		r, _ := strconv.Atoi(rightParts[i])
		if l < r {
			return -1, nil
		}
		if l > r {
			return 1, nil
		}
	}
	return 0, nil
}

func currentPlatformAsset() (string, error) {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "linux/arm64":
		return "baya-linux-arm64", nil
	case "windows/amd64":
		return "baya-windows-amd64.exe", nil
	default:
		return "", fmt.Errorf("当前设备平台 %s/%s 暂无官方更新包", runtime.GOOS, runtime.GOARCH)
	}
}

func updateHTTPClient() *http.Client {
	return &http.Client{Timeout: 90 * time.Second}
}

func fetchLatestRelease() (githubReleaseInfo, error) {
	var release githubReleaseInfo
	request, err := http.NewRequest(http.MethodGet, "https://api.github.com/repos/"+githubRepo+"/releases/latest", nil)
	if err != nil {
		return release, err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "baya/"+appVersion)
	response, err := updateHTTPClient().Do(request)
	if err != nil {
		return release, fmt.Errorf("连接 GitHub 失败：%w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return release, fmt.Errorf("读取 GitHub 最新 Release 失败：HTTP %d %s", response.StatusCode, strings.TrimSpace(string(body)))
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, (2<<20)+1))
	if err != nil {
		return release, err
	}
	if len(data) > 2<<20 {
		return release, errors.New("GitHub Release 信息超过大小限制")
	}
	if err := json.Unmarshal(data, &release); err != nil {
		return release, fmt.Errorf("解析 GitHub Release 信息失败：%w", err)
	}
	if strings.TrimSpace(release.TagName) == "" && strings.TrimSpace(release.Name) == "" {
		return release, errors.New("GitHub 返回的 Release 缺少版本信息")
	}
	return release, nil
}

func releaseAssetURL(release githubReleaseInfo, name string) (string, error) {
	for _, asset := range release.Assets {
		if asset.Name != name {
			continue
		}
		parsed, err := url.Parse(asset.BrowserDownloadURL)
		if err != nil || parsed.Scheme != "https" || !strings.EqualFold(parsed.Hostname(), "github.com") ||
			!strings.HasPrefix(parsed.Path, "/"+githubRepo+"/releases/download/") {
			return "", fmt.Errorf("Release 文件 %s 的下载地址无效", name)
		}
		return asset.BrowserDownloadURL, nil
	}
	return "", fmt.Errorf("GitHub 最新 Release 缺少文件 %s", name)
}

func downloadReleaseAsset(release githubReleaseInfo, name string) ([]byte, error) {
	assetURL, err := releaseAssetURL(release, name)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequest(http.MethodGet, assetURL, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "baya/"+appVersion)
	response, err := updateHTTPClient().Do(request)
	if err != nil {
		return nil, fmt.Errorf("下载 %s 失败：%w", name, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载 %s 失败：HTTP %d", name, response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxUpdateBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("下载文件 %s 为空", name)
	}
	if int64(len(data)) > maxUpdateBytes {
		return nil, fmt.Errorf("下载文件 %s 超过 128 MiB 限制", name)
	}
	return data, nil
}

func verifyReleaseChecksum(sums []byte, assetName string, data []byte) error {
	expected := ""
	for _, line := range strings.Split(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		fileName := strings.TrimPrefix(fields[1], "*")
		if filepath.Base(fileName) == assetName {
			expected = strings.ToLower(fields[0])
			break
		}
	}
	if !sha256RE.MatchString(expected) {
		return fmt.Errorf("SHA256SUMS.txt 中没有 %s 的有效校验值", assetName)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != expected {
		return fmt.Errorf("%s 的 SHA256 校验失败，拒绝安装", assetName)
	}
	return nil
}

func validateUpdateBinary(data []byte) error {
	if len(data) < 4096 {
		return errors.New("更新文件太小，不像完整程序")
	}
	switch runtime.GOOS {
	case "linux":
		file, err := elf.NewFile(bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("上传文件不是有效的 Linux ELF 程序：%w", err)
		}
		defer file.Close()
		var expected elf.Machine
		switch runtime.GOARCH {
		case "arm64":
			expected = elf.EM_AARCH64
		case "amd64":
			expected = elf.EM_X86_64
		case "386":
			expected = elf.EM_386
		default:
			return fmt.Errorf("当前 Linux 架构 %s 暂不支持自助更新", runtime.GOARCH)
		}
		if file.Machine != expected {
			return fmt.Errorf("更新文件架构不匹配：当前需要 Linux/%s", runtime.GOARCH)
		}
	case "windows":
		file, err := pe.NewFile(bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("上传文件不是有效的 Windows PE 程序：%w", err)
		}
		defer file.Close()
		var expected uint16
		switch runtime.GOARCH {
		case "amd64":
			expected = pe.IMAGE_FILE_MACHINE_AMD64
		case "arm64":
			expected = pe.IMAGE_FILE_MACHINE_ARM64
		case "386":
			expected = pe.IMAGE_FILE_MACHINE_I386
		default:
			return fmt.Errorf("当前 Windows 架构 %s 暂不支持自助更新", runtime.GOARCH)
		}
		if file.Machine != expected {
			return fmt.Errorf("更新文件架构不匹配：当前需要 Windows/%s", runtime.GOARCH)
		}
	default:
		return fmt.Errorf("当前系统 %s 暂不支持自助更新", runtime.GOOS)
	}
	return nil
}

func stageUpdateBinary(data []byte) (string, string, error) {
	if int64(len(data)) > maxUpdateBytes {
		return "", "", errors.New("更新文件超过 128 MiB 限制")
	}
	if err := validateUpdateBinary(data); err != nil {
		return "", "", err
	}
	executable, err := os.Executable()
	if err != nil {
		return "", "", fmt.Errorf("获取当前程序路径失败：%w", err)
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return "", "", err
	}
	info, err := os.Stat(executable)
	if err != nil {
		return "", "", fmt.Errorf("读取当前程序文件失败：%w", err)
	}
	temp, err := os.CreateTemp(filepath.Dir(executable), ".baya-update-*")
	if err != nil {
		return "", "", fmt.Errorf("无法在程序目录创建更新临时文件（检查目录写入权限）：%w", err)
	}
	tempPath := temp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tempPath)
		}
	}()
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return "", "", fmt.Errorf("写入更新文件失败：%w", err)
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return "", "", fmt.Errorf("同步更新文件失败：%w", err)
	}
	mode := info.Mode().Perm()
	if runtime.GOOS != "windows" {
		if mode&0111 == 0 {
			mode = 0755
		}
	}
	if err := temp.Chmod(mode); err != nil {
		_ = temp.Close()
		return "", "", fmt.Errorf("设置更新文件权限失败：%w", err)
	}
	if err := temp.Close(); err != nil {
		return "", "", fmt.Errorf("关闭更新文件失败：%w", err)
	}
	ok = true
	return executable, tempPath, nil
}

func copyFileAtomic(source, destination string, mode os.FileMode) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	dir := filepath.Dir(destination)
	out, err := os.CreateTemp(dir, ".baya-backup-*")
	if err != nil {
		return err
	}
	tempPath := out.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tempPath)
		}
	}()
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Chmod(mode.Perm()); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempPath, destination); err != nil {
		return err
	}
	ok = true
	return nil
}

func (a *App) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	release, err := fetchLatestRelease()
	if err != nil {
		a.setUIMessage("检查更新失败：" + err.Error())
		a.addLog("检查更新失败：%v", err)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	remoteVersion, err := releaseVersion(release)
	if err != nil {
		a.setUIMessage("检查更新失败：" + err.Error())
		a.addLog("检查更新失败：%v", err)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	comparison, err := compareVersions(remoteVersion, appVersion)
	if err != nil {
		a.setUIMessage("检查更新失败：" + err.Error())
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if comparison <= 0 {
		message := fmt.Sprintf("当前版本 v%s，GitHub 最新版本 v%s，无需更新。", appVersion, remoteVersion)
		a.setUIMessage(message)
		a.addLog("%s", message)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	assetName, err := currentPlatformAsset()
	if err != nil {
		a.setUIMessage("发现 v" + remoteVersion + "，但" + err.Error())
		a.addLog("检查更新：%v", err)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	binaryData, err := downloadReleaseAsset(release, assetName)
	if err != nil {
		a.setUIMessage("下载更新失败：" + err.Error())
		a.addLog("下载更新失败：%v", err)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	sums, err := downloadReleaseAsset(release, "SHA256SUMS.txt")
	if err != nil {
		a.setUIMessage("下载校验文件失败：" + err.Error())
		a.addLog("下载校验文件失败：%v", err)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if err := verifyReleaseChecksum(sums, assetName, binaryData); err != nil {
		a.setUIMessage("更新校验失败：" + err.Error())
		a.addLog("更新校验失败：%v", err)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	executable, staged, err := stageUpdateBinary(binaryData)
	if err != nil {
		a.setUIMessage("准备更新失败：" + err.Error())
		a.addLog("准备更新失败：%v", err)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	message := fmt.Sprintf("已下载 v%s 并通过 SHA256 与平台校验；程序即将重启。", remoteVersion)
	a.setUIMessage(message)
	a.addLog("已准备 GitHub 更新 v%s，文件校验通过", remoteVersion)
	http.Redirect(w, r, "/", http.StatusSeeOther)
	go a.activateUpdateAfterResponse(executable, staged)
}

func (a *App) handleUpdateUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUpdateBytes+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		a.setUIMessage("上传更新失败：表单无效或文件超过 128 MiB。")
		a.addLog("上传更新失败：表单无效或超过大小限制")
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("update_file")
	if err != nil {
		a.setUIMessage("上传更新失败：请选择从 GitHub Release 下载的当前设备程序文件。")
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxUpdateBytes+1))
	if err != nil {
		a.setUIMessage("读取上传文件失败：" + err.Error())
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if int64(len(data)) > maxUpdateBytes {
		a.setUIMessage("上传更新失败：文件超过 128 MiB 限制。")
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if err := validateUpdateBinary(data); err != nil {
		a.setUIMessage("上传更新失败：" + err.Error())
		a.addLog("上传更新被拒绝（%s）：%v", filepath.Base(header.Filename), err)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	executable, staged, err := stageUpdateBinary(data)
	if err != nil {
		a.setUIMessage("准备更新失败：" + err.Error())
		a.addLog("准备上传更新失败：%v", err)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	message := fmt.Sprintf("文件 %s 已通过平台格式校验；程序即将重启。", filepath.Base(header.Filename))
	a.setUIMessage(message)
	a.addLog("已接收上传更新文件 %s，平台校验通过", filepath.Base(header.Filename))
	http.Redirect(w, r, "/", http.StatusSeeOther)
	go a.activateUpdateAfterResponse(executable, staged)
}

func (a *App) activateUpdateAfterResponse(executable, staged string) {
	time.Sleep(1500 * time.Millisecond)
	if err := activateStagedUpdate(executable, staged); err != nil {
		_ = os.Remove(staged)
		a.setUIMessage("更新未应用：" + err.Error())
		a.addLog("更新应用失败：%v", err)
	}
}
