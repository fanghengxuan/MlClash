package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// 内核在线更新只使用发布工作流产出的固定资产，不再动态信任 fork release。
const (
	kernelRepo            = "fanghengxuan/MlClash"
	kernelReleaseTag      = "v" + panelVersion
	kernelVersion         = "v1.19.35"
	kernelAssetName       = "mihomo-linux-armv7-v1.19.35-af0c8cd6-go1.26.12-upx5.3.1"
	kernelSHA256          = "b842f4ec34bec1532971bcf48b7e24d8c4813b180cb0fd9095a472dd86b82861"
	kernelAssetSize       = int64(7919244)
	kernelDownloadURL     = "https://github.com/" + kernelRepo + "/releases/download/" + kernelReleaseTag + "/" + kernelAssetName
	kernelBuildInfoName   = "mihomo-linux-armv7-v1.19.35-af0c8cd6-go1.26.12.buildinfo"
	kernelBuildInfoSHA256 = "bed7e625961c53e8698744ecd6a661f5edb8c11664776515c46684f13e4780e1"
	kernelBuildInfoSize   = int64(11379)
	kernelBuildInfoURL    = "https://github.com/" + kernelRepo + "/releases/download/" + kernelReleaseTag + "/" + kernelBuildInfoName
	maxKernelFetch        = int64(96 << 20)
)

var kernelMirrors = []string{
	"https://ghfast.top/",
	"https://gh-proxy.com/",
	"https://ghproxy.net/",
	"https://hub.gitmirror.com/",
}

// fetchCandidates 返回依次尝试的 URL：GitHub 直连和各镜像。
func fetchCandidates(rawURL string) []string {
	out := []string{rawURL}
	for _, m := range kernelMirrors {
		out = append(out, m+rawURL)
	}
	return out
}

func (a *App) getWithFallback(rawURL string, maxBytes int64, timeout time.Duration) ([]byte, string, error) {
	return a.getWithFallbackProgress(rawURL, maxBytes, timeout, nil)
}

