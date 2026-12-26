// Wake recovery brings back the macOS ECM interface after sleep. usbnet=1
// stays stored on the module, but sleep can drop the USB enumeration, so the
// Baiwang service and its 192.168.225.x address disappear. Recovery first asks
// macOS to re-enumerate the module over USB, which leaves it running, and sends
// one AT+CFUN=1,1 when the interface is still missing or has no address. It
// does not rewrite usbnet, and it does not touch the module while the lid is
// closed, because kern.waketime also moves on a USB dark wake.
package main

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// usbNetECM is the AT+QCFG="usbnet" mode that gives macOS a CDC-ECM NIC.
	usbNetECM       = 1
	moduleLANPrefix = "192.168.225."
)

var (
	errRecoveryBusy      = errors.New("module operation in progress")
	errRecoveryCancelled = errors.New("recovery cancelled")
	enInterfacePattern   = regexp.MustCompile(`^en[0-9]+$`)
)

type recoveryReason string

const (
	reasonStartup recoveryReason = "startup"
	reasonWake    recoveryReason = "wake"
	reasonRetry   recoveryReason = "retry"
	reasonManual  recoveryReason = "manual"
	reasonEnabled recoveryReason = "enabled"
)

// recoveryOutcome is the "action" field of the web API. app.js labels each value.
type recoveryOutcome string

const (
	outcomeNone        recoveryOutcome = "none"        // link already up, or usbnet is not the internet mode
	outcomeReenumerate recoveryOutcome = "reenumerate" // USB re-enumeration brought the link back without a reboot
	outcomeReset       recoveryOutcome = "reset"       // AT+CFUN=1,1 brought the link back
	outcomeSkipped     recoveryOutcome = "skipped"     // module busy or not connected, or AT or the NIC could not be read yet
	outcomeDeferred    recoveryOutcome = "deferred"    // lid closed; recovery runs once it opens
	outcomeFailed      recoveryOutcome = "failed"      // the link is still not back
)

// followUp tells the wake monitor what to do after a recovery run.
type followUp int

const (
	followNone  followUp = iota
	followRetry          // run again after wakeRecoveryRetryDelay
	followWatch          // watch for the NIC until wakeRecoverySettle, then run again
)

// note is a result message in the two places it appears: Chinese on the web
// page, which has no other language, and English in the log, like the rest
// of the log.
type note struct {
	zh string
	en string
}

func notef(zh, en string, args ...any) note {
	return note{zh: fmt.Sprintf(zh, args...), en: fmt.Sprintf(en, args...)}
}

// because appends err to both texts.
func (n note) because(err error) note {
	return note{zh: n.zh + "：" + err.Error(), en: n.en + ": " + err.Error()}
}

type wakeRecoveryResult struct {
	Reason recoveryReason  `json:"reason,omitempty"`
	Action recoveryOutcome `json:"action,omitempty"`
	Detail string          `json:"detail,omitempty"`
	At     time.Time       `json:"at,omitzero"`
	// logText is the English Detail for the log.
	logText string
	next    followUp
}

func (r wakeRecoveryResult) with(action recoveryOutcome, next followUp, n note) wakeRecoveryResult {
	r.Action = action
	r.next = next
	r.Detail = n.zh
	r.logText = n.en
	return r
}

var (
	noteCancelled = note{zh: "恢复被取消", en: "recovery cancelled"}
	noteBusy      = note{
		zh: "模块正在执行短信、通话或模式切换，稍后再试",
		en: "the module is busy with an SMS, a call or a usbnet request; trying again later",
	}
	// noteModuleNotConnected ends a run that found no module on USB. There is
	// nothing to recover, so the monitor does not retry: the module is usually
	// just unplugged.
	noteModuleNotConnected = note{zh: "模块未连接，无需恢复", en: "the module is not connected; nothing to recover"}
)

// skipped reports a run that could not tell whether the link needs a reset.
// It is retried, except when the app is stopping.
func (r wakeRecoveryResult) skipped(what note, err error) wakeRecoveryResult {
	switch {
	case errors.Is(err, errRecoveryCancelled):
		return r.with(outcomeSkipped, followNone, noteCancelled)
	case errors.Is(err, errRecoveryBusy):
		return r.with(outcomeSkipped, followRetry, noteBusy)
	default:
		return r.with(outcomeSkipped, followRetry, what.because(err))
	}
}

