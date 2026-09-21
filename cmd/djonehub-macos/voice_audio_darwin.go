//go:build darwin && cgo

package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gen2brain/malgo"
)

type coreAudioBridge struct {
	mu              sync.Mutex
	inventoryMu     sync.Mutex
	context         *malgo.AllocatedContext
	moduleCapture   *malgo.Device
	modulePlayback  *malgo.Device
	macCapture      *malgo.Device
	macPlayback     *malgo.Device
	downlinkBuffer  *pcmJitterBuffer
	uplinkBuffer    *pcmJitterBuffer
	status          voiceAudioStatus
	inventory       voiceAudioInventory
	selected        selectedVoiceDevices
	inventoryLoaded bool
	moduleLevel     atomic.Uint32
	macLevel        atomic.Uint32
	recordingMu     sync.Mutex
	recorder        atomic.Pointer[stereoCallRecorder]
	recordingStatus voiceRecordingStatus
}

type selectedVoiceDevices struct {
	moduleCapture  malgo.DeviceInfo
	modulePlayback malgo.DeviceInfo
	macCapture     malgo.DeviceInfo
	macPlayback    malgo.DeviceInfo
}

func newVoiceAudioBridge() voiceAudioBridge {
	return &coreAudioBridge{}
}

func initCoreAudioContext() (*malgo.AllocatedContext, error) {
	return malgo.InitContext([]malgo.Backend{malgo.BackendCoreaudio}, malgo.ContextConfig{}, nil)
}

func (b *coreAudioBridge) Inventory() voiceAudioInventory {
	b.inventoryMu.Lock()
	defer b.inventoryMu.Unlock()
	b.mu.Lock()
	if b.inventoryLoaded {
		inventory := b.inventory
		b.mu.Unlock()
		return inventory
	}
	b.mu.Unlock()

	context, err := initCoreAudioContext()
	if err != nil {
		return voiceAudioInventory{Error: fmt.Sprintf("初始化 CoreAudio 失败: %v", err)}
	}
	defer func() {
		_ = context.Uninit()
		context.Free()
	}()

	selected, inventory, err := selectVoiceAudioDevices(context)
	if err != nil {
		inventory.Error = err.Error()
		b.cacheInventory(selectedVoiceDevices{}, inventory, false)
		return inventory
	}
	inventory.Available = true
	inventory.ModuleCapture = selected.moduleCapture.Name()
	inventory.ModulePlayback = selected.modulePlayback.Name()
	inventory.MacCapture = selected.macCapture.Name()
	inventory.MacPlayback = selected.macPlayback.Name()
	b.cacheInventory(selected, inventory, true)
	return inventory
}

func (b *coreAudioBridge) cacheInventory(selected selectedVoiceDevices, inventory voiceAudioInventory, loaded bool) {
	b.mu.Lock()
	b.selected = selected
	b.inventory = inventory
	b.inventoryLoaded = loaded
	b.mu.Unlock()
}

