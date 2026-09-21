package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var voiceDialNumberPattern = regexp.MustCompile(`^\+?[0-9*#]{3,32}$`)

type voiceCall struct {
	ID         int    `json:"id"`
	Direction  string `json:"direction"`
	State      string `json:"state"`
	Number     string `json:"number,omitempty"`
	Type       int    `json:"type,omitempty"`
	Multiparty bool   `json:"multiparty"`
}

type voiceOverview struct {
	Available  bool                  `json:"available"`
	Calls      []voiceCall           `json:"calls"`
	Audio      voiceAudioStatus      `json:"audio"`
	Recording  voiceRecordingStatus  `json:"recording"`
	Inventory  voiceAudioInventory   `json:"inventory"`
	UACEnabled bool                  `json:"uac_enabled"`
	AudioRoute bool                  `json:"audio_route"`
	RouteMode  string                `json:"route_mode,omitempty"`
	Runtime    qdcVoiceRuntimeStatus `json:"runtime"`
	USBCfg     string                `json:"usbcfg,omitempty"`
	IMS        string                `json:"ims,omitempty"`
	Warning    string                `json:"warning,omitempty"`
	LastError  string                `json:"last_error,omitempty"`
}

type voiceService struct {
	mu              sync.Mutex
	runAT           func(string, time.Duration) (string, error)
	audio           voiceAudioBridge
	runtime         moduleVoiceRuntime
	demo            bool
	lastError       string
	audioRoute      bool
	routeMode       string
	routeAttempt    time.Time
	routeStarting   bool
	routeGeneration uint64
	callActive      bool
}

func newVoiceService(
	runAT func(string, time.Duration) (string, error),
	runSensitiveAT func(string, time.Duration) (string, error),
	demo bool,
) *voiceService {
	service := &voiceService{runAT: runAT, audio: newVoiceAudioBridge(), demo: demo}
	if !demo {
		service.runtime = newQDCVoiceRuntime(runAT, runSensitiveAT)
	}
	return service
}

func (a *app) currentVoiceService() *voiceService {
	a.voiceMu.Lock()
	defer a.voiceMu.Unlock()
	if a.voice == nil {
		a.voice = newVoiceService(a.runATCommand, a.runSensitiveATCommand, a.demo)
	}
	return a.voice
}

func (a *app) stopVoiceService() {
	a.voiceMu.Lock()
	service := a.voice
	a.voiceMu.Unlock()
	if service != nil {
		service.StopAudio()
		if service.runtime != nil {
			service.runtime.Shutdown()
		}
	}
}

func (a *app) voiceStatus(w http.ResponseWriter, _ *http.Request) {
	snapshot := a.callSnapshot()
	writeJSON(w, http.StatusOK, a.currentVoiceService().Overview(snapshot.Calls, snapshot.LastPollError))
}

func (a *app) voiceCalls(w http.ResponseWriter, _ *http.Request) {
	service := a.currentVoiceService()
	snapshot := a.callSnapshot()
	service.mu.Lock()
	audioRoute := service.audioRoute
	routeMode := service.routeMode
	service.mu.Unlock()
	response := map[string]any{
		"calls": snapshot.Calls, "active": snapshot.Active, "history": snapshot.History,
		"polling": snapshot.Polling, "poll_interval_s": int(snapshot.PollInterval.Seconds()),
		"last_poll": snapshot.LastPoll, "last_poll_error": snapshot.LastPollError,
		"audio": service.audio.Status(), "audio_route": audioRoute,
		"route_mode": routeMode, "runtime": service.runtimeStatus(),
		"recording": service.audio.RecordingStatus(),
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) voiceDial(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Number    string `json:"number"`
		WithAudio bool   `json:"with_audio"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if err := a.currentVoiceService().Dial(body.Number, body.WithAudio); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *app) voiceAnswer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WithAudio bool `json:"with_audio"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if err := a.currentVoiceService().Answer(body.WithAudio); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *app) voiceHangup(w http.ResponseWriter, _ *http.Request) {
	if err := a.currentVoiceService().Hangup(); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *app) voiceAudioStart(w http.ResponseWriter, _ *http.Request) {
	service := a.currentVoiceService()
	if err := service.StartAudio(); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "audio": service.audio.Status()})
}