// afterReset reports a reset whose result could not be confirmed. USB may
// still be enumerating, so the monitor watches for the NIC before trying again.
func (r wakeRecoveryResult) afterReset(what note, err error) wakeRecoveryResult {
	if errors.Is(err, errRecoveryCancelled) {
		return r.with(outcomeSkipped, followNone, noteCancelled)
	}
	return r.with(outcomeFailed, followWatch, what.because(err))
}

type recoveryPolicy struct {
	ModeAttempts int // polls for AT+QCFG="usbnet" to answer
	LinkAttempts int // polls for the NIC before touching the module
	// ReenumerateLinkAttempts polls for the NIC after the USB re-enumeration
	// and before the module is rebooted.
	ReenumerateLinkAttempts int
	PostResetLinkAttempts   int // polls for the NIC to re-enumerate after AT+CFUN
	Pause                   time.Duration
}

// defaultRecoveryPolicy gives macOS two seconds to bring the NIC back by
// itself, then re-enumerates, and reboots the module only when that did not
// help. The NIC stayed down through the whole first wait in four lid tests,
// so that wait is kept short.
func defaultRecoveryPolicy() recoveryPolicy {
	return recoveryPolicy{ModeAttempts: 15, LinkAttempts: 2, ReenumerateLinkAttempts: 8, PostResetLinkAttempts: 20, Pause: 2 * time.Second}
}

type internetRecoveryDeps struct {
	// Enabled is checked right before AT+CFUN, so turning the feature off on
	// the web page stops a run that has not reset the module yet. Nil means on.
	Enabled   func() bool
	QueryMode func() (int, error)
	Observe   func() (dongleLink, error)
	// LockModule takes the module for AT+CFUN=1,1 without waiting. It fails
	// while an SMS or usbnet request is running. Nil always succeeds.
	LockModule func() (unlock func(), ok bool)
	// AllowReset is checked right before AT+CFUN. Wake recovery passes false
	// while the lid is closed. Nil allows the reset.
	AllowReset func() bool
	Reset      func() error
	// Reenumerate asks macOS to re-enumerate the module over USB. It runs
	// before Reset and leaves the module running. Nil goes straight to Reset.
	Reenumerate func() error
	Sleep       func(time.Duration) bool
	// Progress receives one line per step, so the log says what recovery is
	// doing and what it waits for. Nil drops them.
	Progress func(string)
}

func (d internetRecoveryDeps) progress(format string, args ...any) {
	if d.Progress != nil {
		d.Progress(fmt.Sprintf(format, args...))
	}
}

func (d internetRecoveryDeps) lockModule() (func(), bool) {
	if d.LockModule == nil {
		return func() {}, true
	}
	return d.LockModule()
}

func (d internetRecoveryDeps) pause(wait time.Duration) bool {
	if wait <= 0 || d.Sleep == nil {
		return true
	}
	return d.Sleep(wait)
}