func (b *coreAudioBridge) Start() error {
	b.mu.Lock()
	if b.status.Running {
		b.mu.Unlock()
		return nil
	}
	if b.status.Stopping {
		b.mu.Unlock()
		return fmt.Errorf("上一次音频桥仍在停止，请稍后重试")
	}
	b.mu.Unlock()

	context, err := initCoreAudioContext()
	if err != nil {
		return b.recordStartError(fmt.Errorf("初始化 CoreAudio 失败: %w", err))
	}
	// USB audio object IDs change whenever the modem reboots or re-enumerates.
	// Always select devices from the same fresh context used to open them.
	selected, inventory, err := selectVoiceAudioDevices(context)
	if err != nil {
		_ = context.Uninit()
		context.Free()
		return b.recordStartError(fmt.Errorf("USB 音频端点不可用: %w", err))
	}
	inventory.Available = true
	inventory.ModuleCapture = selected.moduleCapture.Name()
	inventory.ModulePlayback = selected.modulePlayback.Name()
	inventory.MacCapture = selected.macCapture.Name()
	inventory.MacPlayback = selected.macPlayback.Name()
	b.cacheInventory(selected, inventory, true)
	downlinkBuffer := newVoiceJitterBuffer()
	uplinkBuffer := newVoiceJitterBuffer()
	moduleCapture, err := initVoiceCaptureDevice(
		context, selected.moduleCapture, downlinkBuffer, &b.moduleLevel,
		func(input []byte) {
			if recorder := b.recorder.Load(); recorder != nil {
				recorder.PushRemote(input)
			}
		},
	)
	if err != nil {
		_ = context.Uninit()
		context.Free()
		return b.recordStartError(fmt.Errorf("打开模块下行音频失败: %w", err))
	}
	macCapture, err := initVoiceCaptureDevice(
		context, selected.macCapture, uplinkBuffer, &b.macLevel,
		func(input []byte) {
			if recorder := b.recorder.Load(); recorder != nil {
				recorder.PushLocal(input)
			}
		},
	)
	if err != nil {
		moduleCapture.Uninit()
		_ = context.Uninit()
		context.Free()
		return b.recordStartError(fmt.Errorf("打开模块上行音频失败: %w", err))
	}

	modulePlayback, err := initVoicePlaybackDevice(context, selected.modulePlayback, uplinkBuffer)
	if err != nil {
		macCapture.Uninit()
		moduleCapture.Uninit()
		_ = context.Uninit()
		context.Free()
		return b.recordStartError(fmt.Errorf("打开模块上行音频失败: %w", err))
	}
	macPlayback, err := initVoicePlaybackDevice(context, selected.macPlayback, downlinkBuffer)
	if err != nil {
		modulePlayback.Uninit()
		macCapture.Uninit()
		moduleCapture.Uninit()
		_ = context.Uninit()
		context.Free()
		return b.recordStartError(fmt.Errorf("打开 Mac 下行播放失败: %w", err))
	}

	devices := []struct {
		device *malgo.Device
		label  string
	}{
		{modulePlayback, "模块上行播放"},
		{macPlayback, "Mac 下行播放"},
		{moduleCapture, "模块下行采集"},
		{macCapture, "Mac 麦克风采集"},
	}
	started := make([]*malgo.Device, 0, len(devices))
	for _, item := range devices {
		if err := item.device.Start(); err != nil {
			for i := len(started) - 1; i >= 0; i-- {
				_ = started[i].Stop()
			}
			macPlayback.Uninit()
			modulePlayback.Uninit()
			macCapture.Uninit()
			moduleCapture.Uninit()
			_ = context.Uninit()
			context.Free()
			return b.recordStartError(fmt.Errorf("启动%s失败: %w", item.label, err))
		}
		started = append(started, item.device)
	}

	b.mu.Lock()
	b.context = context
	b.moduleCapture = moduleCapture
	b.modulePlayback = modulePlayback
	b.macCapture = macCapture
	b.macPlayback = macPlayback
	b.downlinkBuffer = downlinkBuffer
	b.uplinkBuffer = uplinkBuffer
	b.status = voiceAudioStatus{
		Running:        true,
		ModuleCapture:  selected.moduleCapture.Name(),
		ModulePlayback: selected.modulePlayback.Name(),
		MacCapture:     selected.macCapture.Name(),
		MacPlayback:    selected.macPlayback.Name(),
		SampleRate:     voiceSampleRate,
		Warning:        "当前为实验性双向音频桥接；建议佩戴耳机，避免扬声器回声进入麦克风。",
	}
	b.mu.Unlock()
	return nil
}

func (b *coreAudioBridge) recordStartError(err error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.status.Running = false
	b.status.Stopping = false
	b.status.LastError = err.Error()
	return err
}

func (b *coreAudioBridge) Stop() {
	_, _ = b.StopRecording()
	b.mu.Lock()
	if !b.status.Running && !b.status.Stopping {
		b.mu.Unlock()
		return
	}
	devices := []*malgo.Device{b.macCapture, b.moduleCapture, b.macPlayback, b.modulePlayback}
	downlinkBuffer, uplinkBuffer, context := b.downlinkBuffer, b.uplinkBuffer, b.context
	b.moduleCapture, b.modulePlayback, b.macCapture, b.macPlayback = nil, nil, nil, nil
	b.downlinkBuffer, b.uplinkBuffer, b.context = nil, nil, nil
	b.status.Running = false
	b.status.Stopping = true
	b.moduleLevel.Store(0)
	b.macLevel.Store(0)
	b.mu.Unlock()

	go func() {
		for _, device := range devices {
			if device != nil {
				_ = device.Stop()
				device.Uninit()
			}
		}
		if downlinkBuffer != nil {
			downlinkBuffer.Reset()
		}
		if uplinkBuffer != nil {
			uplinkBuffer.Reset()
		}
		if context != nil {
			_ = context.Uninit()
			context.Free()
		}
		b.mu.Lock()
		b.status.Stopping = false
		b.mu.Unlock()
	}()
}