func (a *app) voiceAudioStop(w http.ResponseWriter, _ *http.Request) {
	a.currentVoiceService().StopAudio()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *app) voiceRuntimeInstall(w http.ResponseWriter, r *http.Request) {
	if len(a.callSnapshot().Calls) > 0 {
		writeError(w, http.StatusConflict, "请先结束当前通话，再安装 QDC507 音频组件")
		return
	}
	service := a.currentVoiceService()
	if service.runtime == nil {
		writeError(w, http.StatusNotImplemented, "当前模式不支持 QDC507 音频组件")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Minute)
	defer cancel()
	if err := service.runtime.Install(ctx); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "runtime": service.runtime.Status()})
}

func (a *app) voiceRuntimePrepare(w http.ResponseWriter, r *http.Request) {
	snapshot := a.callSnapshot()
	if len(snapshot.Calls) > 0 {
		writeError(w, http.StatusConflict, "请先结束当前通话，再准备 QDC507 音频组件")
		return
	}
	service := a.currentVoiceService()
	if service.runtime == nil {
		writeError(w, http.StatusNotImplemented, "当前模式不支持 QDC507 音频组件")
		return
	}
	service.StopAudio()
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	if err := service.runtime.Prepare(ctx); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "runtime": service.runtime.Status()})
}

func (a *app) voiceRuntimeRestore(w http.ResponseWriter, r *http.Request) {
	snapshot := a.callSnapshot()
	if len(snapshot.Calls) > 0 {
		writeError(w, http.StatusConflict, "请先结束当前通话，再恢复模块 USB 配置")
		return
	}
	service := a.currentVoiceService()
	if service.runtime == nil {
		writeError(w, http.StatusNotImplemented, "当前模式不支持 QDC507 音频组件")
		return
	}
	service.StopAudio()
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := service.runtime.RestoreUSB(ctx); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "runtime": service.runtime.Status()})
}

func (a *app) voiceRecordingStart(w http.ResponseWriter, _ *http.Request) {
	status, err := a.currentVoiceService().audio.StartRecording()
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recording": status})
}

func (a *app) voiceRecordingStop(w http.ResponseWriter, _ *http.Request) {
	status, err := a.currentVoiceService().audio.StopRecording()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recording": status})
}