func runInternetRecovery(reason recoveryReason, policy recoveryPolicy, deps internetRecoveryDeps) wakeRecoveryResult {
	result := wakeRecoveryResult{Reason: reason}
	mode, err := pollUSBNetMode(policy, deps, "module AT is not answering yet; USB devices need a few seconds to power up after a wake")
	if err != nil {
		// Still no module after the whole first look: it is unplugged. Retrying
		// would only end in a failure report. After a reset or a re-enumeration
		// the module is expected to leave USB for a while, so only this first
		// look ends the run.
		if errors.Is(err, errModuleNotConnected) {
			return result.with(outcomeSkipped, followNone, noteModuleNotConnected)
		}
		return result.skipped(note{zh: "模块 AT 没有及时恢复", en: "module AT did not answer"}, err)
	}
	if mode != usbNetECM {
		return result.with(outcomeNone, followNone,
			notef("当前 usbnet=%d，不是上网模式，不重启模块", "usbnet=%d is not the internet mode; leaving the module alone", mode))
	}
	link, err := pollDongleLink(policy.LinkAttempts, policy, deps, "internet interface not ready; giving macOS a chance to bring it up")
	if err != nil {
		return result.skipped(note{zh: "无法确认 macOS 上网网卡", en: "could not read the macOS network interfaces"}, err)
	}
	switch {
	case link.healthy():
		return result.with(outcomeNone, followNone,
			note{zh: "上网网卡已连通：" + link.describe(), en: "internet link is up: " + link.String()})
	case link.provisional():
		// macOS is still waiting for the module's DHCP reply. A reset would
		// only restart that wait.
		return result.with(outcomeNone, followWatch, notef(
			"上网网卡已出现，当前仍是临时地址 %s，等待模块分配地址",
			"interface is up with placeholder address %s; waiting for the module's DHCP reply", link.IPv4))
	}

	unlock, ok := deps.lockModule()
	if !ok {
		return result.skipped(note{}, errRecoveryBusy)
	}
	if action, why, blocked := blockedReset(deps); blocked {
		unlock()
		return result.with(action, followNone, why)
	}
	result, reloaded := reloadModuleUSB(result, policy, deps, link)
	var rebooted bool
	if !reloaded {
		result, rebooted = sendReset(result, policy, deps, link)
	}
	unlock()
	if !rebooted {
		return result
	}

	link, err = pollDongleLink(policy.PostResetLinkAttempts, policy, deps, "module rebooted; waiting for macOS to bring up the internet interface")
	if err != nil {
		return result.afterReset(note{zh: "模块已重启，但没有读到上网网卡", en: "module rebooted, but the network interfaces could not be read"}, err)
	}
	switch {
	case link.healthy():
		return result.with(outcomeReset, followNone,
			note{zh: "已重启模块，上网网卡恢复：" + link.describe(), en: "module rebooted; internet link is back: " + link.String()})
	case link.provisional():
		return result.with(outcomeReset, followWatch, notef(
			"已重启模块，网卡已出现，当前仍是临时地址 %s",
			"module rebooted; interface is up with placeholder address %s", link.IPv4))
	default:
		return result.with(outcomeFailed, followWatch,
			note{zh: "已重启模块，上网网卡仍未恢复：" + link.describe(), en: "module rebooted, but the internet link is still down: " + link.String()})
	}
}

// blockedReset reports whether the module must be left alone right now, with
// the outcome to report: the feature was turned off on the web page during
// the run, or the lid is closed. It guards the USB re-enumeration and
// AT+CFUN=1,1 alike, and is checked again right before the reboot.
func blockedReset(deps internetRecoveryDeps) (recoveryOutcome, note, bool) {
	switch {
	case deps.Enabled != nil && !deps.Enabled():
		return outcomeSkipped, note{zh: "唤醒恢复已在网页上关闭，没有重启模块", en: "turned off on the web page; the module was not rebooted"}, true
	case deps.AllowReset != nil && !deps.AllowReset():
		return outcomeDeferred, note{zh: "合盖休眠中，等开盖后再恢复上网网卡", en: "the lid is closed; recovery continues once it opens"}, true
	}
	return "", note{}, false
}

// reloadModuleUSB asks macOS to re-enumerate the module and waits for AT and
// the NIC. done is true when the run ends here: the NIC answered, or its
// state could not be read. False means the module still needs AT+CFUN=1,1.
func reloadModuleUSB(result wakeRecoveryResult, policy recoveryPolicy, deps internetRecoveryDeps, link dongleLink) (wakeRecoveryResult, bool) {
	if deps.Reenumerate == nil {
		return result, false
	}
	if err := deps.Reenumerate(); err != nil {
		deps.progress("USB re-enumeration failed: %v; rebooting the module", err)
		return result, false
	}
	if _, err := pollUSBNetMode(policy, deps, "waiting for USB AT to reconnect after the re-enumeration"); err != nil {
		return result.afterReset(note{zh: "已重新加载 USB 设备，但 AT 没有重新连上", en: "USB was re-enumerated, but AT did not come back"}, err), true
	}
	link, err := pollDongleLink(policy.ReenumerateLinkAttempts, policy, deps, "USB re-enumerated; waiting for macOS to bring up the internet interface")
	if err != nil {
		return result.afterReset(note{zh: "已重新加载 USB 设备，但没有读到上网网卡", en: "USB was re-enumerated, but the network interfaces could not be read"}, err), true
	}
	switch {
	case link.healthy():
		return result.with(outcomeReenumerate, followNone,
			note{zh: "已重新加载 USB 设备，上网网卡恢复：" + link.describe(), en: "USB re-enumerated; internet link is back: " + link.String()}), true
	case link.provisional():
		return result.with(outcomeReenumerate, followWatch, notef(
			"已重新加载 USB 设备，网卡已出现，当前仍是临时地址 %s",
			"USB re-enumerated; interface is up with placeholder address %s", link.IPv4)), true
	}
	deps.progress("USB re-enumerated, but macOS still has no internet interface (%s); rebooting the module", link)
	return result, false
}

