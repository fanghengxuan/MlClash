//go:build darwin || linux || freebsd

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

var errKernelUpdateBusy = errors.New("另一个进程正在更新内核")

type kernelFileLock struct {
	file *os.File
}

func acquireKernelFileLock(path string) (*kernelFileLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errKernelUpdateBusy
		}
		return nil, fmt.Errorf("获取内核事务锁失败：%w", err)
	}
	return &kernelFileLock{file: f}, nil
}

func (l *kernelFileLock) release() {
	if l == nil || l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}
