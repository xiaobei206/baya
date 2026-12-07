//go:build !linux && !windows

package main

import "fmt"

func activateStagedUpdate(executable, staged string) error {
	return fmt.Errorf("当前系统不支持在线替换程序，请在关闭程序后手动更新")
}