func (b *coreAudioBridge) StartRecording() (voiceRecordingStatus, error) {
	b.recordingMu.Lock()
	defer b.recordingMu.Unlock()
	if recorder := b.recorder.Load(); recorder != nil {
		return b.recordingStatus, nil
	}
	b.mu.Lock()
	running := b.status.Running
	b.mu.Unlock()
	if !running {
		err := errors.New("请先启动 Mac 双向音频桥，再开始录音")
		b.recordingStatus.LastError = err.Error()
		return b.recordingStatus, err
	}
	directory, err := voiceRecordingsDirectory()
	if err != nil {
		b.recordingStatus.LastError = err.Error()
		return b.recordingStatus, err
	}
	now := time.Now()
	recorder, err := newStereoCallRecorder(directory, now)
	if err != nil {
		b.recordingStatus.LastError = err.Error()
		return b.recordingStatus, err
	}
	b.recorder.Store(recorder)
	b.recordingStatus = voiceRecordingStatus{
		Running:   true,
		StartedAt: &now,
		FileName:  filepath.Base(recorder.finalPath),
		Path:      recorder.finalPath,
	}
	return b.recordingStatus, nil
}

func (b *coreAudioBridge) StopRecording() (voiceRecordingStatus, error) {
	b.recordingMu.Lock()
	defer b.recordingMu.Unlock()
	recorder := b.recorder.Swap(nil)
	if recorder == nil {
		return b.recordingStatus, nil
	}
	status, err := recorder.Stop()
	b.recordingStatus = status
	return status, err
}

func (b *coreAudioBridge) RecordingStatus() voiceRecordingStatus {
	b.recordingMu.Lock()
	defer b.recordingMu.Unlock()
	status := b.recordingStatus
	if status.Running && status.StartedAt != nil {
		status.DurationMilliseconds = time.Since(*status.StartedAt).Milliseconds()
	}
	return status
}

func (b *coreAudioBridge) Status() voiceAudioStatus {
	b.mu.Lock()
	status := b.status
	downlinkBuffer, uplinkBuffer := b.downlinkBuffer, b.uplinkBuffer
	b.mu.Unlock()
	status.ModuleLevel = b.moduleLevel.Load()
	status.MacLevel = b.macLevel.Load()
	if downlinkBuffer != nil {
		status.DroppedFrames += downlinkBuffer.DroppedFrames()
		status.StarvedFrames += downlinkBuffer.StarvedFrames()
	}
	if uplinkBuffer != nil {
		status.DroppedFrames += uplinkBuffer.DroppedFrames()
		status.StarvedFrames += uplinkBuffer.StarvedFrames()
	}
	return status
}

func newVoiceJitterBuffer() *pcmJitterBuffer {
	bytesPerSecond := int(voiceSampleRate) * 2
	return newPCMJitterBuffer(bytesPerSecond*2, bytesPerSecond*60/1000)
}

func initVoiceCaptureDevice(
	context *malgo.AllocatedContext,
	capture malgo.DeviceInfo,
	buffer *pcmJitterBuffer,
	level *atomic.Uint32,
	onPCM func([]byte),
) (*malgo.Device, error) {
	config := malgo.DefaultDeviceConfig(malgo.Capture)
	config.Capture.DeviceID = capture.ID.Pointer()
	config.Capture.Format = malgo.FormatS16
	config.Capture.Channels = 1
	config.SampleRate = voiceSampleRate
	config.PeriodSizeInMilliseconds = 20
	config.PerformanceProfile = malgo.LowLatency

	callbacks := malgo.DeviceCallbacks{Data: func(_ []byte, input []byte, _ uint32) {
		buffer.Write(input)
		level.Store(pcmPeakPercent(input))
		if onPCM != nil {
			onPCM(input)
		}
	}}
	return malgo.InitDevice(context.Context, config, callbacks)
}

