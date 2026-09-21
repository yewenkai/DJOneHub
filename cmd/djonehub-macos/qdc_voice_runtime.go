package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	qdcVoiceRuntimeCommit  = "0443dfdaf8aec086fd76ba2ee9152fd908114524"
	qdcVoiceRuntimeVersion = "qdc507-3.18.44-voice-20260712.5"
	qdcVoiceKernelRelease  = "3.18.44"
	qdcADBServerPort       = "5039"
	qdcRemoteDirectory     = "/tmp/djonehub-call"
	qdcRoutePIDPath        = "/run/djonehub-voice-route.pid"
	qdcCalibrationPIDPath  = "/run/djonehub-call-alsaucm.pid"
	qdcFreshBootMinUptime  = 18 * time.Second
	qdcFreshBootMaxUptime  = 120 * time.Second
)

var qdcVoiceRuntimeBaseURL = "https://raw.githubusercontent.com/moluncn/mavo/" +
	qdcVoiceRuntimeCommit + "/Resources/ModuleVoice/"

type qdcRuntimeArtifact struct {
	Name   string
	Size   int64
	SHA256 string
	Mode   os.FileMode
	Deploy bool
}

var qdcRuntimeArtifacts = []qdcRuntimeArtifact{
	{Name: "qdc507_aprv3.ko", Size: 36_664, SHA256: "3d82d3dec4f1e323201bba87156df9d41438e08314097353f2607f9117211d4a", Mode: 0o600, Deploy: true},
	{Name: "qdc507_voice.ko", Size: 999_236, SHA256: "ed3821682d5309969a01c764192c83feff9669c61ef237c69475cd1619cf296c", Mode: 0o600, Deploy: true},
	{Name: "mavo-pcm-bridge.armv7", Size: 17_860, SHA256: "88d47c15e61d1428a59c821fed804c2e6490e82859a085062f21966b58d167fc", Mode: 0o700, Deploy: true},
	{Name: "manifest.json", Size: 729, SHA256: "f4f6c266ced7015d4e61d993a6e31247c26a9e85a8fdf1c6d842c459e1e2970a", Mode: 0o600},
	{Name: "COPYING-GPL-2.0", Size: 18_693, SHA256: "af8067302947c01fd9eee72befa54c7e3ef8a48fecde7fd71277f2290b2bf0f7", Mode: 0o600},
	{Name: "MODULE-REPORT.md", Size: 7_443, SHA256: "fb9d58336bcfdad8938d7833c113a815c2153d9a04564eb73cddabea737f8be2", Mode: 0o600},
}