func (s *voiceService) Overview(calls []voiceCall, callError string) voiceOverview {
	if s.demo {
		return voiceOverview{
			Available: true,
			Calls:     []voiceCall{},
			Audio:     s.audio.Status(),
			Recording: s.audio.RecordingStatus(),
			Inventory: voiceAudioInventory{
				Available: true, ModuleCapture: "AC Interface", ModulePlayback: "AS Interface",
				MacCapture: "MacBook Pro 麦克风", MacPlayback: "MacBook Pro 扬声器",
			},
			UACEnabled: true,
			Runtime:    qdcVoiceRuntimeStatus{Phase: "demo", RuntimeVersion: qdcVoiceRuntimeVersion, UpstreamCommit: qdcVoiceRuntimeCommit},
			IMS:        `"ims",1,1`,
		}
	}

	overview := voiceOverview{
		Calls: append([]voiceCall(nil), calls...), Audio: s.audio.Status(),
		Recording: s.audio.RecordingStatus(), Runtime: s.runtimeStatus(),
	}
	overview.Inventory = s.audio.Inventory()
	overview.UACEnabled = overview.Inventory.Available
	if callError == "" {
		overview.Available = true
	} else {
		overview.LastError = callError
	}
	if response, err := s.runAT(`AT+QCFG="usbcfg"`, 4*time.Second); err == nil {
		overview.USBCfg = firstATPayload(response, "+QCFG:")
		if s.runtime != nil {
			s.runtime.ObserveUSBCfg(response)
			overview.Runtime = s.runtime.Status()
		}
	}
	if response, err := s.runAT(`AT+QCFG="ims"`, 4*time.Second); err == nil {
		overview.IMS = firstATPayload(response, "+QCFG:")
	}
	s.mu.Lock()
	overview.AudioRoute = s.audioRoute
	overview.RouteMode = s.routeMode
	if overview.LastError == "" {
		overview.LastError = s.lastError
	}
	s.mu.Unlock()
	if !overview.UACEnabled {
		overview.Warning = "模块呼叫控制可用，但 macOS 尚未枚举 USB Audio；需要启用 usbcfg 的 UAC 位并重启模块。"
	} else if overview.Runtime.Prepared {
		overview.Warning = "QDC507 临时语音组件已准备；电话接通后自动启动模块 PCM 路由。建议使用耳机避免回声。"
	} else {
		overview.Warning = "此固件若拒绝 QPCMV，请先安装并准备 QDC507 临时语音组件；该操作需要 adb，但不需要 Docker。"
	}
	return overview
}

func (s *voiceService) runtimeStatus() qdcVoiceRuntimeStatus {
	if s.runtime == nil {
		return qdcVoiceRuntimeStatus{Phase: "unavailable", RuntimeVersion: qdcVoiceRuntimeVersion, UpstreamCommit: qdcVoiceRuntimeCommit}
	}
	return s.runtime.Status()
}

func (s *voiceService) QueryCalls() ([]voiceCall, error) {
	if s.demo {
		return []voiceCall{}, nil
	}
	response, err := s.runAT("AT+CLCC", 4*time.Second)
	if err != nil {
		return []voiceCall{}, err
	}
	return parseCLCC(response), nil
}

func (s *voiceService) ObserveCalls(calls []voiceCall) {
	active := false
	for _, call := range calls {
		if call.State == "active" {
			active = true
			break
		}
	}
	s.mu.Lock()
	wasActive := s.callActive
	s.callActive = active
	if active && s.routeMode == "qdc507" && s.audioRoute && s.runtime != nil && !s.runtime.Status().Active {
		s.audioRoute = false
		s.lastError = "QDC507 模块音频路由已停止，正在尝试恢复"
	}
	if !active {
		s.routeGeneration++
		s.audioRoute = false
	}
	routeMode := s.routeMode
	routeStarting := s.routeStarting
	s.mu.Unlock()
	if !active && wasActive {
		s.StopAudio()
		return
	}
	if active && s.audio.Status().Running {
		s.ensureModuleAudioRoute()
	} else if !active && routeMode == "qdc507" && s.runtime != nil && (s.runtime.Status().Active || routeStarting) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = s.runtime.StopRoute(ctx)
		}()
	}
}

func (s *voiceService) Dial(number string, withAudio bool) error {
	number = strings.TrimSpace(number)
	if !voiceDialNumberPattern.MatchString(number) {
		return errors.New("号码格式无效，只允许数字、+、*、#，长度 3-32 位")
	}
	if withAudio {
		if err := s.StartAudio(); err != nil {
			return fmt.Errorf("音频桥未启动，已取消拨号: %w", err)
		}
	}
	response, err := s.runAT("ATD"+number+";", 8*time.Second)
	if err != nil {
		if withAudio {
			s.StopAudio()
		}
		return fmt.Errorf("拨号失败: %w", err)
	}
	if atCommandFailed(response) {
		if withAudio {
			s.StopAudio()
		}
		return fmt.Errorf("拨号被模块拒绝: %s", compactATResponse(response))
	}
	return nil
}