func initVoicePlaybackDevice(
	context *malgo.AllocatedContext,
	playback malgo.DeviceInfo,
	buffer *pcmJitterBuffer,
) (*malgo.Device, error) {
	config := malgo.DefaultDeviceConfig(malgo.Playback)
	config.Playback.DeviceID = playback.ID.Pointer()
	config.Playback.Format = malgo.FormatS16
	config.Playback.Channels = 1
	config.SampleRate = voiceSampleRate
	config.PeriodSizeInMilliseconds = 20
	config.PerformanceProfile = malgo.LowLatency
	callbacks := malgo.DeviceCallbacks{Data: func(output, _ []byte, _ uint32) {
		buffer.Read(output)
	}}
	return malgo.InitDevice(context.Context, config, callbacks)
}

func selectVoiceAudioDevices(context *malgo.AllocatedContext) (selectedVoiceDevices, voiceAudioInventory, error) {
	captures, err := context.Devices(malgo.Capture)
	if err != nil {
		return selectedVoiceDevices{}, voiceAudioInventory{}, fmt.Errorf("枚举录音设备失败: %w", err)
	}
	playbacks, err := context.Devices(malgo.Playback)
	if err != nil {
		return selectedVoiceDevices{}, voiceAudioInventory{}, fmt.Errorf("枚举播放设备失败: %w", err)
	}

	inventory := voiceAudioInventory{Devices: make([]voiceAudioDevice, 0, len(captures)+len(playbacks))}
	for i := range captures {
		inventory.Devices = append(inventory.Devices, voiceAudioDevice{
			Name: captures[i].Name(), Direction: "capture", Default: captures[i].IsDefault != 0,
		})
	}
	for i := range playbacks {
		inventory.Devices = append(inventory.Devices, voiceAudioDevice{
			Name: playbacks[i].Name(), Direction: "playback", Default: playbacks[i].IsDefault != 0,
		})
	}

	moduleCapture, ok := findAudioDevice(captures, isModuleCapture)
	if !ok {
		return selectedVoiceDevices{}, inventory, fmt.Errorf("未找到模块录音端点 AC Interface；请先启用 USB UAC 并重启模块")
	}
	modulePlayback, ok := findAudioDevice(playbacks, isModulePlayback)
	if !ok {
		return selectedVoiceDevices{}, inventory, fmt.Errorf("未找到模块播放端点 AS Interface；请先启用 USB UAC 并重启模块")
	}
	macCapture, ok := findPreferredMacDevice(captures, isModuleCapture)
	if !ok {
		return selectedVoiceDevices{}, inventory, fmt.Errorf("未找到可用的 Mac 麦克风")
	}
	macPlayback, ok := findPreferredMacDevice(playbacks, isModulePlayback)
	if !ok {
		return selectedVoiceDevices{}, inventory, fmt.Errorf("未找到可用的 Mac 扬声器或耳机")
	}

	return selectedVoiceDevices{
		moduleCapture: moduleCapture, modulePlayback: modulePlayback,
		macCapture: macCapture, macPlayback: macPlayback,
	}, inventory, nil
}

func findAudioDevice(devices []malgo.DeviceInfo, match func(string) bool) (malgo.DeviceInfo, bool) {
	for i := range devices {
		if match(devices[i].Name()) {
			return devices[i], true
		}
	}
	return malgo.DeviceInfo{}, false
}

func findPreferredMacDevice(devices []malgo.DeviceInfo, moduleMatch func(string) bool) (malgo.DeviceInfo, bool) {
	for i := range devices {
		if devices[i].IsDefault != 0 && !moduleMatch(devices[i].Name()) {
			return devices[i], true
		}
	}
	for i := range devices {
		if !moduleMatch(devices[i].Name()) {
			return devices[i], true
		}
	}
	return malgo.DeviceInfo{}, false
}

func isModuleCapture(name string) bool {
	value := strings.ToLower(strings.TrimSpace(name))
	return value == "ac interface" || (strings.Contains(value, "baiwang") && strings.Contains(value, "capture"))
}

func isModulePlayback(name string) bool {
	value := strings.ToLower(strings.TrimSpace(name))
	return value == "as interface" || (strings.Contains(value, "baiwang") && strings.Contains(value, "playback"))
}
