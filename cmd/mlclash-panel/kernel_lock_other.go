//go:build !darwin && !linux && !freebsd

package main

import "fmt"

var errKernelUpdateBusy = fmt.Errorf("当前平台不支持跨进程内核事务锁")

type kernelFileLock struct{}

func acquireKernelFileLock(string) (*kernelFileLock, error) {
	return nil, fmt.Errorf("当前平台不支持跨进程内核事务锁")
}

func (*kernelFileLock) release() {}