func (s *voiceService) Answer(withAudio bool) error {
	if withAudio {
		if err := s.StartAudio(); err != nil {
			return fmt.Errorf("音频桥未启动，已取消接听: %w", err)
		}
	}
	response, err := s.runAT("ATA", 8*time.Second)
	if err != nil {
		if withAudio {
			s.StopAudio()
		}
		return fmt.Errorf("接听失败: %w", err)
	}
	if atCommandFailed(response) {
		if withAudio {
			s.StopAudio()
		}
		return fmt.Errorf("接听被模块拒绝: %s", compactATResponse(response))
	}
	return nil
}

func (s *voiceService) Hangup() error {
	response, err := s.runAT("AT+CHUP", 5*time.Second)
	s.StopAudio()
	if err != nil {
		return fmt.Errorf("挂断失败: %w", err)
	}
	if atCommandFailed(response) {
		return fmt.Errorf("挂断被模块拒绝: %s", compactATResponse(response))
	}
	return nil
}

func (s *voiceService) StartAudio() error {
	if !s.demo && s.runtime != nil && s.runtime.Status().Prepared {
		s.mu.Lock()
		s.routeMode = "qdc507"
		s.audioRoute = false
		s.mu.Unlock()
	} else if !s.demo {
		response, err := s.runAT("AT+QPCMV=1,2", 3*time.Second)
		if err != nil {
			message := fmt.Sprintf("模块 USB 语音路由不可用: %v", err)
			s.setLastError(message)
			return errors.New(message)
		}
		if atCommandFailed(response) {
			message := "当前固件拒绝 QPCMV；请先在通话页安装并准备 QDC507 音频组件，然后再启用有声通话"
			s.setLastError(message)
			return errors.New(message)
		}
		s.mu.Lock()
		s.audioRoute = true
		s.routeMode = "qpcmv"
		s.mu.Unlock()
	} else {
		s.mu.Lock()
		s.routeMode = "demo"
		s.audioRoute = true
		s.mu.Unlock()
	}
	if err := s.audio.Start(); err != nil {
		s.mu.Lock()
		routeMode := s.routeMode
		s.mu.Unlock()
		if routeMode == "qpcmv" {
			_, _ = s.runAT("AT+QPCMV=0", 2*time.Second)
		}
		s.resetAudioRoute()
		s.setLastError(err.Error())
		return err
	}
	s.setLastError("")
	return nil
}

func (s *voiceService) StopAudio() {
	s.mu.Lock()
	routeMode := s.routeMode
	s.routeGeneration++
	s.routeStarting = false
	s.mu.Unlock()
	if routeMode == "qdc507" && s.runtime != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = s.runtime.StopRoute(ctx)
		cancel()
	} else if routeMode == "qpcmv" {
		_, _ = s.runAT("AT+QPCMV=0", 2*time.Second)
	}
	s.resetAudioRoute()
	s.audio.Stop()
}

func (s *voiceService) ensureModuleAudioRoute() {
	s.mu.Lock()
	if s.audioRoute || s.routeStarting || time.Since(s.routeAttempt) < time.Second {
		s.mu.Unlock()
		return
	}
	s.routeAttempt = time.Now()
	routeMode := s.routeMode
	if routeMode == "qdc507" {
		s.routeStarting = true
		s.routeGeneration++
		generation := s.routeGeneration
		s.mu.Unlock()
		go s.startQDCRoute(generation)
		return
	}
	s.mu.Unlock()

	response, err := s.runAT("AT+QPCMV=1,2", 3*time.Second)
	if err != nil {
		s.setLastError(fmt.Sprintf("UAC 已枚举，但模块拒绝 QPCMV 音频路由: %v", err))
		return
	}
	if atCommandFailed(response) {
		s.setLastError("通话已接通，但模块返回 QPCMV ERROR；将在下一次状态轮询时重试")
		return
	}
	s.mu.Lock()
	s.audioRoute = true
	s.lastError = ""
	s.mu.Unlock()
}