func (a *App) getWithFallbackProgress(rawURL string, maxBytes int64, timeout time.Duration, onProgress func(read, total int64)) ([]byte, string, error) {
	var lastErr error
	try := func(u string, viaProxy bool) ([]byte, error) {
		client := a.newHTTPClient(viaProxy, false)
		client.Timeout = timeout
		req, err := http.NewRequest("GET", u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "MlClash/"+panelVersion)
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		total := resp.ContentLength
		if onProgress == nil {
			return io.ReadAll(io.LimitReader(resp.Body, maxBytes))
		}
		buf := make([]byte, 0, 1<<20)
		chunk := make([]byte, 64<<10)
		var read int64
		for {
			n, err := resp.Body.Read(chunk)
			if n > 0 {
				read += int64(n)
				if read > maxBytes {
					return nil, fmt.Errorf("内容超过上限")
				}
				buf = append(buf, chunk[:n]...)
				onProgress(read, total)
			}
			if err != nil {
				if err == io.EOF {
					return buf, nil
				}
				if len(buf) > 0 {
					return buf, nil
				}
				return nil, err
			}
		}
	}

	for _, u := range fetchCandidates(rawURL) {
		b, err := try(u, false)
		if err == nil && len(b) > 0 {
			return b, u, nil
		}
		if err != nil {
			lastErr = err
		}
	}
	// 最后一种手段：借道当前内核代理（仅在用户已启动内核时）。
	if a.engine.Running() {
		if b, err := try(rawURL, true); err == nil && len(b) > 0 {
			return b, rawURL + "（经本机代理）", nil
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("所有下载地址都失败")
	}
	return nil, "", lastErr
}

func verifySHA256Bytes(payload []byte, expected string) error {
	sum := sha256.Sum256(payload)
	actual := hex.EncodeToString(sum[:])
	if actual != strings.ToLower(expected) {
		return fmt.Errorf("内核 SHA-256 不符：%s != %s", actual, expected)
	}
	return nil
}

var fixedKernelExpectation = kernelExpectation{
	KernelSHA256: kernelSHA256, KernelSize: kernelAssetSize,
	BuildInfoSHA256: kernelBuildInfoSHA256, BuildInfoSize: kernelBuildInfoSize,
}

func (a *App) downloadVerifiedKernelUpdate(kernelURL, infoURL string, onProgress func(read, total int64)) ([]byte, []byte, string, error) {
	return a.downloadVerifiedKernelUpdateExpectation(kernelURL, infoURL, fixedKernelExpectation, onProgress)
}

func (a *App) downloadVerifiedKernelUpdateExpectation(kernelURL, infoURL string, expect kernelExpectation, onProgress func(read, total int64)) ([]byte, []byte, string, error) {
	raw, usedURL, err := a.getWithFallbackProgress(kernelURL, maxKernelFetch, 3*time.Minute, onProgress)
	if err != nil {
		return nil, nil, usedURL, fmt.Errorf("下载 kernel 失败：%w", err)
	}
	if expect.KernelSize > 0 && int64(len(raw)) != expect.KernelSize {
		return nil, nil, usedURL, fmt.Errorf("kernel 大小不符：%d != %d", len(raw), expect.KernelSize)
	}
	if err := verifySHA256Bytes(raw, expect.KernelSHA256); err != nil {
		return nil, nil, usedURL, err
	}
	info, _, err := a.getWithFallback(infoURL, 1<<20, 25*time.Second)
	if err != nil {
		return nil, nil, usedURL, fmt.Errorf("下载 buildinfo 失败：%w", err)
	}
	if expect.BuildInfoSize > 0 && int64(len(info)) != expect.BuildInfoSize {
		return nil, nil, usedURL, fmt.Errorf("buildinfo 大小不符：%d != %d", len(info), expect.BuildInfoSize)
	}
	if err := verifyKernelExpectation(raw, info, expect); err != nil {
		return nil, nil, usedURL, fmt.Errorf("kernel+buildinfo 验证失败：%w", err)
	}
	return raw, info, usedURL, nil
}

func latestKernelRelease() (tag, version, assetURL string, size int64) {
	return kernelReleaseTag, kernelVersion, kernelDownloadURL, kernelAssetSize
}

func (a *App) handleKernelCheck(w http.ResponseWriter, r *http.Request) {
	cur := a.currentKernelInfo()
	tag, latest, assetURL, size := latestKernelRelease()
	writeJSON(w, 200, map[string]any{
		"ok":              true,
		"repo":            kernelRepo,
		"current":         cur.Version,
		"latest":          latest,
		"tag":             tag,
		"asset":           kernelAssetName,
		"sha256":          kernelSHA256,
		"buildInfoAsset":  kernelBuildInfoName,
		"buildInfoSha256": kernelBuildInfoSHA256,
		"size":            size,
		"notes":           "固定官方 v1.19.35：with_low_memory，无 gVisor / Tailscale / EasyTier / ZeroTier",
		"hasUpdate":       !sameVersion(cur.Version, latest),
		"download":        assetURL,
		"url":             "https://github.com/" + kernelRepo + "/releases/tag/" + tag,
	})
}

// sameVersion 粗比较：当前内核版本里包含目标版本号即视为同一个。
func sameVersion(current, latest string) bool {
	c := strings.TrimSpace(current)
	l := strings.TrimSpace(latest)
	if c == "" || l == "" {
		return false
	}
	return strings.Contains(c, strings.TrimPrefix(l, "v"))
}

// handleKernelUpdate 下载固定内核资产，严格校验 SHA 后才交给安装流程。
func (a *App) handleKernelUpdate(w http.ResponseWriter, r *http.Request) {
	target := a.kernelMaintenanceTarget()
	a.kernelMu.Lock()
	defer a.kernelMu.Unlock()
	lock, err := acquireKernelFileLock(a.kernelLockPath())
	if err != nil {
		if errors.Is(err, errKernelUpdateBusy) {
			writeErr(w, 409, err.Error())
		} else {
			writeErr(w, 500, err.Error())
		}
		return
	}
	defer lock.release()
	if _, err := a.recoverPendingKernelTransactionsLocked(a.kernelRuntimeOps()); err != nil {
		writeErr(w, 503, "未决内核事务恢复失败："+err.Error())
		return
	}

	tag, _, downloadURL, size := latestKernelRelease()
	a.progPct("kernel", kernelAssetName, "download", "开始下载固定内核…", 0, false, false)
	lastPct := -1
	raw, info, usedURL, err := a.downloadVerifiedKernelUpdate(downloadURL, kernelBuildInfoURL,
		func(read, total int64) {
			pct := 0
			if total > 0 {
				pct = int(read * 100 / total)
			}
			if pct == lastPct || pct%5 != 0 {
				return
			}
			lastPct = pct
			a.progPct("kernel", kernelAssetName, "download",
				fmt.Sprintf("已下载 %s / %s", humanBytes(read), humanBytes(total)), pct, false, false)
		})
	if err != nil {
		writeErr(w, 502, "下载固定内核失败（已尝试 GitHub 直连与镜像）："+err.Error())
		return
	}
	if usedURL != downloadURL {
		a.addLog("info", "固定内核经备用地址下载："+usedURL)
	}
	a.progPct("kernel", kernelAssetName, "verify", "kernel+buildinfo SHA-256 已通过…", 92, false, false)

	payload, _, err := maybeGunzip(raw)
	if err != nil {
		writeErr(w, 502, "下载的内容不是有效内核："+err.Error())
		return
	}
	a.progPct("kernel", kernelAssetName, "install", "写入并重启内核…", 96, false, false)
	res, ierr := a.installKernelPayloadLocked(payload, info, fixedKernelExpectation, kernelAssetName, target, a.kernelInstallHooksOverride)
	if ierr != nil {
		writeErr(w, ierr.code, ierr.msg)
		return
	}
	a.addLog("info", fmt.Sprintf("在线更新固定内核：%s（%s）", res.Version, kernelAssetName))
	writeJSON(w, 200, map[string]any{
		"ok":              res.OK,
		"message":         res.Message,
		"version":         res.Version,
		"tag":             tag,
		"asset":           kernelAssetName,
		"sha256":          kernelSHA256,
		"buildInfoSha256": kernelBuildInfoSHA256,
		"size":            size,
		"restarted":       res.Restarted,
		"rolledBack":      res.RolledBack,
		"error":           res.Error,
		"kernel":          a.currentKernelInfo(),
	})
}