type qdcVoiceRuntimeStatus struct {
	Phase           string `json:"phase"`
	Installed       bool   `json:"installed"`
	Prepared        bool   `json:"prepared"`
	Active          bool   `json:"active"`
	ADBAvailable    bool   `json:"adb_available"`
	ADBEnabled      bool   `json:"adb_enabled"`
	CurrentArtifact string `json:"current_artifact,omitempty"`
	CompletedBytes  int64  `json:"completed_bytes,omitempty"`
	TotalBytes      int64  `json:"total_bytes,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	RuntimeVersion  string `json:"runtime_version"`
	UpstreamCommit  string `json:"upstream_commit"`
}

type moduleVoiceRuntime interface {
	Status() qdcVoiceRuntimeStatus
	ObserveUSBCfg(string)
	Install(context.Context) error
	Prepare(context.Context) error
	StartRoute(context.Context) error
	StopRoute(context.Context) error
	RestoreUSB(context.Context) error
	Shutdown()
}

type qdcVoiceRuntime struct {
	mu sync.Mutex

	runAT          func(string, time.Duration) (string, error)
	runSensitiveAT func(string, time.Duration) (string, error)
	httpClient     *http.Client
	root           string
	adbPath        string
	serial         string
	status         qdcVoiceRuntimeStatus

	routeCmd      *exec.Cmd
	routeDone     chan error
	routeOutput   *synchronizedBuffer
	routeStopping bool
}

type synchronizedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *synchronizedBuffer) Write(input []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(input)
}

func (b *synchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type qdcUSBCfg struct {
	VendorID  uint16    `json:"vendor_id"`
	ProductID uint16    `json:"product_id"`
	Functions []int     `json:"functions"`
	SavedAt   time.Time `json:"saved_at"`
}

func newQDCVoiceRuntime(
	runAT func(string, time.Duration) (string, error),
	runSensitiveAT func(string, time.Duration) (string, error),
) moduleVoiceRuntime {
	configDir, err := os.UserConfigDir()
	root := ""
	if err == nil {
		root = filepath.Join(configDir, "DJOneHub", "VoiceRuntime", qdcVoiceRuntimeVersion)
	}
	runtime := &qdcVoiceRuntime{
		runAT:          runAT,
		runSensitiveAT: runSensitiveAT,
		httpClient:     &http.Client{Timeout: 3 * time.Minute},
		root:           root,
		status: qdcVoiceRuntimeStatus{
			Phase: "unavailable", RuntimeVersion: qdcVoiceRuntimeVersion,
			UpstreamCommit: qdcVoiceRuntimeCommit, TotalBytes: qdcRuntimeTotalBytes(),
		},
	}
	if root != "" && runtime.verifyInstalled() == nil {
		runtime.status.Installed = true
		runtime.status.Phase = "ready"
	}
	if adbPath, findErr := findADBExecutable(); findErr == nil {
		runtime.adbPath = adbPath
		runtime.status.ADBAvailable = true
	}
	return runtime
}

func qdcRuntimeTotalBytes() int64 {
	var total int64
	for _, artifact := range qdcRuntimeArtifacts {
		total += artifact.Size
	}
	return total
}

func (r *qdcVoiceRuntime) Status() qdcVoiceRuntimeStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

func (r *qdcVoiceRuntime) ObserveUSBCfg(response string) {
	config, err := parseQDCUSBCfg(response)
	if err != nil || config.Validate() != nil {
		return
	}
	r.mu.Lock()
	r.status.ADBEnabled = config.Functions[5] != 0
	r.mu.Unlock()
}

func (r *qdcVoiceRuntime) setFailure(err error) error {
	r.mu.Lock()
	r.status.Phase = "failed"
	r.status.LastError = err.Error()
	r.status.Active = false
	r.mu.Unlock()
	return err
}

func (r *qdcVoiceRuntime) Install(ctx context.Context) error {
	r.mu.Lock()
	if r.status.Active {
		r.mu.Unlock()
		return errors.New("通话音频路由运行中，不能更新运行组件")
	}
	r.status.Phase = "downloading"
	r.status.LastError = ""
	r.status.CurrentArtifact = ""
	r.status.CompletedBytes = 0
	r.mu.Unlock()

	if r.root == "" {
		return r.setFailure(errors.New("无法定位 DJOneHub 用户数据目录"))
	}
	if err := ensureSafeDirectory(r.root); err != nil {
		return r.setFailure(err)
	}
	var completed int64
	for _, artifact := range qdcRuntimeArtifacts {
		r.mu.Lock()
		r.status.CurrentArtifact = artifact.Name
		r.status.CompletedBytes = completed
		r.mu.Unlock()
		path := filepath.Join(r.root, artifact.Name)
		if err := verifyRuntimeArtifact(path, artifact); err != nil {
			if err := r.downloadArtifact(ctx, path, artifact); err != nil {
				return r.setFailure(err)
			}
		}
		completed += artifact.Size
	}
	if err := r.verifyInstalled(); err != nil {
		return r.setFailure(err)
	}
	r.mu.Lock()
	r.status.Phase = "ready"
	r.status.Installed = true
	r.status.CurrentArtifact = ""
	r.status.CompletedBytes = completed
	r.status.LastError = ""
	r.mu.Unlock()
	return nil
}

func (r *qdcVoiceRuntime) downloadArtifact(ctx context.Context, path string, artifact qdcRuntimeArtifact) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, qdcVoiceRuntimeBaseURL+artifact.Name, nil)
	if err != nil {
		return fmt.Errorf("创建 %s 下载请求失败: %w", artifact.Name, err)
	}
	response, err := r.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("下载 %s 失败: %w", artifact.Name, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("下载 %s 失败: HTTP %d", artifact.Name, response.StatusCode)
	}
	if response.Request == nil || response.Request.URL.Scheme != "https" ||
		response.Request.URL.Host != "raw.githubusercontent.com" {
		return fmt.Errorf("下载 %s 被重定向到不受信任的地址", artifact.Name)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, artifact.Size+1))
	if err != nil {
		return fmt.Errorf("读取 %s 失败: %w", artifact.Name, err)
	}
	if int64(len(data)) != artifact.Size {
		return fmt.Errorf("%s 大小校验失败: %d/%d", artifact.Name, len(data), artifact.Size)
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != artifact.SHA256 {
		return fmt.Errorf("%s SHA-256 校验失败", artifact.Name)
	}
	temporary, err := os.CreateTemp(r.root, ".download-*")
	if err != nil {
		return fmt.Errorf("创建 %s 临时文件失败: %w", artifact.Name, err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return fmt.Errorf("写入 %s 失败: %w", artifact.Name, err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("同步 %s 失败: %w", artifact.Name, err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("关闭 %s 失败: %w", artifact.Name, err)
	}
	if err := os.Chmod(temporaryPath, artifact.Mode); err != nil {
		return fmt.Errorf("设置 %s 权限失败: %w", artifact.Name, err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("保存 %s 失败: %w", artifact.Name, err)
	}
	return nil
}

func (r *qdcVoiceRuntime) verifyInstalled() error {
	if r.root == "" {
		return errors.New("运行组件目录不可用")
	}
	if err := requireSafeDirectory(r.root); err != nil {
		return err
	}
	for _, artifact := range qdcRuntimeArtifacts {
		if err := verifyRuntimeArtifact(filepath.Join(r.root, artifact.Name), artifact); err != nil {
			return err
		}
	}
	return nil
}

func ensureSafeDirectory(path string) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("创建运行组件父目录失败: %w", err)
	}
	if info, err := os.Lstat(parent); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("运行组件父目录不安全")
	}
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("创建运行组件目录失败: %w", err)
	}
	return requireSafeDirectory(path)
}

func requireSafeDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("运行组件目录不可用: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("运行组件目录不是安全的普通目录")
	}
	return nil
}

func verifyRuntimeArtifact(path string, artifact qdcRuntimeArtifact) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("缺少运行组件 %s", artifact.Name)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("运行组件 %s 不是安全的普通文件", artifact.Name)
	}
	if info.Size() != artifact.Size {
		return fmt.Errorf("运行组件 %s 大小不匹配", artifact.Name)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读取运行组件 %s 失败: %w", artifact.Name, err)
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != artifact.SHA256 {
		return fmt.Errorf("运行组件 %s SHA-256 不匹配", artifact.Name)
	}
	return nil
}

func findADBExecutable() (string, error) {
	if configured := strings.TrimSpace(os.Getenv("DJONEHUB_ADB")); configured != "" {
		if info, err := os.Stat(configured); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return configured, nil
		}
	}
	if path, err := exec.LookPath("adb"); err == nil {
		return path, nil
	}
	candidates := []string{"/opt/homebrew/bin/adb", "/usr/local/bin/adb"}
	if userHome, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(userHome, "Library", "Android", "sdk", "platform-tools", "adb"))
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", errors.New("未找到 adb；请安装 Android platform-tools，或用 DJONEHUB_ADB 指定路径")
}

func (r *qdcVoiceRuntime) Prepare(ctx context.Context) error {
	if err := r.verifyInstalled(); err != nil {
		return r.setFailure(errors.New("请先安装并校验 QDC507 音频组件"))
	}
	r.mu.Lock()
	r.status.Phase = "preparing"
	r.status.Installed = true
	r.status.Prepared = false
	r.status.Active = false
	r.status.LastError = ""
	adbPath := r.adbPath
	r.mu.Unlock()
	if adbPath == "" {
		var err error
		adbPath, err = findADBExecutable()
		if err != nil {
			return r.setFailure(err)
		}
		r.mu.Lock()
		r.adbPath = adbPath
		r.status.ADBAvailable = true
		r.mu.Unlock()
	}

	if err := r.authorizeADB(); err != nil {
		return r.setFailure(err)
	}
	configResponse, err := r.runAT(`AT+QCFG="usbcfg"`, 5*time.Second)
	if err != nil {
		return r.setFailure(fmt.Errorf("读取模块 USB 配置失败: %w", err))
	}
	config, err := parseQDCUSBCfg(configResponse)
	if err != nil {
		return r.setFailure(err)
	}
	if err := config.Validate(); err != nil {
		return r.setFailure(err)
	}
	if config.Functions[5] != 0 {
		r.mu.Lock()
		r.status.ADBEnabled = true
		r.mu.Unlock()
	}
	rebooted := false
	if config.Functions[5] == 0 {
		if err := r.saveUSBBackup(config); err != nil {
			return r.setFailure(err)
		}
		config.Functions[5] = 1
		if response, commandErr := r.runAT(config.Command(), 8*time.Second); commandErr != nil || atCommandFailed(response) {
			if commandErr != nil {
				return r.setFailure(fmt.Errorf("启用模块 ADB 接口失败: %w", commandErr))
			}
			return r.setFailure(errors.New("模块拒绝启用 ADB 接口"))
		}
		r.mu.Lock()
		r.status.ADBEnabled = true
		r.mu.Unlock()
		if _, rebootErr := r.runAT("AT+CFUN=1,1", 8*time.Second); rebootErr != nil {
			return r.setFailure(fmt.Errorf("重启模块以启用 ADB 失败: %w", rebootErr))
		}
		rebooted = true
	}

	var serial string
	if rebooted {
		serial, err = r.waitForFreshADB(ctx, 80*time.Second)
	} else {
		serial, err = r.waitForADB(ctx, 65*time.Second)
	}
	if err != nil {
		return r.setFailure(err)
	}
	r.mu.Lock()
	r.serial = serial
	r.status.ADBEnabled = true
	r.mu.Unlock()

	if err := r.prepareModule(ctx); err != nil {
		return r.setFailure(err)
	}
	r.mu.Lock()
	r.status.Phase = "prepared"
	r.status.Prepared = true
	r.status.LastError = ""
	r.mu.Unlock()
	return nil
}

func (r *qdcVoiceRuntime) authorizeADB() error {
	response, err := r.runAT("AT+QADBKEY?", 5*time.Second)
	if err != nil {
		return fmt.Errorf("读取 QADBKEY 挑战值失败: %w", err)
	}
	challenge, err := parseQDCADBChallenge(response)
	if err != nil {
		return err
	}
	answer, err := deriveQDCADBResponse(challenge)
	if err != nil {
		return err
	}
	response, err = r.runSensitiveAT(`AT+QADBKEY="`+answer+`"`, 8*time.Second)
	answer = ""
	if err != nil {
		return errors.New("QADBKEY 授权失败")
	}
	if atCommandFailed(response) {
		return errors.New("模块拒绝 QADBKEY 授权")
	}
	return nil
}

var qdcUSBCfgPattern = regexp.MustCompile(`(?i)\+QCFG:\s*"usbcfg"\s*,\s*(0x[0-9a-f]+|[0-9]+)\s*,\s*(0x[0-9a-f]+|[0-9]+)((?:\s*,\s*[01])+)`)

func parseQDCUSBCfg(response string) (qdcUSBCfg, error) {
	clean := strings.ReplaceAll(response, "\r", "")
	match := qdcUSBCfgPattern.FindStringSubmatch(clean)
	if len(match) != 4 {
		return qdcUSBCfg{}, errors.New("无法解析模块 USB 配置")
	}
	parseID := func(value string) (uint16, error) {
		base := 10
		if strings.HasPrefix(strings.ToLower(value), "0x") {
			base = 16
			value = value[2:]
		}
		parsed, err := strconv.ParseUint(value, base, 16)
		return uint16(parsed), err
	}
	vendor, err := parseID(match[1])
	if err != nil {
		return qdcUSBCfg{}, errors.New("USB Vendor ID 无效")
	}
	product, err := parseID(match[2])
	if err != nil {
		return qdcUSBCfg{}, errors.New("USB Product ID 无效")
	}
	parts := strings.Split(match[3], ",")
	functions := make([]int, 0, len(parts)-1)
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		value, parseErr := strconv.Atoi(part)
		if parseErr != nil || (value != 0 && value != 1) {
			return qdcUSBCfg{}, errors.New("USB 功能位无效")
		}
		functions = append(functions, value)
	}
	return qdcUSBCfg{VendorID: vendor, ProductID: product, Functions: functions}, nil
}

func (c qdcUSBCfg) Command() string {
	parts := []string{fmt.Sprintf("0x%04X", c.VendorID), fmt.Sprintf("0x%04X", c.ProductID)}
	for _, value := range c.Functions {
		parts = append(parts, strconv.Itoa(value))
	}
	return `AT+QCFG="usbcfg",` + strings.Join(parts, ",")
}

func (c qdcUSBCfg) Validate() error {
	if _, ok := supportedUSBDeviceIdentity(int(c.VendorID), int(c.ProductID)); !ok {
		return fmt.Errorf("USB 配置设备标识不受支持: %04x:%04x", c.VendorID, c.ProductID)
	}
	if len(c.Functions) < 6 || len(c.Functions) > 12 {
		return errors.New("USB 配置功能位数量无效")
	}
	for _, value := range c.Functions {
		if value != 0 && value != 1 {
			return errors.New("USB 配置包含无效功能位")
		}
	}
	return nil
}

func (r *qdcVoiceRuntime) backupPath() string {
	return filepath.Join(filepath.Dir(r.root), "usb-config-before-adb.json")
}

func (r *qdcVoiceRuntime) saveUSBBackup(config qdcUSBCfg) error {
	path := r.backupPath()
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("已有 USB 配置备份不是安全的普通文件")
		}
		data, readErr := os.ReadFile(path)
		var existing qdcUSBCfg
		if readErr != nil || json.Unmarshal(data, &existing) != nil || existing.Validate() != nil || existing.Functions[5] != 0 {
			return errors.New("已有 USB 配置备份无效，拒绝覆盖")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("检查 USB 配置备份失败: %w", err)
	}
	config.SavedAt = time.Now()
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化 USB 配置备份失败: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("创建 USB 配置备份目录失败: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".usb-backup-*")
	if err != nil {
		return fmt.Errorf("创建 USB 配置备份失败: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return fmt.Errorf("写入 USB 配置备份失败: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	_ = os.Chmod(temporaryPath, 0o600)
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("保存 USB 配置备份失败: %w", err)
	}
	return nil
}

func (r *qdcVoiceRuntime) waitForADB(ctx context.Context, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	var lastOutput string
	for time.Now().Before(deadline) {
		attemptCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		output, _ := r.runADB(attemptCtx, "devices", "-l")
		cancel()
		lastOutput = output
		serials := parseADBDevices(output)
		if len(serials) == 1 {
			probeCtx, probeCancel := context.WithTimeout(ctx, 5*time.Second)
			probe, probeErr := r.runADBForSerial(probeCtx, serials[0], "shell", "id -u")
			probeCancel()
			if probeErr == nil && strings.TrimSpace(probe) == "0" {
				return serials[0], nil
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if strings.Contains(lastOutput, "unauthorized") {
		return "", errors.New("模块 ADB 未授权；请重新执行准备")
	}
	return "", errors.New("等待模块 ADB 接口超时")
}

func (r *qdcVoiceRuntime) waitForFreshADB(ctx context.Context, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	var lastOutput string
	for time.Now().Before(deadline) {
		attemptCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		output, _ := r.runADB(attemptCtx, "devices", "-l")
		cancel()
		lastOutput = output
		serials := parseADBDevices(output)
		if len(serials) == 1 {
			probeCtx, probeCancel := context.WithTimeout(ctx, 5*time.Second)
			probe, probeErr := r.runADBForSerial(probeCtx, serials[0], "shell", "id -u; cat /proc/uptime")
			probeCancel()
			uid, uptime, parseErr := parseADBFreshBootProbe(probe)
			if probeErr == nil && parseErr == nil && uid == "0" && uptime >= qdcFreshBootMinUptime && uptime <= qdcFreshBootMaxUptime {
				return serials[0], nil
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if strings.Contains(lastOutput, "unauthorized") {
		return "", errors.New("模块 ADB 未授权；请重新执行准备")
	}
	return "", errors.New("等待模块重启并稳定超时")
}

func parseADBFreshBootProbe(output string) (string, time.Duration, error) {
	lines := strings.Fields(strings.ReplaceAll(output, "\r", ""))
	if len(lines) < 2 {
		return "", 0, errors.New("ADB 启动探测结果不完整")
	}
	uptimeSeconds, err := strconv.ParseFloat(lines[1], 64)
	if err != nil || uptimeSeconds < 0 {
		return "", 0, errors.New("ADB 启动时间无效")
	}
	return lines[0], time.Duration(uptimeSeconds * float64(time.Second)), nil
}

func parseADBDevices(output string) []string {
	var serials []string
	for _, line := range strings.Split(strings.ReplaceAll(output, "\r", ""), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == "device" && fields[0] != "List" {
			serials = append(serials, fields[0])
		}
	}
	return serials
}

func (r *qdcVoiceRuntime) adbCommand(ctx context.Context, serial string, args ...string) *exec.Cmd {
	base := []string{"-P", qdcADBServerPort}
	if serial != "" {
		base = append(base, "-s", serial)
	}
	command := exec.CommandContext(ctx, r.adbPath, append(base, args...)...)
	command.Env = append(os.Environ(), "ADB_LIBUSB=0")
	return command
}

func (r *qdcVoiceRuntime) runADB(ctx context.Context, args ...string) (string, error) {
	output, err := r.adbCommand(ctx, "", args...).CombinedOutput()
	if err != nil {
		return string(output), fmt.Errorf("adb %s 失败: %w: %s", args[0], err, strings.TrimSpace(string(output)))
	}
	return string(output), nil
}

func (r *qdcVoiceRuntime) runADBForSerial(ctx context.Context, serial string, args ...string) (string, error) {
	output, err := r.adbCommand(ctx, serial, args...).CombinedOutput()
	if err != nil {
		return string(output), fmt.Errorf("adb %s 失败: %w: %s", args[0], err, strings.TrimSpace(string(output)))
	}
	return string(output), nil
}

func (r *qdcVoiceRuntime) shell(ctx context.Context, command string) (string, error) {
	r.mu.Lock()
	serial := r.serial
	r.mu.Unlock()
	if serial == "" {
		return "", errors.New("模块 ADB 尚未连接")
	}
	return r.runADBForSerial(ctx, serial, "shell", command)
}

func (r *qdcVoiceRuntime) prepareModule(ctx context.Context) error {
	commandCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	kernel, err := r.shell(commandCtx, "uname -r")
	cancel()
	if err != nil {
		return fmt.Errorf("读取模块内核版本失败: %w", err)
	}
	if strings.TrimSpace(kernel) != qdcVoiceKernelRelease {
		return fmt.Errorf("模块内核版本不兼容: 当前 %s，需要 %s", strings.TrimSpace(kernel), qdcVoiceKernelRelease)
	}

	commandCtx, cancel = context.WithTimeout(ctx, 8*time.Second)
	_, err = r.shell(commandCtx, "mkdir -p '"+qdcRemoteDirectory+"' && chmod 700 '"+qdcRemoteDirectory+"'")
	cancel()
	if err != nil {
		return fmt.Errorf("创建模块临时目录失败: %w", err)
	}
	r.mu.Lock()
	serial := r.serial
	r.mu.Unlock()
	for _, artifact := range qdcRuntimeArtifacts {
		if !artifact.Deploy {
			continue
		}
		pushCtx, pushCancel := context.WithTimeout(ctx, 40*time.Second)
		_, pushErr := r.runADBForSerial(pushCtx, serial, "push", filepath.Join(r.root, artifact.Name), qdcRemoteDirectory+"/"+artifact.Name)
		pushCancel()
		if pushErr != nil {
			return fmt.Errorf("上传 %s 失败: %w", artifact.Name, pushErr)
		}
	}
	commandCtx, cancel = context.WithTimeout(ctx, 8*time.Second)
	_, err = r.shell(commandCtx, "chmod 600 '"+qdcRemoteDirectory+"/qdc507_aprv3.ko' '"+qdcRemoteDirectory+"/qdc507_voice.ko'; chmod 700 '"+qdcRemoteDirectory+"/mavo-pcm-bridge.armv7'")
	cancel()
	if err != nil {
		return err
	}

	for _, module := range []struct{ file, name string }{{"qdc507_aprv3.ko", "qdc507_aprv3"}, {"qdc507_voice.ko", "qdc507_voice"}} {
		checkCtx, checkCancel := context.WithTimeout(ctx, 25*time.Second)
		command := "grep -q '^" + module.name + " ' /proc/modules || insmod '" + qdcRemoteDirectory + "/" + module.file + "'"
		_, moduleErr := r.shell(checkCtx, command)
		checkCancel()
		if moduleErr != nil {
			diagnosticCtx, diagnosticCancel := context.WithTimeout(ctx, 5*time.Second)
			diagnostics, _ := r.shell(diagnosticCtx, "dmesg | tail -n 80")
			diagnosticCancel()
			return fmt.Errorf("加载 %s 失败: %v\n%s", module.file, moduleErr, strings.TrimSpace(diagnostics))
		}
	}

	waitCtx, waitCancel := context.WithTimeout(ctx, 25*time.Second)
	_, err = r.shell(waitCtx, `ready=0; n=0; while test "$n" -lt 100; do if test -c /dev/snd/controlC0 && test -c /dev/snd/pcmC0D4p && test -c /dev/snd/pcmC0D4c && test -c /dev/snd/pcmC0D5p && test -c /dev/snd/pcmC0D6c && grep -Fq 'mdm9607-tomtom-i2s-snd-card' /proc/asound/cards; then ready=1; break; fi; sleep 0.2; n=$((n+1)); done; test "$ready" -eq 1`)
	waitCancel()
	if err != nil {
		return fmt.Errorf("模块 VoLTE PCM 设备未就绪: %w", err)
	}
	if err := r.ensureCalibration(ctx); err != nil {
		return err
	}
	checkCtx, checkCancel := context.WithTimeout(ctx, 15*time.Second)
	_, err = r.shell(checkCtx, "'"+qdcRemoteDirectory+"/mavo-pcm-bridge.armv7' --check")
	checkCancel()
	if err != nil {
		return fmt.Errorf("模块 PCM helper 自检失败: %w", err)
	}
	return nil
}

func (r *qdcVoiceRuntime) ensureCalibration(ctx context.Context) error {
	command := `owned=0; if test -s '` + qdcCalibrationPIDPath + `'; then read pid expected < '` + qdcCalibrationPIDPath + `' || true; current=$(cut -d ' ' -f 22 "/proc/$pid/stat" 2>/dev/null); argv0=$(tr '\000' '\n' < "/proc/$pid/cmdline" 2>/dev/null | sed -n '1p'); test "$current" = "$expected" && test "$argv0" = /usr/bin/alsaucm_test && owned=1 || true; fi; if test "$owned" -eq 0; then rm -f /run/alsaucm_test '` + qdcCalibrationPIDPath + `' /run/djonehub-call-alsaucm.log; nohup /usr/bin/alsaucm_test </dev/null >>/run/djonehub-call-alsaucm.log 2>&1 & pid=$!; start=$(cut -d ' ' -f 22 "/proc/$pid/stat" 2>/dev/null); printf '%s %s\n' "$pid" "$start" > '` + qdcCalibrationPIDPath + `'; n=0; while test "$n" -lt 50 && test ! -p /run/alsaucm_test; do kill -0 "$pid" 2>/dev/null || exit 72; sleep 0.1; n=$((n+1)); done; test -p /run/alsaucm_test || exit 73; fi; if ! grep -q 'ACDB -> Sent VocProc Cal!' /run/djonehub-call-alsaucm.log 2>/dev/null; then printf 'open snd_soc_msm_9x07_Tomtom_I2S\n' > /run/alsaucm_test; printf 'set _verb VoLTE\n' > /run/alsaucm_test; printf 'set _enadev Auxpcm Rx\n' > /run/alsaucm_test; printf 'set _enadev Auxpcm Tx\n' > /run/alsaucm_test; n=0; while test "$n" -lt 100; do grep -q 'ACDB -> Sent VocProc Cal!' /run/djonehub-call-alsaucm.log 2>/dev/null && break; sleep 0.1; n=$((n+1)); done; fi; grep -q 'ACDB -> Sent VocProc Cal!' /run/djonehub-call-alsaucm.log`
	calibrationCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	_, err := r.shell(calibrationCtx, command)
	cancel()
	if err == nil {
		return nil
	}
	logCtx, logCancel := context.WithTimeout(ctx, 5*time.Second)
	logOutput, _ := r.shell(logCtx, "tail -n 80 /run/djonehub-call-alsaucm.log 2>/dev/null")
	logCancel()
	return fmt.Errorf("模块 VoLTE 音频校准失败: %v\n%s", err, strings.TrimSpace(logOutput))
}

func (r *qdcVoiceRuntime) StartRoute(ctx context.Context) error {
	r.mu.Lock()
	if r.status.Active {
		r.mu.Unlock()
		return nil
	}
	if !r.status.Prepared || r.serial == "" {
		r.mu.Unlock()
		return errors.New("QDC507 音频组件尚未准备")
	}
	r.status.Phase = "routing"
	r.status.LastError = ""
	serial := r.serial
	output := &synchronizedBuffer{}
	remote := `rm -f '` + qdcRoutePIDPath + `'; pid=$$; start=$(cut -d ' ' -f 22 "/proc/$pid/stat" 2>/dev/null); printf '%s %s\n' "$pid" "$start" > '` + qdcRoutePIDPath + `'; exec '` + qdcRemoteDirectory + `/mavo-pcm-bridge.armv7' --voice-route-session --verbose`
	cmd := r.adbCommand(context.Background(), serial, "shell", remote)
	cmd.Stdout = output
	cmd.Stderr = output
	if err := cmd.Start(); err != nil {
		r.mu.Unlock()
		return r.setFailure(fmt.Errorf("启动 QDC507 音频路由失败: %w", err))
	}
	done := make(chan error, 1)
	r.routeCmd = cmd
	r.routeDone = done
	r.routeOutput = output
	r.routeStopping = false
	r.mu.Unlock()
	go func() {
		err := cmd.Wait()
		done <- err
		r.mu.Lock()
		if r.routeCmd == cmd {
			intentionalStop := r.routeStopping
			r.routeCmd = nil
			r.routeDone = nil
			r.routeOutput = nil
			wasActive := r.status.Active
			r.status.Active = false
			if wasActive && !intentionalStop {
				r.status.Phase = "failed"
				if err != nil {
					r.status.LastError = "模块音频路由意外退出: " + err.Error()
				} else {
					r.status.LastError = "模块音频路由意外结束"
				}
			} else if intentionalStop && r.status.Prepared {
				r.status.Phase = "prepared"
				r.status.LastError = ""
			}
		}
		r.mu.Unlock()
	}()

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			if err == nil {
				err = errors.New("模块音频路由提前结束")
			}
			return r.setFailure(fmt.Errorf("模块音频路由启动失败: %v: %s", err, strings.TrimSpace(output.String())))
		default:
		}
		checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, readyErr := r.shell(checkCtx, qdcRouteReadyCommand())
		cancel()
		if readyErr == nil && strings.Contains(output.String(), "VoLTE route session active on hw:0,4") {
			r.mu.Lock()
			r.status.Phase = "active"
			r.status.Active = true
			r.status.LastError = ""
			r.mu.Unlock()
			return nil
		}
		select {
		case <-ctx.Done():
			_ = r.StopRoute(context.Background())
			return r.setFailure(ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
	_ = r.StopRoute(context.Background())
	return r.setFailure(fmt.Errorf("等待模块音频路由超时: %s", strings.TrimSpace(output.String())))
}

func qdcRouteReadyCommand() string {
	return `test -s '` + qdcRoutePIDPath + `' && read pid expected < '` + qdcRoutePIDPath + `' && test "$(cut -d ' ' -f 22 "/proc/$pid/stat" 2>/dev/null)" = "$expected" && test "$(tr '\000' '\n' < "/proc/$pid/cmdline" 2>/dev/null | sed -n '1p')" = '` + qdcRemoteDirectory + `/mavo-pcm-bridge.armv7' && test "$(cat /sys/class/android_usb/f_audio/audio_enable 2>/dev/null)" = 1 && grep -q '^state: RUNNING' /proc/asound/card0/pcm4p/sub0/status && grep -q '^state: RUNNING' /proc/asound/card0/pcm4c/sub0/status`
}

func (r *qdcVoiceRuntime) StopRoute(ctx context.Context) error {
	r.mu.Lock()
	cmd, done := r.routeCmd, r.routeDone
	serialReady := r.serial != ""
	r.mu.Unlock()
	if cmd == nil || !serialReady {
		r.mu.Lock()
		r.status.Active = false
		if r.status.Prepared {
			r.status.Phase = "prepared"
			r.status.LastError = ""
		}
		r.mu.Unlock()
		return nil
	}
	r.mu.Lock()
	r.status.Phase = "stopping"
	r.routeStopping = true
	r.mu.Unlock()
	stopCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	_, stopErr := r.shell(stopCtx, `if test -s '`+qdcRoutePIDPath+`'; then read pid expected < '`+qdcRoutePIDPath+`'; current=$(cut -d ' ' -f 22 "/proc/$pid/stat" 2>/dev/null); argv0=$(tr '\000' '\n' < "/proc/$pid/cmdline" 2>/dev/null | sed -n '1p'); if test "$current" = "$expected" && test "$argv0" = '`+qdcRemoteDirectory+`/mavo-pcm-bridge.armv7'; then kill -TERM "$pid"; fi; fi`)
	cancel()
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			select {
			case <-done:
			case <-time.After(time.Second):
			}
		}
	}
	r.mu.Lock()
	r.routeCmd = nil
	r.routeDone = nil
	r.routeOutput = nil
	r.routeStopping = false
	r.status.Active = false
	r.status.LastError = ""
	if r.status.Prepared {
		r.status.Phase = "prepared"
	} else {
		r.status.Phase = "ready"
	}
	r.mu.Unlock()
	if stopErr != nil {
		return fmt.Errorf("停止模块音频路由失败: %w", stopErr)
	}
	return nil
}

func (r *qdcVoiceRuntime) RestoreUSB(ctx context.Context) error {
	if err := r.StopRoute(ctx); err != nil {
		return r.setFailure(err)
	}
	data, err := os.ReadFile(r.backupPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("没有找到启用 ADB 前的 USB 配置备份")
		}
		return err
	}
	var config qdcUSBCfg
	if err := json.Unmarshal(data, &config); err != nil || config.Validate() != nil || config.Functions[5] != 0 {
		return errors.New("USB 配置备份无效")
	}
	response, err := r.runAT(config.Command(), 8*time.Second)
	if err != nil || atCommandFailed(response) {
		return r.setFailure(errors.New("恢复模块 USB 配置失败"))
	}
	if _, err := r.runAT("AT+CFUN=1,1", 8*time.Second); err != nil {
		return r.setFailure(fmt.Errorf("恢复配置后重启模块失败: %w", err))
	}
	r.mu.Lock()
	r.status.Prepared = false
	r.status.Active = false
	r.status.ADBEnabled = false
	r.status.Phase = "ready"
	r.serial = ""
	adbPath := r.adbPath
	r.mu.Unlock()
	if adbPath != "" {
		killCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _ = r.runADB(killCtx, "kill-server")
		cancel()
	}
	return nil
}

func (r *qdcVoiceRuntime) Shutdown() {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	_ = r.StopRoute(shutdownCtx)
}