func (s *voiceService) startQDCRoute(generation uint64) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	err := s.runtime.StartRoute(ctx)
	cancel()
	s.mu.Lock()
	stillCurrent := s.callActive && s.routeMode == "qdc507" && s.routeGeneration == generation
	s.routeStarting = false
	if err == nil && stillCurrent {
		s.audioRoute = true
		s.lastError = ""
		s.mu.Unlock()
		return
	}
	if err != nil && stillCurrent {
		s.lastError = "QDC507 音频路由启动失败: " + err.Error()
	}
	s.audioRoute = false
	s.mu.Unlock()
	if err == nil && !stillCurrent {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = s.runtime.StopRoute(stopCtx)
		stopCancel()
	}
}

func (s *voiceService) resetAudioRoute() {
	s.mu.Lock()
	s.audioRoute = false
	s.routeMode = ""
	s.routeAttempt = time.Time{}
	s.mu.Unlock()
}

func (s *voiceService) setLastError(value string) {
	s.mu.Lock()
	s.lastError = value
	s.mu.Unlock()
}

func parseCLCC(response string) []voiceCall {
	calls := make([]voiceCall, 0)
	for _, line := range strings.Split(strings.ReplaceAll(response, "\r", ""), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(strings.ToUpper(line), "+CLCC:") {
			continue
		}
		fields := splitATCSV(strings.TrimSpace(line[len("+CLCC:"):]))
		if len(fields) < 5 {
			continue
		}
		id, idErr := strconv.Atoi(fields[0])
		direction, dirErr := strconv.Atoi(fields[1])
		state, stateErr := strconv.Atoi(fields[2])
		mode, modeErr := strconv.Atoi(fields[3])
		multiparty, mptyErr := strconv.Atoi(fields[4])
		if idErr != nil || dirErr != nil || stateErr != nil || modeErr != nil || mptyErr != nil || mode != 0 {
			continue
		}
		call := voiceCall{
			ID: id, Direction: mapCallDirection(direction), State: mapCallState(state), Multiparty: multiparty != 0,
		}
		if len(fields) > 5 {
			call.Number = strings.Trim(fields[5], `"`)
		}
		if len(fields) > 6 {
			call.Type, _ = strconv.Atoi(fields[6])
		}
		calls = append(calls, call)
	}
	return calls
}

func splitATCSV(value string) []string {
	fields := make([]string, 0, 8)
	var current strings.Builder
	quoted := false
	for _, r := range value {
		switch r {
		case '"':
			quoted = !quoted
			current.WriteRune(r)
		case ',':
			if quoted {
				current.WriteRune(r)
			} else {
				fields = append(fields, strings.TrimSpace(current.String()))
				current.Reset()
			}
		default:
			current.WriteRune(r)
		}
	}
	fields = append(fields, strings.TrimSpace(current.String()))
	return fields
}

func mapCallDirection(value int) string {
	if value == 1 {
		return "incoming"
	}
	return "outgoing"
}

func mapCallState(value int) string {
	states := map[int]string{0: "active", 1: "held", 2: "dialing", 3: "alerting", 4: "incoming", 5: "waiting", 6: "disconnected"}
	if state, ok := states[value]; ok {
		return state
	}
	return "unknown"
}

func firstATPayload(response, prefix string) string {
	for _, line := range strings.Split(strings.ReplaceAll(response, "\r", ""), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToUpper(line), strings.ToUpper(prefix)) {
			return strings.TrimSpace(line[len(prefix):])
		}
	}
	return ""
}

func atCommandFailed(response string) bool {
	upper := strings.ToUpper(response)
	return strings.Contains(upper, "\nERROR") || strings.Contains(upper, "+CME ERROR") || strings.Contains(upper, "+CMS ERROR")
}

func compactATResponse(response string) string {
	return strings.Join(strings.Fields(response), " ")
}