// sendReset sends AT+CFUN=1,1 and waits for AT to answer again. The caller
// holds the module lock for this window, so a queued SMS or usbnet request
// waits for the module instead of running into the reboot.
func sendReset(result wakeRecoveryResult, policy recoveryPolicy, deps internetRecoveryDeps, link dongleLink) (wakeRecoveryResult, bool) {
	if action, why, blocked := blockedReset(deps); blocked {
		return result.with(action, followNone, why), false
	}
	deps.progress("macOS still has no internet interface (%s); rebooting the module", link)
	if err := deps.Reset(); err != nil {
		// The command may still have reached the module, so watch before
		// sending another one.
		return result.with(outcomeFailed, followWatch, note{zh: "重启模块失败", en: "module reboot failed"}.because(err)), false
	}
	if _, err := pollUSBNetMode(policy, deps, "waiting for the module to finish rebooting and USB AT to reconnect"); err != nil {
		return result.afterReset(note{zh: "模块已重启，但 AT 没有重新连上", en: "module rebooted, but AT did not come back"}, err), false
	}
	return result, true
}

// pollUSBNetMode queries usbnet until AT answers. If the first query fails,
// it logs waitingFor with the current error and the longest remaining wait.
func pollUSBNetMode(policy recoveryPolicy, deps internetRecoveryDeps, waitingFor string) (int, error) {
	var mode int
	var lastErr error
	err := pollAttempts(policy.ModeAttempts, policy, deps, func() bool {
		mode, lastErr = deps.QueryMode()
		return lastErr == nil
	}, func(remaining time.Duration) {
		deps.progress("%s (now: %v); waiting up to about %s", waitingFor, lastErr, durationText(remaining))
	})
	if err != nil {
		return -1, err
	}
	if lastErr != nil {
		return -1, lastErr
	}
	return mode, nil
}

// pollDongleLink observes the NIC until it is healthy or the attempts run out,
// and returns the last observation. It fails only if no observation succeeded.
// If the first observation is not healthy, it logs waitingFor like pollUSBNetMode.
func pollDongleLink(attempts int, policy recoveryPolicy, deps internetRecoveryDeps, waitingFor string) (dongleLink, error) {
	var last dongleLink
	var lastErr error
	seen := false
	err := pollAttempts(attempts, policy, deps, func() bool {
		link, observeErr := deps.Observe()
		if observeErr != nil {
			lastErr = observeErr
			return false
		}
		last, seen = link, true
		return link.healthy()
	}, func(remaining time.Duration) {
		current := last.String()
		if !seen {
			current = "unreadable: " + lastErr.Error()
		}
		deps.progress("%s (now: %s); waiting up to about %s", waitingFor, current, durationText(remaining))
	})
	if err != nil {
		return last, err
	}
	if !seen {
		return dongleLink{}, lastErr
	}
	return last, nil
}

// pollAttempts runs step until it reports done or attempts run out, pausing
// between tries. Before the first pause it calls waiting with the longest
// remaining wait. It returns errRecoveryCancelled if a pause is cut short.
func pollAttempts(attempts int, policy recoveryPolicy, deps internetRecoveryDeps, step func() bool, waiting func(remaining time.Duration)) error {
	for i := 1; ; i++ {
		if step() || i >= attempts {
			return nil
		}
		if i == 1 {
			waiting(time.Duration(attempts-1) * policy.Pause)
		}
		if !deps.pause(policy.Pause) {
			return errRecoveryCancelled
		}
	}
}

// holdModuleOp marks a request that must not be cut off by a module reboot.
// Wake recovery does not send AT+CFUN=1,1 while one is running.
func (a *app) holdModuleOp() func() {
	a.moduleOps.RLock()
	return a.moduleOps.RUnlock
}

// tryLockModule takes the module for AT+CFUN=1,1 without waiting. It fails
// while a request holds the module or a call is in progress: the reboot would
// drop the call, so recovery retries after it ends.
func (a *app) tryLockModule() (func(), bool) {
	if a.callInProgress() {
		return nil, false
	}
	if !a.moduleOps.TryLock() {
		return nil, false
	}
	return a.moduleOps.Unlock, true
}

