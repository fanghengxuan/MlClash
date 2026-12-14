package main

import (
	"fmt"
	"time"
)

type kernelRuntime interface {
	Stop() error
	RestartAndVerify(target *engineTicket) (engineAction, engineTicket, string, error)
	StartAndVerify() (engineAction, string, error)
}

type engineKernelRuntime struct {
	engine *Engine
}

func (r engineKernelRuntime) Stop() error {
	if r.engine == nil || !r.engine.Running() {
		return nil
	}
	return r.engine.Stop()
}

func (r engineKernelRuntime) RestartAndVerify(target *engineTicket) (engineAction, engineTicket, string, error) {
	if r.engine == nil {
		return actionSkipped, engineTicket{}, "", nil
	}
	action, ticket, err := r.engine.restartForMaintenance(target)
	if action == actionCompleted && !r.engine.waitCoreReady(30*time.Second) {
		return actionFailed, ticket, "", fmt.Errorf("内核进程未通过控制 API 可达性探测")
	}
	if action != actionCompleted {
		if err == nil {
			err = fmt.Errorf("启动动作未完成：%v", action)
		}
		return action, ticket, "", err
	}
	version, verr := r.engine.app.clash.Version()
	if verr != nil {
		return actionFailed, ticket, "", fmt.Errorf("读取控制 API 版本失败：%w", verr)
	}
	return action, ticket, version, nil
}

func (r engineKernelRuntime) StartAndVerify() (engineAction, string, error) {
	if r.engine == nil {
		return actionFailed, "", fmt.Errorf("内核运行时未初始化")
	}
	if err := r.engine.Start(); err != nil {
		return actionFailed, "", err
	}
	if !r.engine.waitCoreReady(30 * time.Second) {
		return actionFailed, "", fmt.Errorf("内核进程未通过控制 API 可达性探测")
	}
	version, err := r.engine.app.clash.Version()
	if err != nil {
		return actionFailed, "", fmt.Errorf("读取控制 API 版本失败：%w", err)
	}
	return actionCompleted, version, nil
}

func verifyCandidateStart(action engineAction, observedVersion string, startErr error, expectedVersion string) error {
	if startErr != nil {
		return startErr
	}
	if action != actionCompleted {
		return fmt.Errorf("候选内核启动动作未完成：%v", action)
	}
	if !kernelVersionsEqual(expectedVersion, observedVersion) {
		return fmt.Errorf("候选内核版本不符：期望 %q，API 返回 %q", expectedVersion, observedVersion)
	}
	return nil
}

func (a *App) kernelRuntimeOps() kernelRuntime {
	if a.kernelRuntimeOverride != nil {
		return a.kernelRuntimeOverride
	}
	return engineKernelRuntime{engine: a.engine}
}
