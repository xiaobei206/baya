//go:build windows

package main

import (
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func activateStagedUpdate(executable, staged string) error {
	scriptPath := filepath.Join(os.TempDir(), "baya-update-"+fmt.Sprint(os.Getpid())+".ps1")
	args := make([]string, 0, len(os.Args)-1)
	for _, arg := range os.Args[1:] {
		args = append(args, quoteWindowsArgument(arg))
	}
	argumentLine := strings.Join(args, " ")
	argumentLineBase64 := base64.StdEncoding.EncodeToString([]byte(argumentLine))
	backup := executable + ".previous"
	script := fmt.Sprintf("$ErrorActionPreference = 'Stop'\n"+
		"$pidToWait = %d\n"+
		"$target = %s\n"+
		"$staged = %s\n"+
		"$backup = %s\n"+
		"$argumentLine = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('%s'))\n"+
		"while (Get-Process -Id $pidToWait -ErrorAction SilentlyContinue) { Start-Sleep -Milliseconds 300 }\n"+
		"try {\n"+
		"  Copy-Item -LiteralPath $target -Destination $backup -Force\n"+
		"  Remove-Item -LiteralPath $target -Force\n"+
		"  Move-Item -LiteralPath $staged -Destination $target -Force\n"+
		"  Start-Process -FilePath $target -ArgumentList $argumentLine -WorkingDirectory (Split-Path -Parent $target)\n"+
		"} catch {\n"+
		"  if (Test-Path -LiteralPath $backup) { Copy-Item -LiteralPath $backup -Destination $target -Force }\n"+
		"  exit 1\n"+
		"}\n"+
		"Remove-Item -LiteralPath $PSCommandPath -Force\n",
		os.Getpid(), powershellQuote(executable), powershellQuote(staged), powershellQuote(backup), argumentLineBase64)
	if err := os.WriteFile(scriptPath, []byte(script), 0600); err != nil {
		return fmt.Errorf("创建 Windows 更新脚本失败：%w", err)
	}
	command := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden", "-File", scriptPath)
	if err := command.Start(); err != nil {
		_ = os.Remove(scriptPath)
		return fmt.Errorf("启动 Windows 更新脚本失败：%w", err)
	}
	_ = command.Process.Release()
	log.Printf("baya v%s 已准备更新；Windows 将在主程序退出后替换文件并重新启动", appVersion)
	os.Exit(0)
	return nil
}

func powershellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func quoteWindowsArgument(value string) string {
	if value != "" && !strings.ContainsAny(value, " \t\n\v\"") {
		return value
	}
	var b strings.Builder
	b.WriteByte('"')
	backslashes := 0
	for _, r := range value {
		if r == '\\' {
			backslashes++
			continue
		}
		if r == '"' {
			b.WriteString(strings.Repeat("\\", backslashes*2+1))
			b.WriteRune(r)
			backslashes = 0
			continue
		}
		if backslashes > 0 {
			b.WriteString(strings.Repeat("\\", backslashes))
			backslashes = 0
		}
		b.WriteRune(r)
	}
	if backslashes > 0 {
		b.WriteString(strings.Repeat("\\", backslashes*2))
	}
	b.WriteByte('"')
	return b.String()
}