// callInProgress reports whether the module is carrying a call, including one
// that is still ringing.
func (a *app) callInProgress() bool {
	a.callMu.RLock()
	defer a.callMu.RUnlock()
	return a.callActive != nil
}

func (a *app) readUSBNetMode() (int, error) {
	response, err := a.runATCommand(`AT+QCFG="usbnet"`, 5*time.Second)
	if err != nil {
		return -1, err
	}
	parsed := parseUSBNetMode(response)
	if parsed == "" {
		return -1, fmt.Errorf("usbnet mode missing in %q", response)
	}
	return strconv.Atoi(parsed)
}

func (a *app) resetModuleForRecovery() error {
	viaUSBAT := a.modem == nil
	if viaUSBAT {
		a.beginModuleReboot()
	}
	_, err := a.runATCommand("AT+CFUN=1,1", 8*time.Second)
	if viaUSBAT {
		// Drop the old libusb handle right away. A QCFG reply on that handle
		// can arrive before the bus actually disconnects, and treating it as
		// "AT is back" makes the NIC check time out while the module is
		// still rebooting.
		a.markUSBATDetached("module reset")
	}
	if err == nil || resetCutOff(err) {
		return nil
	}
	if viaUSBAT {
		a.abortModuleReboot(err)
	}
	return err
}

// reenumerateModuleUSB asks macOS to re-enumerate the module over USB, as if it
// had been unplugged and plugged back in. The module keeps running, so its
// CDC-ECM interface comes back in a few seconds when this is enough. libusb
// waits for the device and keeps the AT bridge valid when its descriptors did
// not change.
//
// An error does not say whether the device moved: libusb reports one for a
// rejected request and also when the re-enumeration replaced the device. The
// bridge is probed to tell them apart. When the device did move, the old
// handle is dead, so the bridge is dropped and the next AT request opens a
// new one.
func (a *app) reenumerateModuleUSB() error {
	if a.modem != nil {
		return errors.New("USB re-enumeration needs the USB AT bridge")
	}
	dev := a.currentUSBAT()
	if dev == nil {
		return errors.New("USB AT bridge is not open")
	}
	err := dev.Reenumerate()
	if err == nil {
		return nil
	}
	if response, probeErr := dev.Command("AT", 900*time.Millisecond); probeErr == nil && atProbeSucceeded(response) {
		return err
	}
	a.markUSBATDetached("USB re-enumeration")
	return nil
}

func (a *app) setWakeRecovery(result wakeRecoveryResult) {
	a.recoveryMu.Lock()
	a.recoveryResult = result
	a.recoveryMu.Unlock()
}

func (a *app) wakeRecoverySnapshot() wakeRecoveryResult {
	a.recoveryMu.Lock()
	defer a.recoveryMu.Unlock()
	return a.recoveryResult
}

// wakeRecoveryStatus is the "wake_recovery" object of GET /api/network: the
// switch on the web page plus the last result.
type wakeRecoveryStatus struct {
	Enabled bool `json:"enabled"`
	// ForcedOff means -wake-recovery=false, which the page cannot override.
	ForcedOff bool `json:"forced_off,omitempty"`
	wakeRecoveryResult
}

func (a *app) wakeRecoveryStatus() wakeRecoveryStatus {
	return wakeRecoveryStatus{
		Enabled:            a.wakeRecoveryEnabled(),
		ForcedOff:          a.wakeRecoveryForcedOff,
		wakeRecoveryResult: a.wakeRecoverySnapshot(),
	}
}

func (a *app) wakeRecoveryEnabled() bool {
	if a.wakeRecoveryForcedOff {
		return false
	}
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	return a.settings.wakeRecoveryOn()
}

func (a *app) setWakeRecoveryEnabled(on bool) error {
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	next := a.settings
	next.WakeRecovery = &on
	if a.settingsPath != "" {
		if err := saveSettings(a.settingsPath, next); err != nil {
			return err
		}
	}
	a.settings = next
	return nil
}

