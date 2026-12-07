//go:build linux

package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

func activateStagedUpdate(executable, staged string) error {
	info, err := os.Stat(executable)
	if err != nil {
		return fmt.Errorf("读取当前程序失败：%w", err)
	}
	backup := executable + ".previous"
	if err := copyFileAtomic(executable, backup, info.Mode()); err != nil {
		return fmt.Errorf("备份当前程序失败：%w", err)
	}
	if err := os.Rename(staged, executable); err != nil {
		return fmt.Errorf("替换程序失败，旧程序仍保留：%w", err)
	}
	if err := os.Chmod(executable, info.Mode().Perm()); err != nil {
		_ = copyFileAtomic(backup, executable, info.Mode())
		return fmt.Errorf("设置新程序权限失败，已尝试回滚：%w", err)
	}

	log.Printf("baya v%s 已安装更新；旧程序备份：%s", appVersion, backup)
	if runningUnderLinuxServiceManager() {
		// procd, systemd and Supervisor restart the process on exit.
		os.Exit(0)
	}

	script := []string{
		"#!/bin/sh",
		"pid=" + strconv.Itoa(os.Getpid()),
		"while kill -0 \"$pid\" 2>/dev/null; do sleep 0.2; done",
		"rm -f -- \"$0\"",
		"exec " + shellQuote(executable) + " " + shellQuoteArgs(os.Args[1:]),
		"",
	}
	scriptFile, err := os.CreateTemp("", "baya-restart-*.sh")
	if err != nil {
		_ = copyFileAtomic(backup, executable, info.Mode())
		return fmt.Errorf("创建重启脚本失败，已尝试回滚：%w", err)
	}
	scriptPath := scriptFile.Name()
	if _, err := scriptFile.WriteString(strings.Join(script, "\n")); err != nil {
		_ = scriptFile.Close()
		_ = os.Remove(scriptPath)
		_ = copyFileAtomic(backup, executable, info.Mode())
		return fmt.Errorf("写入重启脚本失败，已尝试回滚：%w", err)
	}
	if err := scriptFile.Chmod(0700); err != nil {
		_ = scriptFile.Close()
		_ = os.Remove(scriptPath)
		_ = copyFileAtomic(backup, executable, info.Mode())
		return fmt.Errorf("设置重启脚本权限失败，已尝试回滚：%w", err)
	}
	if err := scriptFile.Close(); err != nil {
		_ = os.Remove(scriptPath)
		_ = copyFileAtomic(backup, executable, info.Mode())
		return fmt.Errorf("关闭重启脚本失败，已尝试回滚：%w", err)
	}
	command := exec.Command("/bin/sh", scriptPath)
	if err := command.Start(); err != nil {
		_ = os.Remove(scriptPath)
		_ = copyFileAtomic(backup, executable, info.Mode())
		return fmt.Errorf("启动重启程序失败，已尝试回滚：%w", err)
	}
	_ = command.Process.Release()
	os.Exit(0)
	return nil
}

func runningUnderLinuxServiceManager() bool {
	if os.Getenv("INVOCATION_ID") != "" || os.Getenv("SUPERVISOR_ENABLED") != "" {
		return true
	}
	parentName := processName(os.Getppid())
	if isServiceManagerName(parentName) {
		return true
	}
	if os.Getppid() == 1 {
		return isServiceManagerName(processName(1))
	}
	return false
}

func processName(pid int) string {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func isServiceManagerName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "systemd", "procd", "supervisord", "s6-supervise", "runsv", "runit":
		return true
	default:
		return false
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func shellQuoteArgs(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, shellQuote(arg))
	}
	return strings.Join(quoted, " ")
}