// updateWakeRecoverySetting handles PUT /api/network/wake-recovery. The wake
// monitor picks the change up on its next tick.
func (a *app) updateWakeRecoverySetting(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Enabled == nil {
		writeError(w, http.StatusBadRequest, "enabled is required")
		return
	}
	if a.wakeRecoveryForcedOff {
		writeError(w, http.StatusConflict, "唤醒恢复已通过启动参数 -wake-recovery=false 关闭；去掉该参数并重启 DJOneHub 后才能在网页上开启")
		return
	}
	if err := a.setWakeRecoveryEnabled(*body.Enabled); err != nil {
		writeError(w, http.StatusInternalServerError, "保存设置失败："+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, a.wakeRecoveryStatus())
}

type hardwarePort struct {
	Name   string
	Device string
}

// dongleLink is the macOS Ethernet service created by usbnet=1 (CDC-ECM).
// On this module that service is named Baiwang and gets a 192.168.225.x address.
type dongleLink struct {
	Port   string
	Name   string
	Status string
	IPv4   string
	Found  bool
}

func (l dongleLink) active() bool {
	return l.Found && strings.EqualFold(l.Status, "active")
}

func (l dongleLink) healthy() bool {
	return l.active() && usableIPv4(l.IPv4) && !l.provisional()
}

// provisional is the placeholder address (192.0.0.2) that macOS puts on a
// freshly enumerated USB NIC before the module's DHCP server offers 192.168.225.x.
func (l dongleLink) provisional() bool {
	return l.active() && strings.HasPrefix(l.IPv4, "192.0.0.")
}

// String describes the link for the log.
func (l dongleLink) String() string {
	if !l.Found {
		return "no Baiwang or 192.168.225.x interface"
	}
	ip := l.IPv4
	if !usableIPv4(ip) {
		ip = "no IPv4"
	}
	name := cmp.Or(l.Name, l.Port, "unknown interface")
	return fmt.Sprintf("%s %s %s", name, cmp.Or(l.Status, "unknown"), ip)
}

// describe is String for the web page.
func (l dongleLink) describe() string {
	if !l.Found {
		return "未发现 Baiwang / 192.168.225.x 网卡"
	}
	ip := l.IPv4
	if !usableIPv4(ip) {
		ip = "无 IPv4"
	}
	return fmt.Sprintf("%s %s %s", cmp.Or(l.Name, l.Port, "未知接口"), cmp.Or(l.Status, "unknown"), ip)
}

func usableIPv4(ip string) bool {
	return ip != "" && ip != "0.0.0.0"
}

func donglePortName(name string) bool {
	folded := strings.ToLower(name)
	return strings.Contains(folded, "baiwang") ||
		strings.Contains(folded, "dji") ||
		strings.Contains(folded, "quectel")
}

func isModuleLAN(ip string) bool {
	return strings.HasPrefix(ip, moduleLANPrefix) && usableIPv4(ip)
}

func parseHardwarePorts(out string) []hardwarePort {
	var ports []hardwarePort
	var current hardwarePort
	flush := func() {
		if current.Name == "" && current.Device == "" {
			return
		}
		ports = append(ports, current)
		current = hardwarePort{}
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "Hardware Port:"):
			flush()
			current.Name = strings.TrimSpace(strings.TrimPrefix(line, "Hardware Port:"))
		case strings.HasPrefix(line, "Device:"):
			current.Device = strings.TrimSpace(strings.TrimPrefix(line, "Device:"))
		}
	}
	flush()
	return ports
}

func selectDongleLink(ports []hardwarePort, ifaces []macNetInterface) dongleLink {
	byName := make(map[string]macNetInterface, len(ifaces))
	for _, iface := range ifaces {
		byName[iface.Name] = iface
	}
	var found []dongleLink
	seen := make(map[string]bool)
	for _, port := range ports {
		if !donglePortName(port.Name) || !enInterfacePattern.MatchString(port.Device) {
			continue
		}
		found = append(found, linkFromInterface(port.Name, port.Device, byName[port.Device]))
		seen[port.Device] = true
	}
	for _, iface := range ifaces {
		if seen[iface.Name] || !isModuleLAN(iface.IPv4) {
			continue
		}
		found = append(found, linkFromInterface("", iface.Name, iface))
	}
	best := dongleLink{}
	for _, link := range found {
		if linkRank(link) > linkRank(best) {
			best = link
		}
	}
	return best
}

func linkFromInterface(portName, device string, iface macNetInterface) dongleLink {
	link := dongleLink{Port: portName, Name: device, Found: true}
	if iface.Name == "" {
		link.Status = "missing"
		return link
	}
	link.Name = iface.Name
	link.Status = iface.Status
	link.IPv4 = iface.IPv4
	return link
}

func linkRank(link dongleLink) int {
	switch {
	case !link.Found:
		return 0
	case link.healthy():
		return 3
	case link.active():
		return 2
	default:
		return 1
	}
}
