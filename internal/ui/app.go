package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/egoist/mygo"
	mygoui "github.com/egoist/mygo/ui"

	mygoadapter "github.com/web-casa/divemakeup/internal/adapters/mygo"
	"github.com/web-casa/divemakeup/internal/buildflags"
	"github.com/web-casa/divemakeup/internal/config"
	"github.com/web-casa/divemakeup/internal/control"
	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/dsl"
	"github.com/web-casa/divemakeup/internal/engine/tutor"
	"github.com/web-casa/divemakeup/internal/media"
	"github.com/web-casa/divemakeup/internal/media/speech"
	"github.com/web-casa/divemakeup/internal/platform/observe"
	"github.com/web-casa/divemakeup/internal/privacy"
	"github.com/web-casa/divemakeup/internal/skills"
	"github.com/web-casa/divemakeup/internal/telemetry"
	"github.com/web-casa/divemakeup/internal/uiclient"
)

// islandHandoffState coordinates focus transitions between the non-focusing LiveBar capsule
// and the pixel-flush focusable IslandSheet so handoff NEVER kills active listening or a
// microphone lease owned by LiveBar / GlobalToggle / HandsFree (Codex P1 #5).
type islandHandoffState struct {
	active        atomic.Bool
	transitioning atomic.Bool
	anchorMu      sync.RWMutex
	hasAnchor     bool
	anchorCenterX float64
	anchorY       float64
	anchorWork    domain.Rect
}

func (h *islandHandoffState) BeginOpen() {
	h.transitioning.Store(true)
	h.active.Store(true)
}

func (h *islandHandoffState) FinishOpen() {
	h.transitioning.Store(false)
}

func (h *islandHandoffState) BeginClose() {
	h.transitioning.Store(true)
	h.active.Store(false)
}

func (h *islandHandoffState) FinishClose() {
	h.transitioning.Store(false)
}

func (h *islandHandoffState) RecordAnchor(centerX, y float64, workArea domain.Rect) {
	h.anchorMu.Lock()
	h.hasAnchor = true
	h.anchorCenterX = centerX
	h.anchorY = y
	h.anchorWork = workArea
	h.anchorMu.Unlock()
}

func (h *islandHandoffState) PeekAnchor() (centerX, y float64, workArea domain.Rect, ok bool) {
	h.anchorMu.RLock()
	centerX = h.anchorCenterX
	y = h.anchorY
	workArea = h.anchorWork
	ok = h.hasAnchor
	h.anchorMu.RUnlock()
	return centerX, y, workArea, ok
}

func (h *islandHandoffState) TakeAnchor() (centerX, y float64, workArea domain.Rect, ok bool) {
	h.anchorMu.Lock()
	centerX = h.anchorCenterX
	y = h.anchorY
	workArea = h.anchorWork
	ok = h.hasAnchor
	h.hasAnchor = false
	h.anchorMu.Unlock()
	return centerX, y, workArea, ok
}

func (h *islandHandoffState) AnchoredIslandPos(desiredW, desiredH int, fallbackWork domain.Rect) (int, int, bool) {
	if !h.IsActive() {
		return 0, 0, false
	}
	h.anchorMu.RLock()
	ok := h.hasAnchor
	centerX := h.anchorCenterX
	anchorY := h.anchorY
	wa := h.anchorWork
	h.anchorMu.RUnlock()
	if !ok {
		return 0, 0, false
	}
	if !wa.Valid() {
		wa = fallbackWork
	}
	targetX := centerX - float64(desiredW)/2.0
	cx, cy, _ := SnapAnchorToWorkArea(targetX, anchorY, float64(desiredW), float64(desiredH), wa)
	return int(cx), int(cy), true
}

func (h *islandHandoffState) ShouldSkipLiveBarWindowOps() bool {
	return h.active.Load()
}

func (h *islandHandoffState) IsActive() bool {
	return h.active.Load()
}

func (h *islandHandoffState) ShouldIgnoreLiveBarBlur() bool {
	return h.active.Load() || h.transitioning.Load()
}

func (h *islandHandoffState) ShouldIgnoreInputBlur(quitting bool) bool {
	return quitting || h.transitioning.Load()
}

func (h *islandHandoffState) ShouldAbortMicOnInputHide(owner PTTSource) bool {
	return owner == PTTSourceQuickInput
}

func (h *islandHandoffState) ShouldAbortMicOnLiveBarBlur(owner PTTSource) bool {
	return !h.ShouldIgnoreLiveBarBlur() && owner == PTTSourceLiveBar
}

const (
	// DefaultTogglePTTHotkey registers via Carbon RegisterEventHotKey (macOS) / Win32 RegisterHotKey
	// (Windows) with zero Input Monitoring or Accessibility TCC prompts.
	DefaultTogglePTTHotkey = "CmdOrCtrl+Shift+Space"
	// DefaultEmergencyStopHotkey immediately ends the active session and clears overlays/audio.
	// Uses CmdOrCtrl+Alt+Shift+E so Windows never collides with Task Manager (Ctrl+Shift+Esc) (Audit P1-7).
	DefaultEmergencyStopHotkey = "CmdOrCtrl+Alt+Shift+E"
	maxMicBufferedFrames       = 6000 // ~120s @ 20ms safety ceiling
)

// DesktopAppOptions configures the M1 read-only Tutor desktop application.
type DesktopAppOptions struct {
	Lang                      Language
	LangExplicit              bool // True when -lang was explicitly passed on CLI; otherwise config.json UI.Language wins (Audit P1-10).
	ConfigPath                string
	AfterTCCRestart           bool
	ProviderOverride          string // Ephemeral CLI override (mock/qwen/gemini); NEVER written to config.json.
	SandboxID                 string // Optional startup offline sandbox (flyer_annotate/guide_finder/mock_form).
	EnableSelfPollutionMarker bool
	SmokeExit                 bool   // Strictly offline ProviderMock smoke check (zero disk/network touch) -> clean App.Quit.
	LauncherTicketPath        string // Optional one-shot RoleUI launcher control ticket (ADR-0004).
	LauncherTicketPointer     string // Optional non-secret pointer file to RoleUI launcher control ticket (zero-race).
	Logger                    *slog.Logger
}

// mygoPermissionAdapter narrows mygoadapter M1-only permission queries to SessionCore's interface.
type mygoPermissionAdapter struct{}

func (mygoPermissionAdapter) CheckAll() (control.PermissionSnapshot, error) {
	rep, err := mygoadapter.CheckAllM1Permissions()
	if err != nil {
		return control.PermissionSnapshot{
			ScreenRecording: string(mygoadapter.PermissionUnknown),
			Microphone:      string(mygoadapter.PermissionUnknown),
		}, err
	}
	return control.PermissionSnapshot{
		ScreenRecording: string(rep.ScreenRecording),
		Microphone:      string(rep.Microphone),
	}, nil
}

// mygoMicAdapter lazily opens mygoadapter.MicCapturer on first Start(sessionID, epoch) (never touching
// audio hardware prior to App.Run or user interaction; Pi P2-4), binds SessionID + Epoch provenance
// onto every tutor.AudioFrame (Pi P1-1), and aborts fail-closed if maxMicBufferedFrames is exceeded (Pi P2-9).
type mygoMicAdapter struct {
	mu           sync.Mutex
	capturer     *mygoadapter.MicCapturer
	onError      func(error)
	rmsMeter     *AtomicRMSMeter
	onRMSNotify  func(epoch uint64)
	onRawRMS     func(epoch uint64, rms float64)
	curSessionID string
	buf          []tutor.AudioFrame
	streamSink   chan tutor.AudioFrame
	capExceeded  bool
	closed       bool
	stopCh       chan struct{}
	flushCh      chan chan struct{}
	drainWg      sync.WaitGroup
}

func newMyGoMicAdapter(onError func(error)) *mygoMicAdapter {
	return &mygoMicAdapter{
		onError:  onError,
		rmsMeter: NewAtomicRMSMeter(),
		stopCh:   make(chan struct{}),
		flushCh:  make(chan chan struct{}),
	}
}

func (a *mygoMicAdapter) ensureRMSMeterLocked() *AtomicRMSMeter {
	if a.rmsMeter == nil {
		a.rmsMeter = NewAtomicRMSMeter()
	}
	return a.rmsMeter
}

// RMSMeter returns the lock-free atomic RMS side-tap attached to this microphone adapter.
func (a *mygoMicAdapter) RMSMeter() *AtomicRMSMeter {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ensureRMSMeterLocked()
}

func (a *mygoMicAdapter) appendFrameLocked(capHandle *mygoadapter.MicCapturer, fr mygoadapter.MicFrame) (bool, func(uint64), uint64) {
	if a.curSessionID == "" || a.capExceeded {
		return false, nil, 0
	}
	af := tutor.AudioFrame{
		SessionID: a.curSessionID,
		Epoch:     fr.Epoch,
		PCM16:     fr.PCM16,
	}
	if a.streamSink != nil {
		// Production continuous Hands-Free streaming path: non-blocking forward to SessionCore consumer.
		select {
		case a.streamSink <- af:
		default:
		}
		_, shouldNotify := a.ensureRMSMeterLocked().Observe(fr.Epoch, fr.RMS)
		if shouldNotify && a.onRMSNotify != nil {
			return true, a.onRMSNotify, fr.Epoch
		}
		return false, nil, 0
	}
	if len(a.buf) >= maxMicBufferedFrames {
		// Fail closed on buffer cap: abort capture and drop buffered audio (never silently truncate; Pi P2-9).
		a.capExceeded = true
		a.buf = nil
		a.ensureRMSMeterLocked().Reset(0)
		capHandle.Abort()
		if a.onRMSNotify != nil {
			return true, a.onRMSNotify, 0
		}
		return false, nil, 0
	}
	a.buf = append(a.buf, af)
	_, shouldNotify := a.ensureRMSMeterLocked().Observe(fr.Epoch, fr.RMS)
	if shouldNotify && a.onRMSNotify != nil {
		return true, a.onRMSNotify, fr.Epoch
	}
	return false, nil, 0
}

func (a *mygoMicAdapter) ensureOpenedLocked() error {
	if a.closed {
		return mygoadapter.ErrMicClosed
	}
	if a.capturer != nil {
		return nil
	}
	capHandle, err := mygoadapter.NewMicCapturer(mygoadapter.MicOptions{
		SampleRate: mygoadapter.DefaultMicSampleRate,
		HighPass:   true,
		OnError:    a.onError,
	})
	if err != nil {
		return err
	}
	a.capturer = capHandle
	a.drainWg.Add(1)
	go func() {
		defer a.drainWg.Done()
		// Codex P2-6: Single exclusive consumer for capHandle.Frames() preserving strict FIFO order
		// and synchronized flush barriers on StopAndCommit.
		for {
			select {
			case <-a.stopCh:
				return
			case ack := <-a.flushCh:
			drainAll:
				for {
					select {
					case fr, ok := <-capHandle.Frames():
						if !ok {
							close(ack)
							return
						}
						a.mu.Lock()
						notify, fn, ep := a.appendFrameLocked(capHandle, fr)
						var rawFn func(uint64, float64)
						if a.curSessionID != "" && !a.capExceeded {
							rawFn = a.onRawRMS
						}
						a.mu.Unlock()
						if notify && fn != nil {
							fn(ep)
						}
						if rawFn != nil {
							rawFn(fr.Epoch, fr.RMS)
						}
					default:
						break drainAll
					}
				}
				close(ack)
			case fr, ok := <-capHandle.Frames():
				if !ok {
					return
				}
				a.mu.Lock()
				notify, fn, ep := a.appendFrameLocked(capHandle, fr)
				var rawFn func(uint64, float64)
				if a.curSessionID != "" && !a.capExceeded {
					rawFn = a.onRawRMS
				}
				a.mu.Unlock()
				if notify && fn != nil {
					fn(ep)
				}
				if rawFn != nil {
					rawFn(fr.Epoch, fr.RMS)
				}
			}
		}
	}()
	return nil
}

func (a *mygoMicAdapter) Start(sessionID string, epoch uint64) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("mic: sessionID is required")
	}
	a.mu.Lock()
	if err := a.ensureOpenedLocked(); err != nil {
		a.mu.Unlock()
		return err
	}
	a.curSessionID = sessionID
	a.buf = nil
	if a.streamSink != nil {
		close(a.streamSink)
		a.streamSink = nil
	}
	a.capExceeded = false
	a.ensureRMSMeterLocked().Reset(epoch)
	notifyFn := a.onRMSNotify
	capHandle := a.capturer
	a.mu.Unlock()
	if notifyFn != nil {
		notifyFn(epoch)
	}
	err := capHandle.Start(epoch)
	if err != nil {
		a.mu.Lock()
		a.ensureRMSMeterLocked().Reset(0)
		notifyFn = a.onRMSNotify
		a.mu.Unlock()
		if notifyFn != nil {
			notifyFn(0)
		}
	}
	return err
}

// StartHandsFreeStream implements HandsFreeStreamHandle for production continuous capture (v0.5.1 Codex P1).
func (a *mygoMicAdapter) StartHandsFreeStream(sessionID string, epoch uint64) (<-chan tutor.AudioFrame, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, errors.New("mic: sessionID is required")
	}
	a.mu.Lock()
	if err := a.ensureOpenedLocked(); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if a.streamSink != nil {
		close(a.streamSink)
	}
	ch := make(chan tutor.AudioFrame, 64)
	a.curSessionID = sessionID
	a.buf = nil
	a.streamSink = ch
	a.capExceeded = false
	a.ensureRMSMeterLocked().Reset(epoch)
	notifyFn := a.onRMSNotify
	capHandle := a.capturer
	a.mu.Unlock()
	if notifyFn != nil {
		notifyFn(epoch)
	}
	if err := capHandle.Start(epoch); err != nil {
		a.mu.Lock()
		if a.streamSink == ch {
			close(a.streamSink)
			a.streamSink = nil
			a.curSessionID = ""
		}
		a.ensureRMSMeterLocked().Reset(0)
		notifyFn = a.onRMSNotify
		a.mu.Unlock()
		if notifyFn != nil {
			notifyFn(0)
		}
		return nil, err
	}
	return ch, nil
}

func (a *mygoMicAdapter) StopAndCommit() ([]tutor.AudioFrame, error) {
	a.mu.Lock()
	capHandle := a.capturer
	sid := a.curSessionID
	a.mu.Unlock()
	if capHandle == nil {
		a.mu.Lock()
		a.ensureRMSMeterLocked().Reset(0)
		notifyFn := a.onRMSNotify
		a.mu.Unlock()
		if notifyFn != nil {
			notifyFn(0)
		}
		return nil, nil
	}

	tail, err := capHandle.StopAndCommit()

	// Synchronize with the single Frames() consumer so every already-emitted 20ms frame is
	// appended in exact FIFO capture order BEFORE reading a.buf (Codex P2-6).
	ack := make(chan struct{})
	select {
	case a.flushCh <- ack:
		select {
		case <-ack:
		case <-a.stopCh:
		}
	case <-a.stopCh:
	}

	a.mu.Lock()
	capHit := a.capExceeded
	out := slices.Clone(a.buf)
	a.buf = nil
	a.curSessionID = ""
	a.capExceeded = false
	a.ensureRMSMeterLocked().Reset(0)
	notifyFn := a.onRMSNotify
	a.mu.Unlock()
	if notifyFn != nil {
		notifyFn(0)
	}

	if capHit {
		return nil, ErrPTTBlockedSafety
	}
	if err != nil {
		return nil, err
	}
	if tail != nil && len(tail.PCM16) > 0 && sid != "" {
		out = append(out, tutor.AudioFrame{
			SessionID: sid,
			Epoch:     tail.Epoch,
			PCM16:     tail.PCM16,
		})
	}
	return out, nil
}

func (a *mygoMicAdapter) Abort() {
	a.mu.Lock()
	capHandle := a.capturer
	a.curSessionID = ""
	a.buf = nil
	if a.streamSink != nil {
		close(a.streamSink)
		a.streamSink = nil
	}
	a.capExceeded = false
	a.ensureRMSMeterLocked().Reset(0)
	notifyFn := a.onRMSNotify
	a.mu.Unlock()
	if notifyFn != nil {
		notifyFn(0)
	}
	if capHandle != nil {
		capHandle.Abort()
	}
}

func (a *mygoMicAdapter) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	capHandle := a.capturer
	a.curSessionID = ""
	a.buf = nil
	if a.streamSink != nil {
		close(a.streamSink)
		a.streamSink = nil
	}
	a.ensureRMSMeterLocked().Reset(0)
	notifyFn := a.onRMSNotify
	close(a.stopCh)
	a.mu.Unlock()
	if notifyFn != nil {
		notifyFn(0)
	}

	var err error
	if capHandle != nil {
		err = capHandle.Close()
		a.drainWg.Wait()
	}
	return err
}

// DesktopApp wires the M1 read-only Tutor desktop surfaces (LiveBar + per-display GPU ScreenOverlay +
// QuickInput + Settings + Onboarding + Tray + Carbon/Win32 GlobalShortcut) together with SessionCore.
// By design, this package NEVER imports internal/broker or any OS write-execution handle.
type DesktopApp struct {
	Epochs         *domain.EpochController
	State          *control.StateMachine
	LiveBar        *LiveBarState
	Overlay        *OverlayStore
	OverlayManager *OverlayManager
	QuickInput     *QuickInputState
	Settings       *SettingsState
	Onboarding     *OnboardingUIState
	Replay         *ReplayUIState
	SandboxPreview *SandboxPreviewState
	Dispatcher     *UIDispatcher
	Core           *SessionCore
	Parser         *dsl.StreamingCommandParser
	Tutor          *tutor.TutorEngine // Retained for offline FlyerAnnotate direct callers & backward compat.
	Logger         *slog.Logger

	opts             DesktopAppOptions
	primaryDisplayID string
	sandboxDisplayID string
	sandboxMu        sync.RWMutex
	sandboxInset     domain.Point
	displayMetas     map[string]overlayDisplayMeta
	lastDisplaysMu   sync.RWMutex
	lastDisplays     []DisplayChoice

	ipcMu             sync.Mutex
	launcherClient    *uiclient.LauncherClient
	brokerClient      *uiclient.BrokerReadClient
	player            *mygoadapter.StreamingPlayer
	micAdapter        *mygoMicAdapter
	islandHandoff     islandHandoffState
	liveBarVisible    atomic.Bool
	replayLoadGen     atomic.Uint64
	onboardingVisible atomic.Bool
	settingsVisible   atomic.Bool
	replayVisible     atomic.Bool
	sandboxVisible    atomic.Bool

	transcriptMu     sync.Mutex
	transcriptTurnID string
	transcriptBuf    strings.Builder
	lastDoneTurnID   string

	// Codex P1-2 & P1-3: Single mutex serializing async mic open/release/abort/global-toggle transitions.
	pttStateMu               sync.Mutex
	liveBarPTTSeq            uint64
	liveBarOpening           bool
	liveBarLatched           bool
	liveBarToken             uint64
	liveBarAutoCancel        context.CancelFunc
	togglePTTSeq             uint64
	toggleOpening            bool
	toggleToken              uint64
	toggleAutoCancel         context.CancelFunc
	quickInputPTTSeq         uint64
	quickInputOpening        bool
	quickInputToken          uint64
	quickInputAutoCancel     context.CancelFunc
	handsFreeOpening         bool
	pttOnsetTokens           map[PTTSource]uint64
	handsFreeSeq             uint64
	handsFreeMutedByLocalCmd atomic.Bool

	// Opensky unified one-bar UX runtime state (v0.7.8 Wave-C).
	silenceVAD                SilenceEndpointTracker
	numberBadges              NumberBadgeStore
	numberBadgeReqSeq         atomic.Uint64
	numberBadgeTimerMu        sync.Mutex
	numberBadgeTimer          *time.Timer
	scrollFollowUp            ScrollFollowUpTracker
	islandBusy                atomic.Bool
	barDodging                atomic.Bool
	lastSubmittedDraft        string
	lastSubmittedDraftGen     uint64
	islandOpenGen             atomic.Uint64
	islandDoneTimerMu         sync.Mutex
	islandDoneSeq             uint64
	islandDoneTimer           *time.Timer
	barDodgeMu                sync.Mutex
	barDodgeGen               uint64
	barDodgeTimer             *time.Timer
	onCollapseIslandSheetFunc atomic.Value // func()
	onBarDodgeClickFunc       atomic.Value // func(targetX, targetY float64)

	guidedToScreen atomic.Bool
	smokeErr       atomic.Value

	// Desktop Skills & M1 Read-Only Record a Skill runtime state (Codex B3 / Option B Track 2).
	skillsMu           sync.Mutex
	skillRecOpMu       sync.Mutex
	skillRecGen        atomic.Uint64
	skillRunOpMu       sync.Mutex
	skillRunGen        atomic.Uint64
	skillStepEpoch     atomic.Uint64
	skillRunCancel     context.CancelFunc
	skillRunWg         sync.WaitGroup
	skillActiveName    string
	skillStartSHA      string
	skillAnchorSource  string
	skillCatalogMu     sync.Mutex
	skillCatalogGen    atomic.Uint64
	skillCatalogCancel context.CancelFunc
	skillCatalog       *skills.VerifiedCatalog
	skillRemoteClient  *skills.RemoteRegistryClient
	skillsReg          *skills.Registry
	skillsBridge       *tutor.SkillTutorBridge
	skillRecorder      *skills.SkillRecorder
	skillRecCancel     context.CancelFunc
	skillRecWg         sync.WaitGroup
	skillsDir          string

	// Ordered latest-wins persistence for rapid UI preference switches (Codex P2-2).
	prefSaveMu           sync.Mutex
	langSeq              atomic.Uint64
	themeSeq             atomic.Uint64
	mouseTakeoverSeq     atomic.Uint64
	liveBarAnchorSeq     atomic.Uint64
	routingPresetSeq     atomic.Uint64
	voiceEnabledSeq      atomic.Uint64
	autoListenSeq        atomic.Uint64
	earconsSeq           atomic.Uint64
	actionMotionSeq      atomic.Uint64
	showInSeq            atomic.Uint64
	cliDiscoverSeq       atomic.Uint64
	cliProbeSeq          atomic.Uint64
	localProbeSeq        atomic.Uint64
	providerSelectionSeq atomic.Uint64
	providerCommitMu     sync.Mutex
	onboardingLocalDLSeq atomic.Uint64
	customInstrSeq       atomic.Uint64
	customInstrTimerMu   sync.Mutex
	customInstrTimer     *time.Timer
	platformVerifySeq    atomic.Uint64
	orbDoneSeq           atomic.Uint64
	orbDoneTimerMu       sync.Mutex
	orbDoneTimer         *time.Timer
	liveBarGlide         WindowGlideController
	liveBarGlideMu       sync.Mutex
	liveBarGlideStop     chan struct{}

	// M1.5 read-only execution visual feedback poller (broker -> sanitized uiclient -> OverlayManager).
	// execVisualLifeMu serializes start/stop/close transitions so wg.Add(1) never races wg.Wait()
	// and poller cannot restart after DesktopApp.Close().
	execVisualLifeMu         sync.Mutex
	execVisualClosed         bool
	execVisualMu             sync.Mutex
	execVisualCancel         context.CancelFunc
	execVisualBrokerEpoch    uint64
	execVisualSeq            uint64
	execVisualClearTimer     *time.Timer
	execVisualClearGen       uint64
	execVisualConsecFailures int
	execVisualWg             sync.WaitGroup
	// v0.7.5 controlled-execution task poller (launcher -> sanitized uiclient -> LiveBar/QuickInput).
	// execTaskLifeMu serializes start/stop/close transitions so wg.Add(1) never races wg.Wait().
	execModeActive         atomic.Bool
	execTierAtomic         atomic.Value // string: normalized active/configured approval tier
	execPermAtomic         atomic.Value // string: "", "accessibility", "input_monitoring", or "both"
	execPolicySeq          atomic.Uint64
	execPolicyMu           sync.Mutex
	configSyncMu           sync.Mutex
	configSyncCancel       context.CancelFunc
	configSyncWg           sync.WaitGroup
	configSyncModTime      time.Time
	configSyncSize         int64
	configSyncHasBaseline  bool
	execTaskLifeMu         sync.Mutex
	execTaskClosed         bool
	execTaskMu             sync.Mutex
	execTaskGen            uint64
	execTaskSubmitting     bool
	execTaskSubmitCancel   context.CancelFunc
	execTaskCancel         context.CancelFunc
	execTaskDone           chan struct{}
	execTaskJobID          string
	execTaskLastPrompt     string
	execTaskStepSummaries  []string
	execTaskCostMu         sync.Mutex
	execTaskCostByJob      map[string]execTaskCostSnapshot
	execTaskWg             sync.WaitGroup
	execTaskClientOverride execTaskClient
	execThinkingToken      atomic.Uint64
	execCancelWasVoice     atomic.Bool
	execCancelVoiceGen     atomic.Uint64
	execClarifyMu          sync.Mutex
	execClarifyGoal        string
	execClarifyQuestion    string
	execClarifyAt          time.Time
	pendingConsentMu       sync.Mutex
	pendingConsentExec     string
	execTaskStatusMu       sync.Mutex
	execTaskRunning        bool
	execTaskStartedAt      time.Time
	execTaskLastStatus     uiclient.ExecTaskStatus
	execTaskTrayLabel      string
	execTaskTickCancel     context.CancelFunc
	execTaskDoneClearSeq   uint64
	execTaskDoneTimer      *time.Timer
	execVoiceMu            sync.Mutex
	execVoiceEpoch         uint64
	execVoiceTurnID        string
	execVoiceText          string
	execVoiceTimer         *time.Timer
	execVoiceGen           uint64
	execVoiceCancelGen     uint64
	execVoiceThinkingToken uint64
	execVoiceSettleDelay   time.Duration
	systemFluidMu          sync.Mutex
	systemFluidCtrl        *SystemFluidCursorController
	// v0.7.9 Opensky/Freefall 60fps task-active mouse-following AI cursor companion (Option 1A).
	cursorPointMu                      sync.RWMutex
	cursorPointFn                      func() (domain.Point, bool)
	execVisualLastExecEp               uint64
	execVisualLastExecSeq              uint64
	execVisualLastExecKind             string
	execVisualLastExecPt               domain.Point
	execVisualSynthTimer               *time.Timer
	companionQuitting                  atomic.Bool
	execCompanionLifeMu                sync.Mutex
	execCompanionClosed                bool
	execCompanionMu                    sync.Mutex
	execCompanionCancel                context.CancelFunc
	execCompanionGen                   uint64
	execCompanionKeepGen               uint64
	execCompanionHoldUntil             time.Time
	execCompanionTrail                 []fluidTrailSample
	execCompanionLastPt                domain.Point
	execCompanionLastDisp              string
	execCompanionHasLast               bool
	execCompanionLastMove              time.Time
	execCompanionSpinDeg               float64
	execCompanionLastTick              time.Time
	execCompanionWg                    sync.WaitGroup
	liveBarGlideSeq                    atomic.Uint64
	startSkillWithCB                   func(skillName string, onStarted func(err error))
	lastProgrammaticMoveNs             atomic.Int64
	lastPerms                          atomic.Value // control.PermissionSnapshot for lock-free Tray/QuickSettings sync
	lastLang                           atomic.Value // Language snapshot for lock-free Tray/QuickSettings sync
	turnBusy                           atomic.Bool
	duckSink                           *duckingAudioSink
	windowLockEnabled                  atomic.Bool
	lockedAppLabel                     atomic.Value // string
	brokerMonitorHealthy               atomic.Bool
	brokerLockdownMode                 atomic.Bool
	selfCheckRunning                   atomic.Bool
	hideFromScreenShare                atomic.Bool
	liveSharingActive                  atomic.Bool
	livePreProbeActive                 atomic.Bool
	phaseProtEpoch                     atomic.Uint64
	onProtectionChangeFunc             atomic.Value // func(hide, liveAct bool) scheduled async on main thread
	onPrepareLiveCaptureProtectionFunc atomic.Value // func(active bool) bool synced before StartLiveSession capture probe
	onLiveBarDockChangeFunc            atomic.Value // func(config.LiveBarDock) invoked on main thread when UI.LiveBarDock changes
	onShowAINotConnectedFunc           atomic.Value // func()
	onShowQuickInputWithDraftFunc      atomic.Value // func(string) invoked on main thread for opt-in short-utterance confirmation (v0.5.3)
	onShowQuickInputForClarifyFunc     atomic.Value // func(question string) invoked on main thread to collect clarification reply (v0.7.8)
	onOpenLocalVoiceFallbackFunc       atomic.Value // func() invoked on main thread when text-only provider needs local voice (v0.7.8)
	onOpenLocalVoiceSetupFunc          atomic.Value // func() invoked on main thread to open Models -> Speech local voice setup (v0.7.8)
	onVisualDodgeActionFunc            atomic.Value // func(string, domain.Point, []dsl.AnnotationCommand) invoked on main thread for LiveBar visual anti-occlusion (v0.5.3)
	onRefreshTrayFunc                  atomic.Value // func() invoked when AI/busy/permission/shortcut state changes
	onSyncQuickSettingsFunc            atomic.Value // func() invoked when config/keys/permissions/skills change

	sessionActionOnce sync.Once
	sessionActionMu   sync.Mutex
	sessionActionCh   chan func()
	sessionActionDone chan struct{}
	sessionActionStop bool

	stopOnce  sync.Once
	unsub     func()
	done      chan struct{}
	closeDone chan struct{}
}

// detectEnvLocales reads standard POSIX/Windows locale env vars without touching MyGo's main thread.
// Follows GNU gettext precedence (LC_ALL > LANGUAGE > LC_MESSAGES > LANG; Issue #11).
func detectEnvLocales() []string {
	var out []string
	for _, key := range []string{"LC_ALL", "LANGUAGE", "LC_MESSAGES", "LANG"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			for _, part := range strings.Split(v, ":") {
				if p := strings.TrimSpace(part); p != "" {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

// NewDesktopApp creates the M0/M1 read-only desktop assembly with default options.
func NewDesktopApp(lang Language, enableSelfPollutionMarker bool, logger *slog.Logger) *DesktopApp {
	return NewDesktopAppWithOptions(DesktopAppOptions{
		Lang:                      lang,
		LangExplicit:              lang != "" && lang != LangSystem,
		EnableSelfPollutionMarker: enableSelfPollutionMarker,
		Logger:                    logger,
	})
}

// NewDesktopAppWithOptions constructs the full M1 Step 6A desktop application shell.
func NewDesktopAppWithOptions(opts DesktopAppOptions) *DesktopApp {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	initLang := ResolveEffectiveLanguage(opts.Lang, detectEnvLocales()...)
	if opts.LangExplicit {
		initLang = ResolveEffectiveLanguage(opts.Lang, detectEnvLocales()...)
	}

	epochs := domain.NewEpochController()
	initialEpoch := epochs.Current()
	sm := control.NewStateMachine(initialEpoch)
	disp := NewUIDispatcher()

	// --smoke-exit MUST NEVER read or overwrite user config.json / onboarding.json (Pi P1-4).
	var cfgStore *config.Store
	var onbStore *config.OnboardingStore
	if !opts.SmokeExit {
		if st, err := config.NewStore(opts.ConfigPath); err == nil {
			cfgStore = st
		}
		if p, err := config.OnboardingPathForConfig(opts.ConfigPath); err == nil {
			if st, err := config.NewOnboardingStore(p); err == nil {
				onbStore = st
			}
		}
	}

	// --smoke-exit MUST NEVER read or write the real OS Keychain (Codex P1-8).
	var secrets config.SecretStore
	if opts.SmokeExit {
		secrets = config.NewMemorySecretStore()
	} else {
		secrets = mygoadapter.NewSecretStore(config.DefaultServiceID)
	}

	// Production self-pollution scan mode (Pi P0-1, Codex P1-1):
	// When --self-pollution-marker=false on platforms with OS-level exclusion (macOS/Windows), use
	// MarkerScanOSExclusionOnly so normal desktop magenta content never causes false SafetyStop.
	// On Linux Wayland (no OS-level capture exclusion or OwnWindowRegions masking), keep
	// MarkerScanDefault enabled for real 2D self-pollution marker detection.
	markerMode := privacy.MarkerScanOSExclusionOnly
	if opts.EnableSelfPollutionMarker || (runtime.GOOS == "linux" && strings.HasPrefix(string(observe.DetectLinuxDesktopSession(nil)), "wayland")) {
		markerMode = privacy.MarkerScanDefault
	}
	var portalTokenStore *observe.PortalTokenStore
	if !opts.SmokeExit && runtime.GOOS == "linux" {
		if tokPath, err := config.DefaultPortalRestoreTokenPath(); err == nil && tokPath != "" {
			portalTokenStore = &observe.PortalTokenStore{
				Load: func() (string, error) {
					return config.LoadPortalRestoreToken(tokPath)
				},
				Save: func(token string) error {
					return config.SavePortalRestoreToken(tokPath, token)
				},
				Clear: func() error {
					return config.RemovePortalRestoreToken(tokPath)
				},
			}
		}
	}
	obs := observe.New(observe.Options{
		Privacy: privacy.Policy{
			MarkerScanMode: markerMode,
		},
		PortalTokenStore: portalTokenStore,
	})

	var audioSink tutor.AudioSink
	var player *mygoadapter.StreamingPlayer
	var duckSink *duckingAudioSink
	var playbackClock *media.PlaybackClock
	var playbackRef *media.PlaybackReference
	if sp, err := mygoadapter.NewStreamingPlayer(24000, 1, 60*time.Second, initialEpoch); err == nil {
		player = sp
		duckSink = newDuckingAudioSink(sp)
		audioSink = duckSink
		playbackClock = sp.Clock()
		playbackRef = sp.PlaybackReference()
	}
	// Lazy mic adapter: does NOT open audio hardware until first BeginPTT (Pi P2-4).
	var appRef atomic.Pointer[DesktopApp]
	var micHandle MicCaptureHandle
	var micAdapter *mygoMicAdapter
	if !opts.SmokeExit {
		ma := newMyGoMicAdapter(func(err error) {
			if a := appRef.Load(); a != nil && a.Core != nil {
				a.Core.HandleMicHardwareError(err)
			}
		})
		micAdapter = ma
		micHandle = ma
	}

	ovMgr := NewOverlayManager(initialEpoch, opts.EnableSelfPollutionMarker)
	// Codex P2-8: Pre-bind ALL 3 canonical sandboxes at startup so SandboxPreview subscribes cleanly on mount.
	var ov *OverlayStore
	for _, sb := range tutor.AllSandboxes() {
		st, _ := ovMgr.BindDisplay(sb.DisplayID, sb.LogicalSize, domain.Point{}, 0)
		if sb.DisplayID == tutor.SandboxFlyerDisplayID {
			ov = st
		}
	}

	sharedLang := mygoui.NewSignal(initLang)
	lb := NewCompactLiveBarStateWithLang(sharedLang, initialEpoch)
	qi := NewQuickInputStateWithLang(sharedLang)

	app := &DesktopApp{
		Epochs:           epochs,
		State:            sm,
		LiveBar:          lb,
		Overlay:          ov,
		OverlayManager:   ovMgr,
		QuickInput:       qi,
		Dispatcher:       disp,
		Parser:           dsl.NewStreamingCommandParser(dsl.ModeTutorOnly),
		Logger:           opts.Logger,
		opts:             opts,
		player:           player,
		duckSink:         duckSink,
		micAdapter:       micAdapter,
		sandboxDisplayID: tutor.SandboxFlyerDisplayID,
		done:             make(chan struct{}),
		closeDone:        make(chan struct{}),
	}
	appRef.Store(app)
	if micAdapter != nil {
		// Wire lock-free atomic RMS side-tap onto BOTH LiveBar and IslandSheet UI threads,
		// discarding stale queued callbacks cleanly on Stop or epoch switches.
		micAdapter.onRMSNotify = func(ep uint64) {
			meter := micAdapter.RMSMeter()
			if meter == nil {
				return
			}
			curEpochFn := app.currentActiveMicEpoch
			if app.LiveBar != nil && app.LiveBar.MicRMS != nil {
				meter.PostCoalesced(func(fn func()) {
					app.Dispatcher.Post(WindowRoleLiveBar, fn)
				}, ep, curEpochFn, app.LiveBar.MicRMS)
			}
			if app.QuickInput != nil && app.QuickInput.MicRMS != nil {
				meter.PostCoalesced(func(fn func()) {
					app.Dispatcher.Post(WindowRoleQuickInput, fn)
				}, ep, curEpochFn, app.QuickInput.MicRMS)
			}
		}
		micAdapter.onRawRMS = func(ep uint64, rms float64) {
			app.handleRawMicRMS(ep, rms)
		}
	}

	core := NewSessionCore(SessionCoreOptions{
		ConfigStore:     cfgStore,
		OnboardingStore: onbStore,
		Secrets:         secrets,
		Observer:        obs,
		Mic:             micHandle,
		Audio:           audioSink,
		PlaybackClock:   playbackClock,
		PlaybackRef:     playbackRef,
		Permissions:     mygoPermissionAdapter{},
		OverlayManager:  ovMgr,
		Epochs:          epochs,
		State:           sm,
		Logger:          opts.Logger,
		HostOS:          runtime.GOOS,
		MarkerEnabled:   opts.EnableSelfPollutionMarker,
		Callbacks: SessionCoreCallbacks{
			OnIssue: func(iss control.Issue) {
				app.setVoiceConnecting(PTTSourceAny, false)
				if !app.turnBusy.Load() || iss.Severity == control.IssueSeverityError || iss.Severity == control.IssueSeverityCritical {
					app.setVoiceTranscribing(false)
				}
				// Avoid popping a redundant floating LiveBar permission card directly over the
				// Onboarding wizard when Onboarding already renders the exact advisory inline.
				if app.onboardingVisible.Load() && (iss.Code == control.IssueScreenPermissionRequired ||
					iss.Code == control.IssueScreenPermissionRestartNeeded ||
					iss.Code == control.IssueMicPermissionDenied) {
					return
				}
				cp := iss
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					app.LiveBar.SetIssue(&cp)
				})
			},
			OnIssueCleared: func() {
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					app.LiveBar.SetIssue(nil)
				})
			},
			OnPrepareLiveCaptureProtection: func(active bool) bool {
				if fn, ok := app.onPrepareLiveCaptureProtectionFunc.Load().(func(bool) bool); ok && fn != nil {
					return fn(active)
				}
				return true
			},
			OnPhaseChanged: func(phase control.SessionPhase, ep uint64) {
				stopped := phase == control.SessionPhaseStopped || phase == control.SessionPhaseStoppedForSafety
				shouldUpdateProt := ep == 0
				if ep > 0 {
					for {
						cur := app.phaseProtEpoch.Load()
						if ep < cur {
							break
						}
						if cur == ep || app.phaseProtEpoch.CompareAndSwap(cur, ep) {
							shouldUpdateProt = true
							break
						}
					}
				}
				if stopped {
					app.turnBusy.Store(false)
					app.cancelPendingRealtimeVoiceExec()
					if !app.isExecTaskActiveOrSubmitting() {
						app.clearLastSubmittedDraftAndUI()
					}
					if shouldUpdateProt {
						if app.Core != nil {
							app.liveSharingActive.Store(app.Core.IsLiveSharingSessionActive())
						} else {
							app.liveSharingActive.Store(false)
						}
					}
					app.cancelOrbDoneTimer()
					app.transcriptMu.Lock()
					app.transcriptTurnID = ""
					app.transcriptBuf.Reset()
					app.lastDoneTurnID = ""
					app.transcriptMu.Unlock()
				} else if phase == control.SessionPhasePaused {
					app.turnBusy.Store(false)
					app.cancelOrbDoneTimer()
					if shouldUpdateProt && app.Core != nil {
						app.liveSharingActive.Store(app.Core.IsLiveSharingSessionActive())
					}
				} else if phase == control.SessionPhaseActive && shouldUpdateProt && app.Core != nil {
					actualLive := app.Core.IsLiveSharingSessionActive()
					app.liveSharingActive.Store(actualLive)
					if actualLive {
						app.livePreProbeActive.Store(false)
					}
				}
				if shouldUpdateProt {
					if fn, ok := app.onProtectionChangeFunc.Load().(func(bool, bool)); ok && fn != nil {
						fn(app.hideFromScreenShare.Load(), app.effectiveLiveCaptureActive())
					}
				}
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					if ep > app.LiveBar.Epoch.Get() {
						app.LiveBar.Epoch.Set(ep)
					}
					if stopped {
						app.LiveBar.SetTranscript("")
						if app.LiveBar.VoiceConnecting != nil {
							app.pttStateMu.Lock()
							wantConn := app.liveBarOpening || app.toggleOpening
							app.pttStateMu.Unlock()
							app.LiveBar.VoiceConnecting.Set(wantConn)
						}
						if app.LiveBar.VoiceTranscribing != nil {
							app.LiveBar.VoiceTranscribing.Set(false)
						}
						if app.LiveBar.Busy != nil {
							app.LiveBar.Busy.Set(false)
						}
						if app.LiveBar.Speaking != nil {
							app.LiveBar.Speaking.Set(false)
						}
						if app.LiveBar.OrbOverride != nil {
							app.LiveBar.OrbOverride.Set(OrbIdle)
						}
					} else if phase == control.SessionPhasePaused {
						if app.LiveBar.VoiceConnecting != nil {
							app.pttStateMu.Lock()
							wantConn := app.liveBarOpening || app.toggleOpening
							app.pttStateMu.Unlock()
							app.LiveBar.VoiceConnecting.Set(wantConn)
						}
						if app.LiveBar.VoiceTranscribing != nil {
							app.LiveBar.VoiceTranscribing.Set(false)
						}
						if app.LiveBar.Busy != nil {
							app.LiveBar.Busy.Set(false)
						}
						if app.LiveBar.Speaking != nil {
							app.LiveBar.Speaking.Set(false)
						}
						if app.LiveBar.OrbOverride != nil {
							app.LiveBar.OrbOverride.Set(OrbIdle)
						}
					}
					app.LiveBar.SetPhase(phase)
				})
				app.Dispatcher.Post(WindowRoleQuickInput, func() {
					if app.QuickInput == nil {
						return
					}
					if stopped {
						if app.QuickInput.VoiceConnecting != nil {
							app.pttStateMu.Lock()
							wantConn := app.quickInputOpening || app.toggleOpening
							app.pttStateMu.Unlock()
							app.QuickInput.VoiceConnecting.Set(wantConn)
						}
						if app.QuickInput.VoiceTranscribing != nil {
							app.QuickInput.VoiceTranscribing.Set(false)
						}
						if app.QuickInput.Busy != nil {
							app.QuickInput.Busy.Set(false)
						}
						if app.QuickInput.MicRMS != nil {
							app.QuickInput.MicRMS.Set(0)
						}
						app.QuickInput.UpdateStreamingReply("")
					} else if phase == control.SessionPhasePaused {
						if app.QuickInput.VoiceConnecting != nil {
							app.pttStateMu.Lock()
							wantConn := app.quickInputOpening || app.toggleOpening
							app.pttStateMu.Unlock()
							app.QuickInput.VoiceConnecting.Set(wantConn)
						}
						if app.QuickInput.VoiceTranscribing != nil {
							app.QuickInput.VoiceTranscribing.Set(false)
						}
						if app.QuickInput.Busy != nil {
							app.QuickInput.Busy.Set(false)
						}
					}
				})
				app.triggerTrayRefresh()
			},
			OnPTTChanged: func(active bool, src PTTSource) {
				if active {
					if app.Core != nil {
						tok := app.Core.HandleSpeechOnset()
						app.recordPTTOnset(src, tok)
					}
					if src == PTTSourceQuickInput || src == PTTSourceGlobalToggle || (src == PTTSourceLiveBar && app.isLiveBarLatched()) {
						app.silenceVAD.Start(time.Now())
					}
					app.playEarcon(EarconListening)
				} else {
					app.silenceVAD.Reset()
					app.releasePTTOnset(src)
					app.pttStateMu.Lock()
					switch src {
					case PTTSourceLiveBar:
						app.liveBarToken = 0
						app.liveBarLatched = false
					case PTTSourceGlobalToggle:
						app.toggleToken = 0
					case PTTSourceQuickInput:
						app.quickInputToken = 0
					default:
						app.liveBarToken = 0
						app.liveBarLatched = false
						app.toggleToken = 0
						app.quickInputToken = 0
					}
					app.pttStateMu.Unlock()
				}
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					if app.LiveBar.VoiceConnecting != nil {
						app.pttStateMu.Lock()
						wantConn := app.liveBarOpening || app.toggleOpening
						app.pttStateMu.Unlock()
						if app.LiveBar.VoiceConnecting.Get() != wantConn {
							app.LiveBar.VoiceConnecting.Set(wantConn)
						}
					}
					if active && app.LiveBar.VoiceTranscribing != nil && app.LiveBar.VoiceTranscribing.Get() {
						app.LiveBar.VoiceTranscribing.Set(false)
					}
					if app.LiveBar.Listening.Get() != active {
						app.LiveBar.Listening.Set(active)
					}
					if !active && app.LiveBar.MicRMS != nil {
						app.LiveBar.MicRMS.Set(0)
					}
				})
				app.Dispatcher.Post(WindowRoleQuickInput, func() {
					if app.QuickInput == nil {
						return
					}
					if app.QuickInput.VoiceConnecting != nil {
						app.pttStateMu.Lock()
						wantConn := app.quickInputOpening || app.toggleOpening
						app.pttStateMu.Unlock()
						if app.QuickInput.VoiceConnecting.Get() != wantConn {
							app.QuickInput.VoiceConnecting.Set(wantConn)
						}
					}
					if active && app.QuickInput.VoiceTranscribing != nil && app.QuickInput.VoiceTranscribing.Get() {
						app.QuickInput.VoiceTranscribing.Set(false)
					}
					if app.QuickInput.Listening != nil && app.QuickInput.Listening.Get() != active {
						app.QuickInput.Listening.Set(active)
					}
					if !active && app.QuickInput.MicRMS != nil {
						app.QuickInput.MicRMS.Set(0)
					}
				})
				app.triggerTrayRefresh()
			},
			OnTranscriptDelta: func(_ uint64, turnID, delta string) {
				if delta == "" {
					return
				}
				app.setVoiceTranscribing(false)
				if app.turnBusy.CompareAndSwap(false, true) {
					app.triggerTrayRefresh()
				}
				app.transcriptMu.Lock()
				if app.transcriptTurnID != turnID {
					app.transcriptTurnID = turnID
					app.transcriptBuf.Reset()
				}
				app.transcriptBuf.WriteString(delta)
				cur := app.transcriptBuf.String()
				app.transcriptMu.Unlock()
				app.cancelOrbDoneTimer()
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					app.LiveBar.SetTranscript(cur)
					if app.LiveBar.Speaking != nil {
						app.LiveBar.Speaking.Set(true)
					}
					if app.LiveBar.OrbOverride != nil {
						app.LiveBar.OrbOverride.Set(OrbSpeaking)
					}
				})
				app.Dispatcher.Post(WindowRoleQuickInput, func() {
					if app.QuickInput != nil {
						app.QuickInput.UpdateStreamingReply(cur)
					}
				})
			},
			OnTranscriptDone: func(ep uint64, turnID, full string) {
				app.Logger.Info("tutor turn transcript done", "epoch", ep, "turn", turnID)
				app.setVoiceTranscribing(false)
				app.turnBusy.Store(false)
				if strings.TrimSpace(full) != "" {
					playDone := false
					app.transcriptMu.Lock()
					app.transcriptTurnID = turnID
					app.transcriptBuf.Reset()
					app.transcriptBuf.WriteString(full)
					if turnID == "" || app.lastDoneTurnID != turnID {
						app.lastDoneTurnID = turnID
						playDone = true
					}
					app.transcriptMu.Unlock()
					if playDone && (app.Core == nil || app.Core.ActiveSandboxID() == "") {
						app.playEarcon(EarconDone)
					}
					app.setLiveBarOrbDone(full)
					app.Dispatcher.Post(WindowRoleQuickInput, func() {
						if app.QuickInput != nil {
							app.QuickInput.UpdateStreamingReply(full)
							if app.QuickInput.Busy != nil {
								app.QuickInput.Busy.Set(false)
							}
						}
					})
					app.triggerTrayRefresh()
				} else {
					app.resetLiveBarOrb()
					app.Dispatcher.Post(WindowRoleQuickInput, func() {
						if app.QuickInput != nil && app.QuickInput.Busy != nil {
							app.QuickInput.Busy.Set(false)
						}
					})
					app.triggerTrayRefresh()
				}
			},
			OnUserTranscript: func(ep uint64, turnID string, text string) {
				app.handleUserTranscript(ep, turnID, text)
			},
			OnAudioDuck: func(_ bool, gain float32) {
				if app.duckSink != nil {
					app.duckSink.SetGain(gain)
				}
			},
			OnHonestActionNotice: func(notice string) {
				msg := strings.TrimSpace(notice)
				if msg == "" {
					return
				}
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					if app.LiveBar != nil {
						app.LiveBar.SetTranscript(msg)
					}
				})
				app.Dispatcher.Post(WindowRoleQuickInput, func() {
					if app.QuickInput != nil && app.QuickInput.StatusHint != nil {
						app.QuickInput.StatusHint.Set(msg)
					}
				})
			},
			OnShortUtterance: func(transcript string) {
				app.setVoiceTranscribing(false)
				app.turnBusy.Store(false)
				app.triggerTrayRefresh()
				app.resetLiveBarOrb()
				trimmed := strings.TrimSpace(transcript)
				if trimmed == "" {
					return
				}
				app.Dispatcher.Post(WindowRoleQuickInput, func() {
					if app.QuickInput != nil && app.QuickInput.Busy != nil {
						app.QuickInput.Busy.Set(false)
					}
				})
				if fn, ok := app.onShowQuickInputWithDraftFunc.Load().(func(string)); ok && fn != nil {
					fn(trimmed)
					return
				}
				app.Dispatcher.Post(WindowRoleQuickInput, func() {
					if app.QuickInput == nil {
						return
					}
					if app.QuickInput.Draft != nil && strings.TrimSpace(app.QuickInput.Draft.Peek()) == "" {
						app.QuickInput.Draft.Set(trimmed)
					} else if app.QuickInput.StatusHint != nil {
						app.QuickInput.StatusHint.Set(trimmed)
					}
				})
			},
			OnEmptyUtterance: func() {
				app.setVoiceTranscribing(false)
				app.turnBusy.Store(false)
				app.triggerTrayRefresh()
				app.cancelOrbDoneTimer()
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					if app.LiveBar != nil {
						app.LiveBar.SetTranscript(emptyVoiceHintLabel(app.LiveBar.Lang.Get()))
						if app.LiveBar.Busy != nil {
							app.LiveBar.Busy.Set(false)
						}
						if app.LiveBar.Speaking != nil {
							app.LiveBar.Speaking.Set(false)
						}
						if app.LiveBar.OrbOverride != nil {
							app.LiveBar.OrbOverride.Set(OrbIdle)
						}
					}
				})
				app.Dispatcher.Post(WindowRoleQuickInput, func() {
					if app.QuickInput != nil && app.QuickInput.Busy != nil {
						app.QuickInput.Busy.Set(false)
					}
				})
			},
			OnSandboxVerified: func(res tutor.SandboxResult) {
				if res.Passed {
					app.playEarcon(EarconDone)
				}
				st := app.Core.OnboardingState()
				app.Dispatcher.Post(WindowRoleOnboarding, func() {
					if app.Onboarding != nil {
						app.Onboarding.SetCompletedSandboxes(st.CompletedSandboxes)
						if res.Passed {
							switch res.SandboxID {
							case tutor.SandboxFlyerAnnotateID:
								if app.Onboarding.CoachTaskCircleDone != nil {
									app.Onboarding.CoachTaskCircleDone.Set(true)
								}
							case tutor.SandboxGuideFinderID:
								if app.Onboarding.CoachTaskSkillDone != nil {
									app.Onboarding.CoachTaskSkillDone.Set(true)
								}
							case tutor.SandboxMockFormID:
								if app.Onboarding.CoachTaskSafetyDone != nil {
									app.Onboarding.CoachTaskSafetyDone.Set(true)
								}
							}
						}
					}
				})
				app.Dispatcher.Post(WindowRoleSettings, func() {
					if app.Settings != nil {
						app.Settings.SetCompletedSandboxes(st.CompletedSandboxes)
					}
				})
				app.Dispatcher.Post(WindowRoleSandbox, func() {
					if app.SandboxPreview != nil && app.SandboxPreview.SandboxID.Get() == res.SandboxID && res.Passed {
						app.SandboxPreview.PassedText.Set("✓ " + copyFor(app.SandboxPreview.Lang.Get()).OnbSandboxPassed)
					}
				})
			},
			OnAIConsentRequired: func(missing []ThirdPartyAIProviderInfo) {
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					if app.LiveBar != nil {
						app.LiveBar.SetAIConsentPending(missing)
					}
					if app.Settings != nil && app.Settings.OnShowLiveBar != nil {
						app.Settings.OnShowLiveBar()
					}
				})
			},
		},
	})
	app.Core = core

	// Apply ephemeral CLI overrides in memory ONLY (never overwriting user's config.json; Pi P1-4).
	initCfg := core.Config()
	app.hideFromScreenShare.Store(initCfg.Privacy.HideWindowsFromScreenShare)
	// Honor persisted UI.Language from config.json unless CLI explicitly passed -lang (Audit P1-10).
	if !opts.LangExplicit && !opts.SmokeExit {
		savedPref := NormalizeLanguagePref(initCfg.UI.Language)
		resolvedLang := ResolveEffectiveLanguage(savedPref, detectEnvLocales()...)
		sharedLang.Set(resolvedLang)
		lb.StatusText.Set(lb.effectiveStatusText(resolvedLang, lb.Phase.Get()))
	}
	if opts.SmokeExit {
		initCfg.Provider.Active = config.ProviderMock
		initCfg.Share.DefaultShareMode = domain.ShareDisabled
		initCfg.Share.AuthorizedDisplayIDs = []string{}
		_ = core.ApplyEphemeralConfig(initCfg)
	} else if opts.ProviderOverride != "" {
		cand := initCfg.Clone()
		cand.Provider.Active = config.ProviderID(strings.ToLower(strings.TrimSpace(opts.ProviderOverride)))
		if cand.Validate() == nil {
			initCfg = cand
			_ = core.ApplyEphemeralConfig(initCfg)
		}
	}

	// Always run ApplyStartupResume on non-smoke startup so stale PendingTCCRestart markers are consumed/expired (Pi P2-6).
	if !opts.SmokeExit {
		_, _ = core.ApplyStartupResume(opts.AfterTCCRestart)
	}

	keyConfigured := false
	if sk := initCfg.Provider.ActiveSecretKey(); sk != "" {
		if has, err := core.HasAPIKey(sk); err == nil {
			keyConfigured = has
		}
	}
	perms := control.PermissionSnapshot{
		ScreenRecording: string(mygoadapter.PermissionUnknown),
		Microphone:      string(mygoadapter.PermissionUnknown),
	}
	if !opts.SmokeExit {
		perms, _ = mygoPermissionAdapter{}.CheckAll()
	}
	app.lastPerms.Store(perms)
	app.lastLang.Store(sharedLang.Peek())
	app.Core.SetEffectiveLanguage(sharedLang.Peek())
	app.Settings = NewSettingsState(sharedLang, initCfg, keyConfigured, nil)
	if siblingLauncher := resolveSiblingLauncherExe(); siblingLauncher != "" {
		app.Settings.MCPLauncherPath = siblingLauncher
		if app.Settings.MCPLauncherPathSig != nil {
			app.Settings.MCPLauncherPathSig.Set(siblingLauncher)
		}
	}
	if opts.LangExplicit {
		app.Settings.LangPref.Set(NormalizeLanguagePref(string(opts.Lang)))
	}
	app.Onboarding = NewOnboardingUIState(sharedLang, core.OnboardingState(), perms)
	app.Onboarding.SyncLocalEndpointsFromConfig(initCfg.LocalLLM)
	app.Onboarding.syncHelpModeFromConfig(initCfg.Execution)
	providerReadyInit := initCfg.Provider.Active != config.ProviderMock &&
		(keyConfigured || (initCfg.Provider.Active == config.ProviderCustom && config.IsLoopbackEndpoint(initCfg.Provider.CustomBaseURL)))
	app.Onboarding.ProviderReady.Set(providerReadyInit)
	app.Onboarding.TextOnlyMode.Set(!initCfg.Audio.MicEnabled)
	app.Onboarding.ShortcutLabel.Set(formatShortcutDisplayLabel(initCfg.UI.EffectiveTogglePTTHotkey()))
	app.SandboxPreview = NewSandboxPreviewState(sharedLang, ovMgr)
	app.Replay = NewReplayUIState(sharedLang, NewReplayStore())

	// Initialize per-window Glacier ThemeMode & ReduceMotion signals independently (never share
	// mutable Signal pointers across window owners; broadcast updates via UIDispatcher; Codex P1-1).
	initTheme := NormalizeThemeMode(initCfg.UI.Theme)
	app.LiveBar.Theme.Set(initTheme)
	app.LiveBar.ReduceMotion.Set(initCfg.UI.ReduceMotion)
	if !opts.SmokeExit && app.LiveBar.CollapsedMini != nil {
		app.LiveBar.CollapsedMini.Set(initCfg.UI.LiveBarCollapsed)
	}
	app.QuickInput.Theme.Set(initTheme)
	app.Onboarding.Theme.Set(initTheme)
	app.Onboarding.ReduceMotion.Set(initCfg.UI.ReduceMotion)
	app.SandboxPreview.Theme.Set(initTheme)
	app.Replay.Theme.Set(initTheme)
	app.Replay.ReduceMotion.Set(initCfg.UI.ReduceMotion)
	app.SandboxPreview.ReduceMotion.Set(initCfg.UI.ReduceMotion)
	if app.QuickInput.QuickSettings != nil {
		qs := app.QuickInput.QuickSettings
		qs.Theme.Set(initTheme)
		qs.AppVersionLabel.Set(AppVersion)
		qs.AIConfigured.Set(providerReadyInit)
		qs.AISummary.Set(summarizeActiveProvider(initCfg))
		qs.VoiceEnabled.Set(initCfg.Audio.MicEnabled)
		qs.AutoListen.Set(initCfg.Audio.HandsFreeEnabled)
		qs.EarconsEnabled.Set(initCfg.UI.EffectiveEarconsEnabled())
		qs.ScreenPermissionOK.Set(perms.ScreenGranted())
		qs.MicPermissionOK.Set(perms.MicGranted())
		qs.CloudConsentActive.Set(len(initCfg.Privacy.ConsentedAIProviders) > 0)
		qs.CloudConsentSummary.Set(strings.Join(initCfg.Privacy.ConsentedAIProviders, ", "))
		qs.RoutingPreset.Set(routingPresetForConfig(initCfg))
		qs.SessionBudgetSummary.Set(formatSessionBudgetSummary(sharedLang.Peek(), initCfg.Budget))
		qs.ShortcutLabel.Set(formatShortcutDisplayLabel(initCfg.UI.EffectiveTogglePTTHotkey()))
		qs.ShowIn.Set(QuickSettingsShowIn(initCfg.UI.EffectiveShowInMode()))
		qs.CustomInstructions.Set(initCfg.UI.CustomInstructions)
		qs.lastAppliedInstructions = initCfg.UI.CustomInstructions
		qs.ModelCards.Set(buildQuickSettingsAIModelCards(sharedLang.Peek(), initCfg, func(sk config.SecretKey) bool {
			has, err := core.HasAPIKey(sk)
			return err == nil && has
		}))
	}
	if core.RecoveredFromCorrupt() {
		notice := firstRunLabel(sharedLang.Peek(), "config_recovered_readonly")
		app.Settings.setFeedback(notice, true)
		if app.QuickInput != nil && app.QuickInput.StatusHint != nil {
			app.QuickInput.StatusHint.Set(notice)
		}
	}
	app.Settings.ScreenPermStatus.Set(perms.ScreenRecording)
	app.Settings.MicPermStatus.Set(perms.Microphone)
	app.Settings.ShowRestartButton.Set(runtime.GOOS == "darwin" && !perms.ScreenGranted())
	app.Settings.SetCompletedSandboxes(core.OnboardingState().CompletedSandboxes)
	app.Replay.IsSharingActive = core.IsLiveSharingActive
	app.Replay.ExclusionVerifier = core.IsExclusionVerified
	app.Replay.OnSuspendSharing = core.SuspendSharingForReplay
	app.Replay.OnClearOverlay = func() {
		app.OverlayManager.ClearAll(app.Epochs.Current())
	}
	app.Replay.OnProjectAnnotations = func(cmds []dsl.AnnotationCommand) {
		ep := app.Epochs.Current()
		app.OverlayManager.ClearAll(ep)
		if len(cmds) == 0 {
			return
		}
		targetDisplay := app.primaryOverlayDisplayID()
		for _, cmd := range cmds {
			_ = app.OverlayManager.Apply(targetDisplay, ep, cmd)
		}
	}

	// Wire per-window UI context registration into UIDispatcher.
	lb.OnContext = func(ctx *mygoui.Context) { app.Dispatcher.RegisterContext(WindowRoleLiveBar, ctx) }
	qi.OnContext = func(ctx *mygoui.Context) { app.Dispatcher.RegisterContext(WindowRoleQuickInput, ctx) }
	app.Settings.OnContext = func(ctx *mygoui.Context) { app.Dispatcher.RegisterContext(WindowRoleSettings, ctx) }
	app.Onboarding.OnContext = func(ctx *mygoui.Context) { app.Dispatcher.RegisterContext(WindowRoleOnboarding, ctx) }
	app.Replay.OnContext = func(ctx *mygoui.Context) { app.Dispatcher.RegisterContext(WindowRoleReplay, ctx) }
	app.SandboxPreview.OnContext = func(ctx *mygoui.Context) { app.Dispatcher.RegisterContext(WindowRoleSandbox, ctx) }

	// Pre-start offline sandbox when requested, in SmokeExit, or when user config is still default ProviderMock.
	if opts.SmokeExit || opts.SandboxID != "" || initCfg.Provider.Active == config.ProviderMock {
		startSandbox := opts.SandboxID
		if startSandbox == "" {
			startSandbox = tutor.SandboxFlyerAnnotateID
		}
		if _, ok := tutor.SandboxByID(startSandbox); !ok {
			startSandbox = tutor.SandboxFlyerAnnotateID
		}
		if err := core.StartSandboxSession(context.Background(), startSandbox); err == nil {
			core.opMu.Lock()
			app.Tutor = core.activeEngine
			core.opMu.Unlock()
		}
	}

	// Non-blocking coalesced epoch revocation consumer.
	evCh, unsub := epochs.Subscribe()
	app.unsub = unsub
	go func() {
		defer close(app.closeDone)
		for {
			select {
			case <-app.done:
				return
			case ev, ok := <-evCh:
				if !ok {
					return
				}
				sm.OnEpochRevoked(ev.NewEpoch)
				ovMgr.ClearAll(ev.NewEpoch)
				app.Dispatcher.Post(WindowRoleLiveBar, func() {
					if ev.NewEpoch <= lb.Epoch.Get() {
						return
					}
					lb.Epoch.Set(ev.NewEpoch)
					lb.AbortListening()
				})
			}
		}
	}()

	lb.OnStartLive = func() {
		if app.aiNotConnected() {
			app.showAINotConnected()
			return
		}
		app.enqueueSessionAction(func() {
			if err := app.Core.StartLiveSession(context.Background()); err != nil {
				app.Logger.Warn("start live session failed", "err", err)
			}
		})
	}
	lb.OnAgreeAIConsent = func(providerIDs []string) {
		ids := append([]string(nil), providerIDs...)
		app.enqueueSessionAction(func() {
			if err := app.Core.GrantThirdPartyAIConsents(ids); err != nil {
				app.Logger.Warn("persist third-party AI consent failed", "err", err)
				return
			}
			consented := app.Core.Config().Privacy.ConsentedAIProviders
			app.Dispatcher.Post(WindowRoleSettings, func() {
				if app.Settings != nil {
					app.Settings.SetConsentedAIProviders(consented)
					if app.Settings.AIConsentRevokeMsg != nil {
						app.Settings.AIConsentRevokeMsg.Set("")
					}
				}
			})
			if pendingPrompt := app.takePendingConsentExec(); pendingPrompt != "" && app.isExecModeActive() {
				go func(prompt string) {
					if _, err := app.submitControlledExecTask(context.Background(), prompt); err != nil && !errors.Is(err, context.Canceled) {
						app.turnBusy.Store(false)
						app.resetLiveBarOrb()
						app.triggerTrayRefresh()
						if app.Logger != nil {
							app.Logger.Warn("resume controlled execution after AI consent failed", "err", err)
						}
					}
				}(pendingPrompt)
				return
			}
			if err := app.Core.StartLiveSession(context.Background()); err != nil {
				app.Logger.Warn("start live session after AI consent failed", "err", err)
			}
		})
	}
	lb.OnCancelAIConsent = func() {
		app.clearPendingConsentExec()
		app.turnBusy.Store(false)
		app.resetLiveBarOrb()
		app.clearPreExecutionThinkingVisual()
		app.clearPreExecutionLiveBarThinking()
		app.triggerTrayRefresh()
		app.Logger.Info("user declined third-party AI data sharing consent; no remote data transmitted")
	}
	lb.OnInterrupt = func() {
		app.clearLastSubmittedDraftAndUI()
		rep := app.Core.InterruptReply(control.StopSourceLiveBarButton, "user clicked Interrupt in LiveBar")
		app.Logger.Info("tutor reply interrupted", "epoch", rep.NewEpoch, "phase", rep.ResultPhase)
	}
	lb.OnCancelExecTask = func() {
		app.cancelControlledExecTask()
	}
	lb.OnStop = func() {
		app.playEarcon(EarconStop)
		app.clearLastSubmittedDraftAndUI()
		app.propagateEmergencyStop("LiveBar Stop button")
		app.cancelControlledExecTaskIfActive()
		app.enqueueSessionAction(func() {
			rep := app.Core.StopSession(control.StopSourceLiveBarButton, "user clicked Stop in LiveBar")
			app.Logger.Info("tutor session stopped", "epoch", rep.NewEpoch, "phase", rep.ResultPhase)
			app.triggerTrayRefresh()
		})
	}
	lb.OnTogglePTT = func(listening bool) {
		if listening && app.aiNotConnected() {
			lb.Listening.Set(false)
			app.showAINotConnected()
			return
		}
		app.handleLiveBarTogglePTT(lb, listening)
	}
	lb.OnLatchPTT = func() {
		app.handleLiveBarLatchPTT()
	}
	lb.OnAbortPTT = func() {
		app.handleLiveBarAbortPTT()
	}

	refreshOnboardingProviderReady := func() {
		cfg := app.Core.Config()
		ready := false
		if cfg.Provider.Active != config.ProviderMock {
			if cfg.Provider.Active == config.ProviderCustom && config.IsLoopbackEndpoint(cfg.Provider.CustomBaseURL) {
				ready = true
			} else if cfg.Provider.ActiveSecretKey() != "" {
				if has, err := app.Core.HasPrimaryAPIKey(cfg.Provider); err == nil && has {
					ready = true
				}
			}
		}
		app.Dispatcher.Post(WindowRoleOnboarding, func() {
			if app.Onboarding != nil {
				app.Onboarding.ProviderReady.Set(ready)
			}
		})
	}

	// Wire Settings callbacks to SessionCore ReauthGate, Connectivity Probes & write-only SecretStore.
	app.Settings.OnTestConnection = func(cfg config.Config, draftKey []byte) (time.Duration, error) {
		return app.Core.TestProviderConnection(context.Background(), cfg, draftKey)
	}
	app.Settings.OnTestConnectionWithDraft = func(cfg config.Config, slot config.SecretKey, draftKey []byte, excludeDedicated bool) (time.Duration, error) {
		return app.Core.testProviderConnection(context.Background(), cfg, slot, draftKey, excludeDedicated)
	}
	app.Settings.OnTestConnectionCtx = func(ctx context.Context, cfg config.Config, slot config.SecretKey, draftKey []byte, excludeDedicated bool) (time.Duration, error) {
		return app.Core.testProviderConnection(ctx, cfg, slot, draftKey, excludeDedicated)
	}
	app.Settings.OnTestDecisionConnection = func(cfg config.Config, draftKey []byte) (time.Duration, error) {
		return app.Core.TestDecisionConnection(context.Background(), cfg, draftKey)
	}
	app.Settings.OnTestDecisionConnectionWithDraft = func(cfg config.Config, slot config.SecretKey, draftKey []byte, excludeDedicated bool) (time.Duration, error) {
		return app.Core.testDecisionConnection(context.Background(), cfg, slot, draftKey, excludeDedicated)
	}
	app.Settings.OnTestDecisionConnectionCtx = func(ctx context.Context, cfg config.Config, slot config.SecretKey, draftKey []byte, excludeDedicated bool) (time.Duration, error) {
		return app.Core.testDecisionConnection(ctx, cfg, slot, draftKey, excludeDedicated)
	}
	app.Settings.OnTestPlannerConnectionCtx = func(ctx context.Context, cfg config.Config, slot config.SecretKey, draftKey []byte, excludeDedicated bool) (time.Duration, error) {
		return app.Core.testPlannerConnection(ctx, cfg, slot, draftKey, excludeDedicated)
	}
	app.Settings.OnTestRoleEndpointCtx = func(ctx context.Context, slot config.SecretKey, protocol config.CustomProtocol, baseURL string, draftSlot config.SecretKey, draftKey []byte, excludeDedicated bool) (time.Duration, error) {
		return app.Core.TestRoleEndpointConnection(ctx, slot, protocol, baseURL, draftSlot, draftKey, excludeDedicated)
	}
	app.Settings.OnTestPlannerConnection = func(cfg config.Config, draftKey []byte) (time.Duration, error) {
		return app.Core.TestPlannerConnection(context.Background(), cfg, draftKey)
	}
	app.Settings.OnTestPlannerConnectionWithDraft = func(cfg config.Config, slot config.SecretKey, draftKey []byte, excludeDedicated bool) (time.Duration, error) {
		return app.Core.testPlannerConnection(context.Background(), cfg, slot, draftKey, excludeDedicated)
	}
	app.Settings.OnSaveKey = func(key config.SecretKey, rawBytes []byte) error {
		err := app.Core.SaveAPIKey(key, rawBytes)
		if err == nil {
			go refreshOnboardingProviderReady()
			app.triggerQuickSettingsSync()
			app.triggerTrayRefresh()
		}
		return err
	}
	app.Settings.OnClearKey = func(key config.SecretKey) error {
		err := app.Core.SaveAPIKey(key, nil)
		if err == nil {
			go refreshOnboardingProviderReady()
			app.triggerQuickSettingsSync()
			app.triggerTrayRefresh()
		}
		return err
	}
	app.Settings.OnCheckKey = func(key config.SecretKey) (bool, error) {
		if key == "" {
			return false, nil
		}
		return app.Core.HasAPIKey(key)
	}
	app.Settings.OnRefreshKeychain = func() {
		app.Core.InvalidateSecretCache()
	}
	app.Settings.OnProviderChanged = func(key config.SecretKey) bool {
		if key == "" {
			return false
		}
		has, err := app.Core.HasAPIKey(key)
		return err == nil && has
	}
	if !opts.SmokeExit {
		app.Settings.refreshAllKeyStatuses()
	}
	app.Settings.OnRevokeAIConsents = func() (int, error) {
		n, err := app.Core.RevokeAllThirdPartyAIConsents()
		if err == nil {
			app.Dispatcher.Post(WindowRoleLiveBar, func() {
				if app.LiveBar != nil {
					app.LiveBar.SetAIConsentPending(nil)
				}
			})
			app.triggerQuickSettingsSync()
			app.triggerTrayRefresh()
		}
		return n, err
	}
	app.Settings.OnSaveConfig = func(cfg config.Config) error {
		_, _, err := app.Core.SaveConfig(cfg)
		if err == nil {
			if !app.opts.LangExplicit {
				if savedPref := NormalizeLanguagePref(cfg.UI.Language); savedPref != LangSystem {
					app.Core.SetEffectiveLanguage(savedPref)
					app.lastLang.Store(savedPref)
				}
			}
			app.broadcastTheme(NormalizeThemeMode(cfg.UI.Theme))
			if app.OverlayManager != nil {
				app.OverlayManager.SetActionMotionMode(cfg.UI.EffectiveActionFeedbackMotion())
			}
			if resolveEffectiveActionMotion(cfg.UI.EffectiveActionFeedbackMotion(), cfg.UI.ReduceMotion) == "off" {
				app.cancelCursorCompanionAsync()
			}
			app.broadcastReduceMotion(cfg.UI.ReduceMotion)
			app.hideFromScreenShare.Store(cfg.Privacy.HideWindowsFromScreenShare)
			if fn, ok := app.onProtectionChangeFunc.Load().(func(bool, bool)); ok && fn != nil {
				fn(cfg.Privacy.HideWindowsFromScreenShare, app.effectiveLiveCaptureActive())
			}
			if fn, ok := app.onLiveBarDockChangeFunc.Load().(func(config.LiveBarDock)); ok && fn != nil {
				fn(cfg.UI.EffectiveLiveBarDock())
			}
			app.syncSystemFluidCursor()
			go refreshOnboardingProviderReady()
			app.triggerQuickSettingsSync()
			app.triggerTrayRefresh()
		}
		return err
	}
	if app.Settings.LocalLLM != nil {
		toSnap := func(st uiclient.LocalLLMStatus) LocalLLMSnapshot {
			return LocalLLMSnapshot{
				PackageFlavor:     st.PackageFlavor,
				RuntimeInstalled:  st.RuntimeInstalled,
				Running:           st.Running,
				LoopbackBaseURL:   st.LoopbackBaseURL,
				LoadedModelID:     st.LoadedModelID,
				ServedAlias:       st.ServedAlias,
				AcceleratorLabel:  st.AcceleratorLabel,
				DownloadedModels:  st.DownloadedModels,
				DownloadingID:     st.DownloadingID,
				DownloadPercent:   st.DownloadPercent,
				DownloadStatus:    st.DownloadStatus,
				ErrorText:         st.ErrorText,
				LauncherConnected: true,
			}
		}
		app.Settings.LocalLLM.OnReadLocalToken = app.Core.ReadLocalToken
		app.Settings.LocalLLM.OnRefreshStatus = func(ctx context.Context) (LocalLLMSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				return LocalLLMSnapshot{PackageFlavor: "thin", LauncherConnected: false}, nil
			}
			st, err := lc.LocalLLMStatus(ctx)
			if err != nil {
				return LocalLLMSnapshot{PackageFlavor: "thin", LauncherConnected: true}, err
			}
			snap := toSnap(st)
			app.syncOnboardingLocalDownload(snap)
			return snap, nil
		}
		app.Settings.LocalLLM.OnDownloadModel = func(ctx context.Context, modelID string, useMirror bool) (LocalLLMSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				if buildflags.DisableExternalRuntimeDownload {
					return LocalLLMSnapshot{PackageFlavor: "thin"}, errors.New("local_llm_err:store_external_binary_disabled")
				}
				return LocalLLMSnapshot{PackageFlavor: "thin"}, errors.New("dive-launcher is required to download managed local models")
			}
			st, err := lc.LocalLLMDownload(ctx, modelID, useMirror)
			if err != nil {
				return LocalLLMSnapshot{PackageFlavor: "thin", LauncherConnected: true}, err
			}
			snap := toSnap(st)
			app.syncOnboardingLocalDownload(snap)
			return snap, nil
		}
		app.Settings.LocalLLM.OnCancelDownload = func(ctx context.Context) (LocalLLMSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				return LocalLLMSnapshot{PackageFlavor: "thin"}, nil
			}
			st, err := lc.LocalLLMCancelDownload(ctx)
			if err != nil {
				return LocalLLMSnapshot{PackageFlavor: "thin", LauncherConnected: true}, err
			}
			snap := toSnap(st)
			app.syncOnboardingLocalDownload(snap)
			return snap, nil
		}
		app.Settings.LocalLLM.OnStartEngine = func(ctx context.Context, modelID, customGGUF, customMMProj string, accel config.LocalAccelerator, port, contextSize int) (LocalLLMSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				return LocalLLMSnapshot{PackageFlavor: "thin"}, errors.New("dive-launcher is required to launch managed local llama-server")
			}
			st, err := lc.LocalLLMStart(ctx, modelID, customGGUF, customMMProj, string(accel), port, contextSize)
			if err != nil {
				return LocalLLMSnapshot{PackageFlavor: "thin", LauncherConnected: true}, err
			}
			snap := toSnap(st)
			app.syncOnboardingLocalDownload(snap)
			return snap, nil
		}
		app.Settings.LocalLLM.OnStopEngine = func(ctx context.Context) (LocalLLMSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				return LocalLLMSnapshot{PackageFlavor: "thin"}, nil
			}
			st, err := lc.LocalLLMStop(ctx)
			if err != nil {
				return LocalLLMSnapshot{PackageFlavor: "thin", LauncherConnected: true}, err
			}
			snap := toSnap(st)
			app.syncOnboardingLocalDownload(snap)
			return snap, nil
		}
	}

	if app.Settings.LocalSTT != nil {
		app.Settings.LocalSTT.OnRefresh = func(ctx context.Context) (LocalSTTSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				return LocalSTTSnapshot{Supported: !buildflags.IsStoreBuild(), LauncherConnected: false}, nil
			}
			st, err := lc.Status(ctx)
			if err != nil {
				return LocalSTTSnapshot{Supported: !buildflags.IsStoreBuild(), LauncherConnected: true}, err
			}
			return app.applyLauncherLocalSTT(st), nil
		}
		app.Settings.LocalSTT.OnDownload = func(ctx context.Context, modelID string) (LocalSTTSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				return LocalSTTSnapshot{Supported: !buildflags.IsStoreBuild(), LauncherConnected: false}, errors.New("local_stt_err:manager_closed")
			}
			st, err := lc.LocalSTTDownload(ctx, modelID)
			if err != nil {
				return LocalSTTSnapshot{Supported: !buildflags.IsStoreBuild(), LauncherConnected: true, ErrorCode: classifyLocalSTTUIError(err)}, err
			}
			return app.applyLauncherLocalSTT(st), nil
		}
		app.Settings.LocalSTT.OnCancelDownload = func(ctx context.Context) (LocalSTTSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				return LocalSTTSnapshot{Supported: !buildflags.IsStoreBuild(), LauncherConnected: false}, nil
			}
			st, err := lc.LocalSTTCancelDownload(ctx)
			if err != nil {
				return LocalSTTSnapshot{Supported: !buildflags.IsStoreBuild(), LauncherConnected: true, ErrorCode: classifyLocalSTTUIError(err)}, err
			}
			return app.applyLauncherLocalSTT(st), nil
		}
		app.Settings.LocalSTT.OnStart = func(ctx context.Context, modelID string) (LocalSTTSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				return LocalSTTSnapshot{Supported: !buildflags.IsStoreBuild(), LauncherConnected: false}, errors.New("local_stt_err:manager_closed")
			}
			st, err := lc.LocalSTTStart(ctx, modelID)
			if err != nil {
				return LocalSTTSnapshot{Supported: !buildflags.IsStoreBuild(), LauncherConnected: true, ErrorCode: classifyLocalSTTUIError(err)}, err
			}
			return app.applyLauncherLocalSTT(st), nil
		}
		app.Settings.LocalSTT.OnStop = func(ctx context.Context) (LocalSTTSnapshot, error) {
			app.ipcMu.Lock()
			lc := app.launcherClient
			app.ipcMu.Unlock()
			if lc == nil {
				return LocalSTTSnapshot{Supported: !buildflags.IsStoreBuild(), LauncherConnected: false}, nil
			}
			st, err := lc.LocalSTTStop(ctx)
			if err != nil {
				return LocalSTTSnapshot{Supported: !buildflags.IsStoreBuild(), LauncherConnected: true, ErrorCode: classifyLocalSTTUIError(err)}, err
			}
			return app.applyLauncherLocalSTT(st), nil
		}
	}

	app.wireSkillsPanel(opts.SmokeExit)

	return app
}

// wireSkillsPanel binds Control Center's Desktop Skills & Record a Skill UI panel to a live
// skills.Registry, M1 read-only SkillTutorBridge, and bounded SkillRecorder (Codex B3).
func (a *DesktopApp) wireSkillsPanel(smokeExit bool) {
	if a == nil || a.Settings == nil || a.Settings.Skills == nil {
		return
	}
	regOpts := skills.RegistryOptions{IncludeBuiltin: true}
	if !smokeExit {
		regOpts = skills.DefaultRegistryOptions()
	}
	reg, err := skills.NewRegistry(regOpts)
	if err != nil {
		a.Logger.Warn("load desktop skills registry failed, falling back to builtin starter pack", "err", err)
		reg, _ = skills.NewRegistry(skills.RegistryOptions{IncludeBuiltin: true})
	}
	a.skillsMu.Lock()
	a.skillsReg = reg
	a.skillsDir = regOpts.UserDir
	bridge := tutor.NewSkillTutorBridge(reg, dsl.NewWhiteboardCanvas(), nil)
	bridge.SetAppVersion(AppVersion)
	a.skillsBridge = bridge
	a.skillsMu.Unlock()

	a.skillCatalogMu.Lock()
	if a.skillRemoteClient == nil {
		a.skillRemoteClient = skills.NewDefaultRemoteRegistryClient()
	}
	a.skillCatalogMu.Unlock()

	if reg != nil {
		a.Settings.Skills.RefreshFromRegistry(reg, runtime.GOOS, domain.WindowIdentity{})
		if a.QuickInput != nil && a.QuickInput.QuickSettings != nil {
			items := quickSettingsSkillsFromRegistry(reg)
			a.QuickInput.QuickSettings.Skills.Set(items)
			a.QuickInput.QuickSettings.AvailableSkillCount.Set(len(items))
		}
	}

	makeRunStatus := func(snap *skills.StepSnapshot, dryRun bool, anchorSource string) *SkillRunStatus {
		if snap == nil || snap.Aborted {
			return nil
		}
		var trust skills.TrustTier
		var verified bool
		a.skillsMu.Lock()
		reg := a.skillsReg
		a.skillsMu.Unlock()
		if reg != nil {
			if doc, ok := reg.Get(snap.SkillName); ok && doc != nil {
				trust = doc.Trust
				verified = !doc.Unverified
			}
		}
		return &SkillRunStatus{
			SkillName:             snap.SkillName,
			Trust:                 trust,
			Verified:              verified,
			StepIndex:             snap.StepIndex,
			TotalSteps:            snap.TotalSteps,
			StepTitle:             snap.Title,
			Instruction:           snap.Instruction,
			DowngradedToGuideOnly: snap.DowngradedToGuideOnly,
			Completed:             snap.Completed,
			DryRun:                dryRun,
			CanGoBack:             snap.CanGoBack,
			StandardFallback:      snap.StandardFallback,
			LastAnchorSource:      anchorSource,
		}
	}

	postActiveSkill := func(snap *skills.StepSnapshot, dryRun bool, anchorSource string, gen uint64) {
		if a.skillRunGen.Load() != gen {
			return
		}
		settingsStatus := makeRunStatus(snap, dryRun, anchorSource)
		liveStatus := makeRunStatus(snap, dryRun, anchorSource)
		a.Dispatcher.Post(WindowRoleSettings, func() {
			if a.skillRunGen.Load() != gen {
				return
			}
			if a.Settings != nil && a.Settings.Skills != nil {
				a.Settings.Skills.SetActiveSessionStatus(settingsStatus)
			}
		})
		a.Dispatcher.Post(WindowRoleLiveBar, func() {
			if a.skillRunGen.Load() != gen {
				return
			}
			if a.LiveBar != nil {
				a.LiveBar.SetActiveSkill(liveStatus)
			}
		})
	}

	clearActiveSkillUI := func(gen uint64, statusKey string, tone statusTone) {
		if a.skillRunGen.Load() != gen {
			return
		}
		a.Dispatcher.Post(WindowRoleSettings, func() {
			if a.skillRunGen.Load() != gen {
				return
			}
			if a.Settings != nil && a.Settings.Skills != nil {
				a.Settings.Skills.SetActiveSessionStatus(nil)
				if statusKey != "" {
					a.Settings.Skills.StatusTone.Set(tone)
					a.Settings.Skills.StatusText.Set(skillsLabel(a.Settings.Skills.Lang.Get(), statusKey))
				}
			}
		})
		a.Dispatcher.Post(WindowRoleLiveBar, func() {
			if a.skillRunGen.Load() != gen {
				return
			}
			if a.LiveBar != nil {
				a.LiveBar.SetActiveSkill(nil)
			}
		})
	}

	captureOptionalStepObs := func(ctx context.Context, winBounds domain.Rect) (skills.RecordObservationInput, bool) {
		if a.Core != nil {
			if obs, cerr := a.Core.CaptureReadOnlySkillObservation(ctx); cerr == nil {
				return obs, true
			}
		}
		return skills.RecordObservationInput{
			ObservedAt: time.Now(),
			ActiveWindow: domain.WindowIdentity{
				Bounds: winBounds,
			},
		}, false
	}

	projectStepCue := func(ctx context.Context, b *tutor.SkillTutorBridge, recObs skills.RecordObservationInput, winBounds domain.Rect) (string, error) {
		if b == nil {
			return "", nil
		}
		activeWin := recObs.ActiveWindow
		if !activeWin.Bounds.Valid() {
			activeWin.Bounds = winBounds
		}
		cmds, source, cerr := b.RenderCurrentStepCue(
			ctx,
			skills.StepObservation{
				ObservedAt:     recObs.ObservedAt,
				ActiveWindow:   activeWin,
				AfterFrame:     recObs.FrameRGBA,
				SensitiveRects: recObs.SensitiveRects,
			},
			winBounds,
			nil,
		)
		if cerr != nil {
			return source, cerr
		}
		if source == "text_card" || len(cmds) == 0 {
			if a.OverlayManager != nil && source == "text_card" {
				a.OverlayManager.ClearAll(a.Epochs.Current())
			}
			return source, nil
		}
		if a.OverlayManager != nil {
			ep := a.Epochs.Current()
			targetDisplay := a.primaryOverlayDisplayID()
			a.OverlayManager.ClearAll(ep)
			for _, cmd := range cmds {
				_ = a.OverlayManager.Apply(targetDisplay, ep, cmd)
			}
		}
		return source, nil
	}

	refreshRegistryUI := func(r *skills.Registry) {
		if r == nil {
			return
		}
		_ = r.Reload()
		a.skillCatalogMu.Lock()
		cat := a.skillCatalog
		a.skillCatalogMu.Unlock()
		var catSnap *RemoteCatalogSnapshot
		if cat != nil {
			catSnap = buildRemoteCatalogSnapshot(cat, r)
		}
		a.Dispatcher.Post(WindowRoleSettings, func() {
			if a.Settings != nil && a.Settings.Skills != nil {
				a.Settings.Skills.RefreshFromRegistry(r, runtime.GOOS, domain.WindowIdentity{})
				if catSnap != nil {
					a.Settings.Skills.CatalogItems.Set(catSnap)
				}
			}
		})
		items := quickSettingsSkillsFromRegistry(r)
		a.Dispatcher.Post(WindowRoleQuickInput, func() {
			if a.QuickInput != nil && a.QuickInput.QuickSettings != nil {
				a.QuickInput.QuickSettings.Skills.Set(items)
				a.QuickInput.QuickSettings.AvailableSkillCount.Set(len(items))
			}
		})
	}

	finalizeCompletedSkill := func(gen uint64, name, startSHA string, isDryRun, verifiedPersisted bool, runErr error, r *skills.Registry) {
		if a.OverlayManager != nil {
			a.OverlayManager.ClearAll(a.Epochs.Current())
		}
		a.skillsMu.Lock()
		if a.skillRunGen.Load() == gen {
			a.skillActiveName = ""
			a.skillStartSHA = ""
			a.skillAnchorSource = ""
		}
		a.skillsMu.Unlock()

		if errors.Is(runErr, skills.ErrFallbackNotAnchorVerifiable) {
			clearActiveSkillUI(gen, "status_walkthrough_done", toneOK)
			return
		}
		if runErr != nil {
			a.Dispatcher.Post(WindowRoleSettings, func() {
				if a.skillRunGen.Load() != gen {
					return
				}
				if a.Settings != nil && a.Settings.Skills != nil {
					a.Settings.Skills.SetActiveSessionStatus(nil)
					a.Settings.Skills.StatusTone.Set(toneDanger)
					a.Settings.Skills.StatusText.Set(runErr.Error())
				}
			})
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				if a.skillRunGen.Load() != gen {
					return
				}
				if a.LiveBar != nil {
					a.LiveBar.SetActiveSkill(nil)
				}
			})
			return
		}
		if isDryRun && verifiedPersisted {
			refreshRegistryUI(r)
			clearActiveSkillUI(gen, "status_dryrun_verified", toneOK)
			return
		}
		clearActiveSkillUI(gen, "status_skill_completed", toneOK)
		a.playEarcon(EarconDone)
	}

	startGuidedSkillWithResult := func(skillName string, dryRun bool, onStarted func(err error)) {
		gen := a.skillRunGen.Add(1)
		go func(myGen uint64, name string, isDryRun bool) {
			a.skillRunOpMu.Lock()
			defer a.skillRunOpMu.Unlock()
			a.stopSkillRunLoopLocked()
			if a.skillRunGen.Load() != myGen {
				if onStarted != nil {
					onStarted(errors.New("skill start superseded"))
				}
				return
			}

			a.skillsMu.Lock()
			b := a.skillsBridge
			r := a.skillsReg
			a.skillsMu.Unlock()
			if b == nil || r == nil {
				if onStarted != nil {
					onStarted(errors.New("skills registry unavailable"))
				}
				return
			}
			_ = r.Reload()
			var startSHA string
			if doc, ok := r.Get(name); ok {
				startSHA = doc.SourceSHA256
			}
			winBounds := a.Core.PrimaryDisplayBounds()
			ep := a.Epochs.Current()
			var snap *skills.StepSnapshot
			var serr error
			if isDryRun {
				snap, serr = b.StartDryRun("desktop-skill", ep, name, skills.SessionOptions{M1Only: true}, winBounds)
			} else {
				snap, serr = b.StartSkill("desktop-skill", ep, name, skills.SessionOptions{M1Only: true}, winBounds)
			}
			if serr != nil {
				if onStarted != nil {
					onStarted(serr)
				}
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.skillRunGen.Load() != myGen {
						return
					}
					if a.Settings != nil && a.Settings.Skills != nil {
						a.Settings.Skills.StatusTone.Set(toneDanger)
						a.Settings.Skills.StatusText.Set(serr.Error())
					}
				})
				return
			}
			if onStarted != nil {
				onStarted(nil)
			}

			runCtx, runCancel := context.WithCancel(context.Background())
			initRecObs, hasRealObs := captureOptionalStepObs(runCtx, winBounds)
			anchorSource, _ := projectStepCue(runCtx, b, initRecObs, winBounds)

			a.skillsMu.Lock()
			a.skillActiveName = name
			a.skillStartSHA = startSHA
			a.skillAnchorSource = anchorSource
			a.skillRunCancel = runCancel
			a.skillsMu.Unlock()

			postActiveSkill(snap, isDryRun, anchorSource, myGen)
			a.Dispatcher.Post(WindowRoleSettings, func() {
				if a.skillRunGen.Load() != myGen {
					return
				}
				if a.Settings != nil && a.Settings.Skills != nil {
					if isDryRun {
						a.Settings.Skills.StatusTone.Set(toneAccent)
						a.Settings.Skills.StatusText.Set(skillsLabel(a.Settings.Skills.Lang.Get(), "status_dryrun_started"))
					} else {
						a.Settings.Skills.StatusTone.Set(toneOK)
						a.Settings.Skills.StatusText.Set("")
					}
				}
			})

			// Bounded $0 local auto-advance polling loop (cancels cleanly on stop/replace/Close).
			// Tracks (prevStepIdx, prevStepEp) so manual Next/Prev ALWAYS resets the pixel/window
			// baseline before the next poll can evaluate Before/After (Codex P1-3).
			var prevFrame *image.RGBA
			var prevWin domain.WindowIdentity
			prevStepIdx := -1
			prevStepEp := a.skillStepEpoch.Add(1)
			if hasRealObs {
				prevFrame = initRecObs.FrameRGBA
				prevWin = initRecObs.ActiveWindow
				if snap != nil {
					prevStepIdx = snap.StepIndex
				}
			}
			a.skillRunWg.Add(1)
			go func() {
				defer a.skillRunWg.Done()
				ticker := time.NewTicker(1500 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-runCtx.Done():
						return
					case <-ticker.C:
						if a.skillRunGen.Load() != myGen || a.Core == nil {
							return
						}
						recObs, cerr := a.Core.CaptureReadOnlySkillObservation(runCtx)
						if cerr != nil {
							// Permission not granted or capture temporarily unavailable: stay idle cleanly.
							continue
						}
						if runCtx.Err() != nil || a.skillRunGen.Load() != myGen {
							return
						}
						curSnap, hasActive := b.ActiveSnapshot()
						if !hasActive || curSnap.Completed || curSnap.Aborted {
							return
						}
						curStepEp := a.skillStepEpoch.Load()
						if prevFrame == nil || curSnap.StepIndex != prevStepIdx || curStepEp != prevStepEp {
							prevFrame = recObs.FrameRGBA
							prevWin = recObs.ActiveWindow
							prevStepIdx = curSnap.StepIndex
							prevStepEp = curStepEp
							continue
						}
						stepObs := skills.StepObservation{
							ObservedAt:     recObs.ObservedAt,
							BeforeWindow:   prevWin,
							ActiveWindow:   recObs.ActiveWindow,
							BeforeFrame:    prevFrame,
							AfterFrame:     recObs.FrameRGBA,
							SensitiveRects: recObs.SensitiveRects,
						}
						adv, aerr := b.EvaluateObservation("desktop-skill", a.Epochs.Current(), stepObs)
						if aerr != nil {
							if adv.PrivacyBlocked {
								prevFrame = nil
								prevWin = domain.WindowIdentity{}
								prevStepIdx = -1
							}
							continue
						}
						if !adv.Advanced {
							continue
						}
						prevFrame = recObs.FrameRGBA
						prevWin = recObs.ActiveWindow
						prevStepIdx = adv.NextIndex
						prevStepEp = a.skillStepEpoch.Load()
						if adv.AllDone {
							var verifiedPersisted bool
							var finErr error
							if isDryRun {
								verifiedPersisted, finErr = b.CompleteDryRun(AppVersion)
							}
							finalizeCompletedSkill(myGen, name, startSHA, isDryRun, verifiedPersisted, finErr, r)
							return
						}
						if nextSnap, ok := b.ActiveSnapshot(); ok {
							curBounds := a.Core.PrimaryDisplayBounds()
							src, _ := projectStepCue(runCtx, b, recObs, curBounds)
							a.skillsMu.Lock()
							if a.skillRunGen.Load() == myGen {
								a.skillAnchorSource = src
							}
							a.skillsMu.Unlock()
							postActiveSkill(&nextSnap, isDryRun, src, myGen)
						}
					}
				}
			}()
		}(gen, skillName, dryRun)
	}

	stopGuidedSkill := func() {
		a.stopSkillRunLoop()
		a.skillsMu.Lock()
		b := a.skillsBridge
		a.skillActiveName = ""
		a.skillStartSHA = ""
		a.skillAnchorSource = ""
		a.skillsMu.Unlock()
		if b != nil {
			b.Abort("desktop-skill", a.Epochs.Current(), "skill_user_cancel")
		}
		if a.OverlayManager != nil {
			a.OverlayManager.ClearAll(a.Epochs.Current())
		}
		gen := a.skillRunGen.Load()
		clearActiveSkillUI(gen, "status_skill_stopped", toneNeutral)
	}

	stepPrevSkill := func() {
		gen := a.skillRunGen.Load()
		go func(myGen uint64) {
			winBounds := a.Core.PrimaryDisplayBounds()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			recObs, _ := captureOptionalStepObs(ctx, winBounds)

			// Codex P2-4 & P1-3: Serialize against start/stop under skillRunOpMu and verify myGen
			// BEFORE mutating the shared bridge, then bump skillStepEpoch to reset polling baseline.
			a.skillRunOpMu.Lock()
			if a.skillRunGen.Load() != myGen {
				a.skillRunOpMu.Unlock()
				return
			}
			a.skillsMu.Lock()
			b := a.skillsBridge
			a.skillsMu.Unlock()
			if b == nil {
				a.skillRunOpMu.Unlock()
				return
			}
			snap, ok := b.StepBack("desktop-skill", a.Epochs.Current())
			if !ok {
				a.skillRunOpMu.Unlock()
				return
			}
			a.skillStepEpoch.Add(1)
			isDry := b.IsDryRun()
			a.skillRunOpMu.Unlock()

			src, _ := projectStepCue(ctx, b, recObs, winBounds)
			if a.skillRunGen.Load() != myGen {
				return
			}
			a.skillsMu.Lock()
			if a.skillRunGen.Load() == myGen {
				a.skillAnchorSource = src
			}
			a.skillsMu.Unlock()
			postActiveSkill(snap, isDry, src, myGen)
		}(gen)
	}

	stepNextSkill := func() {
		gen := a.skillRunGen.Load()
		go func(myGen uint64) {
			winBounds := a.Core.PrimaryDisplayBounds()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			recObs, _ := captureOptionalStepObs(ctx, winBounds)
			activeWin := recObs.ActiveWindow
			if !activeWin.Bounds.Valid() {
				activeWin.Bounds = winBounds
			}
			stepObs := skills.StepObservation{
				ObservedAt:     recObs.ObservedAt,
				ActiveWindow:   activeWin,
				AfterFrame:     recObs.FrameRGBA,
				SensitiveRects: recObs.SensitiveRects,
			}

			// Codex P2-4 & P1-3: Serialize against start/stop under skillRunOpMu and verify myGen
			// BEFORE mutating the shared bridge, then bump skillStepEpoch to reset polling baseline.
			a.skillRunOpMu.Lock()
			if a.skillRunGen.Load() != myGen {
				a.skillRunOpMu.Unlock()
				return
			}
			a.skillsMu.Lock()
			b := a.skillsBridge
			r := a.skillsReg
			activeName := a.skillActiveName
			startSHA := a.skillStartSHA
			a.skillsMu.Unlock()
			if b == nil {
				a.skillRunOpMu.Unlock()
				return
			}
			isDryRun := b.IsDryRun()
			res, verifiedPersisted, cerr := b.ConfirmCurrentStep(ctx, "desktop-skill", a.Epochs.Current(), stepObs, AppVersion)
			if res.Advanced || res.AllDone {
				a.skillStepEpoch.Add(1)
			}
			a.skillRunOpMu.Unlock()

			if a.skillRunGen.Load() != myGen {
				return
			}
			if res.AllDone {
				a.stopSkillRunLoop()
				finalizeCompletedSkill(a.skillRunGen.Load(), activeName, startSHA, isDryRun, verifiedPersisted, cerr, r)
				return
			}
			if cerr != nil {
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.skillRunGen.Load() != myGen {
						return
					}
					if a.Settings != nil && a.Settings.Skills != nil {
						a.Settings.Skills.StatusTone.Set(toneWarn)
						a.Settings.Skills.StatusText.Set(cerr.Error())
					}
				})
				return
			}
			if !res.Advanced {
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.skillRunGen.Load() != myGen {
						return
					}
					if a.Settings != nil && a.Settings.Skills != nil {
						a.Settings.Skills.StatusTone.Set(toneNeutral)
						a.Settings.Skills.StatusText.Set(skillsLabel(a.Settings.Skills.Lang.Get(), "status_step_waiting_verify"))
					}
				})
				return
			}
			if nextSnap, ok := b.ActiveSnapshot(); ok {
				src, _ := projectStepCue(ctx, b, recObs, winBounds)
				if a.skillRunGen.Load() != myGen {
					return
				}
				a.skillsMu.Lock()
				if a.skillRunGen.Load() == myGen {
					a.skillAnchorSource = src
				}
				a.skillsMu.Unlock()
				postActiveSkill(&nextSnap, isDryRun, src, myGen)
			}
		}(gen)
	}

	redrawSkillCue := func() {
		gen := a.skillRunGen.Load()
		go func(myGen uint64) {
			winBounds := a.Core.PrimaryDisplayBounds()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			recObs, _ := captureOptionalStepObs(ctx, winBounds)

			a.skillRunOpMu.Lock()
			if a.skillRunGen.Load() != myGen {
				a.skillRunOpMu.Unlock()
				return
			}
			a.skillsMu.Lock()
			b := a.skillsBridge
			a.skillsMu.Unlock()
			if b == nil {
				a.skillRunOpMu.Unlock()
				return
			}
			isDry := b.IsDryRun()
			a.skillRunOpMu.Unlock()

			src, cerr := projectStepCue(ctx, b, recObs, winBounds)
			if a.skillRunGen.Load() != myGen {
				return
			}
			if cerr != nil {
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.skillRunGen.Load() != myGen {
						return
					}
					if a.Settings != nil && a.Settings.Skills != nil {
						a.Settings.Skills.StatusTone.Set(toneWarn)
						a.Settings.Skills.StatusText.Set(cerr.Error())
					}
				})
				return
			}
			a.skillsMu.Lock()
			if a.skillRunGen.Load() == myGen {
				a.skillAnchorSource = src
			}
			a.skillsMu.Unlock()
			if curSnap, ok := b.ActiveSnapshot(); ok {
				postActiveSkill(&curSnap, isDry, src, myGen)
			}
		}(gen)
	}

	startGuidedSkill := func(skillName string, dryRun bool) {
		startGuidedSkillWithResult(skillName, dryRun, nil)
	}
	a.startSkillWithCB = func(skillName string, onStarted func(err error)) {
		startGuidedSkillWithResult(skillName, false, onStarted)
	}
	a.Settings.Skills.OnStartSkill = func(skillName string) {
		startGuidedSkill(skillName, false)
	}
	a.Settings.Skills.OnStopSkill = stopGuidedSkill
	a.Settings.Skills.OnPrevStep = stepPrevSkill
	a.Settings.Skills.OnNextStep = stepNextSkill
	a.Settings.Skills.OnRedrawCue = redrawSkillCue
	if a.LiveBar != nil {
		a.LiveBar.OnSkillNextStep = stepNextSkill
		a.LiveBar.OnSkillStop = stopGuidedSkill
	}
	a.Settings.Skills.OnStartRecord = func() {
		gen := a.skillRecGen.Add(1)
		go func(myGen uint64) {
			a.skillRecOpMu.Lock()
			defer a.skillRecOpMu.Unlock()
			a.stopSkillRecordingLoopLocked()
			if a.skillRecGen.Load() != myGen {
				return
			}
			cfg := a.Core.Config()
			pol := privacy.Policy{
				AllowTerminals:    !cfg.Privacy.ProtectTerminals,
				SensitiveKeywords: append([]string(nil), cfg.Privacy.ExtraBlockedKeywords...),
			}
			rec := skills.NewSkillRecorder(skills.RecorderOptions{Policy: pol})
			rec.Start()
			recCtx, recCancel := context.WithCancel(context.Background())

			a.skillsMu.Lock()
			a.skillRecorder = rec
			a.skillRecCancel = recCancel
			a.skillsMu.Unlock()

			a.skillRecWg.Add(1)
			go func() {
				defer a.skillRecWg.Done()
				sampleOnce := func() {
					obs, err := a.Core.CaptureReadOnlySkillObservation(recCtx)
					if err != nil {
						return
					}
					if _, oerr := rec.ObserveFrame(obs); oerr != nil {
						return
					}
					stepsCount := rec.EventCount()
					rep := rec.PrivacyReport()
					a.Dispatcher.Post(WindowRoleSettings, func() {
						if a.Settings != nil && a.Settings.Skills != nil {
							a.Settings.Skills.RecordedSteps.Set(stepsCount)
							a.Settings.Skills.PrivacyGaps.Set(rep.DroppedSensitiveFrames)
						}
					})
				}
				sampleOnce()
				ticker := time.NewTicker(time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-recCtx.Done():
						return
					case <-ticker.C:
						sampleOnce()
					}
				}
			}()
		}(gen)
	}
	a.Settings.Skills.OnStopRecord = func() {
		a.skillRecGen.Add(1)
		go func() {
			a.skillRecOpMu.Lock()
			a.stopSkillRecordingLoopLocked()
			a.skillsMu.Lock()
			rec := a.skillRecorder
			a.skillRecorder = nil
			a.skillsMu.Unlock()
			a.skillRecOpMu.Unlock()
			if rec == nil {
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.Settings != nil && a.Settings.Skills != nil {
						a.Settings.Skills.Recording.Set(false)
					}
				})
				return
			}
			rec.Stop()
			slug := fmt.Sprintf("recorded-workflow-%s", time.Now().UTC().Format("20060102-150405"))
			draft, derr := rec.BuildDraft(slug, "Recorded M1 read-only desktop workflow")
			a.Dispatcher.Post(WindowRoleSettings, func() {
				if a.Settings == nil || a.Settings.Skills == nil {
					return
				}
				if derr != nil {
					a.Settings.Skills.Recording.Set(false)
					a.Settings.Skills.StatusTone.Set(toneWarn)
					a.Settings.Skills.StatusText.Set(skillsLabel(a.Settings.Skills.Lang.Get(), "err_record_empty"))
					return
				}
				_ = a.Settings.Skills.FinishRecording(draft)
			})
		}()
	}
	a.Settings.Skills.OnMarkRecordStep = func() {
		go func() {
			a.skillsMu.Lock()
			rec := a.skillRecorder
			a.skillsMu.Unlock()
			if rec == nil || a.Core == nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			obs, err := a.Core.CaptureReadOnlySkillObservation(ctx)
			if err != nil {
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.Settings != nil && a.Settings.Skills != nil {
						a.Settings.Skills.StatusTone.Set(toneWarn)
						a.Settings.Skills.StatusText.Set(skillsLabel(a.Settings.Skills.Lang.Get(), "err_mark_step_unavailable"))
					}
				})
				return
			}
			obs.ManualBookmark = true
			if _, oerr := rec.ObserveFrame(obs); oerr != nil {
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.Settings != nil && a.Settings.Skills != nil {
						a.Settings.Skills.StatusTone.Set(toneWarn)
						a.Settings.Skills.StatusText.Set(oerr.Error())
					}
				})
				return
			}
			stepsCount := rec.EventCount()
			rep := rec.PrivacyReport()
			a.Dispatcher.Post(WindowRoleSettings, func() {
				if a.Settings != nil && a.Settings.Skills != nil {
					a.Settings.Skills.RecordedSteps.Set(stepsCount)
					a.Settings.Skills.PrivacyGaps.Set(rep.DroppedSensitiveFrames)
					a.Settings.Skills.StatusTone.Set(toneOK)
					a.Settings.Skills.StatusText.Set(skillsLabel(a.Settings.Skills.Lang.Get(), "status_step_marked"))
				}
			})
		}()
	}
	a.Settings.Skills.OnSaveDraft = func(draft skills.RecordedSkillDraft, approved bool) error {
		a.skillsMu.Lock()
		dir := a.skillsDir
		r := a.skillsReg
		a.skillsMu.Unlock()
		if strings.TrimSpace(dir) == "" {
			if opts := skills.DefaultRegistryOptions(); opts.UserDir != "" {
				dir = opts.UserDir
			} else {
				return errors.New("skills: user skills directory unavailable")
			}
		}
		if _, err := skills.SaveRecordedSkill(dir, draft, approved); err != nil {
			return err
		}
		refreshRegistryUI(r)
		return nil
	}
	a.Settings.Skills.OnSaveApprovedDraft = func(snap skills.ApprovedDraftSnapshot, approvedHash string, allowOverwrite bool) error {
		a.skillsMu.Lock()
		dir := a.skillsDir
		r := a.skillsReg
		a.skillsMu.Unlock()
		if strings.TrimSpace(dir) == "" {
			if opts := skills.DefaultRegistryOptions(); opts.UserDir != "" {
				dir = opts.UserDir
			} else {
				return errors.New("skills: user skills directory unavailable")
			}
		}
		if _, err := skills.SaveApprovedRecordedSkill(dir, snap, approvedHash, allowOverwrite); err != nil {
			return err
		}
		refreshRegistryUI(r)
		return nil
	}
	a.Settings.Skills.OnDryRunVerify = func(skillName string) {
		startGuidedSkill(skillName, true)
	}
	a.Settings.Skills.OnRefreshCatalog = func() {
		gen := a.skillCatalogGen.Add(1)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		a.skillCatalogMu.Lock()
		if a.skillCatalogCancel != nil {
			a.skillCatalogCancel()
		}
		a.skillCatalogCancel = cancel
		client := a.skillRemoteClient
		a.skillCatalogMu.Unlock()

		a.Dispatcher.Post(WindowRoleSettings, func() {
			if a.skillCatalogGen.Load() != gen {
				return
			}
			if a.Settings != nil && a.Settings.Skills != nil {
				a.Settings.Skills.CatalogLoading.Set(true)
				a.Settings.Skills.CatalogError.Set("")
				a.Settings.Skills.CatalogNotice.Set("")
			}
		})

		go func(myGen uint64, fetchCtx context.Context, c *skills.RemoteRegistryClient) {
			defer cancel()
			if c == nil {
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.skillCatalogGen.Load() != myGen {
						return
					}
					if a.Settings != nil && a.Settings.Skills != nil {
						a.Settings.Skills.CatalogLoading.Set(false)
						a.Settings.Skills.CatalogError.Set(skillsLabel(a.Settings.Skills.Lang.Get(), "err_catalog_unavailable"))
					}
				})
				return
			}
			a.skillsMu.Lock()
			r := a.skillsReg
			a.skillsMu.Unlock()
			var minSeq uint64
			if r != nil {
				minSeq = r.LastRegistryReleaseSeq()
			}
			cat, ferr := c.FetchCatalog(fetchCtx, minSeq)
			if a.skillCatalogGen.Load() != myGen {
				return
			}
			if ferr != nil {
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.skillCatalogGen.Load() != myGen {
						return
					}
					if a.Settings != nil && a.Settings.Skills != nil {
						a.Settings.Skills.CatalogLoading.Set(false)
						a.Settings.Skills.CatalogError.Set(ferr.Error())
					}
				})
				return
			}
			if r != nil {
				if seqErr := r.RecordRegistryReleaseSeq(cat.Release().ReleaseSeq); seqErr != nil {
					a.Dispatcher.Post(WindowRoleSettings, func() {
						if a.skillCatalogGen.Load() != myGen {
							return
						}
						if a.Settings != nil && a.Settings.Skills != nil {
							a.Settings.Skills.CatalogLoading.Set(false)
							a.Settings.Skills.CatalogError.Set(seqErr.Error())
						}
					})
					return
				}
			}
			a.skillCatalogMu.Lock()
			a.skillCatalog = cat
			a.skillCatalogMu.Unlock()
			snap := buildRemoteCatalogSnapshot(cat, r)
			a.Dispatcher.Post(WindowRoleSettings, func() {
				if a.skillCatalogGen.Load() != myGen {
					return
				}
				if a.Settings != nil && a.Settings.Skills != nil {
					a.Settings.Skills.CatalogLoading.Set(false)
					a.Settings.Skills.CatalogItems.Set(snap)
					lang := a.Settings.Skills.Lang.Get()
					a.Settings.Skills.CatalogNotice.Set(fmt.Sprintf(skillsLabel(lang, "status_catalog_refreshed_fmt"), snap.ReleaseSeq, len(snap.Items)))
				}
			})
		}(gen, ctx, client)
	}
	a.Settings.Skills.OnInstallRemoteSkill = func(cat *skills.VerifiedCatalog, entry skills.RegistrySkillEntry, overwrite bool) {
		a.Dispatcher.Post(WindowRoleSettings, func() {
			if a.Settings != nil && a.Settings.Skills != nil {
				a.Settings.Skills.InstallingName.Set(entry.Name)
				a.Settings.Skills.CatalogError.Set("")
				a.Settings.Skills.CatalogNotice.Set("")
			}
		})
		go func(catalog *skills.VerifiedCatalog, e skills.RegistrySkillEntry, allowOW bool) {
			a.skillCatalogMu.Lock()
			client := a.skillRemoteClient
			latestCat := a.skillCatalog
			a.skillCatalogMu.Unlock()
			a.skillsMu.Lock()
			dir := a.skillsDir
			r := a.skillsReg
			a.skillsMu.Unlock()
			if client == nil {
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.Settings != nil && a.Settings.Skills != nil {
						a.Settings.Skills.InstallingName.Set("")
						a.Settings.Skills.CatalogError.Set(skillsLabel(a.Settings.Skills.Lang.Get(), "err_catalog_unavailable"))
					}
				})
				return
			}
			// Codex P1-1: Refuse installing from a stale catalog if a newer release_seq has already been accepted.
			var minSeq uint64
			if r != nil {
				minSeq = r.LastRegistryReleaseSeq()
			}
			if latestCat != nil && latestCat.Release().ReleaseSeq > minSeq {
				minSeq = latestCat.Release().ReleaseSeq
			}
			if strings.TrimSpace(dir) == "" {
				if opts := skills.DefaultRegistryOptions(); opts.UserDir != "" {
					dir = opts.UserDir
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			doc, _, ierr := client.InstallFromCatalog(ctx, catalog, minSeq, e.Name, e.Version, e.ManifestSHA256, dir, allowOW)
			if ierr != nil {
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.Settings != nil && a.Settings.Skills != nil {
						a.Settings.Skills.InstallingName.Set("")
						a.Settings.Skills.CatalogError.Set(ierr.Error())
					}
				})
				return
			}
			if r != nil {
				if doc != nil {
					_ = r.RecordInstalledOrigin(e.Name, e.Version, doc.SourceSHA256)
				}
				_ = r.Reload()
			}
			a.skillCatalogMu.Lock()
			curCat := a.skillCatalog
			a.skillCatalogMu.Unlock()
			var snap *RemoteCatalogSnapshot
			if curCat != nil {
				snap = buildRemoteCatalogSnapshot(curCat, r)
			}
			a.Dispatcher.Post(WindowRoleSettings, func() {
				if a.Settings != nil && a.Settings.Skills != nil {
					a.Settings.Skills.InstallingName.Set("")
					if r != nil {
						a.Settings.Skills.RefreshFromRegistry(r, runtime.GOOS, domain.WindowIdentity{})
					}
					if snap != nil {
						a.Settings.Skills.CatalogItems.Set(snap)
					}
					lang := a.Settings.Skills.Lang.Get()
					a.Settings.Skills.CatalogNotice.Set(fmt.Sprintf(skillsLabel(lang, "discover_installed_ok_fmt"), e.Name, e.Version))
				}
			})
		}(cat, entry, overwrite)
	}
}

func buildRemoteCatalogSnapshot(cat *skills.VerifiedCatalog, reg *skills.Registry) *RemoteCatalogSnapshot {
	if cat == nil {
		return nil
	}
	rel := cat.Release()
	entries := cat.Entries()
	items := make([]RemoteSkillItem, 0, len(entries))
	for _, entry := range entries {
		var installed bool
		var instVer string
		var updateAvail bool
		if reg != nil {
			if doc, ok := reg.Get(entry.Name); ok && doc.Trust == skills.TrustUserLocal {
				installed = true
				if st, ok := reg.LocalVerificationState(entry.Name); ok {
					instVer = st.OriginRegistryVersion
				}
				if instVer != "" && instVer != entry.Version {
					updateAvail = true
				}
			}
		}
		items = append(items, RemoteSkillItem{
			Entry:            entry,
			Installed:        installed,
			InstalledVersion: instVer,
			UpdateAvailable:  updateAvail,
			Revoked:          cat.IsRevoked(entry.Name, entry.Version, entry.ManifestSHA256, entry.SkillSHA256),
		})
	}
	return &RemoteCatalogSnapshot{
		ReleaseSeq:     rel.ReleaseSeq,
		GeneratedAtUTC: rel.GeneratedAtUTC,
		Catalog:        cat,
		Items:          items,
	}
}

func (a *DesktopApp) stopSkillRunLoop() {
	if a == nil {
		return
	}
	a.skillRunGen.Add(1)
	a.skillRunOpMu.Lock()
	defer a.skillRunOpMu.Unlock()
	a.stopSkillRunLoopLocked()
}

func (a *DesktopApp) stopSkillRunLoopLocked() {
	a.skillsMu.Lock()
	cancel := a.skillRunCancel
	a.skillRunCancel = nil
	a.skillsMu.Unlock()
	if cancel != nil {
		cancel()
	}
	a.skillRunWg.Wait()
}

func (a *DesktopApp) cancelSkillCatalogFetch() {
	if a == nil {
		return
	}
	a.skillCatalogGen.Add(1)
	a.skillCatalogMu.Lock()
	cancel := a.skillCatalogCancel
	a.skillCatalogCancel = nil
	a.skillCatalogMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *DesktopApp) stopSkillRecordingLoop() {
	if a == nil {
		return
	}
	a.skillRecGen.Add(1)
	a.skillRecOpMu.Lock()
	defer a.skillRecOpMu.Unlock()
	a.stopSkillRecordingLoopLocked()
}

func (a *DesktopApp) stopSkillRecordingLoopLocked() {
	a.skillsMu.Lock()
	cancel := a.skillRecCancel
	a.skillRecCancel = nil
	a.skillsMu.Unlock()
	if cancel != nil {
		cancel()
	}
	a.skillRecWg.Wait()
}

// StartOfflineSandbox starts the wired offline FlyerAnnotate TutorEngine session (idempotent).
func (a *DesktopApp) StartOfflineSandbox(ctx context.Context) error {
	return a.StartSandbox(ctx, tutor.SandboxFlyerAnnotateID)
}

// StartSandbox activates any of the 3 canonical offline sandboxes (flyer_annotate, guide_finder, mock_form).
func (a *DesktopApp) StartSandbox(ctx context.Context, sandboxID string) error {
	if a.Core.ActiveSandboxID() == sandboxID {
		a.Core.opMu.Lock()
		eng := a.Core.activeEngine
		a.Core.opMu.Unlock()
		if eng != nil && eng.Phase() != control.SessionPhaseStopped {
			return nil
		}
	}
	if err := a.Core.StartSandboxSession(ctx, sandboxID); err != nil {
		return err
	}
	a.Core.opMu.Lock()
	a.Tutor = a.Core.activeEngine
	a.Core.opMu.Unlock()
	if spec, ok := tutor.SandboxByID(sandboxID); ok {
		a.sandboxMu.Lock()
		a.sandboxDisplayID = spec.DisplayID
		a.sandboxMu.Unlock()
		if st, ok := a.OverlayManager.StoreFor(spec.DisplayID); ok {
			a.Overlay = st
		}
	}
	return nil
}

// SubmitSandboxPrompt submits a text prompt paired with a fresh synthetic sandbox observation
// using zero overlay inset so standalone sandbox preview annotations stay aligned with the canvas.
func (a *DesktopApp) SubmitSandboxPrompt(ctx context.Context, text string) (string, error) {
	sandboxID := a.Core.ActiveSandboxID()
	if sandboxID == "" {
		sandboxID = tutor.SandboxFlyerAnnotateID
	}
	if err := a.StartSandbox(ctx, sandboxID); err != nil {
		return "", err
	}
	return a.Core.SubmitTextTurn(ctx, text, domain.Point{})
}

// SubmitActivePrompt routes QuickInput prompts cleanly to whichever mode/session is active:
//   - Controlled Execution Mode -> dive-launcher RunExecTask (strictly via uiclient MsgUserIntent);
//   - Active live desktop session -> Core.SubmitTextTurn (physical capture + cloud/mock provider);
//   - Active offline sandbox -> Core.SubmitTextTurn (synthetic sandbox observation, zero inset);
//   - No AI connected and no practice window open -> errAINotConnected, never a canned practice reply;
//   - Stopped session -> starts configured live session if BYOK provider is active, else offline sandbox (Pi P1-3).
func (a *DesktopApp) SubmitActivePrompt(ctx context.Context, text string) (string, error) {
	return a.submitActivePromptWithOrigin(ctx, text, "")
}

func (a *DesktopApp) submitActivePromptWithOrigin(ctx context.Context, text, quickInputDraft string) (string, error) {
	if a.aiNotConnected() {
		return "", errAINotConnected
	}
	if a.isExecModeActive() {
		prompt, _ := a.consumeClarifyResumePrompt(text)
		return a.submitControlledExecTaskWithOrigin(ctx, prompt, nil, quickInputDraft)
	}
	if _, active := a.Core.ActivePolicy(); active {
		if a.Core.ActiveSandboxID() != "" {
			return a.Core.SubmitTextTurn(ctx, text, domain.Point{})
		}
		a.sandboxMu.RLock()
		inset := a.sandboxInset
		a.sandboxMu.RUnlock()
		return a.Core.SubmitTextTurn(ctx, text, inset)
	}
	cfg := a.Core.Config()
	if cfg.Provider.Active != config.ProviderMock {
		if err := a.Core.StartLiveSession(ctx); err != nil {
			return "", err
		}
		a.sandboxMu.RLock()
		inset := a.sandboxInset
		a.sandboxMu.RUnlock()
		return a.Core.SubmitTextTurn(ctx, text, inset)
	}
	return a.SubmitSandboxPrompt(ctx, text)
}

func (a *DesktopApp) effectiveLiveCaptureActive() bool {
	return a.liveSharingActive.Load() || a.livePreProbeActive.Load()
}

func (a *DesktopApp) ensureSessionActionWorker() chan func() {
	a.sessionActionOnce.Do(func() {
		a.sessionActionMu.Lock()
		if a.sessionActionStop {
			a.sessionActionMu.Unlock()
			return
		}
		ch := make(chan func(), 64)
		done := make(chan struct{})
		a.sessionActionCh = ch
		a.sessionActionDone = done
		a.sessionActionMu.Unlock()
		go func() {
			defer close(done)
			for fn := range ch {
				if fn != nil {
					fn()
				}
			}
		}()
	})
	a.sessionActionMu.Lock()
	ch := a.sessionActionCh
	stopped := a.sessionActionStop
	a.sessionActionMu.Unlock()
	if stopped {
		return nil
	}
	return ch
}

// enqueueSessionAction runs UI-triggered Start/Stop actions strictly FIFO on a single
// background worker so rapid Stop -> Start clicks execute in user order without blocking
// the UI main thread. Emergency stop paths bypass this queue so Esc cuts inputs immediately.
func (a *DesktopApp) enqueueSessionAction(fn func()) {
	if fn == nil {
		return
	}
	ch := a.ensureSessionActionWorker()
	if ch == nil {
		return
	}
	a.sessionActionMu.Lock()
	defer a.sessionActionMu.Unlock()
	if a.sessionActionStop || a.sessionActionCh == nil {
		return
	}
	select {
	case a.sessionActionCh <- fn:
	default:
		a.Logger.Warn("dropping UI session action: queue full")
	}
}

// enqueueSessionActionErr runs a cancellable Start/Stop action strictly FIFO on the session
// action worker while unblocking immediately if ctx is canceled by the initiating gesture.
func (a *DesktopApp) enqueueSessionActionErr(ctx context.Context, fn func(context.Context) error) error {
	if fn == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ch := a.ensureSessionActionWorker()
	if ch == nil {
		return errors.New("session: core closed")
	}
	resCh := make(chan error, 1)
	work := func() {
		if err := ctx.Err(); err != nil {
			resCh <- err
			return
		}
		resCh <- fn(ctx)
	}
	a.sessionActionMu.Lock()
	if a.sessionActionStop || a.sessionActionCh == nil {
		a.sessionActionMu.Unlock()
		return errors.New("session: core closed")
	}
	select {
	case a.sessionActionCh <- work:
		a.sessionActionMu.Unlock()
	case <-ctx.Done():
		a.sessionActionMu.Unlock()
		return ctx.Err()
	default:
		a.sessionActionMu.Unlock()
		if a.Logger != nil {
			a.Logger.Warn("dropping UI session action: queue full")
		}
		return ErrReauthInProgress
	}
	select {
	case err := <-resCh:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *DesktopApp) stopSessionActionWorker() {
	a.sessionActionMu.Lock()
	if a.sessionActionStop {
		a.sessionActionMu.Unlock()
		return
	}
	a.sessionActionStop = true
	ch := a.sessionActionCh
	done := a.sessionActionDone
	a.sessionActionCh = nil
	a.sessionActionMu.Unlock()
	if ch != nil {
		close(ch)
		<-done
	}
}

// Close shuts down SessionCore, Dispatcher, read-only IPC clients, and epoch listeners cleanly.
func (a *DesktopApp) Close() {
	a.stopOnce.Do(func() {
		a.cancelCustomInstrTimer()
		a.cancelOrbDoneTimer()
		a.cancelIslandDoneTimer()
		a.cancelBarDodgeTimer()
		a.silenceVAD.Reset()
		a.clearNumberBadges()
		a.scrollFollowUp.Clear()
		a.clearLastSubmittedDraft()
		a.cancelPendingRealtimeVoiceExec()
		a.clearPendingClarification()
		a.clearPendingConsentExec()
		a.stopExecTrayTimer("")
		a.companionQuitting.Store(true)
		a.closeCursorCompanion()
		a.stopSystemFluidCursor()
		a.stopConfigSyncWatcher()
		a.cancelLiveBarGlide()
		a.stopSkillRunLoop()
		a.stopSkillRecordingLoop()
		a.cancelSkillCatalogFetch()
		a.closeExecTaskPoller()
		a.closeExecutionVisualPoller()
		if a.OverlayManager != nil {
			a.OverlayManager.ClearExecutionVisual()
		}
		a.skillsMu.Lock()
		bridge := a.skillsBridge
		a.skillsMu.Unlock()
		if bridge != nil {
			bridge.Abort("desktop-skill", a.Epochs.Current(), "app_close")
		}
		a.ipcMu.Lock()
		bc := a.brokerClient
		lc := a.launcherClient
		a.brokerClient = nil
		a.launcherClient = nil
		a.ipcMu.Unlock()
		if bc != nil {
			_ = bc.Close()
		}
		if lc != nil {
			_ = lc.Close()
		}
		if a.Core != nil {
			a.Core.SetExtraExcludePIDs(nil)
		}
		a.pttStateMu.Lock()
		lbAutoCancel := a.liveBarAutoCancel
		a.liveBarAutoCancel = nil
		a.liveBarOpening = false
		qiAutoCancel := a.quickInputAutoCancel
		a.quickInputAutoCancel = nil
		a.quickInputOpening = false
		tgAutoCancel := a.toggleAutoCancel
		a.toggleAutoCancel = nil
		a.toggleOpening = false
		a.pttStateMu.Unlock()
		if lbAutoCancel != nil {
			lbAutoCancel()
		}
		if qiAutoCancel != nil {
			qiAutoCancel()
		}
		if tgAutoCancel != nil {
			tgAutoCancel()
		}
		a.stopSessionActionWorker()
		if a.Settings != nil && a.Settings.LocalSTT != nil {
			a.Settings.LocalSTT.StopPolling()
		}
		a.Dispatcher.Close()
		if a.Core != nil {
			a.Core.Close()
		}
		if a.OverlayManager != nil {
			a.OverlayManager.Close()
		}
		if a.unsub != nil {
			a.unsub()
		}
		close(a.done)
		<-a.closeDone
	})
}

func (a *DesktopApp) broadcastTheme(mode ThemeMode) {
	if a.Dispatcher == nil {
		return
	}
	a.Dispatcher.Post(WindowRoleLiveBar, func() {
		if a.LiveBar != nil && a.LiveBar.Theme != nil {
			a.LiveBar.Theme.Set(mode)
		}
	})
	a.Dispatcher.Post(WindowRoleQuickInput, func() {
		if a.QuickInput != nil && a.QuickInput.Theme != nil {
			a.QuickInput.Theme.Set(mode)
		}
		if a.QuickInput != nil && a.QuickInput.QuickSettings != nil && a.QuickInput.QuickSettings.Theme != nil {
			a.QuickInput.QuickSettings.Theme.Set(mode)
		}
	})
	a.Dispatcher.Post(WindowRoleOnboarding, func() {
		if a.Onboarding != nil && a.Onboarding.Theme != nil {
			a.Onboarding.Theme.Set(mode)
		}
	})
	a.Dispatcher.Post(WindowRoleSandbox, func() {
		if a.SandboxPreview != nil && a.SandboxPreview.Theme != nil {
			a.SandboxPreview.Theme.Set(mode)
		}
	})
	a.Dispatcher.Post(WindowRoleReplay, func() {
		if a.Replay != nil && a.Replay.Theme != nil {
			a.Replay.Theme.Set(mode)
		}
	})
}

func (a *DesktopApp) broadcastReduceMotion(on bool) {
	if a.Dispatcher == nil {
		return
	}
	a.Dispatcher.Post(WindowRoleLiveBar, func() {
		if a.LiveBar != nil && a.LiveBar.ReduceMotion != nil {
			a.LiveBar.ReduceMotion.Set(on)
		}
	})
	a.Dispatcher.Post(WindowRoleOnboarding, func() {
		if a.Onboarding != nil && a.Onboarding.ReduceMotion != nil {
			a.Onboarding.ReduceMotion.Set(on)
		}
	})
	a.Dispatcher.Post(WindowRoleReplay, func() {
		if a.Replay != nil && a.Replay.ReduceMotion != nil {
			a.Replay.ReduceMotion.Set(on)
		}
	})
	a.Dispatcher.Post(WindowRoleSandbox, func() {
		if a.SandboxPreview != nil && a.SandboxPreview.ReduceMotion != nil {
			a.SandboxPreview.ReduceMotion.Set(on)
		}
	})
}

func (a *DesktopApp) primaryOverlayDisplayID() string {
	a.sandboxMu.RLock()
	physID := a.primaryDisplayID
	sbID := a.sandboxDisplayID
	a.sandboxMu.RUnlock()
	if physID != "" {
		return physID
	}
	if sbID != "" {
		return sbID
	}
	return tutor.SandboxFlyerDisplayID
}

func isSafeHotkeyBadge(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	runeCount := 0
	for _, r := range trimmed {
		runeCount++
		if runeCount > 24 {
			return false
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || domain.IsInvisibleTextRune(r) {
			return false
		}
	}
	parts := strings.Split(trimmed, "+")
	if len(parts) == 0 || len(parts) > 6 {
		return false
	}
	totalTokens := 0
	for _, raw := range parts {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			return false
		}
		rest := tok
		peeledMods := 0
		for rest != "" {
			r := []rune(rest)[0]
			if !strings.ContainsRune("⌘⌃⌥⇧", r) {
				break
			}
			peeledMods++
			rest = strings.TrimSpace(rest[len(string(r)):])
		}
		totalTokens += peeledMods
		if rest == "" {
			if peeledMods == 0 {
				return false
			}
		} else {
			totalTokens++
			if !domain.IsKnownActionKeyToken(rest) {
				return false
			}
		}
		if totalTokens > 6 {
			return false
		}
	}
	return totalTokens > 0
}

type overlayDisplayMeta struct {
	Origin domain.Point // Desktop logical origin (Bounds.X, Bounds.Y)
	Size   domain.Size  // Logical display size (Bounds.Width, Bounds.Height)
	Scale  float64      // Display scale factor (default 1.0)
	Inset  domain.Point // WorkArea origin offset relative to Bounds origin
}

func lookupDisplayMeta(metas map[string]overlayDisplayMeta, id string, geom tutor.OverlayGeometry) overlayDisplayMeta {
	if m, ok := metas[id]; ok {
		if !isFiniteFloat64(m.Scale) || m.Scale <= 0 {
			m.Scale = 1.0
		}
		return m
	}
	return overlayDisplayMeta{
		Size:  geom.LogicalSize,
		Scale: 1.0,
		Inset: geom.OverlayInset,
	}
}

func desktopDisplayBounds(geom tutor.OverlayGeometry, meta overlayDisplayMeta, goos string) domain.Rect {
	w := geom.LogicalSize.Width
	h := geom.LogicalSize.Height
	if w <= 0 || h <= 0 {
		w = meta.Size.Width
		h = meta.Size.Height
	}
	scale := 1.0
	if strings.EqualFold(goos, "windows") && isFiniteFloat64(meta.Scale) && meta.Scale > 0 {
		scale = meta.Scale
	}
	return domain.Rect{
		X:      meta.Origin.X * scale,
		Y:      meta.Origin.Y * scale,
		Width:  w * scale,
		Height: h * scale,
	}
}

func projectDesktopPointToOverlay(pt domain.Point, geom tutor.OverlayGeometry, meta overlayDisplayMeta, goos string) domain.Point {
	scale := 1.0
	physOrigin := meta.Origin
	if strings.EqualFold(goos, "windows") && isFiniteFloat64(meta.Scale) && meta.Scale > 0 {
		scale = meta.Scale
		physOrigin = domain.Point{X: meta.Origin.X * scale, Y: meta.Origin.Y * scale}
	}
	return domain.Point{
		X: (pt.X-physOrigin.X)/scale - geom.OverlayInset.X,
		Y: (pt.Y-physOrigin.Y)/scale - geom.OverlayInset.Y,
	}
}

func projectDesktopRectToOverlay(r domain.Rect, geom tutor.OverlayGeometry, meta overlayDisplayMeta, goos string) domain.Rect {
	scale := 1.0
	physOrigin := meta.Origin
	if strings.EqualFold(goos, "windows") && isFiniteFloat64(meta.Scale) && meta.Scale > 0 {
		scale = meta.Scale
		physOrigin = domain.Point{X: meta.Origin.X * scale, Y: meta.Origin.Y * scale}
	}
	return domain.Rect{
		X:      (r.X-physOrigin.X)/scale - geom.OverlayInset.X,
		Y:      (r.Y-physOrigin.Y)/scale - geom.OverlayInset.Y,
		Width:  r.Width / scale,
		Height: r.Height / scale,
	}
}

func (a *DesktopApp) resolveExecutionDisplay(av *uiclient.ActionVisualFeedback) (targetDispID string, geom tutor.OverlayGeometry, meta overlayDisplayMeta, bound bool) {
	if a.OverlayManager == nil || av == nil {
		return "", tutor.OverlayGeometry{}, overlayDisplayMeta{}, false
	}
	a.sandboxMu.RLock()
	metas := a.displayMetas
	primaryID := a.primaryDisplayID
	a.sandboxMu.RUnlock()

	explicitID := strings.TrimSpace(av.DisplayID)
	if explicitID != "" {
		g, ok := a.OverlayManager.DisplayOverlayGeometry(explicitID)
		if !ok {
			return explicitID, tutor.OverlayGeometry{}, overlayDisplayMeta{}, false
		}
		return explicitID, g, lookupDisplayMeta(metas, explicitID, g), true
	}

	boundIDs := a.OverlayManager.BoundDisplayIDs()
	if len(boundIDs) == 0 {
		return "", tutor.OverlayGeometry{}, overlayDisplayMeta{}, false
	}
	var probe domain.Point
	hasProbe := false
	if av.TargetX != 0 || av.TargetY != 0 {
		probe = domain.Point{X: av.TargetX, Y: av.TargetY}
		hasProbe = true
	} else if av.TargetRect != nil && av.TargetRect.Valid() {
		probe = domain.Point{
			X: av.TargetRect.X + av.TargetRect.Width/2,
			Y: av.TargetRect.Y + av.TargetRect.Height/2,
		}
		hasProbe = true
	}
	if hasProbe && probe.Valid() {
		for _, id := range boundIDs {
			g, ok := a.OverlayManager.DisplayOverlayGeometry(id)
			if !ok {
				continue
			}
			m := lookupDisplayMeta(metas, id, g)
			if desktopDisplayBounds(g, m, runtime.GOOS).Contains(probe) {
				return id, g, m, true
			}
		}
	}
	if primaryID != "" {
		if g, ok := a.OverlayManager.DisplayOverlayGeometry(primaryID); ok {
			return primaryID, g, lookupDisplayMeta(metas, primaryID, g), true
		}
	}
	firstID := boundIDs[0]
	if g, ok := a.OverlayManager.DisplayOverlayGeometry(firstID); ok {
		return firstID, g, lookupDisplayMeta(metas, firstID, g), true
	}
	return "", tutor.OverlayGeometry{}, overlayDisplayMeta{}, false
}

// localizeActionVisualBadge converts a sanitized broker ActionVisualFeedback event into a short
// localized micro-badge. Raw typed text is NEVER echoed: type actions always display ActionBadgeTyping.
func localizeActionVisualBadge(lang Language, av *uiclient.ActionVisualFeedback) string {
	if av == nil {
		return ""
	}
	c := copyFor(lang)
	switch av.Phase {
	case "pending_approval":
		return c.ActionBadgePending
	case "denied":
		return c.ActionBadgeNotApproved
	case "takeover":
		return c.ActionBadgeTookOver
	}
	switch av.ActionKind {
	case "type":
		return c.ActionBadgeTyping
	case "click":
		return c.ActionBadgeClick
	case "double_click":
		return c.ActionBadgeDoubleClick
	case "right_click":
		return c.ActionBadgeRightClick
	case "drag":
		return c.ActionBadgeDrag
	case "scroll":
		return c.ActionBadgeScroll
	case "focus_window":
		return c.ActionBadgeFocus
	case "open_url":
		return v078For(lang).ActionBadgeOpenURL
	case "open_app":
		return v078For(lang).ActionBadgeOpenApp
	case "hotkey":
		if isSafeHotkeyBadge(av.BadgeText) {
			return strings.TrimSpace(av.BadgeText)
		}
		return ""
	default:
		return ""
	}
}

const execVisualMaxConsecFailures = 5

func executionVisualTerminalTTL(phase string) time.Duration {
	switch phase {
	case "completed":
		return 650 * time.Millisecond
	case "denied":
		return 1150 * time.Millisecond // >= 800ms hold + 250ms fade in OverlayManager
	case "takeover":
		return 1800 * time.Millisecond
	case "pending_approval":
		return 60 * time.Second
	case "executing":
		return 15 * time.Second
	default:
		return 0
	}
}

func (a *DesktopApp) stopExecutionVisualPollerLocked() {
	a.execVisualMu.Lock()
	cancel := a.execVisualCancel
	a.execVisualCancel = nil
	timer := a.execVisualClearTimer
	a.execVisualClearTimer = nil
	synthTimer := a.execVisualSynthTimer
	a.execVisualSynthTimer = nil
	a.execVisualClearGen++
	a.execVisualBrokerEpoch = 0
	a.execVisualSeq = 0
	a.execVisualLastExecEp = 0
	a.execVisualLastExecSeq = 0
	a.execVisualLastExecKind = ""
	a.execVisualLastExecPt = domain.Point{}
	a.execVisualConsecFailures = 0
	a.execVisualMu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	if synthTimer != nil {
		synthTimer.Stop()
	}
	if cancel != nil {
		cancel()
	}
	a.execVisualWg.Wait()
}

func (a *DesktopApp) stopExecutionVisualPoller() {
	a.execVisualLifeMu.Lock()
	a.stopExecutionVisualPollerLocked()
	a.execVisualLifeMu.Unlock()
}

func (a *DesktopApp) closeExecutionVisualPoller() {
	a.execVisualLifeMu.Lock()
	a.execVisualClosed = true
	a.stopExecutionVisualPollerLocked()
	a.execVisualLifeMu.Unlock()
}

func (a *DesktopApp) isExecutionVisualClosed() bool {
	a.execVisualLifeMu.Lock()
	closed := a.execVisualClosed
	a.execVisualLifeMu.Unlock()
	return closed
}

type execTaskClient interface {
	RunExecTask(ctx context.Context, prompt, shareMode string, displayIDs []string, maxSteps int) (uiclient.ExecTaskStatus, error)
	ExecTaskStatus(ctx context.Context, jobID string) (uiclient.ExecTaskStatus, error)
	CancelExecTask(ctx context.Context, jobID string) (uiclient.ExecTaskStatus, error)
	EmergencyStop(ctx context.Context) (uiclient.LauncherState, error)
}

var (
	errExecNoLauncher    = errors.New("controlled execution unavailable: launcher not connected")
	errExecShareDisabled = errors.New("controlled execution unavailable: screen sharing is disabled or no authorized display selected")
	errExecTaskBusy      = errors.New("controlled execution unavailable: another task is already active")
)

const (
	defaultExecTaskMaxSteps = 12
	execTaskPollInterval    = 350 * time.Millisecond
)

func (a *DesktopApp) activeExecTaskClient() execTaskClient {
	if a == nil {
		return nil
	}
	if a.execTaskClientOverride != nil {
		return a.execTaskClientOverride
	}
	a.ipcMu.Lock()
	lc := a.launcherClient
	a.ipcMu.Unlock()
	if lc != nil {
		return lc
	}
	return nil
}

func (a *DesktopApp) lastLanguageOrDefault() Language {
	if a == nil {
		return LangEN
	}
	if lang, ok := a.lastLang.Load().(Language); ok && lang != "" {
		return lang
	}
	if a.Core != nil {
		if lang := a.Core.EffectiveLanguage(); lang != "" {
			return lang
		}
	}
	return LangEN
}

func (a *DesktopApp) isExecModeActive() bool {
	if a == nil || buildflags.DisableControlledExecution {
		return false
	}
	return a.execModeActive.Load()
}

func (a *DesktopApp) syncExecFlagsToSettings(launcherConnected, execMode *bool) {
	if a == nil || a.Dispatcher == nil || a.Settings == nil {
		return
	}
	var lcVal, emVal bool
	hasLC := launcherConnected != nil
	hasEM := execMode != nil
	if hasLC {
		lcVal = *launcherConnected
	}
	if hasEM {
		emVal = *execMode
	}
	a.Dispatcher.Post(WindowRoleSettings, func() {
		if a.Settings == nil {
			return
		}
		if hasLC && a.Settings.LauncherConnected != nil {
			a.Settings.LauncherConnected.Set(lcVal)
		}
		if hasEM && a.Settings.ExecMode != nil {
			a.Settings.ExecMode.Set(emVal)
		}
	})
}

func normalizeKnownApprovalTier(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(config.ApprovalPolicyFullAuto):
		return string(config.ApprovalPolicyFullAuto)
	case string(config.ApprovalPolicyRelaxedSafe):
		return string(config.ApprovalPolicyRelaxedSafe)
	case string(config.ApprovalPolicyStandard):
		return string(config.ApprovalPolicyStandard)
	case string(config.ApprovalPolicyStrict):
		return string(config.ApprovalPolicyStrict)
	default:
		return ""
	}
}

func normalizeExactExecPermTarget(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "accessibility":
		return "accessibility"
	case "input_monitoring":
		return "input_monitoring"
	case "both":
		return "both"
	default:
		return ""
	}
}

func (a *DesktopApp) currentExecTier() string {
	if a == nil {
		return ""
	}
	if v, ok := a.execTierAtomic.Load().(string); ok {
		return normalizeKnownApprovalTier(v)
	}
	return ""
}

func (a *DesktopApp) currentExecPermNeeded() string {
	if a == nil {
		return ""
	}
	if v, ok := a.execPermAtomic.Load().(string); ok {
		return normalizeExactExecPermTarget(v)
	}
	return ""
}

func (a *DesktopApp) syncLauncherConnected(connected bool) {
	if a == nil {
		return
	}
	if a.Dispatcher != nil {
		if a.LiveBar != nil {
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				if a.LiveBar != nil && a.LiveBar.LauncherConnected != nil {
					a.LiveBar.LauncherConnected.Set(connected)
				}
			})
		}
		if a.QuickInput != nil {
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				if a.QuickInput == nil {
					return
				}
				if a.QuickInput.LauncherConnected != nil {
					a.QuickInput.LauncherConnected.Set(connected)
				}
				if qs := a.QuickInput.QuickSettings; qs != nil && qs.LauncherConnected != nil {
					qs.LauncherConnected.Set(connected)
				}
			})
		}
	}
	a.syncExecFlagsToSettings(&connected, nil)
}

func (a *DesktopApp) setExecStatus(enabled bool, tier string, permNeeded string, hint string) {
	if a == nil {
		return
	}
	normTier := normalizeKnownApprovalTier(tier)
	normPerm := normalizeExactExecPermTarget(permNeeded)
	a.execModeActive.Store(enabled)
	if !enabled {
		a.cancelPendingRealtimeVoiceExec()
		a.clearPendingClarification()
		a.clearPendingConsentExec()
		a.applyWindowLockState(false, "")
		a.brokerMonitorHealthy.Store(false)
		a.brokerLockdownMode.Store(false)
	}
	if normTier != "" {
		a.execTierAtomic.Store(normTier)
	}
	a.execPermAtomic.Store(normPerm)
	if a.Dispatcher != nil {
		if a.LiveBar != nil {
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				if a.LiveBar == nil {
					return
				}
				a.LiveBar.SetExecMode(enabled, hint)
				if normTier != "" && a.LiveBar.ApprovalTier != nil {
					a.LiveBar.ApprovalTier.Set(normTier)
				}
				if a.LiveBar.ExecPermNeeded != nil {
					a.LiveBar.ExecPermNeeded.Set(normPerm)
				}
			})
		}
		if a.QuickInput != nil {
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				if a.QuickInput == nil {
					return
				}
				if a.QuickInput.ExecMode != nil {
					a.QuickInput.ExecMode.Set(enabled)
				}
				if normTier != "" && a.QuickInput.ApprovalTier != nil {
					a.QuickInput.ApprovalTier.Set(normTier)
				}
				if a.QuickInput.ExecPermNeeded != nil {
					a.QuickInput.ExecPermNeeded.Set(normPerm)
				}
				if qs := a.QuickInput.QuickSettings; qs != nil {
					if qs.ExecMode != nil {
						qs.ExecMode.Set(enabled)
					}
					if normTier != "" && qs.ApprovalTier != nil {
						qs.ApprovalTier.Set(normTier)
					}
					if qs.ExecPermNeeded != nil {
						qs.ExecPermNeeded.Set(normPerm)
					}
				}
			})
		}
		if a.Onboarding != nil {
			a.Dispatcher.Post(WindowRoleOnboarding, func() {
				if a.Onboarding != nil {
					a.Onboarding.ExecActive.Set(enabled)
					a.Onboarding.ExecPermNeeded.Set(normPerm)
				}
			})
		}
		if a.Settings != nil {
			a.Dispatcher.Post(WindowRoleSettings, func() {
				if a.Settings == nil {
					return
				}
				if a.Settings.ExecMode != nil {
					a.Settings.ExecMode.Set(enabled)
				}
				if normTier != "" && a.Settings.ExecApprovalTier != nil {
					a.Settings.ExecApprovalTier.Set(config.ApprovalPolicyTier(normTier))
				}
				if a.Settings.ExecPermNeeded != nil {
					a.Settings.ExecPermNeeded.Set(normPerm)
				}
			})
		}
	}
}

func (a *DesktopApp) clearExecPermNeeded() {
	if a == nil {
		return
	}
	a.execPermAtomic.Store("")
	if a.Dispatcher == nil {
		return
	}
	if a.LiveBar != nil {
		a.Dispatcher.Post(WindowRoleLiveBar, func() {
			if a.LiveBar != nil && a.LiveBar.ExecPermNeeded != nil {
				a.LiveBar.ExecPermNeeded.Set("")
			}
		})
	}
	if a.QuickInput != nil {
		a.Dispatcher.Post(WindowRoleQuickInput, func() {
			if a.QuickInput == nil {
				return
			}
			if a.QuickInput.ExecPermNeeded != nil {
				a.QuickInput.ExecPermNeeded.Set("")
			}
			if qs := a.QuickInput.QuickSettings; qs != nil && qs.ExecPermNeeded != nil {
				qs.ExecPermNeeded.Set("")
			}
		})
	}
	if a.Settings != nil {
		a.Dispatcher.Post(WindowRoleSettings, func() {
			if a.Settings != nil && a.Settings.ExecPermNeeded != nil {
				a.Settings.ExecPermNeeded.Set("")
			}
		})
	}
}

func resolveRestoreExecPolicy(execCfg config.ExecutionConfig) (config.ExecutionStartupMode, config.ApprovalPolicyTier) {
	savedMode := execCfg.EffectiveStartupMode()
	savedTier := execCfg.EffectiveApprovalTier()
	if savedTier == config.ApprovalPolicyStrict || savedTier == config.ApprovalPolicyStandard {
		return config.ExecutionModeApproval, savedTier
	}
	if savedMode == config.ExecutionModeApproval {
		return config.ExecutionModeApproval, config.ApprovalPolicyStandard
	}
	return config.ExecutionModeAuto, config.ApprovalPolicyRelaxedSafe
}

// nextQuickToggleExecPolicy decides the target (mode, tier) when clicking the floating bar mode pill.
// Clicking an active Full Auto badge always steps safely down to AI Auto; toggling from Read-Only
// never silently enters Full Auto without explicit confirmation.
func nextQuickToggleExecPolicy(execActive bool, currentTier string, execCfg config.ExecutionConfig) (config.ExecutionStartupMode, config.ApprovalPolicyTier) {
	curTier := config.ApprovalPolicyTier(normalizeKnownApprovalTier(currentTier))
	if curTier == "" {
		curTier = execCfg.EffectiveApprovalTier()
	}
	if execActive {
		if curTier == config.ApprovalPolicyFullAuto {
			return config.ExecutionModeAuto, config.ApprovalPolicyRelaxedSafe
		}
		return config.ExecutionModeReadOnly, curTier
	}
	return resolveRestoreExecPolicy(execCfg)
}

const (
	defaultConfigSyncInterval = 1500 * time.Millisecond
	maxExternalConfigBytes    = 1 << 20
)

func (a *DesktopApp) startConfigSyncWatcher(interval time.Duration) {
	if a == nil || a.Core == nil || buildflags.DisableControlledExecution {
		return
	}
	cfgPath := a.Core.ConfigStorePath()
	if cfgPath == "" {
		return
	}
	if interval <= 0 {
		interval = defaultConfigSyncInterval
	}
	// Record baseline stat so tick 1 only reacts to subsequent external writes.
	a.configSyncMu.Lock()
	if a.configSyncCancel != nil {
		a.configSyncMu.Unlock()
		return
	}
	if info, err := os.Stat(cfgPath); err == nil {
		a.configSyncModTime = info.ModTime()
		a.configSyncSize = info.Size()
		a.configSyncHasBaseline = true
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.configSyncCancel = cancel
	a.configSyncWg.Add(1)
	a.configSyncMu.Unlock()

	go func() {
		defer a.configSyncWg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-a.done:
				return
			case <-ticker.C:
				a.syncExternalExecutionConfigOnce()
			}
		}
	}()
}

func (a *DesktopApp) stopConfigSyncWatcher() {
	if a == nil {
		return
	}
	a.configSyncMu.Lock()
	cancel := a.configSyncCancel
	a.configSyncCancel = nil
	a.configSyncMu.Unlock()
	if cancel != nil {
		cancel()
	}
	a.configSyncWg.Wait()
}

func (a *DesktopApp) syncExternalExecutionConfigOnce() bool {
	if a == nil || a.Core == nil || buildflags.DisableControlledExecution {
		return false
	}
	cfgPath := a.Core.ConfigStorePath()
	if cfgPath == "" {
		return false
	}
	info, err := os.Stat(cfgPath)
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > maxExternalConfigBytes {
		return false
	}
	modTime := info.ModTime()
	size := info.Size()

	a.configSyncMu.Lock()
	if a.configSyncHasBaseline && modTime.Equal(a.configSyncModTime) && size == a.configSyncSize {
		a.configSyncMu.Unlock()
		return false
	}
	a.configSyncMu.Unlock()

	raw, err := os.ReadFile(cfgPath)
	if err != nil || len(raw) == 0 || len(raw) > maxExternalConfigBytes {
		return false
	}
	loaded, _, err := config.ParseStoreJSON(raw)
	if err != nil {
		return false
	}

	// Serialize with applyExecutionPolicy so we never overwrite an in-flight local save.
	if !a.execPolicyMu.TryLock() {
		// Retry on next tick without advancing the modTime baseline.
		return false
	}
	defer a.execPolicyMu.Unlock()

	// Re-check latest on-disk content once execPolicyMu is held to avoid stale pre-lock snapshots.
	if latestInfo, stErr := os.Stat(cfgPath); stErr == nil && !latestInfo.IsDir() && latestInfo.Size() > 0 && latestInfo.Size() <= maxExternalConfigBytes {
		if latestRaw, rErr := os.ReadFile(cfgPath); rErr == nil && len(latestRaw) > 0 && len(latestRaw) <= maxExternalConfigBytes {
			if latestCfg, _, pErr := config.ParseStoreJSON(latestRaw); pErr == nil {
				loaded = latestCfg
				modTime = latestInfo.ModTime()
				size = latestInfo.Size()
			}
		}
	}

	applied, changed, retryLater := a.Core.TryApplyExternalExecutionConfig(loaded.Execution)
	if retryLater {
		// SessionCore is mid-transition; leave baseline uncommitted so the next tick retries.
		return false
	}
	a.configSyncMu.Lock()
	a.configSyncModTime = modTime
	a.configSyncSize = size
	a.configSyncHasBaseline = true
	a.configSyncMu.Unlock()
	if !changed {
		return false
	}
	nextMode := applied.EffectiveStartupMode()
	nextTier := applied.EffectiveApprovalTier()
	seq := a.execPolicySeq.Add(1)
	isCurrent := func() bool { return a.execPolicySeq.Load() == seq }

	if a.Dispatcher != nil && a.Settings != nil {
		a.Dispatcher.Post(WindowRoleSettings, func() {
			if !isCurrent() || a.Settings == nil {
				return
			}
			if a.Settings.ExecStartupMode != nil {
				a.Settings.ExecStartupMode.Set(nextMode)
			}
			if a.Settings.ExecApprovalTier != nil {
				a.Settings.ExecApprovalTier.Set(nextTier)
			}
			if a.Settings.ConfirmingFullAuto != nil && a.Settings.ConfirmingFullAuto.Peek() {
				a.Settings.ConfirmingFullAuto.Set(false)
			}
		})
	}
	if a.Dispatcher != nil && a.QuickInput != nil {
		a.Dispatcher.Post(WindowRoleQuickInput, func() {
			if !isCurrent() || a.QuickInput == nil || a.QuickInput.QuickSettings == nil {
				return
			}
			if a.QuickInput.QuickSettings.ConfirmingFullAuto != nil && a.QuickInput.QuickSettings.ConfirmingFullAuto.Peek() {
				a.QuickInput.QuickSettings.ConfirmingFullAuto.Set(false)
			}
		})
	}

	if nextMode == config.ExecutionModeReadOnly {
		a.execTierAtomic.Store(string(nextTier))
		a.cancelControlledExecTaskIfActive()
		if a.isExecModeActive() || a.launcherClientRef() != nil {
			_ = a.disableExecutionNow(string(nextTier), isCurrent)
		} else {
			a.setExecStatus(false, string(nextTier), "", "")
		}
	} else {
		a.execTierAtomic.Store(string(nextTier))
		a.setExecStatus(a.isExecModeActive(), string(nextTier), a.currentExecPermNeeded(), "")
	}
	a.triggerQuickSettingsSync()
	a.triggerTrayRefresh()
	return true
}

func (a *DesktopApp) launcherClientRef() *uiclient.LauncherClient {
	if a == nil {
		return nil
	}
	a.ipcMu.Lock()
	defer a.ipcMu.Unlock()
	return a.launcherClient
}

func (a *DesktopApp) rollbackExecution(client *uiclient.LauncherClient, reason string) error {
	if client == nil {
		return errors.New("launcher client unavailable")
	}
	rbCtx, rbCancel := context.WithTimeout(context.Background(), 10*time.Second)
	_, dErr := client.DisableExecution(rbCtx)
	rbCancel()
	if dErr != nil {
		if a != nil && a.Logger != nil {
			a.Logger.Warn("rollback controlled execution failed", "reason", reason, "err", dErr)
		}
		return dErr
	}
	if a != nil && a.Core != nil {
		a.Core.SetExtraExcludePIDs(nil)
	}
	return nil
}

func (a *DesktopApp) setExecMode(enabled bool, hint string) {
	if a == nil {
		return
	}
	a.setExecStatus(enabled, a.currentExecTier(), "", hint)
}

func (a *DesktopApp) disableExecutionNow(tier string, isCurrent func() bool) error {
	a.cancelControlledExecTaskIfActive()
	a.stopExecutionVisualPoller()
	if a.OverlayManager != nil {
		a.OverlayManager.ClearExecutionVisual()
	}
	a.ipcMu.Lock()
	lc := a.launcherClient
	bc := a.brokerClient
	a.brokerClient = nil
	a.ipcMu.Unlock()

	a.stopExecTaskPoller()
	if bc != nil {
		_ = bc.Close()
	}
	var disableErr error
	if lc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, disableErr = lc.DisableExecution(ctx)
		cancel()
		if disableErr != nil && a.Logger != nil {
			a.Logger.Warn("disable controlled execution reported error", "err", disableErr)
		}
	}
	// Codex P1-25: Clear ApprovalPID exclusion ONLY AFTER DisableExecution has confirmed exit!
	if disableErr == nil {
		if a.Core != nil {
			a.Core.SetExtraExcludePIDs(nil)
		}
		a.execModeActive.Store(false)
		if isCurrent == nil || isCurrent() {
			a.setExecStatus(false, tier, "", "")
		}
		return nil
	}
	if (isCurrent == nil || isCurrent()) && a.Dispatcher != nil && a.LiveBar != nil {
		a.Dispatcher.Post(WindowRoleLiveBar, func() {
			if a.LiveBar != nil && a.LiveBar.ExecStatusHint != nil {
				a.LiveBar.ExecStatusHint.Set(copyFor(a.LiveBar.Lang.Get()).ExecErrCleanup)
			}
		})
	}
	return disableErr
}

func (a *DesktopApp) applyExecutionPolicy(mode config.ExecutionStartupMode, tier config.ApprovalPolicyTier) {
	if a == nil || buildflags.DisableControlledExecution {
		return
	}
	normMode := config.ExecutionStartupMode(strings.ToLower(strings.TrimSpace(string(mode))))
	switch normMode {
	case config.ExecutionModeAuto, config.ExecutionModeApproval, config.ExecutionModeReadOnly:
	default:
		if a.Logger != nil {
			a.Logger.Warn("rejected invalid execution startup mode", "mode", string(mode))
		}
		return
	}
	rawTier := strings.ToLower(strings.TrimSpace(string(tier)))
	var normTier config.ApprovalPolicyTier
	if rawTier == "" {
		switch normMode {
		case config.ExecutionModeAuto:
			normTier = config.ApprovalPolicyRelaxedSafe
		case config.ExecutionModeApproval:
			normTier = config.ApprovalPolicyStandard
		case config.ExecutionModeReadOnly:
			if a.Core != nil {
				normTier = a.Core.Config().Execution.EffectiveApprovalTier()
			} else {
				normTier = config.ApprovalPolicyRelaxedSafe
			}
		}
	} else {
		known := normalizeKnownApprovalTier(rawTier)
		if known == "" {
			if a.Logger != nil {
				a.Logger.Warn("rejected invalid approval policy tier", "tier", string(tier))
			}
			return
		}
		normTier = config.ApprovalPolicyTier(known)
	}
	if normMode == config.ExecutionModeReadOnly && normTier == config.ApprovalPolicyFullAuto {
		// Leaving Full Auto into Read-Only always clears persisted full_auto so re-enabling
		// later cannot silently re-enter Full Auto without a fresh physical-pointer confirmation.
		normTier = config.ApprovalPolicyRelaxedSafe
	}

	seq := a.execPolicySeq.Add(1)
	isCurrent := func() bool { return a.execPolicySeq.Load() == seq }

	go func(targetMode config.ExecutionStartupMode, targetTier config.ApprovalPolicyTier) {
		a.execPolicyMu.Lock()
		defer a.execPolicyMu.Unlock()
		if !isCurrent() {
			return
		}
		var saveErr error
		if a.Core != nil {
			if _, err := a.Core.SaveConfigPatch(func(c *config.Config) {
				c.Execution.StartupMode = targetMode
				c.Execution.ApprovalTier = targetTier
			}); err != nil {
				saveErr = err
				if a.Logger != nil {
					a.Logger.Warn("persist execution policy failed", "err", err)
				}
			}
		}
		syncPersistedExecPolicyUI := func(msg string, isErr bool) {
			if a.Dispatcher == nil || a.Settings == nil || a.Core == nil {
				return
			}
			persisted := a.Core.Config().Execution
			pm := persisted.EffectiveStartupMode()
			pt := persisted.EffectiveApprovalTier()
			a.Dispatcher.Post(WindowRoleSettings, func() {
				if !isCurrent() || a.Settings == nil {
					return
				}
				if a.Settings.ExecStartupMode != nil {
					a.Settings.ExecStartupMode.Set(pm)
				}
				if a.Settings.ExecApprovalTier != nil {
					a.Settings.ExecApprovalTier.Set(pt)
				}
				if msg != "" {
					a.Settings.setFeedback(msg, isErr)
				}
			})
		}
		setLiveBarHintOnly := func(msg string) {
			if !isCurrent() || a.Dispatcher == nil || a.LiveBar == nil {
				return
			}
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				if a.LiveBar != nil && a.LiveBar.ExecStatusHint != nil {
					a.LiveBar.ExecStatusHint.Set(msg)
				}
			})
		}
		if saveErr != nil {
			msg := localizedSettingsError(a.lastLanguageOrDefault(), saveErr)
			syncPersistedExecPolicyUI(msg, true)
			if targetMode == config.ExecutionModeReadOnly {
				dErr := a.disableExecutionNow(string(targetTier), isCurrent)
				if dErr == nil {
					setLiveBarHintOnly(msg)
				}
			} else {
				setLiveBarHintOnly(msg)
			}
			a.triggerQuickSettingsSync()
			a.triggerTrayRefresh()
			return
		}
		if a.Dispatcher != nil && a.Settings != nil {
			a.Dispatcher.Post(WindowRoleSettings, func() {
				if !isCurrent() || a.Settings == nil {
					return
				}
				if a.Settings.ExecStartupMode != nil {
					a.Settings.ExecStartupMode.Set(targetMode)
				}
				if a.Settings.ExecApprovalTier != nil {
					a.Settings.ExecApprovalTier.Set(targetTier)
				}
			})
		}
		if targetMode == config.ExecutionModeReadOnly {
			_ = a.disableExecutionNow(string(targetTier), isCurrent)
			a.triggerQuickSettingsSync()
			a.triggerTrayRefresh()
			return
		}
		a.ipcMu.Lock()
		lc := a.launcherClient
		a.ipcMu.Unlock()
		if lc == nil {
			if isCurrent() {
				a.setExecStatus(false, string(targetTier), "", copyFor(a.lastLanguageOrDefault()).ExecErrGeneric)
			}
			a.triggerQuickSettingsSync()
			a.triggerTrayRefresh()
			return
		}
		if a.isExecModeActive() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			st, err := lc.SetApprovalTier(ctx, string(targetTier))
			cancel()
			if err != nil {
				if a.Logger != nil {
					a.Logger.Warn("set approval tier failed", "tier", string(targetTier), "err", err)
				}
				if isCurrent() {
					prevTier := a.currentExecTier()
					a.setExecStatus(true, prevTier, "", formatExecEnableError(a.lastLanguageOrDefault(), err))
				}
				a.triggerQuickSettingsSync()
				a.triggerTrayRefresh()
				return
			}
			appliedTier := normalizeKnownApprovalTier(st.ApprovalTier)
			if appliedTier == "" {
				appliedTier = string(targetTier)
			}
			a.execTierAtomic.Store(appliedTier)
			if isCurrent() {
				a.setExecStatus(true, appliedTier, "", "")
			}
			a.triggerQuickSettingsSync()
			a.triggerTrayRefresh()
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		st, err := lc.EnableExecutionWithTier(ctx, true, string(targetTier))
		if err != nil {
			cancel()
			if a.Logger != nil {
				a.Logger.Warn("enable controlled execution with tier failed", "tier", string(targetTier), "err", err)
			}
			permTarget := classifyExecPermTarget(err.Error())
			if isCurrent() {
				a.setExecStatus(false, string(targetTier), permTarget, formatExecEnableError(a.lastLanguageOrDefault(), err))
			}
			a.triggerQuickSettingsSync()
			a.triggerTrayRefresh()
			return
		}
		if st.ApprovalPID > 0 && a.Core != nil {
			a.Core.SetExtraExcludePIDs([]int{st.ApprovalPID})
		}
		if strings.TrimSpace(st.BrokerTicketPath) == "" {
			cancel()
			rbErr := a.rollbackExecution(lc, "apply policy missing broker ticket")
			if isCurrent() {
				hint := copyFor(a.lastLanguageOrDefault()).ExecErrTicketMissing
				if rbErr != nil {
					hint = copyFor(a.lastLanguageOrDefault()).ExecErrCleanup
				}
				a.setExecStatus(false, string(targetTier), "", hint)
			}
			a.triggerQuickSettingsSync()
			a.triggerTrayRefresh()
			return
		}
		bc, bErr := uiclient.DialBrokerTicket(ctx, st.BrokerTicketPath)
		cancel()
		if bErr != nil {
			if a.Logger != nil {
				a.Logger.Warn("connect RoleUI broker read client failed; rolling back execution", "err", bErr)
			}
			rbErr := a.rollbackExecution(lc, "apply policy broker dial failed")
			if isCurrent() {
				hint := copyFor(a.lastLanguageOrDefault()).ExecErrAuth
				if rbErr != nil {
					hint = copyFor(a.lastLanguageOrDefault()).ExecErrCleanup
				}
				a.setExecStatus(false, string(targetTier), "", hint)
			}
			a.triggerQuickSettingsSync()
			a.triggerTrayRefresh()
			return
		}
		if !isCurrent() {
			_ = bc.Close()
			return
		}
		a.attachBrokerReadClient(bc)
		appliedTier := normalizeKnownApprovalTier(st.ApprovalTier)
		if appliedTier == "" {
			appliedTier = string(targetTier)
		}
		a.execModeActive.Store(true)
		a.execTierAtomic.Store(appliedTier)
		if isCurrent() {
			a.setExecStatus(true, appliedTier, "", "")
		}
		a.triggerQuickSettingsSync()
		a.triggerTrayRefresh()
	}(normMode, normTier)
}

func (a *DesktopApp) resolveDefaultPinnedDisplayID(ctx context.Context) string {
	if a == nil || a.Core == nil {
		return ""
	}
	if !a.Core.queryPermissions().ScreenGranted() {
		return ""
	}
	type displayLister interface {
		Displays(context.Context) ([]domain.DisplayInfo, error)
	}
	if lister, ok := a.Core.observer.(displayLister); ok && lister != nil {
		dispCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		displays, err := lister.Displays(dispCtx)
		cancel()
		if err == nil {
			first := ""
			for _, d := range displays {
				id := strings.TrimSpace(d.ID)
				if id == "" {
					continue
				}
				if d.IsPrimary {
					return id
				}
				if first == "" {
					first = id
				}
			}
			if first != "" {
				return first
			}
		}
	}
	a.sandboxMu.RLock()
	physID := strings.TrimSpace(a.primaryDisplayID)
	a.sandboxMu.RUnlock()
	if physID != "" {
		return physID
	}
	a.lastDisplaysMu.RLock()
	cached := slices.Clone(a.lastDisplays)
	a.lastDisplaysMu.RUnlock()
	first := ""
	for _, d := range cached {
		id := strings.TrimSpace(d.ID)
		if id == "" {
			continue
		}
		if d.Primary {
			return id
		}
		if first == "" {
			first = id
		}
	}
	if first != "" {
		return first
	}
	return ""
}

func isTerminalExecTaskState(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "idle", "completed", "paused", "cancelled", "failed":
		return true
	default:
		return false
	}
}

func formatExecTaskStage(lang Language, st uiclient.ExecTaskStatus) string {
	c := copyFor(lang)
	switch strings.ToLower(strings.TrimSpace(st.State)) {
	case "running":
		if st.StepCount > 0 {
			if st.MaxSteps > 0 {
				return fmt.Sprintf(c.ExecStageExecutingStep, st.StepCount, st.MaxSteps)
			}
			return fmt.Sprintf("%s (%d)", c.ExecStageExecuting, st.StepCount)
		}
		return c.ExecStagePlanning
	case "awaiting_approval":
		return c.ExecStageAwaitingApproval
	case "completed":
		if sum := localizeCanonicalExecSummary(lang, sanitizeDiagDetail(st.Summary)); sum != "" {
			return c.ExecStageCompleted + ": " + sum
		}
		return c.ExecStageCompleted
	case "paused":
		if q := sanitizeDiagDetail(st.ClarifyQuestion); q != "" {
			return c.ExecStagePaused + ": " + q
		}
		if det := cleanSlogErrorDetail(sanitizeDiagDetail(st.Detail)); det != "" {
			return c.ExecStagePaused + ": " + det
		}
		if sum := localizeCanonicalExecSummary(lang, sanitizeDiagDetail(st.Summary)); sum != "" {
			return c.ExecStagePaused + ": " + sum
		}
		return c.ExecStagePaused
	case "cancelled":
		return c.ExecStageCancelled
	case "failed":
		if det := cleanSlogErrorDetail(sanitizeDiagDetail(st.Detail)); det != "" {
			return c.ExecStageFailed + ": " + det
		}
		return c.ExecStageFailed
	default:
		return ""
	}
}

// cleanSlogErrorDetail strips raw Go slog key-value envelopes (`time=... level=ERROR msg="..." err="..."`)
// from subprocess failure lines so user-facing error pills show concise human-readable text.
func cleanSlogErrorDetail(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "level=") && !strings.HasPrefix(s, "time=") {
		return s
	}
	extractQuoted := func(key string) string {
		idx := strings.Index(s, key+`="`)
		if idx < 0 {
			return ""
		}
		rest := s[idx+len(key)+2:]
		var out strings.Builder
		escaped := false
		for i := 0; i < len(rest); i++ {
			ch := rest[i]
			if escaped {
				out.WriteByte(ch)
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				return strings.TrimSpace(out.String())
			}
			out.WriteByte(ch)
		}
		return strings.TrimSpace(out.String())
	}
	if errVal := extractQuoted("err"); errVal != "" {
		return errVal
	}
	if msgVal := extractQuoted("msg"); msgVal != "" {
		return msgVal
	}
	return s
}

func (a *DesktopApp) isExecTaskActiveOrSubmitting() bool {
	if a == nil {
		return false
	}
	a.execTaskMu.Lock()
	active := a.execTaskSubmitting || a.execTaskCancel != nil || a.execTaskJobID != ""
	a.execTaskMu.Unlock()
	return active
}

func (a *DesktopApp) isExecTaskGenCurrent(gen uint64, expectedJobID string) bool {
	if a == nil {
		return false
	}
	a.execTaskMu.Lock()
	ok := a.execTaskGen == gen
	if ok && expectedJobID != "" && a.execTaskJobID != "" && expectedJobID != a.execTaskJobID {
		ok = false
	}
	a.execTaskMu.Unlock()
	return ok
}

func (a *DesktopApp) stopExecTaskPollerLocked() {
	a.execTaskMu.Lock()
	a.execTaskGen++
	submitCancel := a.execTaskSubmitCancel
	cancel := a.execTaskCancel
	a.execTaskSubmitting = false
	a.execTaskSubmitCancel = nil
	a.execTaskCancel = nil
	a.execTaskDone = nil
	a.execTaskJobID = ""
	a.execTaskMu.Unlock()
	if submitCancel != nil {
		submitCancel()
	}
	if cancel != nil {
		cancel()
	}
	a.execTaskWg.Wait()
}

func (a *DesktopApp) stopExecTaskPoller() {
	a.execTaskLifeMu.Lock()
	a.stopExecTaskPollerLocked()
	a.execTaskLifeMu.Unlock()
}

func (a *DesktopApp) closeExecTaskPoller() {
	a.execTaskLifeMu.Lock()
	a.execTaskClosed = true
	a.stopExecTaskPollerLocked()
	a.execTaskLifeMu.Unlock()
}

func (a *DesktopApp) recordPTTOnset(src PTTSource, tok uint64) {
	if a == nil || tok == 0 {
		return
	}
	a.pttStateMu.Lock()
	if a.pttOnsetTokens == nil {
		a.pttOnsetTokens = make(map[PTTSource]uint64)
	}
	prev := a.pttOnsetTokens[src]
	a.pttOnsetTokens[src] = tok
	a.pttStateMu.Unlock()
	if prev != 0 && prev != tok && a.Core != nil {
		a.Core.DiscardEchoOnset(prev)
	}
}

func (a *DesktopApp) releasePTTOnset(src PTTSource) {
	if a == nil {
		return
	}
	var toDiscard []uint64
	a.pttStateMu.Lock()
	if src == PTTSourceAny || src == PTTSourceNone {
		for k, tok := range a.pttOnsetTokens {
			if tok != 0 {
				toDiscard = append(toDiscard, tok)
			}
			delete(a.pttOnsetTokens, k)
		}
	} else if tok := a.pttOnsetTokens[src]; tok != 0 {
		toDiscard = append(toDiscard, tok)
		delete(a.pttOnsetTokens, src)
	}
	a.pttStateMu.Unlock()
	if a.Core != nil {
		for _, tok := range toDiscard {
			a.Core.DiscardEchoOnset(tok)
		}
	}
}

func (a *DesktopApp) waitForOnsetUnlock(ctx context.Context) {
	if a == nil || a.Core == nil || !a.Core.IsOnsetLocked() {
		return
	}
	deadline := time.Now().Add(250 * time.Millisecond)
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	for a.Core.IsOnsetLocked() && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *DesktopApp) applyExecTaskStatusForGen(gen uint64, st uiclient.ExecTaskStatus) bool {
	stJobID := strings.TrimSpace(st.JobID)
	if !a.isExecTaskGenCurrent(gen, stJobID) {
		return false
	}
	a.foldExecTaskCost(st)
	terminal := isTerminalExecTaskState(st.State)
	if !terminal && st.StepCount > 0 {
		if stepSum := localizeCanonicalExecSummary(a.currentLangSnapshot(), sanitizeDiagDetail(st.Summary)); stepSum != "" {
			a.execTaskMu.Lock()
			if a.execTaskGen == gen {
				n := len(a.execTaskStepSummaries)
				if n == 0 || a.execTaskStepSummaries[n-1] != stepSum {
					if n >= 16 {
						copy(a.execTaskStepSummaries, a.execTaskStepSummaries[1:])
						a.execTaskStepSummaries[n-1] = stepSum
					} else {
						a.execTaskStepSummaries = append(a.execTaskStepSummaries, stepSum)
					}
				}
			}
			a.execTaskMu.Unlock()
		}
	}
	if a.Dispatcher != nil {
		if a.LiveBar != nil {
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				if a.LiveBar == nil || !a.isExecTaskGenCurrent(gen, stJobID) {
					return
				}
				lang := a.LiveBar.Lang.Get()
				stage := formatExecTaskStage(lang, st)
				if terminal {
					if a.LiveBar.ExecTaskActive != nil {
						a.LiveBar.ExecTaskActive.Set(false)
					}
					if a.LiveBar.ExecTaskStage != nil {
						a.LiveBar.ExecTaskStage.Set("")
					}
					if a.LiveBar.Busy != nil {
						a.LiveBar.Busy.Set(false)
					}
				} else {
					if a.LiveBar.ExecTaskActive != nil {
						a.LiveBar.ExecTaskActive.Set(true)
					}
					if a.LiveBar.ExecTaskStage != nil {
						a.LiveBar.ExecTaskStage.Set(stage)
					}
				}
				if stage != "" {
					if strings.EqualFold(strings.TrimSpace(st.State), "cancelled") && (a.execCancelWasVoice.Load() || (gen > 0 && a.execCancelVoiceGen.Load() == gen)) {
						stage = v078For(lang).VoiceStoppedByCommand
					}
					a.LiveBar.SetTranscript(stage)
				}
			})
		}
		if a.QuickInput != nil {
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				if a.QuickInput == nil || !a.isExecTaskGenCurrent(gen, stJobID) {
					return
				}
				lang := a.QuickInput.Lang.Get()
				stage := formatExecTaskStage(lang, st)
				if strings.EqualFold(strings.TrimSpace(st.State), "failed") {
					// Avoid rendering duplicate gray reply drawer underneath the red ErrorText pill on failure.
					a.QuickInput.UpdateStreamingReply("")
				} else if stage != "" {
					if strings.EqualFold(strings.TrimSpace(st.State), "cancelled") && (a.execCancelWasVoice.Load() || (gen > 0 && a.execCancelVoiceGen.Load() == gen)) {
						stage = v078For(lang).VoiceStoppedByCommand
					}
					a.QuickInput.UpdateStreamingReply(stage)
				}
				if terminal && a.QuickInput.Busy != nil {
					a.QuickInput.Busy.Set(false)
				}
			})
		}
	}
	if terminal && a.isExecTaskGenCurrent(gen, stJobID) {
		var pollerCancel context.CancelFunc
		a.execTaskMu.Lock()
		if a.execTaskGen == gen && (stJobID == "" || a.execTaskJobID == stJobID) {
			a.execTaskJobID = ""
			pollerCancel = a.execTaskCancel
			a.execTaskCancel = nil
			a.execTaskDone = nil
		}
		a.execTaskMu.Unlock()
		if pollerCancel != nil {
			pollerCancel()
		}
		a.islandBusy.Store(false)
		a.clearPreExecutionThinkingVisual()
		a.clearPendingClarification()
		if a.Core != nil && stJobID != "" {
			stateLowerPre := strings.ToLower(strings.TrimSpace(st.State))
			lang := a.currentLangSnapshot()
			notice := v0710Label(lang, "voice_honest_action_failed")
			var outcome domain.Outcome
			switch stateLowerPre {
			case "completed":
				outcome = domain.OutcomeVerified
				notice = ""
			case "paused":
				outcome = domain.OutcomeRejected
				if q := sanitizeDiagDetail(st.ClarifyQuestion); q != "" {
					notice = q
				} else {
					notice = formatExecTaskStage(lang, st)
				}
			case "cancelled":
				outcome = domain.OutcomeRejected
				if a.execCancelWasVoice.Load() || (gen > 0 && a.execCancelVoiceGen.Load() == gen) {
					notice = v078For(lang).VoiceStoppedByCommand
				} else {
					notice = copyFor(lang).ExecStageCancelled
				}
			case "denied":
				outcome = domain.OutcomeRejected
			default:
				outcome = domain.OutcomeFailed
			}
			a.Core.ResolvePendingAction(domain.ActionResult{
				ActionID: stJobID,
				Outcome:  outcome,
			}, notice)
		}
		stateLower := strings.ToLower(strings.TrimSpace(st.State))
		if stateLower == "paused" {
			a.cancelIslandDoneTimer()
			if q := sanitizeDiagDetail(st.ClarifyQuestion); q != "" {
				lang := a.currentLangSnapshot()
				a.execTaskMu.Lock()
				origGoal := strings.TrimSpace(a.execTaskLastPrompt)
				a.execTaskMu.Unlock()
				a.recordPendingClarification(origGoal, q)
				a.endExecTrayTimer(v078For(lang).TrayExecClarifyShort, false)
				hint := v078For(lang).ClarifyReplyHint
				if a.Dispatcher != nil {
					if a.LiveBar != nil {
						a.Dispatcher.Post(WindowRoleLiveBar, func() {
							if a.LiveBar != nil {
								a.LiveBar.SetTranscript("❓ " + q)
							}
						})
					}
					if a.QuickInput != nil {
						a.Dispatcher.Post(WindowRoleQuickInput, func() {
							if a.QuickInput != nil {
								if a.QuickInput.PlaceholderOverride != nil {
									a.QuickInput.PlaceholderOverride.Set(hint)
								}
								if a.QuickInput.StatusHint != nil {
									a.QuickInput.StatusHint.Set("❓ " + q)
								}
							}
						})
					}
				}
				if fn, ok := a.onShowQuickInputForClarifyFunc.Load().(func(string)); ok && fn != nil {
					fn(q)
				}
			} else {
				a.endExecTrayTimer("", false)
			}
		} else {
			a.clearPendingClarification()
			if stateLower == "completed" {
				lang := a.currentLangSnapshot()
				elapsed := a.currentExecTaskElapsed()
				a.clearLastSubmittedDraft()
				if a.Dispatcher != nil && a.QuickInput != nil {
					a.Dispatcher.Post(WindowRoleQuickInput, func() {
						if a.QuickInput == nil {
							return
						}
						if a.QuickInput.LastSubmittedText != nil {
							a.QuickInput.LastSubmittedText.Set("")
						}
						if a.QuickInput.ErrorText != nil {
							a.QuickInput.ErrorText.Set("")
						}
						if a.QuickInput.StatusHint != nil {
							a.QuickInput.StatusHint.Set(v078For(a.QuickInput.Lang.Get()).TaskDoneShort)
						}
					})
				}
				a.scheduleIslandDoneAutoCollapse(gen)
				a.endExecTrayTimer(fmt.Sprintf(v078For(lang).TrayExecDoneFmt, math.Max(0.1, elapsed.Seconds())), true)
			} else if stateLower == "failed" {
				a.cancelIslandDoneTimer()
				last := a.takeLastSubmittedDraftForGen(gen)
				if a.Dispatcher != nil && a.QuickInput != nil {
					a.Dispatcher.Post(WindowRoleQuickInput, func() {
						if a.QuickInput == nil {
							return
						}
						if a.QuickInput.LastSubmittedText != nil {
							a.QuickInput.LastSubmittedText.Set("")
						}
						if a.QuickInput.Draft != nil && strings.TrimSpace(a.QuickInput.Draft.Peek()) == "" && last != "" {
							a.QuickInput.Draft.Set(last)
						}
						if a.QuickInput.ErrorText != nil {
							a.QuickInput.ErrorText.Set(formatExecTaskStage(a.QuickInput.Lang.Get(), st))
						}
					})
				}
				if last != "" {
					if fn, ok := a.onOpenLocalVoiceFallbackFunc.Load().(func()); ok && fn != nil {
						fn()
					}
				}
				a.endExecTrayTimer("", false)
			} else {
				a.cancelIslandDoneTimer()
				a.endExecTrayTimer("", false)
			}
		}
		a.turnBusy.Store(false)
		a.resetLiveBarOrb()
		a.triggerTrayRefresh()
	} else if !terminal && a.isExecTaskGenCurrent(gen, stJobID) {
		if strings.EqualFold(strings.TrimSpace(st.State), "waiting_approval") || st.StepCount > 0 {
			a.clearPreExecutionThinkingVisual()
		}
		a.updateExecTrayStatus(st)
	}
	return terminal
}

func (a *DesktopApp) startExecTaskPoller(client execTaskClient, jobID string, gen uint64) {
	a.execTaskLifeMu.Lock()
	defer a.execTaskLifeMu.Unlock()
	if a.execTaskClosed || client == nil {
		return
	}
	a.execTaskMu.Lock()
	if a.execTaskGen != gen {
		a.execTaskMu.Unlock()
		return
	}
	prevCancel := a.execTaskCancel
	a.execTaskCancel = nil
	a.execTaskDone = nil
	a.execTaskMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	a.execTaskWg.Wait()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	a.execTaskMu.Lock()
	if a.execTaskClosed || a.execTaskGen != gen {
		a.execTaskMu.Unlock()
		cancel()
		return
	}
	a.execTaskCancel = cancel
	a.execTaskDone = done
	a.execTaskJobID = jobID
	a.execTaskMu.Unlock()
	a.execTaskWg.Add(1)
	go func() {
		defer a.execTaskWg.Done()
		defer close(done)
		ticker := time.NewTicker(execTaskPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				callCtx, callCancel := context.WithTimeout(ctx, 2*time.Second)
				st, err := client.ExecTaskStatus(callCtx, jobID)
				callCancel()
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					if a.Logger != nil {
						a.Logger.Warn("poll controlled execution task status failed", "err", err)
					}
					continue
				}
				if stJobID := strings.TrimSpace(st.JobID); stJobID != "" && stJobID != jobID {
					continue
				}
				if a.applyExecTaskStatusForGen(gen, st) {
					a.execTaskMu.Lock()
					if a.execTaskDone == done && a.execTaskGen == gen {
						a.execTaskCancel = nil
						a.execTaskDone = nil
						a.execTaskJobID = ""
					}
					a.execTaskMu.Unlock()
					return
				}
			}
		}
	}()
}

func (a *DesktopApp) submitControlledExecTask(ctx context.Context, text string) (string, error) {
	return a.submitControlledExecTaskWithOrigin(ctx, text, nil, "")
}

func (a *DesktopApp) submitControlledExecTaskWithGuard(ctx context.Context, text string, guard func() bool) (string, error) {
	return a.submitControlledExecTaskWithOrigin(ctx, text, guard, "")
}

func (a *DesktopApp) submitControlledExecTaskWithOrigin(ctx context.Context, text string, guard func() bool, quickInputDraft string) (string, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		a.clearPreExecutionThinkingVisual()
		a.clearPreExecutionLiveBarThinking()
		return "", errors.New("execution task prompt must not be empty")
	}
	client := a.activeExecTaskClient()
	if client == nil {
		a.clearPreExecutionThinkingVisual()
		a.clearPreExecutionLiveBarThinking()
		return "", errExecNoLauncher
	}
	if a.Core == nil {
		a.clearPreExecutionThinkingVisual()
		a.clearPreExecutionLiveBarThinking()
		return "", errExecShareDisabled
	}
	cfg := a.Core.Config()
	if missing := MissingThirdPartyAIConsents(cfg); len(missing) > 0 {
		a.clearPreExecutionThinkingVisual()
		a.clearPreExecutionLiveBarThinking()
		a.setPendingConsentExec(trimmed)
		if a.Dispatcher != nil && a.LiveBar != nil {
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				if a.LiveBar != nil {
					a.LiveBar.SetAIConsentPending(missing)
				}
				if a.Settings != nil && a.Settings.OnShowLiveBar != nil {
					a.Settings.OnShowLiveBar()
				}
			})
		}
		return "", ErrThirdPartyAIConsentRequired
	}
	var displayIDs []string
	for _, id := range cfg.Share.AuthorizedDisplayIDs {
		if id = strings.TrimSpace(id); id != "" {
			displayIDs = append(displayIDs, id)
		}
	}
	callCtx := ctx
	var callCancel context.CancelFunc
	if callCtx == nil {
		callCtx = context.Background()
	}
	if _, hasDeadline := callCtx.Deadline(); !hasDeadline {
		callCtx, callCancel = context.WithTimeout(callCtx, 15*time.Second)
		defer callCancel()
	}
	var shareMode string
	switch cfg.Share.DefaultShareMode {
	case domain.ShareFollowActive:
		shareMode = domain.ShareFollowActive.String()
	case domain.SharePinnedDisplay:
		if len(displayIDs) == 0 {
			if resolved := a.resolveDefaultPinnedDisplayID(callCtx); resolved != "" {
				displayIDs = []string{resolved}
			} else {
				a.clearPreExecutionThinkingVisual()
				a.clearPreExecutionLiveBarThinking()
				return "", errExecShareDisabled
			}
		}
		shareMode = domain.SharePinnedDisplay.String()
	case domain.ShareExplicitDisplays:
		if len(displayIDs) == 0 {
			a.clearPreExecutionThinkingVisual()
			a.clearPreExecutionLiveBarThinking()
			return "", errExecShareDisabled
		}
		shareMode = domain.ShareExplicitDisplays.String()
	default:
		a.clearPreExecutionThinkingVisual()
		a.clearPreExecutionLiveBarThinking()
		return "", errExecShareDisabled
	}

	a.execTaskLifeMu.Lock()
	if a.execTaskClosed {
		a.execTaskLifeMu.Unlock()
		a.clearPreExecutionThinkingVisual()
		a.clearPreExecutionLiveBarThinking()
		return "", context.Canceled
	}
	a.execTaskMu.Lock()
	if !a.isExecModeActive() || (guard != nil && !guard()) {
		a.execTaskMu.Unlock()
		a.execTaskLifeMu.Unlock()
		a.clearPreExecutionThinkingVisual()
		a.clearPreExecutionLiveBarThinking()
		return "", context.Canceled
	}
	if a.execTaskSubmitting || a.execTaskCancel != nil || a.execTaskJobID != "" {
		jobID := strings.TrimSpace(a.execTaskJobID)
		prevGoal := strings.TrimSpace(a.execTaskLastPrompt)
		prevSummaries := slices.Clone(a.execTaskStepSummaries)
		a.execTaskMu.Unlock()
		a.execTaskLifeMu.Unlock()
		if jobID == "" || strings.TrimSpace(quickInputDraft) == "" {
			return "", errExecTaskBusy
		}
		steerer, ok := client.(interface {
			SteerExecTask(context.Context, string, string) (uiclient.ExecTaskStatus, error)
		})
		if !ok {
			return "", errExecTaskBusy
		}
		steeredGoal := trimmed
		if prevGoal != "" {
			steeredGoal = speech.MergeRevisedGoal(prevGoal, trimmed, prevSummaries)
		}
		st, steerErr := steerer.SteerExecTask(callCtx, jobID, steeredGoal)
		if steerErr != nil {
			return "", steerErr
		}
		a.execTaskMu.Lock()
		if a.execTaskJobID == jobID {
			a.execTaskLastPrompt = steeredGoal
		}
		a.execTaskMu.Unlock()
		if taskID := strings.TrimSpace(st.TaskID); taskID != "" {
			return taskID, nil
		}
		return jobID, nil
	}
	a.execTaskGen++
	myGen := a.execTaskGen
	submitCtx, submitCancel := context.WithCancel(callCtx)
	a.execCancelWasVoice.Store(false)
	a.execCancelVoiceGen.Store(0)
	a.execTaskSubmitting = true
	a.execTaskSubmitCancel = submitCancel
	a.execTaskLastPrompt = trimmed
	a.execTaskStepSummaries = nil
	trimmedDraft := strings.TrimSpace(quickInputDraft)
	if trimmedDraft != "" {
		a.lastSubmittedDraft = trimmedDraft
		a.lastSubmittedDraftGen = myGen
	} else {
		a.lastSubmittedDraft = ""
		a.lastSubmittedDraftGen = 0
	}
	a.execTaskMu.Unlock()
	a.execTaskLifeMu.Unlock()
	if trimmedDraft == "" && a.Dispatcher != nil && a.QuickInput != nil {
		a.Dispatcher.Post(WindowRoleQuickInput, func() {
			if a.QuickInput != nil && a.QuickInput.LastSubmittedText != nil {
				a.QuickInput.LastSubmittedText.Set("")
			}
		})
	}

	if a.Dispatcher != nil && a.LiveBar != nil {
		a.Dispatcher.Post(WindowRoleLiveBar, func() {
			if a.LiveBar == nil || a.LiveBar.ActiveIssue == nil {
				return
			}
			if cur := a.LiveBar.ActiveIssue.Get(); cur != nil && cur.Severity != control.IssueSeverityCritical {
				switch cur.Code {
				case control.IssueOfflineSandboxTextOnly, control.IssueCustomHTTPTextOnly, control.IssueSessionNotStarted:
					a.LiveBar.SetIssue(nil)
				}
			}
		})
	}
	submitThinkingTok := a.showPreExecutionThinkingVisual(trimmed)
	a.showPreExecutionLiveBarThinking()
	a.beginExecTrayTimer()

	a.waitForOnsetUnlock(submitCtx)
	st, err := client.RunExecTask(submitCtx, trimmed, shareMode, displayIDs, defaultExecTaskMaxSteps)

	a.execTaskMu.Lock()
	stale := a.execTaskGen != myGen
	if !stale {
		a.execTaskSubmitting = false
		a.execTaskSubmitCancel = nil
	}
	if stale || err != nil {
		a.execTaskMu.Unlock()
		submitCancel()
		a.clearPreExecutionThinkingVisualIfToken(submitThinkingTok)
		a.endExecTrayTimer("", false)
		if stale {
			a.clearPreExecutionLiveBarThinking()
			if err == nil {
				if lateJobID := strings.TrimSpace(st.JobID); lateJobID != "" {
					go func(c execTaskClient, id string) {
						cancelCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						if _, cancelErr := c.CancelExecTask(cancelCtx, id); cancelErr != nil && a.Logger != nil {
							a.Logger.Warn("cancel late controlled execution task failed", "err", cancelErr)
						}
					}(client, lateJobID)
				}
			}
			return "", context.Canceled
		}
		a.clearExecTaskUIStateForGen(myGen, false)
		return "", err
	}
	jobID := strings.TrimSpace(st.JobID)
	taskID := strings.TrimSpace(st.TaskID)
	if taskID == "" {
		taskID = jobID
	}
	terminal := isTerminalExecTaskState(st.State)
	if !terminal {
		a.execTaskJobID = jobID
	}
	a.execTaskMu.Unlock()
	submitCancel()

	if a.Core != nil && jobID != "" {
		a.Core.BeginPendingAction(jobID)
	}

	if !a.applyExecTaskStatusForGen(myGen, st) {
		a.startExecTaskPoller(client, jobID, myGen)
	}
	return taskID, nil
}

func (a *DesktopApp) clearExecTaskUIState(showCancelled bool) {
	a.execTaskMu.Lock()
	gen := a.execTaskGen
	a.execTaskMu.Unlock()
	a.clearExecTaskUIStateForGen(gen, showCancelled)
}

func (a *DesktopApp) clearExecTaskUIStateForGen(gen uint64, showCancelled bool) {
	a.execTaskMu.Lock()
	if gen == 0 || a.lastSubmittedDraftGen == gen || a.execTaskGen == gen {
		a.lastSubmittedDraft = ""
		a.lastSubmittedDraftGen = 0
	}
	a.execTaskMu.Unlock()
	a.clearPreExecutionThinkingVisual()
	a.endExecTrayTimer("", false)
	wasVoice := a.execCancelWasVoice.Swap(false) || (gen > 0 && a.execCancelVoiceGen.Load() == gen)
	if a.Dispatcher != nil {
		if a.LiveBar != nil {
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				if a.LiveBar == nil || !a.isExecTaskGenCurrent(gen, "") {
					return
				}
				if a.LiveBar.ExecTaskActive != nil {
					a.LiveBar.ExecTaskActive.Set(false)
				}
				if a.LiveBar.ExecTaskStage != nil {
					a.LiveBar.ExecTaskStage.Set("")
				}
				if a.LiveBar.Busy != nil {
					a.LiveBar.Busy.Set(false)
				}
				if showCancelled {
					msg := copyFor(a.LiveBar.Lang.Get()).ExecStageCancelled
					if wasVoice {
						msg = v078For(a.LiveBar.Lang.Get()).VoiceStoppedByCommand
					}
					a.LiveBar.SetTranscript(msg)
				} else if a.LiveBar.TranscriptText != nil && a.LiveBar.TranscriptText.Get() == v078For(a.LiveBar.Lang.Get()).ThinkingLiveBarStage {
					a.LiveBar.SetTranscript("")
				}
			})
		}
		if a.QuickInput != nil {
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				if a.QuickInput == nil || !a.isExecTaskGenCurrent(gen, "") {
					return
				}
				if a.QuickInput.LastSubmittedText != nil {
					a.QuickInput.LastSubmittedText.Set("")
				}
				if showCancelled {
					msg := copyFor(a.QuickInput.Lang.Get()).ExecStageCancelled
					if wasVoice {
						msg = v078For(a.QuickInput.Lang.Get()).VoiceStoppedByCommand
					}
					a.QuickInput.UpdateStreamingReply(msg)
					if a.QuickInput.Busy != nil {
						a.QuickInput.Busy.Set(false)
					}
				}
			})
		}
	}
	if showCancelled && a.isExecTaskGenCurrent(gen, "") {
		a.islandBusy.Store(false)
		a.cancelIslandDoneTimer()
		a.turnBusy.Store(false)
		a.resetLiveBarOrb()
		a.triggerTrayRefresh()
	}
}

func (a *DesktopApp) cancelControlledExecTask() {
	a.cancelControlledExecTaskInternal(true, false)
}

func (a *DesktopApp) cancelControlledExecTaskIfActive() {
	a.cancelControlledExecTaskInternal(false, false)
}

func (a *DesktopApp) cancelControlledExecTaskByVoice() {
	a.cancelControlledExecTaskInternal(false, true)
}

func (a *DesktopApp) cancelControlledExecTaskInternal(alwaysNotify, byVoice bool) {
	a.execTaskMu.Lock()
	submitting := a.execTaskSubmitting
	submitCancel := a.execTaskSubmitCancel
	cancel := a.execTaskCancel
	jobID := a.execTaskJobID
	hadTask := submitting || submitCancel != nil || cancel != nil || jobID != ""
	var myCancelGen uint64
	if hadTask || alwaysNotify {
		a.execTaskGen++
		myCancelGen = a.execTaskGen
		a.execCancelWasVoice.Store(byVoice)
		if byVoice {
			a.execCancelVoiceGen.Store(myCancelGen)
		} else {
			a.execCancelVoiceGen.Store(0)
		}
		a.execTaskSubmitting = false
		a.execTaskSubmitCancel = nil
		a.execTaskCancel = nil
		a.execTaskDone = nil
		a.execTaskJobID = ""
		a.lastSubmittedDraft = ""
		a.lastSubmittedDraftGen = 0
	}
	a.execTaskMu.Unlock()
	if submitCancel != nil {
		submitCancel()
	}
	if cancel != nil {
		cancel()
	}
	if !hadTask && !alwaysNotify {
		return
	}
	a.clearPendingClarification()
	a.clearExecTaskUIStateForGen(myCancelGen, hadTask)
	if hadTask && jobID != "" && a.Core != nil {
		lang := a.currentLangSnapshot()
		notice := copyFor(lang).ExecStageCancelled
		if byVoice {
			notice = v078For(lang).VoiceStoppedByCommand
		}
		a.Core.ResolvePendingAction(domain.ActionResult{
			ActionID: jobID,
			Outcome:  domain.OutcomeRejected,
		}, notice)
	}
	client := a.activeExecTaskClient()
	if client == nil || !hadTask || jobID == "" {
		return
	}
	go func(c execTaskClient, id string, gen uint64) {
		callCtx, callCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer callCancel()
		st, err := c.CancelExecTask(callCtx, id)
		if err != nil {
			if a.Logger != nil {
				a.Logger.Warn("cancel controlled execution task failed", "err", err)
			}
			return
		}
		if isTerminalExecTaskState(st.State) {
			if !a.isExecTaskGenCurrent(gen, id) {
				return
			}
			if stJobID := strings.TrimSpace(st.JobID); stJobID != "" && stJobID != id {
				return
			}
			a.applyExecTaskStatusForGen(gen, st)
		}
	}(client, jobID, myCancelGen)
}

func (a *DesktopApp) attachBrokerReadClient(bc *uiclient.BrokerReadClient) {
	if bc == nil {
		return
	}
	if a.isExecutionVisualClosed() {
		_ = bc.Close()
		return
	}
	a.ipcMu.Lock()
	oldBC := a.brokerClient
	a.brokerClient = bc
	a.ipcMu.Unlock()
	if oldBC != nil {
		_ = oldBC.Close()
	}
	a.startExecutionVisualPoller(bc)
	go func(readClient *uiclient.BrokerReadClient) {
		<-readClient.Done()
		a.ipcMu.Lock()
		stillMine := a.brokerClient == readClient
		if stillMine {
			a.brokerClient = nil
		}
		a.ipcMu.Unlock()
		if stillMine {
			a.stopExecTaskPoller()
			a.clearExecTaskUIState(false)
			a.stopExecutionVisualPoller()
			if a.OverlayManager != nil {
				a.OverlayManager.ClearExecutionVisual()
			}
			a.setExecMode(false, copyFor(a.lastLanguageOrDefault()).ExecErrClosed)
		}
	}(bc)
}

func (a *DesktopApp) startExecutionVisualPoller(bc *uiclient.BrokerReadClient) {
	if bc == nil {
		a.stopExecutionVisualPoller()
		return
	}
	a.startExecutionVisualPollerWithFetch(bc.Done(), bc.Status)
}

func (a *DesktopApp) startExecutionVisualPollerWithFetch(done <-chan struct{}, fetch func(context.Context) (uiclient.BrokerStatus, error)) {
	a.execVisualLifeMu.Lock()
	defer a.execVisualLifeMu.Unlock()
	if a.execVisualClosed {
		return
	}
	a.stopExecutionVisualPollerLocked()
	if fetch == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.execVisualMu.Lock()
	a.execVisualCancel = cancel
	a.execVisualBrokerEpoch = 0
	a.execVisualSeq = 0
	a.execVisualConsecFailures = 0
	a.execVisualClearGen++
	a.execVisualMu.Unlock()
	a.execVisualWg.Add(1)
	go func() {
		defer a.execVisualWg.Done()
		ticker := time.NewTicker(execVisualPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				callCtx, callCancel := context.WithTimeout(ctx, 100*time.Millisecond)
				st, err := fetch(callCtx)
				callCancel()
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					a.recordExecutionVisualFetchError()
					continue
				}
				a.execVisualMu.Lock()
				a.execVisualConsecFailures = 0
				a.execVisualMu.Unlock()
				a.applyExecutionVisualStatus(ctx, st)
			}
		}
	}()
}

func (a *DesktopApp) recordExecutionVisualFetchError() {
	var (
		prevTimer   *time.Timer
		prevSynth   *time.Timer
		shouldClear bool
	)
	a.execVisualMu.Lock()
	a.execVisualConsecFailures++
	if a.execVisualConsecFailures == execVisualMaxConsecFailures {
		a.execVisualClearGen++
		prevTimer = a.execVisualClearTimer
		a.execVisualClearTimer = nil
		prevSynth = a.execVisualSynthTimer
		a.execVisualSynthTimer = nil
		shouldClear = true
	}
	a.execVisualMu.Unlock()
	if prevTimer != nil {
		prevTimer.Stop()
	}
	if prevSynth != nil {
		prevSynth.Stop()
	}
	if shouldClear {
		a.cancelCursorCompanionAsync()
		if a.OverlayManager != nil {
			a.OverlayManager.ClearExecutionVisual()
		}
	}
}

func (a *DesktopApp) pollExecutionVisualOnce(ctx context.Context, bc *uiclient.BrokerReadClient) bool {
	if bc == nil || a.OverlayManager == nil || ctx.Err() != nil {
		return false
	}
	callCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	st, err := bc.Status(callCtx)
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		a.recordExecutionVisualFetchError()
		return false
	}
	a.execVisualMu.Lock()
	a.execVisualConsecFailures = 0
	a.execVisualMu.Unlock()
	return a.applyExecutionVisualStatus(ctx, st)
}

const (
	takeoverToastTopY               = 76.0
	preExecThinkingTopY             = 82.0
	defaultExecVoiceSettleDelay     = 650 * time.Millisecond
	execClarifyExpiry               = 3 * time.Minute
	execTrayDoneHoldDuration        = 2500 * time.Millisecond
	maxVoiceStopRunes               = 24
	execVisualPollInterval          = 28 * time.Millisecond
	cursorCompanionActiveInterval   = 16 * time.Millisecond
	cursorCompanionIdleInterval     = 45 * time.Millisecond
	cursorCompanionTrailDuration    = 45 * time.Millisecond
	fastActionSynthExecutingHold    = 200 * time.Millisecond
	pointerActionTargetHold         = 200 * time.Millisecond
	fastActionTargetHold            = 220 * time.Millisecond
	cursorCompanionActionSameDistPx = 8.0
)

func isPointerActionKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "click", "double_click", "right_click", "drag", "move":
		return true
	default:
		return false
	}
}

func (a *DesktopApp) companionMotionMode() string {
	if a == nil {
		return "off"
	}
	if a.Core != nil {
		cfg := a.Core.Config()
		return resolveEffectiveActionMotion(cfg.UI.EffectiveActionFeedbackMotion(), cfg.UI.ReduceMotion)
	}
	if a.OverlayManager != nil {
		return a.OverlayManager.EffectiveActionMotion()
	}
	return "full"
}

func (a *DesktopApp) hasLiveCursorSource() bool {
	if a == nil || a.companionQuitting.Load() {
		return false
	}
	a.cursorPointMu.RLock()
	fn := a.cursorPointFn
	a.cursorPointMu.RUnlock()
	return fn != nil
}

func (a *DesktopApp) sampleLiveCursorPoint() (domain.Point, bool) {
	if a == nil || a.companionQuitting.Load() {
		return domain.Point{}, false
	}
	a.cursorPointMu.RLock()
	fn := a.cursorPointFn
	a.cursorPointMu.RUnlock()
	if fn == nil {
		return domain.Point{}, false
	}
	pt, ok := fn()
	if !ok || !pt.Valid() {
		return domain.Point{}, false
	}
	return pt, true
}

func (a *DesktopApp) setCursorPointFn(fn func() (domain.Point, bool)) {
	if a == nil {
		return
	}
	a.cursorPointMu.Lock()
	a.cursorPointFn = fn
	a.cursorPointMu.Unlock()
}

func (a *DesktopApp) resolveLogicalDisplayForPoint(pt domain.Point) (targetDispID string, geom tutor.OverlayGeometry, meta overlayDisplayMeta, bound bool) {
	if a == nil || a.OverlayManager == nil {
		return "", tutor.OverlayGeometry{}, overlayDisplayMeta{}, false
	}
	a.sandboxMu.RLock()
	metas := a.displayMetas
	primaryID := a.primaryDisplayID
	a.sandboxMu.RUnlock()

	boundIDs := a.OverlayManager.BoundDisplayIDs()
	if len(boundIDs) == 0 {
		return "", tutor.OverlayGeometry{}, overlayDisplayMeta{}, false
	}
	if pt.Valid() {
		for _, id := range boundIDs {
			g, ok := a.OverlayManager.DisplayOverlayGeometry(id)
			if !ok {
				continue
			}
			m := lookupDisplayMeta(metas, id, g)
			logicalBounds := domain.Rect{
				X:      m.Origin.X,
				Y:      m.Origin.Y,
				Width:  g.LogicalSize.Width,
				Height: g.LogicalSize.Height,
			}
			if logicalBounds.Contains(pt) {
				return id, g, m, true
			}
		}
	}
	if primaryID != "" {
		if g, ok := a.OverlayManager.DisplayOverlayGeometry(primaryID); ok {
			return primaryID, g, lookupDisplayMeta(metas, primaryID, g), true
		}
	}
	firstID := boundIDs[0]
	if g, ok := a.OverlayManager.DisplayOverlayGeometry(firstID); ok {
		return firstID, g, lookupDisplayMeta(metas, firstID, g), true
	}
	return "", tutor.OverlayGeometry{}, overlayDisplayMeta{}, false
}

func projectLogicalPointToOverlay(pt domain.Point, geom tutor.OverlayGeometry, meta overlayDisplayMeta) domain.Point {
	return domain.Point{
		X: pt.X - meta.Origin.X - geom.OverlayInset.X,
		Y: pt.Y - meta.Origin.Y - geom.OverlayInset.Y,
	}
}

func (a *DesktopApp) noteCursorCompanionTargetHold(dur time.Duration) {
	if a == nil || dur <= 0 {
		return
	}
	until := time.Now().Add(dur)
	a.execCompanionMu.Lock()
	if until.After(a.execCompanionHoldUntil) {
		a.execCompanionHoldUntil = until
	}
	a.execCompanionMu.Unlock()
}

func (a *DesktopApp) startCursorCompanion(seedDispID string, seedPt domain.Point) {
	if a == nil || a.OverlayManager == nil || !a.hasLiveCursorSource() || a.companionMotionMode() == "off" {
		return
	}
	a.execCompanionLifeMu.Lock()
	defer a.execCompanionLifeMu.Unlock()
	if a.execCompanionClosed || a.companionQuitting.Load() {
		return
	}
	now := time.Now()
	a.execCompanionMu.Lock()
	a.execCompanionKeepGen++
	if seedPt.Valid() {
		if !a.execCompanionHasLast || seedDispID != a.execCompanionLastDisp {
			a.execCompanionTrail = []fluidTrailSample{{pos: seedPt, at: now}}
		}
		a.execCompanionLastPt = seedPt
		a.execCompanionLastDisp = seedDispID
		a.execCompanionHasLast = true
		a.execCompanionLastMove = now
	}
	if a.execCompanionCancel != nil {
		a.execCompanionMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.execCompanionGen++
	myGen := a.execCompanionGen
	myKeepGen := a.execCompanionKeepGen
	a.execCompanionCancel = cancel
	a.execCompanionLastTick = now
	a.execCompanionWg.Add(1)
	a.execCompanionMu.Unlock()

	go func(runCtx context.Context, gen uint64, initialKeep uint64) {
		defer a.execCompanionWg.Done()
		seenKeep := initialKeep
		// Wait one active frame interval before the first background tick so the freshly
		// painted seed sample and the next cursor sample are spaced >= 16ms apart.
		firstTimer := time.NewTimer(cursorCompanionActiveInterval)
		select {
		case <-runCtx.Done():
			firstTimer.Stop()
			return
		case <-firstTimer.C:
		}
		for {
			keep, delay := a.stepCursorCompanionOnce(time.Now())
			if !keep {
				a.execCompanionMu.Lock()
				if a.execCompanionGen != gen {
					a.execCompanionMu.Unlock()
					return
				}
				if a.execCompanionKeepGen != seenKeep {
					seenKeep = a.execCompanionKeepGen
					a.execCompanionMu.Unlock()
					continue
				}
				cancelFn := a.execCompanionCancel
				a.execCompanionCancel = nil
				a.execCompanionTrail = nil
				a.execCompanionHasLast = false
				a.execCompanionLastDisp = ""
				a.execCompanionHoldUntil = time.Time{}
				a.execCompanionLastTick = time.Time{}
				a.execCompanionMu.Unlock()
				if cancelFn != nil {
					cancelFn()
				}
				return
			}
			a.execCompanionMu.Lock()
			seenKeep = a.execCompanionKeepGen
			a.execCompanionMu.Unlock()
			if delay <= 0 {
				delay = cursorCompanionIdleInterval
			}
			timer := time.NewTimer(delay)
			select {
			case <-runCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}(ctx, myGen, myKeepGen)
}

func (a *DesktopApp) cancelCursorCompanionAsync() {
	if a == nil {
		return
	}
	a.execCompanionMu.Lock()
	a.execCompanionGen++
	cancel := a.execCompanionCancel
	a.execCompanionCancel = nil
	a.execCompanionTrail = nil
	a.execCompanionHasLast = false
	a.execCompanionLastDisp = ""
	a.execCompanionHoldUntil = time.Time{}
	a.execCompanionLastTick = time.Time{}
	a.execCompanionMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *DesktopApp) stopCursorCompanion() {
	if a == nil {
		return
	}
	a.execCompanionLifeMu.Lock()
	a.cancelCursorCompanionAsync()
	a.execCompanionWg.Wait()
	a.execCompanionLifeMu.Unlock()
}

func (a *DesktopApp) closeCursorCompanion() {
	if a == nil {
		return
	}
	a.execCompanionLifeMu.Lock()
	a.execCompanionClosed = true
	a.cancelCursorCompanionAsync()
	a.execCompanionWg.Wait()
	a.execCompanionLifeMu.Unlock()
}

func (a *DesktopApp) stepCursorCompanionOnce(now time.Time) (keepRunning bool, nextDelay time.Duration) {
	if a == nil || a.OverlayManager == nil || a.companionQuitting.Load() {
		return false, 0
	}
	if a.companionMotionMode() == "off" {
		return false, 0
	}
	_, curFB, curToken := a.OverlayManager.CurrentExecutionVisual()
	taskActive := a.isExecTaskActiveOrSubmitting()

	a.execCompanionMu.Lock()
	holdUntil := a.execCompanionHoldUntil
	a.execCompanionMu.Unlock()

	var (
		effPhase    string
		effKind     string
		effBadge    string
		expectedTok uint64
	)
	if curFB != nil {
		switch curFB.Phase {
		case "takeover", "denied":
			// Never overwrite calm takeover toast or denied highlight with cursor follower.
			return taskActive, cursorCompanionIdleInterval
		case "pending_approval":
			if !curFB.CursorFollow {
				// Preserve concrete amber approval target highlight without moving it.
				return true, cursorCompanionIdleInterval
			}
			effPhase = curFB.Phase
			effKind = curFB.ActionKind
			effBadge = curFB.BadgeText
			expectedTok = curToken
		case "executing":
			if isPointerActionKind(curFB.ActionKind) && !curFB.CursorFollow {
				// Hold concrete pointer glide + click ripple at target until holdUntil elapses.
				if now.Before(holdUntil) {
					return true, cursorCompanionActiveInterval
				}
				if !taskActive {
					return false, 0
				}
				effPhase = "thinking"
				effBadge = v078For(a.currentLangSnapshot()).ThinkingOverlayBadge
				expectedTok = curToken
			} else {
				effPhase = curFB.Phase
				effKind = curFB.ActionKind
				effBadge = curFB.BadgeText
				expectedTok = curToken
			}
		case "completed":
			if !curFB.CursorFollow {
				if now.Before(holdUntil) {
					return true, cursorCompanionActiveInterval
				}
				if !taskActive {
					return false, 0
				}
				effPhase = "thinking"
				effBadge = v078For(a.currentLangSnapshot()).ThinkingOverlayBadge
				expectedTok = curToken
			} else {
				effPhase = curFB.Phase
				effKind = curFB.ActionKind
				effBadge = curFB.BadgeText
				expectedTok = curToken
			}
		case "thinking":
			if !taskActive && a.execThinkingToken.Load() == 0 {
				a.OverlayManager.ClearExecutionVisualIfToken(curToken)
				return false, 0
			}
			effPhase = curFB.Phase
			effKind = ""
			effBadge = curFB.BadgeText
			expectedTok = curToken
		default:
			if !taskActive {
				return false, 0
			}
			effPhase = "thinking"
			effBadge = v078For(a.currentLangSnapshot()).ThinkingOverlayBadge
			expectedTok = curToken
		}
	} else {
		if !taskActive {
			return false, 0
		}
		effPhase = "thinking"
		effBadge = v078For(a.currentLangSnapshot()).ThinkingOverlayBadge
		expectedTok = curToken
	}

	curPt, ok := a.sampleLiveCursorPoint()
	if !ok {
		return taskActive || curFB != nil, cursorCompanionIdleInterval
	}
	dispID, geom, meta, bound := a.resolveLogicalDisplayForPoint(curPt)
	if !bound {
		return taskActive || curFB != nil, cursorCompanionIdleInterval
	}
	overlayPt := projectLogicalPointToOverlay(curPt, geom, meta)

	a.execCompanionMu.Lock()
	moved := !a.execCompanionHasLast || dispID != a.execCompanionLastDisp ||
		math.Hypot(overlayPt.X-a.execCompanionLastPt.X, overlayPt.Y-a.execCompanionLastPt.Y) > fluidStationaryEpsilonPx
	if dispID != a.execCompanionLastDisp {
		a.execCompanionTrail = nil
	}
	if moved || len(a.execCompanionTrail) == 0 {
		a.execCompanionTrail = append(a.execCompanionTrail, fluidTrailSample{pos: overlayPt, at: now})
		a.execCompanionLastPt = overlayPt
		a.execCompanionLastDisp = dispID
		a.execCompanionHasLast = true
		if moved {
			a.execCompanionLastMove = now
		}
	}
	// Keep only a short motion hint so the companion does not visibly chase the user's pointer.
	cutoff := now.Add(-cursorCompanionTrailDuration)
	keep := 0
	for keep < len(a.execCompanionTrail) && a.execCompanionTrail[keep].at.Before(cutoff) {
		keep++
	}
	if keep > 0 {
		remaining := len(a.execCompanionTrail) - keep
		copy(a.execCompanionTrail, a.execCompanionTrail[keep:])
		a.execCompanionTrail = a.execCompanionTrail[:remaining]
	}
	if len(a.execCompanionTrail) > fluidMaxTrailSamples {
		a.execCompanionTrail = append([]fluidTrailSample(nil), a.execCompanionTrail[len(a.execCompanionTrail)-fluidMaxTrailSamples:]...)
	}
	trailPts := make([]domain.Point, len(a.execCompanionTrail))
	for i, s := range a.execCompanionTrail {
		trailPts[i] = s.pos
	}
	speed := computeTrailSpeedPxSec(a.execCompanionTrail)
	if !a.execCompanionLastTick.IsZero() && effPhase == "thinking" {
		dt := now.Sub(a.execCompanionLastTick).Seconds()
		if dt > 0 {
			if dt > 0.1 {
				dt = 0.1
			}
			a.execCompanionSpinDeg = math.Mod(a.execCompanionSpinDeg+dt*thinkingSpinDegPerSec, 360.0)
		}
	}
	spinDeg := a.execCompanionSpinDeg
	a.execCompanionLastTick = now
	trailLen := len(a.execCompanionTrail)
	a.execCompanionMu.Unlock()

	a.execVisualMu.Lock()
	ep := a.execVisualBrokerEpoch
	a.execVisualMu.Unlock()
	if ep == 0 {
		ep = 1
	}
	prog := math.Mod(float64(now.UnixMilli()%1000)/1000.0, 1.0)
	pillAlpha := 1.0
	if curFB != nil && curFB.Phase == "completed" && curFB.PillAlpha > 0 {
		pillAlpha = curFB.PillAlpha
	}
	tok := a.OverlayManager.UpdateCursorFollowFrame(ep, expectedTok, dispID, &ActionFeedbackVisual{
		Phase:        effPhase,
		ActionKind:   effKind,
		Target:       overlayPt,
		Progress:     prog,
		PillAlpha:    pillAlpha,
		BadgeText:    effBadge,
		Lang:         a.currentLangSnapshot(),
		SpinAngleDeg: spinDeg,
		CursorFollow: true,
		Trail:        trailPts,
		SpeedPxSec:   speed,
	})
	if tok == 0 {
		if !a.isExecTaskActiveOrSubmitting() {
			return false, 0
		}
		return true, cursorCompanionIdleInterval
	}
	if effPhase == "thinking" {
		for {
			cur := a.execThinkingToken.Load()
			if tok <= cur || a.execThinkingToken.CompareAndSwap(cur, tok) {
				break
			}
		}
	}
	if moved || trailLen > 1 {
		return true, cursorCompanionActiveInterval
	}
	return true, cursorCompanionIdleInterval
}

var voiceEmergencyStopPhrases = map[string]struct{}{
	// Simplified & Traditional Chinese
	"停": {}, "停下": {}, "停一下": {}, "停吧": {}, "先停": {}, "先停一下": {},
	"暂停": {}, "暫停": {}, "等等": {}, "等一下": {}, "别点": {}, "別點": {},
	"别动": {}, "別動": {}, "算了停": {}, "算了": {}, "停止": {}, "停止操作": {},
	"取消": {}, "中止": {},
	// English
	"stop": {}, "stop now": {}, "stop it": {}, "wait": {}, "wait a second": {},
	"hold on": {}, "pause": {}, "cancel": {}, "abort": {}, "freeze": {},
	"never mind stop": {},
	// French
	"arrête": {}, "arrete": {}, "arrêtez": {}, "arretez": {},
	"attends": {}, "attendez": {}, "annule": {}, "annuler": {},
	// German
	"stopp": {}, "halt": {}, "warte": {}, "warten": {},
	"abbrechen": {}, "abbruch": {},
	// Spanish
	"detente": {}, "detén": {}, "para": {}, "espera": {},
	"pausa": {}, "cancelar": {}, "cancela": {}, "alto": {},
	// Japanese
	"止まって": {}, "とまって": {}, "ストップ": {}, "待って": {},
	"まって": {}, "一時停止": {}, "キャンセル": {}, "やめて": {},
	// Korean
	"멈춰": {}, "멈춰요": {}, "잠깐": {}, "잠깐만": {},
	"정지": {}, "일시정지": {}, "취소": {}, "그만": {},
}

func isVoiceEmergencyStopCommand(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	trimmed = strings.TrimFunc(trimmed, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r)
	})
	if trimmed == "" {
		return false
	}
	norm := strings.ToLower(strings.Join(strings.Fields(trimmed), " "))
	if utf8.RuneCountInString(norm) > maxVoiceStopRunes {
		return false
	}
	_, ok := voiceEmergencyStopPhrases[norm]
	return ok
}

func (a *DesktopApp) hasPendingRealtimeVoiceExec() bool {
	if a == nil {
		return false
	}
	a.execVoiceMu.Lock()
	pending := strings.TrimSpace(a.execVoiceText) != "" || a.execVoiceTimer != nil
	a.execVoiceMu.Unlock()
	return pending
}

func (a *DesktopApp) hasBrokerClient() bool {
	if a == nil {
		return false
	}
	a.ipcMu.Lock()
	ok := a.brokerClient != nil
	a.ipcMu.Unlock()
	return ok
}

func (a *DesktopApp) currentExecVoiceCancelGen() uint64 {
	if a == nil {
		return 0
	}
	a.execVoiceMu.Lock()
	g := a.execVoiceCancelGen
	a.execVoiceMu.Unlock()
	return g
}

func (a *DesktopApp) setPendingConsentExec(prompt string) {
	if a == nil {
		return
	}
	a.pendingConsentMu.Lock()
	a.pendingConsentExec = strings.TrimSpace(prompt)
	a.pendingConsentMu.Unlock()
}

func (a *DesktopApp) takePendingConsentExec() string {
	if a == nil {
		return ""
	}
	a.pendingConsentMu.Lock()
	p := a.pendingConsentExec
	a.pendingConsentExec = ""
	a.pendingConsentMu.Unlock()
	return p
}

func (a *DesktopApp) clearPendingConsentExec() {
	if a == nil {
		return
	}
	a.pendingConsentMu.Lock()
	a.pendingConsentExec = ""
	a.pendingConsentMu.Unlock()
}

func (a *DesktopApp) recordPendingClarification(origGoal, question string) {
	if a == nil {
		return
	}
	q := strings.TrimSpace(question)
	if q == "" {
		return
	}
	a.execClarifyMu.Lock()
	a.execClarifyGoal = strings.TrimSpace(origGoal)
	a.execClarifyQuestion = q
	a.execClarifyAt = time.Now()
	a.execClarifyMu.Unlock()
}

func (a *DesktopApp) clearClarifyQuickInputHints(question string) {
	if a == nil || a.Dispatcher == nil || a.QuickInput == nil {
		return
	}
	clarifyHint := "❓ " + question
	a.Dispatcher.Post(WindowRoleQuickInput, func() {
		if a.QuickInput == nil {
			return
		}
		if a.QuickInput.PlaceholderOverride != nil {
			a.QuickInput.PlaceholderOverride.Set("")
		}
		if a.QuickInput.StatusHint != nil {
			cur := a.QuickInput.StatusHint.Get()
			if strings.HasPrefix(cur, "❓") || (question != "" && cur == clarifyHint) {
				a.QuickInput.StatusHint.Set("")
			}
		}
	})
}

func (a *DesktopApp) clearPendingClarification() {
	if a == nil {
		return
	}
	a.execClarifyMu.Lock()
	had := a.execClarifyQuestion != ""
	question := a.execClarifyQuestion
	a.execClarifyGoal = ""
	a.execClarifyQuestion = ""
	a.execClarifyAt = time.Time{}
	a.execClarifyMu.Unlock()
	if had {
		a.clearClarifyQuickInputHints(question)
	}
}

func (a *DesktopApp) consumeClarifyResumePrompt(userAnswer string) (string, bool) {
	ans := strings.TrimSpace(userAnswer)
	if a == nil || ans == "" {
		return ans, false
	}
	a.execClarifyMu.Lock()
	origGoal := a.execClarifyGoal
	question := a.execClarifyQuestion
	askedAt := a.execClarifyAt
	a.execClarifyGoal = ""
	a.execClarifyQuestion = ""
	a.execClarifyAt = time.Time{}
	a.execClarifyMu.Unlock()
	if question == "" {
		return ans, false
	}
	a.clearClarifyQuickInputHints(question)
	if !askedAt.IsZero() && time.Since(askedAt) > execClarifyExpiry {
		return ans, false
	}
	composed := fmt.Sprintf(
		"Original goal: %s\nAssistant asked for clarification: %s\nUser answered: %s\nContinue and complete the original goal based on the user's answer.",
		origGoal, question, ans,
	)
	return composed, true
}

func (a *DesktopApp) showPreExecutionThinkingVisual(_ string) uint64 {
	if a == nil || a.OverlayManager == nil {
		return 0
	}
	// Pass max(1, current broker epoch) so real broker ActionVisual events (Epoch >= 1) ALWAYS
	// preempt this thinking indicator and glide smoothly into the target coordinate.
	a.execVisualMu.Lock()
	ep := a.execVisualBrokerEpoch
	a.execVisualMu.Unlock()
	if ep == 0 {
		ep = 1
	}
	lang := a.currentLangSnapshot()
	badge := v078For(lang).ThinkingOverlayBadge

	// Option 1A: When a live cursor source is available and action motion isn't "off", anchor the
	// glowing Dive logo-arrow + comet ribbon + thinking pill directly on the live mouse cursor.
	if a.companionMotionMode() != "off" {
		if curPt, ok := a.sampleLiveCursorPoint(); ok {
			if dispID, geom, meta, bound := a.resolveLogicalDisplayForPoint(curPt); bound {
				overlayPt := projectLogicalPointToOverlay(curPt, geom, meta)
				tok := a.OverlayManager.UpdateCursorFollowFrame(ep, 0, dispID, &ActionFeedbackVisual{
					Phase:        "thinking",
					Target:       overlayPt,
					PillAlpha:    1.0,
					BadgeText:    badge,
					Lang:         lang,
					CursorFollow: true,
					Trail:        []domain.Point{overlayPt},
				})
				if tok != 0 {
					for {
						cur := a.execThinkingToken.Load()
						if tok <= cur || a.execThinkingToken.CompareAndSwap(cur, tok) {
							break
						}
					}
					a.startCursorCompanion(dispID, overlayPt)
				}
				return tok
			}
		}
	}

	dispID, geom, _, bound := a.resolveExecutionDisplay(&uiclient.ActionVisualFeedback{})
	if !bound {
		return 0
	}
	y := math.Min(preExecThinkingTopY, math.Max(28.0, geom.LogicalSize.Height*0.14))
	if a.islandHandoff.IsActive() {
		barBottom := 104.0
		if _, anchorY, _, ok := a.islandHandoff.PeekAnchor(); ok {
			_, ih := 0, islandSheetBarHeight+islandSheetPadV
			if a.QuickInput != nil {
				_, ih = a.QuickInput.DesiredSizePeek()
			}
			barBottom = anchorY + float64(ih)
		} else if a.QuickInput != nil {
			_, ih := a.QuickInput.DesiredSizePeek()
			barBottom = 16.0 + float64(ih)
		}
		y = math.Max(148.0, barBottom+44.0)
		maxY := geom.LogicalSize.Height - 40.0
		if maxY > 48.0 && y > maxY {
			y = maxY
		}
	}
	anchor := domain.Point{X: geom.LogicalSize.Width / 2, Y: y}
	tok := a.OverlayManager.ApplyExecutionVisual(ep, dispID, &ActionFeedbackVisual{
		Phase:     "thinking",
		Target:    anchor,
		PillAlpha: 1.0,
		BadgeText: badge,
		Lang:      lang,
	})
	if tok != 0 {
		for {
			cur := a.execThinkingToken.Load()
			if tok <= cur || a.execThinkingToken.CompareAndSwap(cur, tok) {
				break
			}
		}
	}
	return tok
}

func (a *DesktopApp) clearPreExecutionThinkingVisual() {
	if a == nil || a.OverlayManager == nil {
		return
	}
	if tok := a.execThinkingToken.Swap(0); tok != 0 {
		a.OverlayManager.ClearExecutionVisualIfToken(tok)
	}
	if _, curFB, curTok := a.OverlayManager.CurrentExecutionVisual(); curFB != nil && curFB.Phase == "thinking" && curTok != 0 {
		a.OverlayManager.ClearExecutionVisualIfToken(curTok)
	}
	if !a.isExecTaskActiveOrSubmitting() {
		a.cancelCursorCompanionAsync()
	}
}

func (a *DesktopApp) clearPreExecutionThinkingVisualIfToken(tok uint64) {
	if a == nil || tok == 0 {
		return
	}
	a.execThinkingToken.CompareAndSwap(tok, 0)
	if a.OverlayManager != nil && a.OverlayManager.ClearExecutionVisualIfToken(tok) && !a.isExecTaskActiveOrSubmitting() {
		a.cancelCursorCompanionAsync()
	}
}

func (a *DesktopApp) showPreExecutionLiveBarThinking() {
	if a == nil || a.Dispatcher == nil || a.LiveBar == nil {
		return
	}
	a.cancelOrbDoneTimer()
	a.Dispatcher.Post(WindowRoleLiveBar, func() {
		if a.LiveBar == nil {
			return
		}
		stage := v078For(a.LiveBar.Lang.Get()).ThinkingLiveBarStage
		if a.LiveBar.Speaking != nil {
			a.LiveBar.Speaking.Set(false)
		}
		if a.LiveBar.Busy != nil {
			a.LiveBar.Busy.Set(true)
		}
		if a.LiveBar.OrbOverride != nil {
			a.LiveBar.OrbOverride.Set(OrbThinking)
		}
		if a.LiveBar.ExecTaskActive != nil {
			a.LiveBar.ExecTaskActive.Set(true)
		}
		if a.LiveBar.ExecTaskStage != nil {
			a.LiveBar.ExecTaskStage.Set(stage)
		}
		a.LiveBar.SetTranscript(stage)
	})
}

func (a *DesktopApp) clearPreExecutionLiveBarThinking() {
	if a == nil || a.Dispatcher == nil || a.LiveBar == nil {
		return
	}
	if a.isExecTaskActiveOrSubmitting() {
		return
	}
	a.Dispatcher.Post(WindowRoleLiveBar, func() {
		if a.LiveBar == nil || a.isExecTaskActiveOrSubmitting() {
			return
		}
		if a.LiveBar.ExecTaskActive != nil {
			a.LiveBar.ExecTaskActive.Set(false)
		}
		if a.LiveBar.ExecTaskStage != nil {
			a.LiveBar.ExecTaskStage.Set("")
		}
		if a.LiveBar.Busy != nil {
			a.LiveBar.Busy.Set(false)
		}
		stage := v078For(a.LiveBar.Lang.Get()).ThinkingLiveBarStage
		if a.LiveBar.TranscriptText != nil && a.LiveBar.TranscriptText.Get() == stage {
			a.LiveBar.SetTranscript("")
		}
	})
}

func (a *DesktopApp) postVoiceStoppedFeedback() {
	if a == nil || a.Dispatcher == nil {
		return
	}
	if a.LiveBar != nil {
		a.Dispatcher.Post(WindowRoleLiveBar, func() {
			if a.LiveBar == nil {
				return
			}
			msg := v078For(a.LiveBar.Lang.Get()).VoiceStoppedByCommand
			if a.LiveBar.ExecTaskActive != nil {
				a.LiveBar.ExecTaskActive.Set(false)
			}
			if a.LiveBar.ExecTaskStage != nil {
				a.LiveBar.ExecTaskStage.Set("")
			}
			if a.LiveBar.Busy != nil {
				a.LiveBar.Busy.Set(false)
			}
			a.LiveBar.SetTranscript(msg)
		})
	}
	if a.QuickInput != nil {
		a.Dispatcher.Post(WindowRoleQuickInput, func() {
			if a.QuickInput == nil {
				return
			}
			msg := v078For(a.QuickInput.Lang.Get()).VoiceStoppedByCommand
			if a.QuickInput.Busy != nil {
				a.QuickInput.Busy.Set(false)
			}
			if a.QuickInput.StatusHint != nil {
				a.QuickInput.StatusHint.Set(msg)
			}
		})
	}
}

func formatExecElapsedMMSS(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	sec := int(d.Seconds())
	return fmt.Sprintf("%02d:%02d", sec/60, sec%60)
}

func formatTrayExecLabel(lang Language, st uiclient.ExecTaskStatus, elapsed time.Duration) string {
	v := v078For(lang)
	switch strings.ToLower(strings.TrimSpace(st.State)) {
	case "running":
		if st.StepCount > 0 {
			if st.MaxSteps > 0 {
				return fmt.Sprintf("▶ %s %s (%d/%d)", formatExecElapsedMMSS(elapsed), v.TrayExecActing, st.StepCount, st.MaxSteps)
			}
			return fmt.Sprintf("▶ %s %s (%d)", formatExecElapsedMMSS(elapsed), v.TrayExecActing, st.StepCount)
		}
		return fmt.Sprintf("▶ %s %s", formatExecElapsedMMSS(elapsed), v.TrayExecPlanning)
	case "awaiting_approval":
		return fmt.Sprintf("▶ %s %s", formatExecElapsedMMSS(elapsed), v.TrayExecAwaiting)
	case "paused":
		if strings.TrimSpace(st.ClarifyQuestion) != "" {
			return v.TrayExecClarifyShort
		}
		return ""
	case "completed":
		return fmt.Sprintf(v.TrayExecDoneFmt, math.Max(0.1, elapsed.Seconds()))
	default:
		return ""
	}
}

func (a *DesktopApp) currentExecTaskElapsed() time.Duration {
	if a == nil {
		return 0
	}
	a.execTaskStatusMu.Lock()
	started := a.execTaskStartedAt
	a.execTaskStatusMu.Unlock()
	if started.IsZero() {
		return 0
	}
	return time.Since(started)
}

func (a *DesktopApp) beginExecTrayTimer() {
	if a == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.execTaskStatusMu.Lock()
	prevCancel := a.execTaskTickCancel
	prevTimer := a.execTaskDoneTimer
	a.execTaskDoneTimer = nil
	a.execTaskDoneClearSeq++
	a.execTaskRunning = true
	a.execTaskStartedAt = time.Now()
	a.execTaskLastStatus = uiclient.ExecTaskStatus{State: "running"}
	a.execTaskTrayLabel = formatTrayExecLabel(a.currentLangSnapshot(), a.execTaskLastStatus, 0)
	a.execTaskTickCancel = cancel
	a.execTaskStatusMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	if prevTimer != nil {
		prevTimer.Stop()
	}
	a.triggerTrayRefresh()
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.execTaskStatusMu.Lock()
				if !a.execTaskRunning {
					a.execTaskStatusMu.Unlock()
					return
				}
				elapsed := time.Since(a.execTaskStartedAt)
				st := a.execTaskLastStatus
				a.execTaskTrayLabel = formatTrayExecLabel(a.currentLangSnapshot(), st, elapsed)
				a.execTaskStatusMu.Unlock()
				a.triggerTrayRefresh()
			}
		}
	}()
}

func (a *DesktopApp) updateExecTrayStatus(st uiclient.ExecTaskStatus) {
	if a == nil {
		return
	}
	a.execTaskStatusMu.Lock()
	if !a.execTaskRunning {
		a.execTaskStatusMu.Unlock()
		return
	}
	a.execTaskLastStatus = st
	elapsed := time.Since(a.execTaskStartedAt)
	a.execTaskTrayLabel = formatTrayExecLabel(a.currentLangSnapshot(), st, elapsed)
	a.execTaskStatusMu.Unlock()
	a.triggerTrayRefresh()
}

func (a *DesktopApp) endExecTrayTimer(finalLabel string, holdClear bool) {
	if a == nil {
		return
	}
	a.execTaskStatusMu.Lock()
	prevCancel := a.execTaskTickCancel
	a.execTaskTickCancel = nil
	prevTimer := a.execTaskDoneTimer
	a.execTaskDoneTimer = nil
	a.execTaskDoneClearSeq++
	mySeq := a.execTaskDoneClearSeq
	a.execTaskRunning = false
	a.execTaskTrayLabel = strings.TrimSpace(finalLabel)
	if holdClear && a.execTaskTrayLabel != "" {
		a.execTaskDoneTimer = time.AfterFunc(execTrayDoneHoldDuration, func() {
			a.execTaskStatusMu.Lock()
			if a.execTaskDoneClearSeq == mySeq && !a.execTaskRunning {
				a.execTaskTrayLabel = ""
				a.execTaskDoneTimer = nil
			}
			a.execTaskStatusMu.Unlock()
			a.triggerTrayRefresh()
		})
	}
	a.execTaskStatusMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	if prevTimer != nil {
		prevTimer.Stop()
	}
	a.triggerTrayRefresh()
}

func (a *DesktopApp) stopExecTrayTimer(finalLabel string) {
	a.endExecTrayTimer(finalLabel, false)
}

func (a *DesktopApp) handleTextOnlyVoiceFallback() {
	if a == nil {
		return
	}
	if a.Dispatcher != nil && a.QuickInput != nil {
		a.Dispatcher.Post(WindowRoleQuickInput, func() {
			if a.QuickInput == nil {
				return
			}
			v := v078For(a.QuickInput.Lang.Get())
			if a.QuickInput.ErrorText != nil {
				a.QuickInput.ErrorText.Set("")
			}
			if a.QuickInput.StatusHint != nil {
				a.QuickInput.StatusHint.Set(v.LocalVoiceFallbackHint)
			}
			if a.QuickInput.ActionHintLabel != nil {
				a.QuickInput.ActionHintLabel.Set(v.LocalVoiceFallbackBtn)
			}
		})
	}
	if fn, ok := a.onOpenLocalVoiceFallbackFunc.Load().(func()); ok && fn != nil {
		fn()
	}
}

func shouldRunSystemFluidCursor(cfg config.Config, goos string) bool {
	if !cfg.UI.EffectiveExperimentalSystemFluidCursor(goos) {
		return false
	}
	effMotion := resolveEffectiveActionMotion(cfg.UI.EffectiveActionFeedbackMotion(), cfg.UI.ReduceMotion)
	return effMotion == "full" && !cfg.UI.ReduceMotion
}

func (a *DesktopApp) syncSystemFluidCursor() {
	if a == nil || a.Core == nil || a.OverlayManager == nil {
		return
	}
	cfg := a.Core.Config()
	preset := cfg.UI.EffectiveSystemFluidCursorPreset()
	if !shouldRunSystemFluidCursor(cfg, runtime.GOOS) {
		a.stopSystemFluidCursor()
		return
	}
	obs, ok := a.Core.observer.(*observe.Observer)
	if !ok || obs == nil {
		a.stopSystemFluidCursor()
		return
	}
	a.systemFluidMu.Lock()
	if a.systemFluidCtrl != nil {
		a.systemFluidCtrl.SetPreset(preset)
		a.systemFluidMu.Unlock()
		return
	}
	var lastSampleMu sync.Mutex
	var lastSampleDispID string
	ctrl := NewSystemFluidCursorController(SystemFluidCursorOptions{
		Overlay: a.OverlayManager,
		Preset:  preset,
		Sampler: func() (domain.Point, bool, string, bool, bool) {
			s, ok := obs.SampleSystemCursor()
			if !ok {
				return domain.Point{}, false, "", true, false
			}
			yield := s.YieldToNative || a.isExecTaskActiveOrSubmitting()
			if yield || !s.Visible || !s.Position.Valid() {
				return domain.Point{}, s.Visible, s.Shape, yield, true
			}
			id, geom, meta, bound := a.resolveExecutionDisplay(&uiclient.ActionVisualFeedback{
				TargetX: s.Position.X,
				TargetY: s.Position.Y,
			})
			lastSampleMu.Lock()
			if bound {
				lastSampleDispID = id
			} else {
				lastSampleDispID = ""
			}
			lastSampleMu.Unlock()
			if !bound {
				return s.Position, s.Visible, s.Shape, false, true
			}
			return projectDesktopPointToOverlay(s.Position, geom, meta, runtime.GOOS), s.Visible, s.Shape, false, true
		},
		DisplayIDFn: func(overlayPt domain.Point) string {
			lastSampleMu.Lock()
			id := lastSampleDispID
			lastSampleMu.Unlock()
			if id != "" {
				return id
			}
			resolvedID, _, _, bound := a.resolveExecutionDisplay(&uiclient.ActionVisualFeedback{
				TargetX: overlayPt.X,
				TargetY: overlayPt.Y,
			})
			if bound {
				return resolvedID
			}
			return ""
		},
	})
	a.systemFluidCtrl = ctrl
	ctrl.Start()
	a.systemFluidMu.Unlock()
}

func (a *DesktopApp) stopSystemFluidCursor() {
	if a == nil {
		return
	}
	a.systemFluidMu.Lock()
	ctrl := a.systemFluidCtrl
	a.systemFluidCtrl = nil
	a.systemFluidMu.Unlock()
	if ctrl != nil {
		ctrl.Stop()
	}
}

func takeoverToastAnchor(geom tutor.OverlayGeometry) domain.Point {
	y := math.Min(takeoverToastTopY, math.Max(16.0, geom.LogicalSize.Height*0.14))
	return domain.Point{X: geom.LogicalSize.Width / 2, Y: y}
}

func isASCIIAlnumRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

func mergeUserTranscriptChunk(prev, next string) string {
	p := strings.TrimSpace(prev)
	n := strings.TrimSpace(next)
	if p == "" {
		return n
	}
	if n == "" || n == p || strings.HasSuffix(p, n) {
		return p
	}
	if strings.HasPrefix(n, p) {
		return n
	}
	if strings.HasPrefix(p, n) {
		return p
	}
	pr := []rune(p)
	nr := []rune(n)
	maxOv := min(len(pr), len(nr))
	for k := maxOv; k >= 3; k-- {
		match := true
		for i := 0; i < k; i++ {
			if pr[len(pr)-k+i] != nr[i] {
				match = false
				break
			}
		}
		if match {
			return p + string(nr[k:])
		}
	}
	last := pr[len(pr)-1]
	first := nr[0]
	if unicode.IsSpace(last) || unicode.IsSpace(first) {
		return p + n
	}
	if last <= unicode.MaxASCII && first <= unicode.MaxASCII &&
		(isASCIIAlnumRune(last) || strings.ContainsRune(",.;:!?", last)) &&
		isASCIIAlnumRune(first) {
		return p + " " + n
	}
	return p + n
}

func (a *DesktopApp) handleUserTranscript(ep uint64, turnID, text string) {
	a.setVoiceTranscribing(false)
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return
	}
	analysis := speech.AnalyzeVoiceUtterance(trimmed)
	// Feature 1: Wait-free standalone stop command ("停"/"停止"/"stop") runs FIRST
	// so users can stop speech or execution immediately (<15ms).
	if analysis.IsStandaloneStop || isVoiceEmergencyStopCommand(trimmed) {
		if a.Core != nil {
			a.Core.EvaluateUserUtterance(trimmed, true, tutor.MomentBothSpeaking)
		}
		if a.isExecTaskActiveOrSubmitting() || a.hasPendingRealtimeVoiceExec() || a.hasBrokerClient() {
			a.cancelPendingRealtimeVoiceExec()
			a.clearLastSubmittedDraftAndUI()
			a.clearPendingClarification()
			a.propagateEmergencyStop("voice_stop_command")
			a.cancelControlledExecTaskByVoice()
			if a.Core != nil {
				a.Core.InterruptReply(control.StopSourceNewPTT, "voice_stop_command")
			}
			a.turnBusy.Store(false)
			a.resetLiveBarOrb()
			a.postVoiceStoppedFeedback()
			a.triggerTrayRefresh()
			return
		}
		return
	}
	// Short backchannel ("嗯"/"好的"/"ok") ducks and resumes without killing active reply or task.
	if analysis.IsShortBackchannel && (a.turnBusy.Load() || a.isExecTaskActiveOrSubmitting()) {
		if a.Core != nil {
			a.Core.EvaluateUserUtterance(trimmed, true, tutor.MomentBothSpeaking)
		}
		return
	}
	// Mid-flight revision updates the active task goal. Verified steps remain in the same engine run.
	if analysis.HasRevisionCue && (a.turnBusy.Load() || a.isExecTaskActiveOrSubmitting()) {
		if a.Core != nil {
			a.Core.EvaluateUserUtterance(trimmed, true, tutor.MomentBothSpeaking)
		}
		if a.isExecTaskActiveOrSubmitting() && a.isExecModeActive() {
			revised := strings.TrimSpace(analysis.RevisedInstruction)
			if revised == "" {
				revised = trimmed
			}
			a.queueControlledExecGoalRevision(revised)
		}
		return
	}
	if !a.isExecModeActive() {
		return
	}
	if resolved, handledLocal, hint := a.resolveFollowUpOrBadgePrompt(trimmed); handledLocal {
		if hint != "" && a.Dispatcher != nil && a.QuickInput != nil {
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				if a.QuickInput != nil && a.QuickInput.StatusHint != nil {
					a.QuickInput.StatusHint.Set(hint)
				}
			})
		}
		return
	} else {
		trimmed = resolved
	}
	isStandalone := a.Core != nil && a.Core.IsStandaloneSTTSession()
	isBatchFinal := a.Core != nil && a.Core.IsBatchFinalUserTranscriptSession()
	if isStandalone || isBatchFinal {
		if a.isExecTaskActiveOrSubmitting() && a.isExecModeActive() {
			a.queueControlledExecGoalRevision(trimmed)
			return
		}
		voiceCancelGen := a.currentExecVoiceCancelGen()
		if isStandalone {
			if !a.turnBusy.CompareAndSwap(false, true) {
				if a.Logger != nil {
					a.Logger.Debug("ignoring standalone STT transcript while turn is busy", "epoch", ep)
				}
				return
			}
		} else {
			if _, active := a.Core.ActivePolicy(); active {
				a.Core.InterruptReply(control.StopSourceNewPTT, "controlled_exec_voice_routing")
			}
			a.turnBusy.Store(true)
		}
		prompt, _ := a.consumeClarifyResumePrompt(trimmed)
		a.clearLastSubmittedDraftAndUI()
		promptTok := a.showPreExecutionThinkingVisual(prompt)
		a.showPreExecutionLiveBarThinking()
		a.triggerTrayRefresh()
		go func(promptText string, cancelGen uint64, thinkTok uint64) {
			guard := func() bool {
				return a.isExecModeActive() && a.currentExecVoiceCancelGen() == cancelGen
			}
			if _, err := a.submitControlledExecTaskWithGuard(context.Background(), promptText, guard); err != nil {
				if !errors.Is(err, errExecTaskBusy) && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrThirdPartyAIConsentRequired) {
					a.turnBusy.Store(false)
					a.resetLiveBarOrb()
					a.clearPreExecutionThinkingVisualIfToken(thinkTok)
					a.clearPreExecutionLiveBarThinking()
					appLog := a.Logger
					a.triggerTrayRefresh()
					if appLog != nil {
						appLog.Warn("controlled execution task from final voice transcript rejected", "epoch", ep, "err", err)
					}
					return
				}
				if errors.Is(err, context.Canceled) {
					a.turnBusy.Store(false)
					a.resetLiveBarOrb()
					a.clearPreExecutionThinkingVisualIfToken(thinkTok)
					a.clearPreExecutionLiveBarThinking()
					a.triggerTrayRefresh()
					return
				}
				if a.Logger != nil {
					a.Logger.Warn("controlled execution task from final voice transcript rejected", "epoch", ep, "err", err)
				}
			}
		}(prompt, voiceCancelGen, promptTok)
		return
	}
	a.queueRealtimeVoiceExecTranscript(ep, turnID, trimmed)
}

func (a *DesktopApp) queueControlledExecGoalRevision(revised string) {
	if a == nil || strings.TrimSpace(revised) == "" || !a.isExecModeActive() {
		return
	}
	a.execTaskMu.Lock()
	prevGoal := strings.TrimSpace(a.execTaskLastPrompt)
	prevSummaries := slices.Clone(a.execTaskStepSummaries)
	prevJobID := strings.TrimSpace(a.execTaskJobID)
	a.execTaskMu.Unlock()
	mergedGoal := strings.TrimSpace(revised)
	if prevGoal != "" {
		mergedGoal = speech.MergeRevisedGoal(prevGoal, mergedGoal, prevSummaries)
	}
	go a.steerControlledExecTask(mergedGoal, prevJobID, prevSummaries)
}

func (a *DesktopApp) steerControlledExecTask(mergedGoal, prevJobID string, prevSummaries []string) {
	if a == nil || strings.TrimSpace(mergedGoal) == "" || !a.isExecModeActive() {
		return
	}
	client := a.activeExecTaskClient()
	if client == nil {
		return
	}
	steerer, ok := client.(interface {
		SteerExecTask(context.Context, string, string) (uiclient.ExecTaskStatus, error)
	})
	if !ok {
		return
	}
	steerCtx, steerCancel := context.WithTimeout(context.Background(), 5*time.Second)
	st, err := steerer.SteerExecTask(steerCtx, strings.TrimSpace(prevJobID), mergedGoal)
	steerCancel()
	if err != nil {
		if a.Logger != nil && !errors.Is(err, context.Canceled) {
			a.Logger.Warn("send live controlled execution goal update failed", "err", err)
		}
		return
	}
	a.execTaskMu.Lock()
	if a.execTaskJobID == "" || strings.TrimSpace(prevJobID) == "" || a.execTaskJobID == strings.TrimSpace(prevJobID) {
		a.execTaskLastPrompt = mergedGoal
		if len(prevSummaries) > 0 && len(a.execTaskStepSummaries) == 0 {
			a.execTaskStepSummaries = slices.Clone(prevSummaries)
		}
	}
	a.execTaskMu.Unlock()
	if a.Logger != nil {
		a.Logger.Info("live controlled execution goal updated", "job_id", st.JobID, "prompt_bytes", len(mergedGoal))
	}
	if a.Dispatcher != nil {
		hint := v0710Label(a.currentLangSnapshot(), "voice_revision_queued")
		if a.LiveBar != nil {
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				if a.LiveBar != nil {
					a.LiveBar.SetTranscript(hint)
				}
			})
		}
		if a.QuickInput != nil {
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				if a.QuickInput != nil && a.QuickInput.StatusHint != nil {
					a.QuickInput.StatusHint.Set(hint)
				}
			})
		}
	}
}

func (a *DesktopApp) queueRealtimeVoiceExecTranscript(ep uint64, turnID, trimmed string) {
	if a == nil || trimmed == "" || !a.isExecModeActive() {
		return
	}
	var (
		flushPrompt        string
		flushEpoch         uint64
		flushCancelGen     uint64
		flushVoiceTok      uint64
		discardVoiceTok    uint64
		shouldShowThinking bool
	)
	a.execVoiceMu.Lock()
	if ep < a.execVoiceEpoch {
		a.execVoiceMu.Unlock()
		return
	}
	if ep > a.execVoiceEpoch {
		discardVoiceTok = a.execVoiceThinkingToken
		a.execVoiceThinkingToken = 0
		a.execVoiceText = ""
		a.execVoiceEpoch = ep
		a.execVoiceTurnID = turnID
	} else if turnID != "" && a.execVoiceTurnID != "" && turnID != a.execVoiceTurnID {
		// Codex P2-1: Flush the prior non-empty turn immediately instead of silently dropping it.
		if prev := strings.TrimSpace(a.execVoiceText); prev != "" {
			flushPrompt = prev
			flushEpoch = a.execVoiceEpoch
			flushCancelGen = a.execVoiceCancelGen
			flushVoiceTok = a.execVoiceThinkingToken
		} else {
			discardVoiceTok = a.execVoiceThinkingToken
		}
		a.execVoiceThinkingToken = 0
		a.execVoiceText = ""
		a.execVoiceTurnID = turnID
	} else if a.execVoiceTurnID == "" && turnID != "" {
		a.execVoiceTurnID = turnID
	}
	wasEmpty := strings.TrimSpace(a.execVoiceText) == ""
	a.execVoiceText = mergeUserTranscriptChunk(a.execVoiceText, trimmed)
	if wasEmpty {
		shouldShowThinking = true
	}
	a.execVoiceGen++
	gen := a.execVoiceGen
	epoch := a.execVoiceEpoch
	cancelGen := a.execVoiceCancelGen
	delay := a.execVoiceSettleDelay
	if delay <= 0 {
		delay = defaultExecVoiceSettleDelay
	}
	prevTimer := a.execVoiceTimer
	a.execVoiceTimer = time.AfterFunc(delay, func() {
		a.flushRealtimeVoiceExecTask(gen, epoch, cancelGen)
	})
	a.execVoiceMu.Unlock()
	if prevTimer != nil {
		prevTimer.Stop()
	}
	if shouldShowThinking {
		if !a.isExecTaskActiveOrSubmitting() {
			tok := a.showPreExecutionThinkingVisual(trimmed)
			stillPending := false
			a.execVoiceMu.Lock()
			if a.execVoiceGen == gen && a.execVoiceCancelGen == cancelGen && a.execVoiceEpoch == epoch && strings.TrimSpace(a.execVoiceText) != "" {
				a.execVoiceThinkingToken = tok
				stillPending = true
			}
			a.execVoiceMu.Unlock()
			if stillPending {
				a.showPreExecutionLiveBarThinking()
			} else {
				a.clearPreExecutionThinkingVisualIfToken(tok)
			}
			if discardVoiceTok != 0 && tok == 0 {
				a.clearPreExecutionThinkingVisualIfToken(discardVoiceTok)
			}
		} else if discardVoiceTok != 0 {
			a.clearPreExecutionThinkingVisualIfToken(discardVoiceTok)
		}
	} else if discardVoiceTok != 0 {
		a.clearPreExecutionThinkingVisualIfToken(discardVoiceTok)
	}
	if flushPrompt != "" {
		go a.dispatchRealtimeVoicePrompt(flushPrompt, flushEpoch, flushCancelGen, flushVoiceTok)
	}
}

func (a *DesktopApp) cancelPendingRealtimeVoiceExec() {
	if a == nil {
		return
	}
	a.execVoiceMu.Lock()
	a.execVoiceGen++
	a.execVoiceCancelGen++
	a.execVoiceText = ""
	a.execVoiceTurnID = ""
	voiceTok := a.execVoiceThinkingToken
	a.execVoiceThinkingToken = 0
	prevTimer := a.execVoiceTimer
	a.execVoiceTimer = nil
	a.execVoiceMu.Unlock()
	if prevTimer != nil {
		prevTimer.Stop()
	}
	a.clearPreExecutionThinkingVisualIfToken(voiceTok)
	a.clearPreExecutionLiveBarThinking()
}

func (a *DesktopApp) flushRealtimeVoiceExecTask(gen, epoch, cancelGen uint64) {
	a.execVoiceMu.Lock()
	if gen != a.execVoiceGen || cancelGen != a.execVoiceCancelGen {
		a.execVoiceMu.Unlock()
		return
	}
	prompt := strings.TrimSpace(a.execVoiceText)
	voiceTok := a.execVoiceThinkingToken
	a.execVoiceThinkingToken = 0
	a.execVoiceText = ""
	a.execVoiceTurnID = ""
	a.execVoiceTimer = nil
	a.execVoiceMu.Unlock()

	a.dispatchRealtimeVoicePrompt(prompt, epoch, cancelGen, voiceTok)
}

func (a *DesktopApp) dispatchRealtimeVoicePrompt(prompt string, epoch, cancelGen, voiceTok uint64) {
	if prompt == "" || !a.isExecModeActive() || a.currentExecVoiceCancelGen() != cancelGen {
		a.clearPreExecutionThinkingVisualIfToken(voiceTok)
		a.clearPreExecutionLiveBarThinking()
		return
	}
	if a.isExecTaskActiveOrSubmitting() {
		a.queueControlledExecGoalRevision(prompt)
		a.clearPreExecutionThinkingVisualIfToken(voiceTok)
		a.clearPreExecutionLiveBarThinking()
		return
	}
	if a.Core != nil && (a.Core.IsStandaloneSTTSession() || a.Core.IsBatchFinalUserTranscriptSession()) {
		a.clearPreExecutionThinkingVisualIfToken(voiceTok)
		a.clearPreExecutionLiveBarThinking()
		return
	}
	if epoch > 0 && a.Epochs != nil && a.Epochs.Current() > epoch {
		a.clearPreExecutionThinkingVisualIfToken(voiceTok)
		a.clearPreExecutionLiveBarThinking()
		return
	}
	if a.Core != nil {
		if _, active := a.Core.ActivePolicy(); active {
			a.Core.InterruptReply(control.StopSourceNewPTT, "controlled_exec_voice_routing")
		}
	}
	finalPrompt, _ := a.consumeClarifyResumePrompt(prompt)
	if resolved, handledLocal, hint := a.resolveFollowUpOrBadgePrompt(finalPrompt); handledLocal {
		a.clearPreExecutionThinkingVisualIfToken(voiceTok)
		a.clearPreExecutionLiveBarThinking()
		if hint != "" && a.Dispatcher != nil && a.QuickInput != nil {
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				if a.QuickInput != nil && a.QuickInput.StatusHint != nil {
					a.QuickInput.StatusHint.Set(hint)
				}
			})
		}
		return
	} else {
		finalPrompt = resolved
	}
	a.clearLastSubmittedDraftAndUI()
	a.turnBusy.Store(true)
	dispatchTok := a.showPreExecutionThinkingVisual(finalPrompt)
	a.showPreExecutionLiveBarThinking()
	a.triggerTrayRefresh()
	go func(promptText string, taskEpoch uint64, guardCancelGen uint64, thinkTok uint64) {
		guard := func() bool {
			return a.isExecModeActive() && a.currentExecVoiceCancelGen() == guardCancelGen
		}
		if _, err := a.submitControlledExecTaskWithGuard(context.Background(), promptText, guard); err != nil {
			if !errors.Is(err, errExecTaskBusy) && !errors.Is(err, ErrThirdPartyAIConsentRequired) {
				a.turnBusy.Store(false)
				a.resetLiveBarOrb()
				a.clearPreExecutionThinkingVisualIfToken(thinkTok)
				a.clearPreExecutionLiveBarThinking()
				a.triggerTrayRefresh()
			}
			if a.Logger != nil && !errors.Is(err, context.Canceled) {
				a.Logger.Warn("controlled execution task from realtime voice rejected", "epoch", taskEpoch, "err", err)
			}
		}
	}(finalPrompt, epoch, cancelGen, dispatchTok)
}

func (a *DesktopApp) scheduleExecutionVisualTerminalTTL(ctx context.Context, clearGen uint64, phase string, token uint64) {
	ttl := executionVisualTerminalTTL(phase)
	if ttl <= 0 || token == 0 {
		return
	}
	tok := token
	timer := time.AfterFunc(ttl, func() {
		if ctx.Err() != nil {
			return
		}
		a.execVisualMu.Lock()
		stillCurrent := a.execVisualClearGen == clearGen
		if stillCurrent {
			a.execVisualClearTimer = nil
		}
		a.execVisualMu.Unlock()
		if stillCurrent && a.OverlayManager != nil {
			a.OverlayManager.ClearExecutionVisualIfToken(tok)
		}
	})
	a.execVisualMu.Lock()
	if a.execVisualClearGen == clearGen && ctx.Err() == nil {
		a.execVisualClearTimer = timer
	} else {
		timer.Stop()
	}
	a.execVisualMu.Unlock()
}

func (a *DesktopApp) applyExecutionVisualStatus(ctx context.Context, st uiclient.BrokerStatus) bool {
	if ctx.Err() != nil {
		return false
	}
	a.brokerMonitorHealthy.Store(st.MonitorHealthy)
	a.brokerLockdownMode.Store(st.LockdownModeEnabled)
	a.applyWindowLockState(st.WindowLockEnabled, st.LockedAppLabel)
	if a.OverlayManager == nil {
		return false
	}
	av := st.ActionVisual
	if av == nil || av.Seq == 0 || av.Epoch == 0 {
		return false
	}
	a.execVisualMu.Lock()
	if av.Epoch < a.execVisualBrokerEpoch {
		a.execVisualMu.Unlock()
		return false
	}
	if av.Epoch > a.execVisualBrokerEpoch {
		a.execVisualBrokerEpoch = av.Epoch
		a.execVisualSeq = 0
		a.execVisualLastExecEp = 0
		a.execVisualLastExecSeq = 0
		a.execVisualLastExecKind = ""
		a.execVisualLastExecPt = domain.Point{}
	}
	if av.Seq <= a.execVisualSeq {
		a.execVisualMu.Unlock()
		return false
	}
	a.execVisualSeq = av.Seq
	prevTimer := a.execVisualClearTimer
	a.execVisualClearTimer = nil
	prevSynth := a.execVisualSynthTimer
	a.execVisualSynthTimer = nil
	a.execVisualClearGen++
	clearGen := a.execVisualClearGen

	sawMatchingExec := a.execVisualLastExecEp == av.Epoch &&
		a.execVisualLastExecSeq > 0 &&
		av.Seq == a.execVisualLastExecSeq+1 &&
		a.execVisualLastExecKind == av.ActionKind &&
		math.Hypot(av.TargetX-a.execVisualLastExecPt.X, av.TargetY-a.execVisualLastExecPt.Y) <= cursorCompanionActionSameDistPx
	if av.Phase == "executing" {
		a.execVisualLastExecEp = av.Epoch
		a.execVisualLastExecSeq = av.Seq
		a.execVisualLastExecKind = av.ActionKind
		a.execVisualLastExecPt = domain.Point{X: av.TargetX, Y: av.TargetY}
	}
	a.execVisualMu.Unlock()
	if prevTimer != nil {
		prevTimer.Stop()
	}
	if prevSynth != nil {
		prevSynth.Stop()
	}
	if av.Phase == "idle" {
		a.cancelCursorCompanionAsync()
		a.OverlayManager.ClearExecutionVisual()
		return true
	}
	if av.Phase == "executing" {
		switch av.ActionKind {
		case "click", "double_click", "right_click", "drag":
			if fn, ok := a.onBarDodgeClickFunc.Load().(func(float64, float64)); ok && fn != nil {
				fn(av.TargetX, av.TargetY)
			}
		}
	}

	hasConcreteTarget := av.TargetX != 0 || av.TargetY != 0 || (av.TargetRect != nil && av.TargetRect.Valid())
	targetDispID, geom, meta, bound := a.resolveExecutionDisplay(av)
	var (
		fromPt       domain.Point
		targetPt     domain.Point
		targetRect   *domain.Rect
		cursorFollow bool
		livePt       domain.Point
		hasLivePt    bool
	)
	if av.Phase != "takeover" && av.Phase != "denied" {
		livePt, hasLivePt = a.sampleLiveCursorPoint()
	}
	if !hasConcreteTarget && av.Phase != "takeover" && av.Phase != "denied" && hasLivePt && a.companionMotionMode() != "off" {
		if dispID, g, m, okDisp := a.resolveLogicalDisplayForPoint(livePt); okDisp {
			targetDispID = dispID
			geom = g
			meta = m
			bound = true
			targetPt = projectLogicalPointToOverlay(livePt, g, m)
			cursorFollow = true
		}
	}
	if bound && !cursorFollow {
		if av.TargetRect != nil && av.TargetRect.Valid() {
			r := projectDesktopRectToOverlay(*av.TargetRect, geom, meta, runtime.GOOS)
			if r.Valid() {
				targetRect = &r
			}
		}
		if av.ActionKind == "drag" || av.FromX != 0 || av.FromY != 0 {
			fromPt = projectDesktopPointToOverlay(domain.Point{X: av.FromX, Y: av.FromY}, geom, meta, runtime.GOOS)
		}
		switch {
		case av.Phase == "takeover" && av.TargetX == 0 && av.TargetY == 0:
			targetPt = takeoverToastAnchor(geom)
		case av.TargetX == 0 && av.TargetY == 0 && targetRect != nil:
			targetPt = domain.Point{X: targetRect.X + targetRect.Width/2, Y: targetRect.Y + targetRect.Height/2}
		case av.TargetX == 0 && av.TargetY == 0:
			targetPt = domain.Point{X: geom.LogicalSize.Width / 2, Y: geom.LogicalSize.Height / 2}
		default:
			targetPt = projectDesktopPointToOverlay(domain.Point{X: av.TargetX, Y: av.TargetY}, geom, meta, runtime.GOOS)
		}
	}

	// Show the proposed action target directly. Starting this marker from the user's live
	// cursor made it look like the AI cursor was lagging behind or following the user.
	var glideOrigin *domain.Point

	lang := a.currentLangSnapshot()
	fb := &ActionFeedbackVisual{
		Phase:        av.Phase,
		ActionKind:   av.ActionKind,
		From:         fromPt,
		Target:       targetPt,
		TargetRect:   targetRect,
		Progress:     1.0,
		PillAlpha:    1.0,
		BadgeText:    localizeActionVisualBadge(lang, av),
		Lang:         lang,
		GlideOrigin:  glideOrigin,
		CursorFollow: cursorFollow,
		DisableGlide: hasLivePt && hasConcreteTarget && isPointerActionKind(av.ActionKind),
	}
	if cursorFollow {
		fb.Trail = []domain.Point{targetPt}
		token := a.OverlayManager.UpdateCursorFollowFrame(av.Epoch, 0, targetDispID, fb)
		a.execVisualMu.Lock()
		stale := a.execVisualClearGen != clearGen || ctx.Err() != nil
		a.execVisualMu.Unlock()
		if stale {
			if token != 0 {
				a.OverlayManager.ClearExecutionVisualIfToken(token)
			}
			return false
		}
		if token != 0 {
			a.startCursorCompanion(targetDispID, targetPt)
		}
		a.scheduleExecutionVisualTerminalTTL(ctx, clearGen, av.Phase, token)
		return token != 0
	}

	// Fast <5ms pointer action synthesis (e.g. macOS AXPress clicks finishing between 28ms polls):
	// play a brief 200ms "executing" comet-glide + click-pulse before transitioning to "completed".
	if av.Phase == "completed" && !sawMatchingExec && isPointerActionKind(av.ActionKind) && hasConcreteTarget && bound && a.companionMotionMode() != "off" {
		execAV := *av
		execAV.Phase = "executing"
		execFB := cloneActionFeedback(fb)
		execFB.Phase = "executing"
		execFB.Progress = 0
		execFB.PillAlpha = 1.0
		execFB.BadgeText = localizeActionVisualBadge(lang, &execAV)
		a.noteCursorCompanionTargetHold(fastActionTargetHold)
		execTok := a.OverlayManager.ApplyExecutionVisual(av.Epoch, targetDispID, execFB)
		a.execVisualMu.Lock()
		stale := a.execVisualClearGen != clearGen || ctx.Err() != nil
		a.execVisualMu.Unlock()
		if stale {
			if execTok != 0 {
				a.OverlayManager.ClearExecutionVisualIfToken(execTok)
			}
			return false
		}
		if a.hasLiveCursorSource() {
			a.startCursorCompanion(targetDispID, domain.Point{})
		}
		compFB := cloneActionFeedback(fb)
		synthTimer := time.AfterFunc(fastActionSynthExecutingHold, func() {
			if ctx.Err() != nil {
				return
			}
			a.execVisualMu.Lock()
			stillCurrent := a.execVisualClearGen == clearGen
			if stillCurrent {
				a.execVisualSynthTimer = nil
			}
			a.execVisualMu.Unlock()
			if !stillCurrent || a.OverlayManager == nil {
				return
			}
			compTok := a.OverlayManager.ApplyExecutionVisual(av.Epoch, targetDispID, compFB)
			if compTok == 0 {
				return
			}
			a.execVisualMu.Lock()
			stillCurrent = a.execVisualClearGen == clearGen && ctx.Err() == nil
			a.execVisualMu.Unlock()
			if !stillCurrent {
				a.OverlayManager.ClearExecutionVisualIfToken(compTok)
				return
			}
			a.scheduleExecutionVisualTerminalTTL(ctx, clearGen, av.Phase, compTok)
		})
		a.execVisualMu.Lock()
		if a.execVisualClearGen == clearGen && ctx.Err() == nil {
			a.execVisualSynthTimer = synthTimer
		} else {
			synthTimer.Stop()
		}
		a.execVisualMu.Unlock()
		return execTok != 0
	}

	if av.Phase == "executing" && isPointerActionKind(av.ActionKind) && hasConcreteTarget {
		a.noteCursorCompanionTargetHold(pointerActionTargetHold)
	}
	token := a.OverlayManager.ApplyExecutionVisual(av.Epoch, targetDispID, fb)
	a.execVisualMu.Lock()
	stale := a.execVisualClearGen != clearGen || ctx.Err() != nil
	a.execVisualMu.Unlock()
	if stale {
		if token != 0 {
			a.OverlayManager.ClearExecutionVisualIfToken(token)
		}
		return false
	}
	if a.hasLiveCursorSource() && a.companionMotionMode() != "off" && (av.Phase == "executing" || av.Phase == "thinking") {
		a.startCursorCompanion(targetDispID, domain.Point{})
	}
	a.scheduleExecutionVisualTerminalTTL(ctx, clearGen, av.Phase, token)
	return true
}

func (a *DesktopApp) propagateEmergencyStop(detail string) {
	a.cancelPendingRealtimeVoiceExec()
	a.clearPendingClarification()
	a.clearPendingConsentExec()
	// Synchronously bump clearGen, reset seq, cancel pending TTL/synth timers, stop companion,
	// and clear overlay at 0ms — WITHOUT stopping the poller while brokerClient remains connected.
	a.execVisualMu.Lock()
	a.execVisualClearGen++
	a.execVisualSeq = 0
	a.execVisualLastExecEp = 0
	a.execVisualLastExecSeq = 0
	a.execVisualLastExecKind = ""
	a.execVisualLastExecPt = domain.Point{}
	prevTimer := a.execVisualClearTimer
	a.execVisualClearTimer = nil
	prevSynth := a.execVisualSynthTimer
	a.execVisualSynthTimer = nil
	a.execVisualMu.Unlock()
	if prevTimer != nil {
		prevTimer.Stop()
	}
	if prevSynth != nil {
		prevSynth.Stop()
	}
	a.cancelCursorCompanionAsync()
	if a.OverlayManager != nil {
		a.OverlayManager.ClearExecutionVisual()
	}
	a.ipcMu.Lock()
	bc := a.brokerClient
	lc := a.launcherClient
	a.ipcMu.Unlock()
	override := a.execTaskClientOverride
	if bc == nil && lc == nil && override == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		confirmed := false
		if bc != nil {
			res, err := bc.EmergencyStop(ctx, domain.RevokeEscTerminate, detail)
			if err == nil && res.CleanupErr == "" {
				confirmed = true
			} else {
				a.Logger.Warn("broker direct emergency stop failed; falling back to launcher", "err", err, "cleanup_err", res.CleanupErr)
			}
		}
		// Codex P2-01: Fall back to launcher emergency stop channel whenever direct broker call fails!
		if !confirmed && lc != nil {
			if _, err := lc.EmergencyStop(ctx); err == nil {
				confirmed = true
			} else {
				a.Logger.Warn("launcher fallback emergency stop failed", "err", err)
			}
		} else if !confirmed && override != nil {
			if _, err := override.EmergencyStop(ctx); err == nil {
				confirmed = true
			} else if a.Logger != nil {
				a.Logger.Warn("test exec client emergency stop failed", "err", err)
			}
		}
		if !confirmed {
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				a.LiveBar.ExecStatusHint.Set(copyFor(a.LiveBar.Lang.Get()).ExecErrEmergencyStop)
			})
		}
	}()
}

// classifyExecPermTarget translates structured broker/launcher exit tokens or errors
// into the normalized macOS execution permission banner target.
func classifyExecPermTarget(errOrCode string) string {
	msg := strings.ToLower(strings.TrimSpace(errOrCode))
	hasAccess := strings.Contains(msg, "macos_accessibility_required")
	hasInput := strings.Contains(msg, "macos_input_monitoring_required")
	switch {
	case hasAccess && hasInput:
		return "both"
	case hasAccess:
		return "accessibility"
	case hasInput:
		return "input_monitoring"
	case strings.Contains(msg, "os_execution_permission_required"):
		return "both"
	default:
		return ""
	}
}

// formatExecEnableError translates secret-free structured broker/launcher exit tokens into
// actionable bilingual instructions for the user (Audit P0-9).
func formatExecEnableError(lang Language, err error) string {
	c := copyFor(lang)
	if err == nil {
		return c.ExecErrGeneric
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "macos_input_monitoring_required"):
		return c.ExecErrInputMonitoring
	case strings.Contains(msg, "macos_accessibility_required"):
		return c.ExecErrAccessibility
	case strings.Contains(msg, "os_execution_permission_required"):
		return c.ExecErrOSPermissions
	case strings.Contains(msg, "store_locked"):
		return c.ExecErrStoreLocked
	case strings.Contains(msg, "unsafe_db_path"):
		return c.ExecErrUnsafeDBPath
	default:
		return c.ExecErrGeneric
	}
}

// relaunchArgs preserves user flags compatible with BOTH dive-launcher and dive across macOS TCC relaunches,
// intentionally omitting stale single-use launcher IPC tickets and dive-only debug flags (Audit P1-2).
func (a *DesktopApp) relaunchArgs() []string {
	args := []string{"-after-tcc-restart"}
	if a.opts.LangExplicit && a.opts.Lang != "" {
		args = append(args, "-lang", string(a.opts.Lang))
	}
	if strings.TrimSpace(a.opts.ConfigPath) != "" {
		args = append(args, "-config", a.opts.ConfigPath)
	}
	if strings.TrimSpace(a.opts.ProviderOverride) != "" {
		args = append(args, "-provider", a.opts.ProviderOverride)
	}
	if strings.TrimSpace(a.opts.SandboxID) != "" {
		args = append(args, "-sandbox", a.opts.SandboxID)
	}
	return args
}

func buildOfflineSandboxReplaySteps(lang Language) (string, string, []ReplayStep) {
	sandboxes := tutor.AllSandboxes()
	steps := make([]ReplayStep, 0, len(sandboxes)*2)
	seq := 1
	for _, sb := range sandboxes {
		var cmds []dsl.AnnotationCommand
		for i, tgt := range sb.Targets {
			cx := tgt.LogicalRect.X + tgt.LogicalRect.Width/2
			cy := tgt.LogicalRect.Y + tgt.LogicalRect.Height/2
			cmds = append(cmds, dsl.AnnotationCommand{
				Op:     dsl.AnnotCircle,
				Points: []domain.Point{{X: cx, Y: cy}},
				Radius: 24,
				Color:  "blue",
				ID:     fmt.Sprintf("replay_%s_%d", sb.ID, i),
			})
		}
		sbTitle := localizedSandboxTitle(sb.ID, lang)
		if sbTitle == "" {
			sbTitle = sb.TitleEN
		}
		steps = append(steps, ReplayStep{
			Seq:         seq,
			ActionID:    "sandbox-" + sb.ID,
			ActionKind:  "annotate",
			Summary:     fmt.Sprintf("%s (%d)", sbTitle, len(sb.Targets)),
			Outcome:     "verified",
			Verified:    true,
			LatencyMS:   1.2,
			Annotations: cmds,
		})
		seq++
	}
	return "offline-sandboxes", copyFor(lang).ReplayOfflineTitle, steps
}

func selectOverlayBounds(d mygo.Display) mygo.Rectangle {
	if d.WorkArea.Width > 0 && d.WorkArea.Height > 0 {
		return d.WorkArea
	}
	if d.Bounds.Width > 0 && d.Bounds.Height > 0 {
		return d.Bounds
	}
	return mygo.Rectangle{X: 0, Y: 0, Width: 1280, Height: 720}
}

// canonicalDisplayID aligns MyGo's Screen.Displays() identifier with internal/platform/observe's
// native capture display IDs on every OS:
//   - Windows: Win32 MONITORINFOEX.szDevice (`\\.\DISPLAY1` exposed as d.Label) (Audit P0-3)
//   - macOS/Linux: numeric CGDirectDisplayID / X11/Wayland ID
func canonicalDisplayID(goos string, id int64, label string) string {
	if strings.EqualFold(strings.TrimSpace(goos), "windows") {
		if clean := strings.TrimSpace(label); clean != "" {
			return clean
		}
	}
	return strconv.FormatInt(id, 10)
}

func displayIDString(d mygo.Display) string {
	return canonicalDisplayID(runtime.GOOS, d.ID, d.Label)
}

func (a *DesktopApp) currentActiveMicEpoch() uint64 {
	if a == nil || a.Core == nil {
		return 0
	}
	lease := a.Core.PTTLeaseSnapshot()
	if !lease.Active {
		return 0
	}
	return lease.Epoch
}

func (a *DesktopApp) playEarcon(kind EarconKind) {
	if a == nil || a.player == nil || a.Core == nil {
		return
	}
	_ = PlayEarcon(a.player, kind, a.Core.Config().UI.EffectiveEarconsEnabled())
}

func (a *DesktopApp) triggerTrayRefresh() {
	if a == nil {
		return
	}
	if fn, ok := a.onRefreshTrayFunc.Load().(func()); ok && fn != nil {
		fn()
	}
}

func (a *DesktopApp) triggerQuickSettingsSync() {
	if a == nil {
		return
	}
	if fn, ok := a.onSyncQuickSettingsFunc.Load().(func()); ok && fn != nil {
		fn()
	}
}

func formatShortcutDisplayLabelForOS(acc, goos string) string {
	s := strings.TrimSpace(acc)
	if s == "" {
		s = config.DefaultTogglePTTHotkey
	}
	if goos == "darwin" {
		s = strings.ReplaceAll(s, "CmdOrCtrl+", "⌘ ")
		s = strings.ReplaceAll(s, "CommandOrControl+", "⌘ ")
		s = strings.ReplaceAll(s, "Alt+", "⌥ ")
		s = strings.ReplaceAll(s, "Option+", "⌥ ")
		s = strings.ReplaceAll(s, "Shift+", "⇧ ")
		s = strings.ReplaceAll(s, "Ctrl+", "⌃ ")
		return s
	}
	s = strings.ReplaceAll(s, "CmdOrCtrl+", "Ctrl ")
	s = strings.ReplaceAll(s, "CommandOrControl+", "Ctrl ")
	return strings.ReplaceAll(s, "+", " ")
}

func formatShortcutDisplayLabel(acc string) string {
	return formatShortcutDisplayLabelForOS(acc, runtime.GOOS)
}

func routingPresetForConfig(cfg config.Config) string {
	if cfg.Audio.TurnStyle == config.TurnStyleConciseFast {
		return "fast"
	}
	if cfg.Decision.VerifyMode == config.VerifyModeOSThenVLM {
		return "smart"
	}
	return "balanced"
}

func formatSessionBudgetSummary(lang Language, b config.BudgetConfig) string {
	return localizedBudgetSummary(lang, b)
}

func (a *DesktopApp) cancelCustomInstrTimer() {
	if a == nil {
		return
	}
	a.customInstrSeq.Add(1)
	a.customInstrTimerMu.Lock()
	if a.customInstrTimer != nil {
		a.customInstrTimer.Stop()
		a.customInstrTimer = nil
	}
	a.customInstrTimerMu.Unlock()
}

func (a *DesktopApp) cancelOrbDoneTimer() {
	if a == nil {
		return
	}
	a.orbDoneSeq.Add(1)
	a.orbDoneTimerMu.Lock()
	if a.orbDoneTimer != nil {
		a.orbDoneTimer.Stop()
		a.orbDoneTimer = nil
	}
	a.orbDoneTimerMu.Unlock()
}

func (a *DesktopApp) setLiveBarOrbThinking() {
	if a == nil || a.Dispatcher == nil || a.LiveBar == nil {
		return
	}
	a.cancelOrbDoneTimer()
	a.Dispatcher.Post(WindowRoleLiveBar, func() {
		if a.LiveBar == nil {
			return
		}
		if a.LiveBar.Speaking != nil {
			a.LiveBar.Speaking.Set(false)
		}
		if a.LiveBar.Busy != nil {
			a.LiveBar.Busy.Set(true)
		}
		if a.LiveBar.OrbOverride != nil {
			a.LiveBar.OrbOverride.Set(OrbThinking)
		}
	})
}

func (a *DesktopApp) resetLiveBarOrb() {
	if a == nil || a.Dispatcher == nil || a.LiveBar == nil {
		return
	}
	a.cancelOrbDoneTimer()
	a.Dispatcher.Post(WindowRoleLiveBar, func() {
		if a.LiveBar == nil {
			return
		}
		if a.LiveBar.VoiceTranscribing != nil {
			a.LiveBar.VoiceTranscribing.Set(false)
		}
		if a.LiveBar.Speaking != nil {
			a.LiveBar.Speaking.Set(false)
		}
		if a.LiveBar.Busy != nil {
			a.LiveBar.Busy.Set(false)
		}
		if a.LiveBar.OrbOverride != nil {
			a.LiveBar.OrbOverride.Set(OrbIdle)
		}
	})
}

func (a *DesktopApp) setLiveBarOrbDone(full string) {
	if a == nil || a.Dispatcher == nil || a.LiveBar == nil {
		return
	}
	doneSeq := a.orbDoneSeq.Add(1)
	a.orbDoneTimerMu.Lock()
	if a.orbDoneTimer != nil {
		a.orbDoneTimer.Stop()
	}
	a.orbDoneTimer = time.AfterFunc(2*time.Second, func() {
		if a.orbDoneSeq.Load() != doneSeq {
			return
		}
		a.Dispatcher.Post(WindowRoleLiveBar, func() {
			if a.orbDoneSeq.Load() != doneSeq || a.LiveBar == nil || a.LiveBar.OrbOverride == nil {
				return
			}
			if a.LiveBar.OrbOverride.Peek() == OrbDone {
				a.LiveBar.OrbOverride.Set(OrbIdle)
			}
		})
	})
	a.orbDoneTimerMu.Unlock()
	a.Dispatcher.Post(WindowRoleLiveBar, func() {
		if a.LiveBar == nil {
			return
		}
		a.LiveBar.SetTranscript(full)
		if a.LiveBar.Busy != nil {
			a.LiveBar.Busy.Set(false)
		}
		if a.LiveBar.Speaking != nil {
			a.LiveBar.Speaking.Set(false)
		}
		if a.LiveBar.OrbOverride != nil && a.orbDoneSeq.Load() == doneSeq {
			a.LiveBar.OrbOverride.Set(OrbDone)
		}
	})
}

func (a *DesktopApp) cancelLiveBarGlide() {
	if a == nil {
		return
	}
	a.liveBarGlideSeq.Add(1)
	a.liveBarGlide.Cancel()
	a.liveBarGlideMu.Lock()
	ch := a.liveBarGlideStop
	a.liveBarGlideStop = nil
	a.liveBarGlideMu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (a *DesktopApp) nextProviderSelectionSeq() uint64 {
	if a == nil {
		return 0
	}
	return a.providerSelectionSeq.Add(1)
}

func (a *DesktopApp) isCurrentProviderSelectionSeq(seq uint64) bool {
	if a == nil {
		return false
	}
	return a.providerSelectionSeq.Load() == seq
}

func (a *DesktopApp) syncOnboardingLocalDownload(snap LocalLLMSnapshot) {
	if a == nil || a.Dispatcher == nil || a.Onboarding == nil {
		return
	}
	busy := strings.TrimSpace(snap.DownloadingID) != ""
	pct := snap.DownloadPercent
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	downloaded := slices.Clone(snap.DownloadedModels)
	errTxt := strings.TrimSpace(snap.ErrorText)
	dlSelSeq := a.onboardingLocalDLSeq.Load()
	a.Dispatcher.Post(WindowRoleOnboarding, func() {
		if a.Onboarding == nil {
			return
		}
		wasBusy := a.Onboarding.LocalDownloadBusy != nil && a.Onboarding.LocalDownloadBusy.Peek()
		if a.Onboarding.LocalDownloadBusy != nil {
			a.Onboarding.LocalDownloadBusy.Set(busy)
		}
		if a.Onboarding.LocalDownloadPct != nil {
			a.Onboarding.LocalDownloadPct.Set(pct)
		}
		if busy || errTxt != "" || !wasBusy {
			return
		}
		if dlSelSeq != 0 && !a.isCurrentProviderSelectionSeq(dlSelSeq) {
			return
		}
		if a.Onboarding.SelectedLocalBackend == nil || !strings.EqualFold(strings.TrimSpace(a.Onboarding.SelectedLocalBackend.Peek()), string(config.LocalRuntimeEmbedded)) {
			return
		}
		cleanModel := effectiveModelDraftPeek(a.Onboarding.CustomLocalModelDraft, a.Onboarding.SelectedLocalModel)
		targetID := config.DefaultLocalModelID
		servedModel := config.DefaultOllamaVisionModel
		if spec, found := config.LookupLocalModel(cleanModel); found {
			targetID = spec.ID
			servedModel = spec.ServedModelName
		} else if cleanModel != "" {
			targetID = cleanModel
			servedModel = cleanModel
		}
		if !slices.Contains(downloaded, targetID) {
			return
		}
		if dlSelSeq != 0 {
			a.onboardingLocalDLSeq.CompareAndSwap(dlSelSeq, 0)
		}
		lang := a.currentLangSnapshot()
		if a.Onboarding.Lang != nil {
			lang = a.Onboarding.Lang.Get()
		}
		if a.Onboarding.ProviderReady != nil {
			a.Onboarding.ProviderReady.Set(true)
		}
		if a.Onboarding.LocalStatusError != nil {
			a.Onboarding.LocalStatusError.Set(false)
		}
		if a.Onboarding.LocalStatusText != nil {
			a.Onboarding.LocalStatusText.Set(v050Label(lang, "local_connected") + " · " + servedModel)
		}
	})
}

func (a *DesktopApp) cancelQuickInputPTT() {
	if a == nil {
		return
	}
	a.silenceVAD.Reset()
	a.pttStateMu.Lock()
	a.quickInputPTTSeq++
	a.quickInputOpening = false
	a.quickInputToken = 0
	autoCancel := a.quickInputAutoCancel
	a.quickInputAutoCancel = nil
	a.pttStateMu.Unlock()
	a.setVoiceConnecting(PTTSourceQuickInput, false)
	if autoCancel != nil {
		autoCancel()
	}
	if a.Core != nil {
		// Strictly abort ONLY QuickInput-owned mic leases; never kill LiveBar / GlobalToggle / HandsFree!
		a.Core.AbortMicIfOwnedBy(PTTSourceQuickInput)
	}
}

func (a *DesktopApp) handleCancelUnifiedMic() {
	if a == nil {
		return
	}
	a.silenceVAD.Reset()
	a.cancelPendingRealtimeVoiceExec()
	a.pttStateMu.Lock()
	a.quickInputPTTSeq++
	a.quickInputOpening = false
	a.quickInputToken = 0
	qiCancel := a.quickInputAutoCancel
	a.quickInputAutoCancel = nil
	a.togglePTTSeq++
	a.toggleOpening = false
	a.toggleToken = 0
	tgCancel := a.toggleAutoCancel
	a.toggleAutoCancel = nil
	a.pttStateMu.Unlock()
	a.setVoiceConnecting(PTTSourceAny, false)
	a.setVoiceTranscribing(false)
	if qiCancel != nil {
		qiCancel()
	}
	if tgCancel != nil {
		tgCancel()
	}
	if a.Core != nil {
		a.Core.AbortMicIfOwnedBy(PTTSourceQuickInput)
		a.Core.AbortMicIfOwnedBy(PTTSourceGlobalToggle)
	}
}

func (a *DesktopApp) handleRawMicRMS(ep uint64, rms float64) {
	if a == nil || a.Core == nil || !a.silenceVAD.IsActive() {
		return
	}
	lease := a.Core.PTTLeaseSnapshot()
	if !lease.Active || (ep != 0 && lease.Epoch != ep) {
		return
	}
	latchedLiveBar := lease.Source == PTTSourceLiveBar && a.isLiveBarLatched()
	if lease.Source != PTTSourceQuickInput && lease.Source != PTTSourceGlobalToggle && !latchedLiveBar {
		return
	}
	if !a.Core.ShouldClientAutoEndpoint() {
		return
	}
	switch a.silenceVAD.Observe(rms, time.Now()) {
	case EndpointActionCommit:
		a.pttStateMu.Lock()
		var tok uint64
		src := lease.Source
		if src == PTTSourceQuickInput && a.quickInputToken != 0 && a.quickInputToken == lease.Token {
			tok = a.quickInputToken
			a.quickInputToken = 0
		} else if src == PTTSourceGlobalToggle && a.toggleToken != 0 && a.toggleToken == lease.Token {
			tok = a.toggleToken
			a.toggleToken = 0
		} else if src == PTTSourceLiveBar && a.liveBarLatched && a.liveBarToken != 0 && a.liveBarToken == lease.Token {
			tok = a.liveBarToken
			a.liveBarToken = 0
			a.liveBarLatched = false
		}
		a.pttStateMu.Unlock()
		if tok != 0 {
			a.setVoiceTranscribing(true)
			go func(s PTTSource, t uint64) {
				_, submitted, err := a.Core.CommitPTT(context.Background(), s, t)
				if !submitted || err != nil {
					a.setVoiceTranscribing(false)
				}
			}(src, tok)
		}
	case EndpointActionIdleTimeout:
		if lease.Source == PTTSourceLiveBar {
			a.handleLiveBarAbortPTT()
			if a.Dispatcher != nil && a.LiveBar != nil {
				a.Dispatcher.Post(WindowRoleLiveBar, func() {
					if a.LiveBar == nil {
						return
					}
					if a.LiveBar.VoiceConnecting != nil {
						a.pttStateMu.Lock()
						wantConn := a.liveBarOpening || a.toggleOpening
						a.pttStateMu.Unlock()
						a.LiveBar.VoiceConnecting.Set(wantConn)
					}
					if a.LiveBar.Listening != nil {
						a.LiveBar.Listening.Set(false)
					}
					if a.LiveBar.MicRMS != nil {
						a.LiveBar.MicRMS.Set(0)
					}
				})
			}
			return
		}
		a.handleCancelUnifiedMic()
		if a.Dispatcher != nil && a.QuickInput != nil {
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				if a.QuickInput == nil {
					return
				}
				if a.QuickInput.Listening != nil {
					a.QuickInput.Listening.Set(false)
				}
				if a.QuickInput.MicRMS != nil {
					a.QuickInput.MicRMS.Set(0)
				}
			})
		}
	}
}

func (a *DesktopApp) shouldKeepIslandOpenOnBlur() bool {
	if a == nil {
		return false
	}
	return a.barDodging.Load() || a.islandBusy.Load() || a.turnBusy.Load() || a.isExecTaskActiveOrSubmitting()
}

func (a *DesktopApp) setLastSubmittedDraft(s string) {
	if a == nil {
		return
	}
	a.execTaskMu.Lock()
	a.lastSubmittedDraft = strings.TrimSpace(s)
	if a.lastSubmittedDraft != "" {
		a.lastSubmittedDraftGen = a.execTaskGen
	} else {
		a.lastSubmittedDraftGen = 0
	}
	a.execTaskMu.Unlock()
}

func (a *DesktopApp) takeLastSubmittedDraftForGen(gen uint64) string {
	if a == nil {
		return ""
	}
	a.execTaskMu.Lock()
	defer a.execTaskMu.Unlock()
	if a.lastSubmittedDraftGen == gen && a.lastSubmittedDraft != "" {
		out := a.lastSubmittedDraft
		a.lastSubmittedDraft = ""
		a.lastSubmittedDraftGen = 0
		return out
	}
	if a.lastSubmittedDraftGen == gen {
		a.lastSubmittedDraft = ""
		a.lastSubmittedDraftGen = 0
	}
	return ""
}

func (a *DesktopApp) clearLastSubmittedDraft() {
	if a == nil {
		return
	}
	a.execTaskMu.Lock()
	a.lastSubmittedDraft = ""
	a.lastSubmittedDraftGen = 0
	a.execTaskMu.Unlock()
}

func (a *DesktopApp) clearLastSubmittedDraftAndUI() {
	if a == nil {
		return
	}
	a.clearLastSubmittedDraft()
	if a.Dispatcher != nil && a.QuickInput != nil {
		a.Dispatcher.Post(WindowRoleQuickInput, func() {
			if a.QuickInput != nil && a.QuickInput.LastSubmittedText != nil {
				a.QuickInput.LastSubmittedText.Set("")
			}
		})
	}
}

func (a *DesktopApp) cancelIslandDoneTimer() {
	if a == nil {
		return
	}
	a.islandDoneTimerMu.Lock()
	a.islandDoneSeq++
	tm := a.islandDoneTimer
	a.islandDoneTimer = nil
	a.islandDoneTimerMu.Unlock()
	if tm != nil {
		tm.Stop()
	}
}

func (a *DesktopApp) scheduleIslandDoneAutoCollapse(expectedGen uint64) {
	if a == nil {
		return
	}
	capturedOpenGen := a.islandOpenGen.Load()
	a.islandDoneTimerMu.Lock()
	a.islandDoneSeq++
	mySeq := a.islandDoneSeq
	prev := a.islandDoneTimer
	var tm *time.Timer
	tm = time.AfterFunc(2*time.Second, func() {
		a.islandDoneTimerMu.Lock()
		if a.islandDoneSeq != mySeq {
			a.islandDoneTimerMu.Unlock()
			return
		}
		a.islandDoneTimer = nil
		a.islandDoneTimerMu.Unlock()
		if a.islandOpenGen.Load() != capturedOpenGen {
			return
		}
		if a.isExecTaskActiveOrSubmitting() || a.turnBusy.Load() || a.islandBusy.Load() {
			return
		}
		if expectedGen != 0 && !a.isExecTaskGenCurrent(expectedGen, "") {
			return
		}
		if fn, ok := a.onCollapseIslandSheetFunc.Load().(func()); ok && fn != nil {
			fn()
		}
	})
	a.islandDoneTimer = tm
	a.islandDoneTimerMu.Unlock()
	if prev != nil {
		prev.Stop()
	}
}

func (a *DesktopApp) cancelBarDodgeTimer() {
	if a == nil {
		return
	}
	a.barDodgeMu.Lock()
	a.barDodgeGen++
	tm := a.barDodgeTimer
	a.barDodgeTimer = nil
	a.barDodgeMu.Unlock()
	if tm != nil {
		tm.Stop()
	}
	a.barDodging.Store(false)
}

func (a *DesktopApp) stopNumberBadgeTimerLocked() {
	if a.numberBadgeTimer != nil {
		a.numberBadgeTimer.Stop()
		a.numberBadgeTimer = nil
	}
}

func (a *DesktopApp) scheduleNumberBadgeExpiryLocked(gen uint64) {
	a.stopNumberBadgeTimerLocked()
	var tm *time.Timer
	tm = time.AfterFunc(NumberBadgeTTL, func() {
		a.numberBadgeTimerMu.Lock()
		if a.numberBadgeTimer == tm {
			a.numberBadgeTimer = nil
		}
		cleared := a.numberBadges.ClearIfGen(gen)
		if cleared && a.OverlayManager != nil {
			a.OverlayManager.ClearNumberedBadges()
		}
		a.numberBadgeTimerMu.Unlock()
	})
	a.numberBadgeTimer = tm
}

func (a *DesktopApp) handleShowNumberBadges() bool {
	if a == nil || a.Core == nil || a.OverlayManager == nil {
		return false
	}
	a.numberBadgeTimerMu.Lock()
	reqSeq := a.numberBadgeReqSeq.Add(1)
	a.stopNumberBadgeTimerLocked()
	a.numberBadges.Clear()
	a.OverlayManager.ClearNumberedBadges()
	a.numberBadgeTimerMu.Unlock()

	if a.QuickInput != nil && a.QuickInput.StatusHint != nil {
		lang := LangZH
		if a.QuickInput.Lang != nil {
			lang = a.QuickInput.Lang.Get()
		}
		a.QuickInput.StatusHint.Set(v078For(lang).NumberBadgesScanningHint)
	}

	go func(seq uint64) {
		ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
		defer cancel()
		win, snap, err := a.Core.QueryActiveWindowElements(ctx)
		if a.numberBadgeReqSeq.Load() != seq {
			return
		}
		postQuickInput := func(fn func()) {
			if a.QuickInput == nil {
				return
			}
			if a.Dispatcher != nil {
				a.Dispatcher.Post(WindowRoleQuickInput, func() {
					if a.QuickInput == nil || a.numberBadgeReqSeq.Load() != seq {
						return
					}
					fn()
				})
			}
		}
		if err != nil {
			postQuickInput(func() {
				lang := LangZH
				if a.QuickInput.Lang != nil {
					lang = a.QuickInput.Lang.Get()
				}
				if a.QuickInput.StatusHint != nil {
					a.QuickInput.StatusHint.Set("")
				}
				if a.QuickInput.ErrorText != nil {
					a.QuickInput.ErrorText.Set(v078For(lang).NumberBadgesEmptyHint)
				}
			})
			return
		}
		dispID, geom, meta, bound := a.resolveExecutionDisplay(&uiclient.ActionVisualFeedback{
			TargetX: win.Bounds.X + win.Bounds.Width/2,
			TargetY: win.Bounds.Y + win.Bounds.Height/2,
		})
		if !bound {
			dispID = a.primaryOverlayDisplayID()
			if g, ok := a.OverlayManager.DisplayOverlayGeometry(dispID); ok {
				geom = g
			}
			a.sandboxMu.RLock()
			metas := a.displayMetas
			a.sandboxMu.RUnlock()
			meta = lookupDisplayMeta(metas, dispID, geom)
		}
		targets, badges := BuildNumberedTargets(snap.Elements, win.Bounds, meta.Origin, geom.OverlayInset, geom.LogicalSize, MaxNumberBadges)
		if len(targets) == 0 {
			postQuickInput(func() {
				lang := LangZH
				if a.QuickInput.Lang != nil {
					lang = a.QuickInput.Lang.Get()
				}
				if a.QuickInput.StatusHint != nil {
					a.QuickInput.StatusHint.Set(v078For(lang).NumberBadgesEmptyHint)
				}
			})
			return
		}
		a.numberBadgeTimerMu.Lock()
		if a.numberBadgeReqSeq.Load() != seq {
			a.numberBadgeTimerMu.Unlock()
			return
		}
		gen := a.numberBadges.SetForWindow(dispID, win.WindowID, win.PID, targets, time.Now())
		a.scheduleNumberBadgeExpiryLocked(gen)
		a.OverlayManager.SetNumberedBadges(dispID, badges)
		a.numberBadgeTimerMu.Unlock()

		count := len(targets)
		postQuickInput(func() {
			lang := LangZH
			if a.QuickInput.Lang != nil {
				lang = a.QuickInput.Lang.Get()
			}
			if a.QuickInput.StatusHint != nil {
				a.QuickInput.StatusHint.Set(fmt.Sprintf(v078For(lang).NumberBadgesShownFmt, count))
			}
		})
	}(reqSeq)
	return true
}

func (a *DesktopApp) clearNumberBadges() {
	if a == nil {
		return
	}
	a.numberBadgeTimerMu.Lock()
	a.numberBadgeReqSeq.Add(1)
	a.stopNumberBadgeTimerLocked()
	a.numberBadges.Clear()
	if a.OverlayManager != nil {
		a.OverlayManager.ClearNumberedBadges()
	}
	a.numberBadgeTimerMu.Unlock()
}

func (a *DesktopApp) resolveFollowUpOrBadgePrompt(raw string) (resolved string, handledLocal bool, hint string) {
	if a == nil {
		return raw, false, ""
	}
	now := time.Now()
	lang := a.currentLangSnapshot()
	if idx, mode, ok := ParseNumberClickCommand(raw); ok {
		target, total, winID, winPID, found := a.numberBadges.LookupWithMeta(idx, now)
		if total == 0 {
			// Fail closed: never leak "click N" / "点击 N" to the cloud LLM when badges are empty or expired.
			return "", true, v078For(lang).NumberBadgesExpiredOrEmptyHint
		}
		if !found {
			return "", true, fmt.Sprintf(v078For(lang).NumberBadgeNotFoundFmt, idx, total)
		}
		if (winID != "" || winPID > 0) && a.Core != nil {
			checkCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			curWin, err := a.Core.QueryActiveWindowIdentity(checkCtx)
			cancel()
			if err == nil {
				winSwitched := (winID != "" && curWin.WindowID != "" && curWin.WindowID != winID) ||
					(winPID > 0 && curWin.PID > 0 && curWin.PID != winPID)
				if winSwitched {
					a.clearNumberBadges()
					return "", true, v078For(lang).NumberBadgesWindowChangedHint
				}
			}
		}
		a.clearNumberBadges()
		if a.isExecModeActive() {
			return FormatFastClickGoal(target, mode), false, ""
		}
		if a.OverlayManager != nil {
			dispID, geom, meta, bound := a.resolveExecutionDisplay(&uiclient.ActionVisualFeedback{
				TargetX: target.Center.X,
				TargetY: target.Center.Y,
			})
			if !bound {
				dispID = a.primaryOverlayDisplayID()
				if g, ok := a.OverlayManager.DisplayOverlayGeometry(dispID); ok {
					geom = g
				}
				a.sandboxMu.RLock()
				metas := a.displayMetas
				a.sandboxMu.RUnlock()
				meta = lookupDisplayMeta(metas, dispID, geom)
			}
			rx := target.Bounds.X - meta.Origin.X - geom.OverlayInset.X
			ry := target.Bounds.Y - meta.Origin.Y - geom.OverlayInset.Y
			ep := a.Epochs.Current()
			dRev, tRev := a.OverlayManager.CurrentRevisions()
			_ = a.OverlayManager.ApplyBatch(ep, dRev, tRev, []tutor.OverlayBatchItem{
				{
					DisplayID: dispID,
					Command: dsl.AnnotationCommand{
						Op:     dsl.AnnotRect,
						ID:     fmt.Sprintf("badge-target-%d", idx),
						Color:  "#2563EB",
						Points: []domain.Point{{X: rx, Y: ry}, {X: rx + target.Bounds.Width, Y: ry + target.Bounds.Height}},
					},
				},
			})
		}
		return "", true, ""
	}
	if nextPrompt, matched, hasDir := a.scrollFollowUp.ResolveFollowUp(raw, now); matched {
		if !hasDir {
			return "", true, v078For(lang).ScrollFollowUpNoDirHint
		}
		a.scrollFollowUp.RecordFromCommand(nextPrompt, now)
		return nextPrompt, false, ""
	}
	a.scrollFollowUp.RecordFromCommand(raw, now)
	return raw, false, ""
}

// setVoiceConnecting projects LiveBar/QuickInput VoiceConnecting strictly from the
// authoritative opening flags under pttStateMu so stale/superseded PTT goroutines
// and non-fatal issues can never clobber a newer open gesture's connecting indicator.
func (a *DesktopApp) setVoiceConnecting(src PTTSource, _ bool) {
	if a == nil || a.Dispatcher == nil {
		return
	}
	if src == PTTSourceAny || src == PTTSourceLiveBar || src == PTTSourceGlobalToggle {
		if a.LiveBar != nil {
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				a.pttStateMu.Lock()
				want := a.liveBarOpening || a.toggleOpening
				a.pttStateMu.Unlock()
				if a.LiveBar != nil && a.LiveBar.VoiceConnecting != nil && a.LiveBar.VoiceConnecting.Get() != want {
					a.LiveBar.VoiceConnecting.Set(want)
				}
			})
		}
	}
	if src == PTTSourceAny || src == PTTSourceQuickInput || src == PTTSourceGlobalToggle {
		if a.QuickInput != nil {
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				a.pttStateMu.Lock()
				want := a.quickInputOpening || a.toggleOpening
				a.pttStateMu.Unlock()
				if a.QuickInput != nil && a.QuickInput.VoiceConnecting != nil && a.QuickInput.VoiceConnecting.Get() != want {
					a.QuickInput.VoiceConnecting.Set(want)
				}
			})
		}
	}
}

func (a *DesktopApp) setVoiceTranscribing(transcribing bool) {
	if a == nil || a.Dispatcher == nil {
		return
	}
	if a.LiveBar != nil {
		a.Dispatcher.Post(WindowRoleLiveBar, func() {
			if a.LiveBar != nil && a.LiveBar.VoiceTranscribing != nil && a.LiveBar.VoiceTranscribing.Get() != transcribing {
				a.LiveBar.VoiceTranscribing.Set(transcribing)
			}
		})
	}
	if a.QuickInput != nil {
		a.Dispatcher.Post(WindowRoleQuickInput, func() {
			if a.QuickInput != nil && a.QuickInput.VoiceTranscribing != nil && a.QuickInput.VoiceTranscribing.Get() != transcribing {
				a.QuickInput.VoiceTranscribing.Set(transcribing)
			}
		})
	}
}

func (a *DesktopApp) isLiveBarLatched() bool {
	if a == nil {
		return false
	}
	a.pttStateMu.Lock()
	v := a.liveBarLatched
	a.pttStateMu.Unlock()
	return v
}

func (a *DesktopApp) handleLiveBarLatchPTT() {
	if a == nil {
		return
	}
	a.pttStateMu.Lock()
	opening := a.liveBarOpening
	tok := a.liveBarToken
	if !opening && tok == 0 {
		a.pttStateMu.Unlock()
		return
	}
	a.liveBarLatched = true
	a.pttStateMu.Unlock()
	if tok != 0 && a.Core != nil {
		a.Core.ArmPTTWatchdog(PTTSourceLiveBar, tok)
		a.silenceVAD.Start(time.Now())
	}
}

func (a *DesktopApp) handleLiveBarTogglePTT(lb *LiveBarState, listening bool) {
	if a == nil || a.Core == nil {
		return
	}
	postClearListeningIfInactive := func(seq uint64) {
		if a.Dispatcher == nil || lb == nil || lb.Listening == nil {
			return
		}
		a.Dispatcher.Post(WindowRoleLiveBar, func() {
			a.pttStateMu.Lock()
			superseded := a.liveBarPTTSeq != seq || a.liveBarOpening || a.liveBarToken != 0
			wantConn := a.liveBarOpening || a.toggleOpening
			a.pttStateMu.Unlock()
			if superseded || a.Core.PTTLeaseSnapshot().Active {
				return
			}
			if lb.VoiceConnecting != nil {
				lb.VoiceConnecting.Set(wantConn)
			}
			lb.Listening.Set(false)
		})
	}
	if listening {
		// Audit P1-4 & Codex P1-2: Open microphone hardware off the UI main thread with atomic
		// pttStateMu ownership so fast release/abort while opening NEVER leaks an open recording.
		autoCtx, autoCancel := context.WithCancel(context.Background())
		a.pttStateMu.Lock()
		prevAutoCancel := a.liveBarAutoCancel
		a.liveBarPTTSeq++
		mySeq := a.liveBarPTTSeq
		a.liveBarOpening = true
		a.liveBarLatched = false
		a.liveBarAutoCancel = autoCancel
		a.pttStateMu.Unlock()
		if prevAutoCancel != nil {
			prevAutoCancel()
		}
		a.setVoiceTranscribing(false)
		a.setVoiceConnecting(PTTSourceLiveBar, true)

		go func(seq uint64, ctx context.Context, cancel context.CancelFunc) {
			defer cancel()
			clearAutoCancel := func() {
				if a.liveBarPTTSeq == seq {
					a.liveBarOpening = false
					a.liveBarLatched = false
					a.liveBarAutoCancel = nil
				}
			}
			if !a.Core.HasActiveSession() && a.Core.Config().Provider.Active != config.ProviderMock {
				if err := a.enqueueSessionActionErr(ctx, func(runCtx context.Context) error {
					if a.Core.HasActiveSession() {
						return nil
					}
					if err := a.Core.PrecheckPTT(); err != nil {
						return err
					}
					return a.Core.StartLiveSession(runCtx)
				}); err != nil {
					if errors.Is(err, tutor.ErrAudioInputNotSupported) {
						a.handleTextOnlyVoiceFallback()
					} else if !errors.Is(err, context.Canceled) && a.Logger != nil {
						a.Logger.Warn("auto-start live session from LiveBar PTT failed", "err", err)
					}
					a.pttStateMu.Lock()
					clearAutoCancel()
					a.pttStateMu.Unlock()
					a.setVoiceConnecting(PTTSourceLiveBar, false)
					postClearListeningIfInactive(seq)
					return
				}
				a.triggerTrayRefresh()
				a.pttStateMu.Lock()
				canceled := a.liveBarPTTSeq != seq || !a.liveBarOpening || ctx.Err() != nil
				if canceled {
					clearAutoCancel()
				}
				a.pttStateMu.Unlock()
				if canceled {
					a.setVoiceConnecting(PTTSourceLiveBar, false)
					return
				}
				lease := a.Core.PTTLeaseSnapshot()
				if a.Core.Config().Audio.HandsFreeEnabled || (lease.Active && lease.Source == PTTSourceHandsFree) {
					a.pttStateMu.Lock()
					clearAutoCancel()
					a.pttStateMu.Unlock()
					a.setVoiceConnecting(PTTSourceLiveBar, false)
					// Leave lb.Listening reflecting the active Hands-Free lease instead of clearing it.
					return
				}
			}

			tok, err := a.Core.BeginPTT(PTTSourceLiveBar)
			a.pttStateMu.Lock()
			if err != nil {
				clearAutoCancel()
				a.pttStateMu.Unlock()
				if errors.Is(err, tutor.ErrAudioInputNotSupported) {
					a.handleTextOnlyVoiceFallback()
				}
				a.setVoiceConnecting(PTTSourceLiveBar, false)
				postClearListeningIfInactive(seq)
				return
			}
			if a.liveBarPTTSeq != seq || !a.liveBarOpening || ctx.Err() != nil {
				// User released or aborted before hardware finished opening: abort cleanly!
				clearAutoCancel()
				a.pttStateMu.Unlock()
				a.setVoiceConnecting(PTTSourceLiveBar, false)
				a.Core.AbortPTT(PTTSourceLiveBar, tok, false)
				return
			}
			latched := a.liveBarLatched
			a.liveBarOpening = false
			a.liveBarAutoCancel = nil
			a.liveBarToken = tok
			a.pttStateMu.Unlock()
			a.setVoiceConnecting(PTTSourceLiveBar, false)
			if latched {
				a.Core.ArmPTTWatchdog(PTTSourceLiveBar, tok)
				a.silenceVAD.Start(time.Now())
			}
		}(mySeq, autoCtx, autoCancel)
		return
	}

	a.pttStateMu.Lock()
	a.liveBarPTTSeq++
	a.liveBarOpening = false
	a.liveBarLatched = false
	lbAutoCancel := a.liveBarAutoCancel
	a.liveBarAutoCancel = nil
	lbTok := a.liveBarToken
	a.liveBarToken = 0
	var gTok uint64
	var toggleAutoCancel context.CancelFunc
	if lbTok == 0 {
		// Audit P1-3: If Global Toggle is opening or active, clicking LiveBar PTT stops it cleanly.
		if a.toggleOpening {
			a.togglePTTSeq++
			a.toggleOpening = false
			toggleAutoCancel = a.toggleAutoCancel
			a.toggleAutoCancel = nil
		}
		gTok = a.toggleToken
		a.toggleToken = 0
	}
	a.pttStateMu.Unlock()
	a.setVoiceConnecting(PTTSourceAny, false)
	if lbAutoCancel != nil {
		lbAutoCancel()
	}
	if toggleAutoCancel != nil {
		toggleAutoCancel()
	}

	if lbTok != 0 {
		a.setVoiceTranscribing(true)
		go func(t uint64) {
			_, submitted, err := a.Core.CommitPTT(context.Background(), PTTSourceLiveBar, t)
			if !submitted || err != nil {
				a.setVoiceTranscribing(false)
			}
		}(lbTok)
		return
	}
	if gTok != 0 {
		a.setVoiceTranscribing(true)
		go func(t uint64) {
			_, submitted, err := a.Core.CommitPTT(context.Background(), PTTSourceGlobalToggle, t)
			if !submitted || err != nil {
				a.setVoiceTranscribing(false)
			}
		}(gTok)
	}
}

func (a *DesktopApp) handleLiveBarAbortPTT() {
	if a == nil {
		return
	}
	a.pttStateMu.Lock()
	a.liveBarPTTSeq++
	a.liveBarOpening = false
	a.liveBarLatched = false
	a.liveBarToken = 0
	autoCancel := a.liveBarAutoCancel
	a.liveBarAutoCancel = nil
	a.pttStateMu.Unlock()
	a.setVoiceConnecting(PTTSourceLiveBar, false)
	a.setVoiceTranscribing(false)
	if autoCancel != nil {
		autoCancel()
	}
	if a.Core != nil {
		// Strictly abort ONLY LiveBar-owned mic leases; never cancel PTTSourceGlobalToggle / QuickInput / HandsFree (Shard B P1-4).
		a.Core.AbortMicIfOwnedBy(PTTSourceLiveBar)
	}
	a.releasePTTOnset(PTTSourceLiveBar)
}

func (a *DesktopApp) handleLiveBarBlur(ignoreBlur bool) {
	if a == nil {
		return
	}
	leaseSource := PTTSourceNone
	if a.Core != nil {
		leaseSource = a.Core.PTTLeaseSnapshot().Source
	}
	// Codex P1 #5 + Shard B P1-4 + v0.7.11 Tap-to-Toggle:
	// Handing focus from LiveBar -> IslandSheet, losing focus during PTTSourceGlobalToggle,
	// OR clicking target apps while LiveBar voice is latched MUST NOT kill active listening!
	if !ignoreBlur && a.islandHandoff.ShouldAbortMicOnLiveBarBlur(leaseSource) && !a.isLiveBarLatched() {
		if a.LiveBar != nil {
			a.LiveBar.AbortListening()
		}
		if a.Core != nil {
			a.Core.AbortMicIfOwnedBy(PTTSourceLiveBar)
		}
	}
	if a.LiveBar != nil && a.LiveBar.MenuOpen != nil {
		a.LiveBar.MenuOpen.Set(false)
	}
}

func (a *DesktopApp) handleInputHide() {
	if a == nil {
		return
	}
	if a.barDodging.Load() {
		return
	}
	a.silenceVAD.Reset()
	a.islandHandoff.active.Store(false)
	leaseSource := PTTSourceNone
	if a.Core != nil {
		leaseSource = a.Core.PTTLeaseSnapshot().Source
	}
	a.pttStateMu.Lock()
	a.quickInputPTTSeq++
	a.quickInputOpening = false
	a.quickInputToken = 0
	autoCancel := a.quickInputAutoCancel
	a.quickInputAutoCancel = nil
	a.pttStateMu.Unlock()
	a.setVoiceConnecting(PTTSourceQuickInput, false)
	if autoCancel != nil {
		autoCancel()
	}
	if a.Core != nil && a.islandHandoff.ShouldAbortMicOnInputHide(leaseSource) {
		a.Core.AbortMicIfOwnedBy(PTTSourceQuickInput)
	}
	a.releasePTTOnset(PTTSourceQuickInput)
}

func (a *DesktopApp) handleQuickInputToggleMic() {
	if a == nil || a.Core == nil {
		return
	}
	a.cancelIslandDoneTimer()
	lease := a.Core.PTTLeaseSnapshot()
	a.pttStateMu.Lock()
	if a.quickInputOpening {
		a.quickInputPTTSeq++
		a.quickInputOpening = false
		autoCancel := a.quickInputAutoCancel
		a.quickInputAutoCancel = nil
		a.pttStateMu.Unlock()
		a.setVoiceConnecting(PTTSourceQuickInput, false)
		if autoCancel != nil {
			autoCancel()
		}
		return
	}
	curTok := a.quickInputToken
	if lease.Active {
		if lease.Source == PTTSourceQuickInput && curTok != 0 && lease.Token == curTok {
			a.quickInputToken = 0
			a.pttStateMu.Unlock()
			a.setVoiceTranscribing(true)
			go func(t uint64) {
				_, submitted, err := a.Core.CommitPTT(context.Background(), PTTSourceQuickInput, t)
				if !submitted || err != nil {
					a.setVoiceTranscribing(false)
				}
			}(curTok)
			return
		}
		a.pttStateMu.Unlock()
		if a.Dispatcher != nil {
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				if a.QuickInput != nil && a.QuickInput.StatusHint != nil {
					a.QuickInput.StatusHint.Set(v071Label(a.QuickInput.Lang.Get(), "status_mic_busy_other"))
				}
			})
		}
		return
	}
	if curTok != 0 {
		// Lease already ended elsewhere; clear stale token without committing another owner.
		a.quickInputToken = 0
	}
	autoCtx, autoCancel := context.WithCancel(context.Background())
	prevAutoCancel := a.quickInputAutoCancel
	a.quickInputPTTSeq++
	mySeq := a.quickInputPTTSeq
	a.quickInputOpening = true
	a.quickInputAutoCancel = autoCancel
	a.pttStateMu.Unlock()
	if prevAutoCancel != nil {
		prevAutoCancel()
	}
	a.setVoiceTranscribing(false)
	a.setVoiceConnecting(PTTSourceQuickInput, true)

	postQIError := func(seq uint64, err error) {
		if errors.Is(err, context.Canceled) || a.Dispatcher == nil {
			return
		}
		a.Dispatcher.Post(WindowRoleQuickInput, func() {
			a.pttStateMu.Lock()
			stale := a.quickInputPTTSeq != seq
			a.pttStateMu.Unlock()
			if stale {
				return
			}
			if a.QuickInput != nil && a.QuickInput.ErrorText != nil {
				iss := control.ClassifyError(err)
				a.QuickInput.ErrorText.Set(iss.Title(string(a.QuickInput.Lang.Get())))
			}
		})
	}

	go func(seq uint64, ctx context.Context, cancel context.CancelFunc) {
		defer cancel()
		clearAutoCancel := func() {
			if a.quickInputPTTSeq == seq {
				a.quickInputOpening = false
				a.quickInputAutoCancel = nil
			}
		}
		if !a.Core.HasActiveSession() && a.Core.Config().Provider.Active != config.ProviderMock {
			if err := a.enqueueSessionActionErr(ctx, func(runCtx context.Context) error {
				if a.Core.HasActiveSession() {
					return nil
				}
				if err := a.Core.PrecheckPTT(); err != nil {
					return err
				}
				return a.Core.StartLiveSession(runCtx)
			}); err != nil {
				if errors.Is(err, tutor.ErrAudioInputNotSupported) {
					a.handleTextOnlyVoiceFallback()
					a.pttStateMu.Lock()
					clearAutoCancel()
					a.pttStateMu.Unlock()
					a.setVoiceConnecting(PTTSourceQuickInput, false)
					return
				}
				if !errors.Is(err, context.Canceled) && a.Logger != nil {
					a.Logger.Warn("auto-start live session from QuickInput PTT failed", "err", err)
				}
				a.pttStateMu.Lock()
				clearAutoCancel()
				a.pttStateMu.Unlock()
				a.setVoiceConnecting(PTTSourceQuickInput, false)
				postQIError(seq, err)
				return
			}
			a.triggerTrayRefresh()
			a.pttStateMu.Lock()
			canceled := a.quickInputPTTSeq != seq || !a.quickInputOpening || !a.islandHandoff.IsActive() || ctx.Err() != nil
			if canceled {
				clearAutoCancel()
			}
			a.pttStateMu.Unlock()
			if canceled {
				a.setVoiceConnecting(PTTSourceQuickInput, false)
				return
			}
			lease := a.Core.PTTLeaseSnapshot()
			if a.Core.Config().Audio.HandsFreeEnabled || (lease.Active && lease.Source == PTTSourceHandsFree) {
				a.pttStateMu.Lock()
				clearAutoCancel()
				a.pttStateMu.Unlock()
				a.setVoiceConnecting(PTTSourceQuickInput, false)
				return
			}
		}

		tok, err := a.Core.BeginPTT(PTTSourceQuickInput)
		a.pttStateMu.Lock()
		if err != nil {
			clearAutoCancel()
			a.pttStateMu.Unlock()
			a.setVoiceConnecting(PTTSourceQuickInput, false)
			if errors.Is(err, tutor.ErrAudioInputNotSupported) {
				a.handleTextOnlyVoiceFallback()
				return
			}
			postQIError(seq, err)
			return
		}
		if a.quickInputPTTSeq != seq || !a.quickInputOpening || !a.islandHandoff.IsActive() || ctx.Err() != nil {
			clearAutoCancel()
			a.pttStateMu.Unlock()
			a.setVoiceConnecting(PTTSourceQuickInput, false)
			a.Core.AbortPTT(PTTSourceQuickInput, tok, false)
			return
		}
		a.quickInputOpening = false
		a.quickInputAutoCancel = nil
		a.quickInputToken = tok
		a.pttStateMu.Unlock()
		a.setVoiceConnecting(PTTSourceQuickInput, false)
	}(mySeq, autoCtx, autoCancel)
}

func (a *DesktopApp) handleTogglePTTHotkey(showLiveBar func(), openPrompt func()) {
	if a == nil || a.Core == nil {
		return
	}
	a.cancelIslandDoneTimer()
	if a.onboardingVisible.Load() && a.Dispatcher != nil {
		a.Dispatcher.Post(WindowRoleOnboarding, func() {
			if a.Onboarding != nil && a.Onboarding.ShortcutVerified != nil {
				a.Onboarding.ShortcutVerified.Set(true)
			}
		})
	}
	// In text-only mode (MicEnabled == false), or with no AI to listen, route the summon hotkey
	// directly to the focusable prompt sheet.
	if !a.Core.Config().Audio.MicEnabled || a.aiNotConnected() {
		if showLiveBar != nil {
			showLiveBar()
		}
		if openPrompt != nil {
			openPrompt()
		}
		return
	}
	// Codex P1-3 + Opensky Unified One-Bar Summon:
	// Track pending async mic open under pttStateMu so a second hotkey press commits active
	// QuickInput/GlobalToggle voice immediately or cancels a pending open cleanly.
	a.pttStateMu.Lock()
	if a.quickInputOpening {
		a.quickInputPTTSeq++
		a.quickInputOpening = false
		qiCancel := a.quickInputAutoCancel
		a.quickInputAutoCancel = nil
		a.pttStateMu.Unlock()
		a.silenceVAD.Reset()
		a.setVoiceConnecting(PTTSourceQuickInput, false)
		if qiCancel != nil {
			qiCancel()
		}
		return
	}
	if a.toggleOpening {
		a.togglePTTSeq++
		a.toggleOpening = false
		autoCancel := a.toggleAutoCancel
		a.toggleAutoCancel = nil
		a.pttStateMu.Unlock()
		a.silenceVAD.Reset()
		a.setVoiceConnecting(PTTSourceGlobalToggle, false)
		if autoCancel != nil {
			autoCancel()
		}
		return
	}
	if qiTok := a.quickInputToken; qiTok != 0 && a.islandHandoff.IsActive() {
		a.quickInputToken = 0
		a.pttStateMu.Unlock()
		a.silenceVAD.Reset()
		a.setVoiceTranscribing(true)
		go func(t uint64) {
			_, submitted, err := a.Core.CommitPTT(context.Background(), PTTSourceQuickInput, t)
			if !submitted || err != nil {
				a.setVoiceTranscribing(false)
			}
		}(qiTok)
		return
	}
	if tok := a.toggleToken; tok != 0 {
		a.toggleToken = 0
		a.pttStateMu.Unlock()
		a.silenceVAD.Reset()
		a.setVoiceTranscribing(true)
		go func(t uint64) {
			_, submitted, err := a.Core.CommitPTT(context.Background(), PTTSourceGlobalToggle, t)
			if !submitted || err != nil {
				a.setVoiceTranscribing(false)
			}
		}(tok)
		return
	}
	busy := a.islandBusy.Load() || a.isExecTaskActiveOrSubmitting()
	if busy {
		a.pttStateMu.Unlock()
		if openPrompt != nil {
			openPrompt()
		} else if showLiveBar != nil {
			showLiveBar()
		}
		return
	}
	// Unified summon: open QuickInput focused & ready to type, and simultaneously start listening.
	if openPrompt != nil {
		a.pttStateMu.Unlock()
		openPrompt()
		a.pttStateMu.Lock()
	} else if showLiveBar != nil {
		a.pttStateMu.Unlock()
		showLiveBar()
		a.pttStateMu.Lock()
	}
	autoCtx, autoCancel := context.WithCancel(context.Background())
	prevAutoCancel := a.toggleAutoCancel
	a.togglePTTSeq++
	mySeq := a.togglePTTSeq
	a.toggleOpening = true
	a.toggleAutoCancel = autoCancel
	a.pttStateMu.Unlock()
	if prevAutoCancel != nil {
		prevAutoCancel()
	}
	a.setVoiceTranscribing(false)
	a.setVoiceConnecting(PTTSourceGlobalToggle, true)

	go func(seq uint64, ctx context.Context, cancel context.CancelFunc) {
		defer cancel()
		clearAutoCancel := func() {
			if a.togglePTTSeq == seq {
				a.toggleOpening = false
				a.toggleAutoCancel = nil
			}
		}
		if !a.Core.HasActiveSession() && a.Core.Config().Provider.Active != config.ProviderMock {
			if err := a.enqueueSessionActionErr(ctx, func(runCtx context.Context) error {
				if a.Core.HasActiveSession() {
					return nil
				}
				if err := a.Core.PrecheckPTT(); err != nil {
					return err
				}
				return a.Core.StartLiveSession(runCtx)
			}); err != nil {
				if errors.Is(err, tutor.ErrAudioInputNotSupported) {
					a.handleTextOnlyVoiceFallback()
				} else if !errors.Is(err, context.Canceled) && a.Logger != nil {
					a.Logger.Warn("auto-start live session from global toggle PTT failed", "err", err)
				}
				a.pttStateMu.Lock()
				clearAutoCancel()
				a.pttStateMu.Unlock()
				a.setVoiceConnecting(PTTSourceGlobalToggle, false)
				return
			}
			a.triggerTrayRefresh()
			a.pttStateMu.Lock()
			canceled := a.togglePTTSeq != seq || !a.toggleOpening || ctx.Err() != nil
			if canceled {
				clearAutoCancel()
			}
			a.pttStateMu.Unlock()
			if canceled {
				a.setVoiceConnecting(PTTSourceGlobalToggle, false)
				return
			}
			lease := a.Core.PTTLeaseSnapshot()
			if a.Core.Config().Audio.HandsFreeEnabled || (lease.Active && lease.Source == PTTSourceHandsFree) {
				a.pttStateMu.Lock()
				clearAutoCancel()
				a.pttStateMu.Unlock()
				a.setVoiceConnecting(PTTSourceGlobalToggle, false)
				return
			}
		}

		tok, err := a.Core.BeginPTT(PTTSourceGlobalToggle)
		a.pttStateMu.Lock()
		if err != nil {
			clearAutoCancel()
			a.pttStateMu.Unlock()
			a.setVoiceConnecting(PTTSourceGlobalToggle, false)
			if errors.Is(err, tutor.ErrAudioInputNotSupported) {
				a.handleTextOnlyVoiceFallback()
			}
			return
		}
		if a.togglePTTSeq != seq || !a.toggleOpening || ctx.Err() != nil {
			clearAutoCancel()
			a.pttStateMu.Unlock()
			a.setVoiceConnecting(PTTSourceGlobalToggle, false)
			a.Core.AbortPTT(PTTSourceGlobalToggle, tok, false)
			return
		}
		a.toggleOpening = false
		a.toggleAutoCancel = nil
		a.toggleToken = tok
		a.pttStateMu.Unlock()
		a.setVoiceConnecting(PTTSourceGlobalToggle, false)
	}(mySeq, autoCtx, autoCancel)
}

func (a *DesktopApp) hasActiveSkillRun() bool {
	if a == nil {
		return false
	}
	a.skillsMu.Lock()
	b := a.skillsBridge
	activeName := a.skillActiveName
	a.skillsMu.Unlock()
	if b == nil || activeName == "" {
		return false
	}
	snap, ok := b.ActiveSnapshot()
	return ok && !snap.Completed && !snap.Aborted
}

func overlayManagerHasAnnotations(mgr *OverlayManager) bool {
	if mgr == nil {
		return false
	}
	mgr.mu.RLock()
	stores := make([]*OverlayStore, 0, len(mgr.bindings))
	for _, b := range mgr.bindings {
		stores = append(stores, b.store)
	}
	mgr.mu.RUnlock()
	for _, st := range stores {
		if _, items, _ := st.Snapshot(); len(items) > 0 {
			return true
		}
	}
	return false
}

var errStalePlatformVerify = errors.New("platform verification superseded")

func (a *DesktopApp) verifyAndApplyOnboardingPlatform(
	seq uint64,
	plat config.PlatformID,
	pKey, sKey, reg, wsID, cURL, selectedModel string,
	syncQS func(),
	refreshTrayFn func(),
) {
	if a == nil {
		return
	}
	a.verifyAndApplyOnboardingPlatformWithGen(seq, a.providerSelectionSeq.Load(), plat, pKey, sKey, reg, wsID, cURL, selectedModel, syncQS, refreshTrayFn)
}

func (a *DesktopApp) verifyAndApplyOnboardingPlatformWithGen(
	seq, selSeq uint64,
	plat config.PlatformID,
	pKey, sKey, reg, wsID, cURL, selectedModel string,
	syncQS func(),
	refreshTrayFn func(),
) {
	if a == nil || a.Core == nil {
		return
	}
	pRaw := []byte(strings.TrimSpace(pKey))
	sRaw := []byte(strings.TrimSpace(sKey))
	defer config.ZeroBytes(pRaw)
	defer config.ZeroBytes(sRaw)

	isStale := func() bool {
		return a.platformVerifySeq.Load() != seq || !a.isCurrentProviderSelectionSeq(selSeq)
	}
	postErr := func(buildMsg func(Language) string) {
		if isStale() || a.Dispatcher == nil {
			return
		}
		a.Dispatcher.Post(WindowRoleOnboarding, func() {
			if isStale() || a.Onboarding == nil {
				return
			}
			lang := a.currentLangSnapshot()
			if a.Onboarding.Lang != nil {
				lang = a.Onboarding.Lang.Get()
			}
			a.Onboarding.ProbeBusy.Set(false)
			a.Onboarding.SetActivatedRoles(nil)
			a.Onboarding.SetProbeStatus(buildMsg(lang), true)
		})
	}

	spec, ok := config.LookupPlatform(plat)
	if !ok {
		postErr(func(lang Language) string {
			return localizedOnboardingVerifyStatus(lang, "unknown_platform", string(plat), "", 0)
		})
		return
	}
	curCfg := a.Core.Config()
	previewCfg, _, err := config.BuildPlatformConfigPatchDetailed(curCfg, plat, reg, cURL, wsID, selectedModel)
	if err != nil {
		postErr(func(lang Language) string {
			return localizedOnboardingVerifyStatus(lang, "verify_failed", spec.DisplayName, localizedSettingsError(lang, err), 0)
		})
		return
	}
	primarySlot := spec.PrimaryKey
	isRawCustomHost := false
	if plat == config.PlatformCustomGateway {
		if !isVercelAIGatewayURL(previewCfg.Provider.CustomBaseURL) && spec.FallbackKey != "" {
			primarySlot = spec.FallbackKey
			isRawCustomHost = true
		}
	}
	if !spec.KeyOptional && len(pRaw) == 0 {
		postErr(func(lang Language) string {
			return localizedOnboardingVerifyStatus(lang, "key_required", spec.DisplayName, "", 0)
		})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	// Probe and commit MUST use the exact same real primarySlot (never override to SecretKeyCustomAPIKey).
	latency, probeErr := a.Core.testProviderConnection(ctx, previewCfg, primarySlot, bytes.Clone(pRaw), true)
	if isStale() {
		return
	}
	if probeErr != nil {
		postErr(func(lang Language) string {
			return localizedOnboardingVerifyStatus(lang, "verify_failed", spec.DisplayName, localizedSettingsError(lang, probeErr), 0)
		})
		return
	}
	updates := make(map[config.SecretKey][]byte, 2)
	if len(pRaw) > 0 && primarySlot != "" {
		updates[primarySlot] = bytes.Clone(pRaw)
	}
	if spec.RequiresDualKey && spec.SecondaryKey != "" && len(sRaw) > 0 {
		updates[spec.SecondaryKey] = bytes.Clone(sRaw)
	}
	defer func() {
		for k, v := range updates {
			config.ZeroBytes(v)
			delete(updates, k)
		}
	}()
	var secretDeletes []config.SecretKey
	// Remove any stale custom.api_key when committing an official platform (including Vercel AI Gateway)
	// so StartLiveSession can never pick up a leftover custom key ahead of the new platform slot.
	// Also clear stale custom.api_key when switching CustomGateway between distinct non-Vercel hosts
	// without providing a new key.
	if !isRawCustomHost && primarySlot != config.SecretKeyCustomAPIKey && (!spec.RequiresDualKey || spec.SecondaryKey != config.SecretKeyCustomAPIKey) {
		secretDeletes = []config.SecretKey{config.SecretKeyCustomAPIKey}
	} else if isRawCustomHost && len(pRaw) == 0 {
		prevOrigin := normalizedOriginFromURL(curCfg.Provider.CustomBaseURL)
		nextOrigin := normalizedOriginFromURL(previewCfg.Provider.CustomBaseURL)
		if prevOrigin != "" && nextOrigin != "" && prevOrigin != nextOrigin && !isVercelAIGatewayURL(curCfg.Provider.CustomBaseURL) {
			secretDeletes = []config.SecretKey{config.SecretKeyCustomAPIKey}
		}
	}

	var finalRoleCodes []config.ActivatedRoleCode
	a.providerCommitMu.Lock()
	if isStale() {
		a.providerCommitMu.Unlock()
		return
	}
	_, err = a.Core.CommitPlatformBundleFromLatest(func(latest config.Config) (config.Config, error) {
		if isStale() {
			return latest, errStalePlatformVerify
		}
		next, roleCodes, patchErr := config.BuildPlatformConfigPatchDetailed(latest, plat, reg, cURL, wsID, selectedModel)
		if patchErr != nil {
			return latest, patchErr
		}
		finalRoleCodes = roleCodes
		return next, nil
	}, updates, secretDeletes)
	a.providerCommitMu.Unlock()
	if err != nil {
		if errors.Is(err, errStalePlatformVerify) || isStale() {
			return
		}
		postErr(func(lang Language) string {
			return localizedOnboardingVerifyStatus(lang, "save_failed", spec.DisplayName, localizedSettingsError(lang, err), 0)
		})
		return
	}
	if isStale() {
		return
	}
	if a.Dispatcher != nil {
		a.Dispatcher.Post(WindowRoleOnboarding, func() {
			if isStale() || a.Onboarding == nil {
				return
			}
			lang := a.currentLangSnapshot()
			if a.Onboarding.Lang != nil {
				lang = a.Onboarding.Lang.Get()
			}
			roleLabels := make([]string, 0, len(finalRoleCodes))
			for _, code := range finalRoleCodes {
				roleLabels = append(roleLabels, localizedActivatedRole(lang, code))
			}
			a.Onboarding.ProbeBusy.Set(false)
			a.Onboarding.ProviderReady.Set(true)
			a.Onboarding.SetActivatedRoles(roleLabels)
			a.Onboarding.APIKeyDraft.Set("")
			a.Onboarding.SecondaryKeyDraft.Set("")
			a.Onboarding.SetProbeStatus(localizedOnboardingVerifyStatus(lang, "connected", spec.DisplayName, "", latency.Milliseconds()), false)
		})
		a.Dispatcher.Post(WindowRoleSettings, func() {
			if a.Settings != nil {
				latest := a.Core.Config()
				a.Settings.SyncFromConfig(latest, true)
				if a.Settings.V030 != nil {
					a.Settings.V030.SyncFromConfig(latest)
				}
				a.Settings.refreshAllKeyStatuses()
			}
		})
	}
	if syncQS != nil {
		syncQS()
	}
	if refreshTrayFn != nil {
		refreshTrayFn()
	}
}

func (a *DesktopApp) setCLIAgentsAcrossUI(seq uint64, agents []OnboardingCLIAgent) {
	if a == nil || a.Dispatcher == nil {
		return
	}
	a.Dispatcher.Post(WindowRoleOnboarding, func() {
		if a.cliDiscoverSeq.Load() != seq || a.Onboarding == nil {
			return
		}
		a.Onboarding.SetCLIAgents(agents)
	})
	a.Dispatcher.Post(WindowRoleSettings, func() {
		if a.cliDiscoverSeq.Load() != seq || a.Settings == nil || a.Settings.V030 == nil {
			return
		}
		a.Settings.V030.SetCLIAgents(agents)
	})
}

func upsertCLIAgentSlice(existing []OnboardingCLIAgent, conv OnboardingCLIAgent) []OnboardingCLIAgent {
	out := slices.Clone(existing)
	for i := range out {
		if strings.EqualFold(out[i].ID, conv.ID) {
			out[i] = conv
			return out
		}
	}
	return append(out, conv)
}

func (a *DesktopApp) syncSettingsConfigAndKeys(latest config.Config) {
	if a == nil || a.Dispatcher == nil {
		return
	}
	a.Dispatcher.Post(WindowRoleSettings, func() {
		if a.Settings == nil {
			return
		}
		keySet := a.Settings.KeyConfigured != nil && a.Settings.KeyConfigured.Peek()
		a.Settings.SyncFromConfig(latest, keySet)
		if a.Settings.V030 != nil {
			a.Settings.V030.SyncFromConfig(latest)
		}
		a.Settings.refreshAllKeyStatuses()
	})
}

func (a *DesktopApp) postCLIBridgeModelInvalidError() {
	if a == nil || a.Dispatcher == nil {
		return
	}
	a.Dispatcher.Post(WindowRoleOnboarding, func() {
		if a.Onboarding == nil || a.Onboarding.StatusMessage == nil {
			return
		}
		lang := a.currentLangSnapshot()
		if a.Onboarding.Lang != nil {
			lang = a.Onboarding.Lang.Get()
		}
		a.Onboarding.StatusMessage.Set(v050Label(lang, "cli_bridge_model_invalid"))
	})
	a.Dispatcher.Post(WindowRoleSettings, func() {
		if a.Settings == nil {
			return
		}
		lang := a.currentLangSnapshot()
		if a.Settings.Lang != nil {
			lang = a.Settings.Lang.Get()
		}
		a.Settings.setFeedback(v050Label(lang, "cli_bridge_model_invalid"), true)
	})
}

func (a *DesktopApp) discoverCLIAgents(allowTier2 bool) {
	if a == nil || buildflags.IsStoreBuild() {
		return
	}
	a.ipcMu.Lock()
	lc := a.launcherClient
	a.ipcMu.Unlock()
	if lc == nil {
		return
	}
	seq := a.cliDiscoverSeq.Add(1)
	go func(mySeq uint64, client *uiclient.LauncherClient) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		snap, err := client.CLIBridgeDiscover(ctx, allowTier2)
		if a.cliDiscoverSeq.Load() != mySeq {
			return
		}
		if err != nil {
			a.Logger.Warn("CLI bridge discover failed", "err", err)
			return
		}
		agents := make([]OnboardingCLIAgent, 0, len(snap.Agents))
		for _, ag := range snap.Agents {
			agents = append(agents, OnboardingCLIAgent{
				ID:               ag.ID,
				DisplayName:      ag.DisplayName,
				Tier:             ag.Tier,
				Installed:        ag.Installed,
				Version:          ag.Version,
				SupportsVision:   ag.SupportsVision,
				ReadOnlyVerified: ag.ReadOnlyVerified,
				AuthHint:         ag.AuthHint,
			})
		}
		a.setCLIAgentsAcrossUI(mySeq, agents)
	}(seq, lc)
}

func (a *DesktopApp) commitVerifiedCLIBridgeSelection(mySeq uint64, conv OnboardingCLIAgent, allowTier2 bool, cleanModel string, refreshTrayFn func()) {
	if a == nil {
		return
	}
	a.commitVerifiedCLIBridgeSelectionWithGen(mySeq, a.providerSelectionSeq.Load(), conv, allowTier2, cleanModel, refreshTrayFn)
}

func (a *DesktopApp) commitVerifiedCLIBridgeSelectionWithGen(mySeq, selSeq uint64, conv OnboardingCLIAgent, allowTier2 bool, cleanModel string, refreshTrayFn func()) {
	if a == nil || a.Core == nil || buildflags.IsStoreBuild() {
		return
	}
	isStale := func() bool {
		return a.cliProbeSeq.Load() != mySeq || !a.isCurrentProviderSelectionSeq(selSeq)
	}
	if err := config.ValidateCLIBridgeModelID(cleanModel); err != nil {
		if !isStale() {
			a.postCLIBridgeModelInvalidError()
		}
		return
	}
	if !conv.ReadOnlyVerified {
		return
	}
	kind := config.CLIBridgeKind(strings.ToLower(strings.TrimSpace(conv.ID)))
	if !kind.Valid() || !kind.IsEnabled() || (kind.IsTier2() && !allowTier2) {
		return
	}
	a.providerCommitMu.Lock()
	if isStale() {
		a.providerCommitMu.Unlock()
		return
	}
	if _, err := a.Core.SaveConfigPatch(func(c *config.Config) {
		c.Planner.CLIBridge = kind
		c.Planner.CLIBridgeTier2OptIn = allowTier2
		c.Planner.CLIBridgeModel = cleanModel
	}); err != nil {
		a.providerCommitMu.Unlock()
		a.Logger.Warn("persist selected CLI bridge failed", "agent", conv.ID, "err", err)
		if a.Dispatcher != nil {
			a.Dispatcher.Post(WindowRoleOnboarding, func() {
				if isStale() || a.Onboarding == nil || a.Onboarding.CLIProbing == nil {
					return
				}
				a.Onboarding.CLIProbing.Set(false)
			})
		}
		return
	}
	a.providerCommitMu.Unlock()
	if isStale() {
		return
	}
	latest := a.Core.Config()
	a.syncSettingsConfigAndKeys(latest)
	if a.Dispatcher != nil {
		a.Dispatcher.Post(WindowRoleOnboarding, func() {
			if isStale() || a.Onboarding == nil {
				return
			}
			if a.Onboarding.SelectedCLIID != nil {
				a.Onboarding.SelectedCLIID.Set(string(kind))
			}
			if a.Onboarding.CLITier2OptIn != nil {
				a.Onboarding.CLITier2OptIn.Set(allowTier2)
			}
			if a.Onboarding.SelectedCLIModel != nil {
				a.Onboarding.SelectedCLIModel.Set(cleanModel)
			}
			if a.Onboarding.AppliedCLIModel != nil {
				a.Onboarding.AppliedCLIModel.Set(cleanModel)
			}
			if a.Onboarding.CLIProbing != nil {
				a.Onboarding.CLIProbing.Set(false)
			}
			if a.Onboarding.ProviderReady != nil {
				a.Onboarding.ProviderReady.Set(true)
			}
		})
	}
	if refreshTrayFn != nil {
		refreshTrayFn()
	}
}

func (a *DesktopApp) selectCLIAgent(agentID string, allowTier2 bool, modelID string, refreshTrayFn func()) {
	if a == nil || buildflags.IsStoreBuild() {
		return
	}
	cleanModel := strings.TrimSpace(modelID)
	if err := config.ValidateCLIBridgeModelID(cleanModel); err != nil {
		a.postCLIBridgeModelInvalidError()
		return
	}
	cleanID := strings.TrimSpace(agentID)
	if cleanID == "" || strings.EqualFold(cleanID, string(config.CLIBridgeNone)) {
		if a.Core == nil {
			return
		}
		seq := a.cliProbeSeq.Add(1)
		selSeq := a.nextProviderSelectionSeq()
		isStale := func() bool {
			return a.cliProbeSeq.Load() != seq || !a.isCurrentProviderSelectionSeq(selSeq)
		}
		go func() {
			a.providerCommitMu.Lock()
			if isStale() {
				a.providerCommitMu.Unlock()
				return
			}
			if _, err := a.Core.SaveConfigPatch(func(c *config.Config) {
				c.Planner.CLIBridge = config.CLIBridgeNone
				c.Planner.CLIBridgeModel = ""
				c.Planner.CLIBridgeTier2OptIn = allowTier2
			}); err != nil {
				a.providerCommitMu.Unlock()
				a.Logger.Warn("disable CLI bridge failed", "err", err)
				return
			}
			a.providerCommitMu.Unlock()
			if isStale() {
				return
			}
			latest := a.Core.Config()
			a.syncSettingsConfigAndKeys(latest)
			if a.Dispatcher != nil {
				a.Dispatcher.Post(WindowRoleOnboarding, func() {
					if isStale() || a.Onboarding == nil {
						return
					}
					if a.Onboarding.SelectedCLIID != nil {
						a.Onboarding.SelectedCLIID.Set("")
					}
					if a.Onboarding.SelectedCLIModel != nil {
						a.Onboarding.SelectedCLIModel.Set("")
					}
					if a.Onboarding.AppliedCLIModel != nil {
						a.Onboarding.AppliedCLIModel.Set("")
					}
					if a.Onboarding.CustomCLIModelDraft != nil {
						a.Onboarding.CustomCLIModelDraft.Set("")
					}
					if a.Onboarding.CLIProbing != nil {
						a.Onboarding.CLIProbing.Set(false)
					}
				})
			}
			if refreshTrayFn != nil {
				refreshTrayFn()
			}
		}()
		return
	}
	kind := config.CLIBridgeKind(strings.ToLower(cleanID))
	if !kind.Valid() || !kind.IsEnabled() || (kind.IsTier2() && !allowTier2) {
		return
	}
	a.ipcMu.Lock()
	lc := a.launcherClient
	a.ipcMu.Unlock()
	if lc == nil {
		if a.Dispatcher != nil {
			a.Dispatcher.Post(WindowRoleSettings, func() {
				if a.Settings != nil {
					lang := a.currentLangSnapshot()
					if a.Settings.Lang != nil {
						lang = a.Settings.Lang.Get()
					}
					a.Settings.setFeedback(v071Label(lang, "cli_bridge_no_launcher"), true)
				}
			})
			a.Dispatcher.Post(WindowRoleOnboarding, func() {
				if a.Onboarding != nil {
					if a.Onboarding.CLIProbing != nil {
						a.Onboarding.CLIProbing.Set(false)
					}
					if a.Onboarding.StatusMessage != nil {
						lang := a.currentLangSnapshot()
						if a.Onboarding.Lang != nil {
							lang = a.Onboarding.Lang.Get()
						}
						a.Onboarding.StatusMessage.Set(v071Label(lang, "cli_bridge_no_launcher"))
					}
				}
			})
		}
		return
	}
	seq := a.cliProbeSeq.Add(1)
	selSeq := a.nextProviderSelectionSeq()
	isStale := func() bool {
		return a.cliProbeSeq.Load() != seq || !a.isCurrentProviderSelectionSeq(selSeq)
	}
	if a.Dispatcher != nil {
		a.Dispatcher.Post(WindowRoleOnboarding, func() {
			if isStale() || a.Onboarding == nil || a.Onboarding.CLIProbing == nil {
				return
			}
			a.Onboarding.CLIProbing.Set(true)
		})
	}
	go func(mySeq, mySelSeq uint64, client *uiclient.LauncherClient, id string, tier2 bool, mdl string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		info, err := client.CLIBridgeProbe(ctx, id, tier2)
		if isStale() {
			return
		}
		if err != nil {
			a.Logger.Warn("CLI bridge probe failed", "agent", id, "err", err)
			if a.Dispatcher != nil {
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if isStale() || a.Settings == nil {
						return
					}
					lang := a.currentLangSnapshot()
					if a.Settings.Lang != nil {
						lang = a.Settings.Lang.Get()
					}
					a.Settings.setFeedback(v071Label(lang, "cli_bridge_unverified_feedback"), true)
				})
				a.Dispatcher.Post(WindowRoleOnboarding, func() {
					if isStale() || a.Onboarding == nil {
						return
					}
					if a.Onboarding.CLIProbing != nil {
						a.Onboarding.CLIProbing.Set(false)
					}
					if a.Onboarding.StatusMessage != nil {
						lang := a.currentLangSnapshot()
						if a.Onboarding.Lang != nil {
							lang = a.Onboarding.Lang.Get()
						}
						a.Onboarding.StatusMessage.Set(v071Label(lang, "cli_bridge_unverified_feedback"))
					}
				})
			}
			return
		}
		conv := OnboardingCLIAgent{
			ID:               info.ID,
			DisplayName:      info.DisplayName,
			Tier:             info.Tier,
			Installed:        info.Installed,
			Version:          info.Version,
			SupportsVision:   info.SupportsVision,
			ReadOnlyVerified: info.ReadOnlyVerified,
			AuthHint:         info.AuthHint,
		}
		if a.Dispatcher != nil {
			a.Dispatcher.Post(WindowRoleOnboarding, func() {
				if isStale() || a.Onboarding == nil {
					return
				}
				a.Onboarding.SetCLIAgents(upsertCLIAgentSlice(a.Onboarding.CLIAgents.Peek(), conv))
				if a.Onboarding.SelectedCLIID != nil {
					a.Onboarding.SelectedCLIID.Set(conv.ID)
				}
				if !conv.ReadOnlyVerified {
					if a.Onboarding.CLIProbing != nil {
						a.Onboarding.CLIProbing.Set(false)
					}
					if a.Onboarding.StatusMessage != nil {
						lang := a.currentLangSnapshot()
						if a.Onboarding.Lang != nil {
							lang = a.Onboarding.Lang.Get()
						}
						a.Onboarding.StatusMessage.Set(v071Label(lang, "cli_bridge_unverified_feedback"))
					}
				}
			})
			a.Dispatcher.Post(WindowRoleSettings, func() {
				if isStale() || a.Settings == nil || a.Settings.V030 == nil {
					return
				}
				var cur []OnboardingCLIAgent
				if a.Settings.V030.CLIAgents != nil {
					cur = a.Settings.V030.CLIAgents.Peek()
				}
				a.Settings.V030.SetCLIAgents(upsertCLIAgentSlice(cur, conv))
				if !conv.ReadOnlyVerified {
					lang := a.currentLangSnapshot()
					if a.Settings.Lang != nil {
						lang = a.Settings.Lang.Get()
					}
					a.Settings.setFeedback(v071Label(lang, "cli_bridge_unverified_feedback"), true)
				}
			})
		}
		a.commitVerifiedCLIBridgeSelectionWithGen(mySeq, mySelSeq, conv, tier2, mdl, refreshTrayFn)
	}(seq, selSeq, lc, string(kind), allowTier2, cleanModel)
}

func parseOnboardingLocalMode(backend string) (config.LocalRuntimeMode, bool) {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "", string(config.LocalRuntimeEmbedded):
		return config.LocalRuntimeEmbedded, true
	case string(config.LocalRuntimeOllama):
		return config.LocalRuntimeOllama, true
	case string(config.LocalRuntimeLMStudio):
		return config.LocalRuntimeLMStudio, true
	case string(config.LocalRuntimeLemonade):
		return config.LocalRuntimeLemonade, true
	case string(config.LocalRuntimeOMLX):
		return config.LocalRuntimeOMLX, true
	default:
		return "", false
	}
}

func validateOnboardingLoopbackEndpoint(mode config.LocalRuntimeMode, raw string) (string, error) {
	ep := strings.TrimSpace(raw)
	if ep == "" {
		ep = (config.LocalLLMConfig{}).LoopbackBaseURLForMode(mode)
	}
	if !config.IsLoopbackEndpoint(ep) {
		return "", config.ErrDisallowedEndpoint
	}
	u, err := url.Parse(ep)
	if err != nil || u == nil || !strings.EqualFold(u.Scheme, "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", config.ErrDisallowedEndpoint
	}
	switch mode {
	case config.LocalRuntimeOMLX:
		norm, ok := config.NormalizeOMLXLoopbackURL(ep)
		if !ok {
			return "", config.ErrInvalidConfig
		}
		return norm, nil
	case config.LocalRuntimeLemonade:
		clean := strings.TrimRight(ep, "/")
		if !strings.HasSuffix(clean, "/v1") && !strings.HasSuffix(clean, "/api/v1") {
			clean += "/v1"
		}
		testCfg := config.LocalLLMConfig{LemonadeBaseURL: clean}
		if err := testCfg.Validate(); err != nil {
			return "", err
		}
		return clean, nil
	case config.LocalRuntimeOllama:
		norm, ok := config.NormalizeOllamaLoopbackURL(ep)
		if !ok {
			return "", config.ErrInvalidConfig
		}
		return norm, nil
	case config.LocalRuntimeLMStudio:
		norm, ok := config.NormalizeLMStudioLoopbackURL(ep)
		if !ok {
			return "", config.ErrInvalidConfig
		}
		return norm, nil
	default:
		return strings.TrimRight(ep, "/"), nil
	}
}

func (a *DesktopApp) runOnboardingLocalLoopbackProbe(ctx context.Context, targetMode config.LocalRuntimeMode, cleanEP string, draftTok []byte) (reachable, authReq bool, models []string, emptyKey string) {
	tok := draftTok
	if len(tok) == 0 && a.Core != nil {
		var slot config.SecretKey
		savedEP := ""
		curLocal := a.Core.Config().LocalLLM
		switch targetMode {
		case config.LocalRuntimeLemonade:
			slot = config.SecretKeyLocalLemonadeAPIKey
			savedEP = curLocal.EffectiveLemonadeBaseURL()
		case config.LocalRuntimeOMLX:
			slot = config.SecretKeyLocalOMLXAPIKey
			savedEP = curLocal.EffectiveOMLXBaseURL()
		}
		if slot != "" && normalizedOriginFromURL(cleanEP) == normalizedOriginFromURL(savedEP) {
			if stored, sErr := a.Core.ReadLocalToken(slot); sErr == nil && len(stored) > 0 {
				defer config.ZeroBytes(stored)
				tok = stored
			}
		}
	}
	client := &http.Client{
		Timeout: 1200 * time.Millisecond,
		Transport: &http.Transport{
			Proxy: nil,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	switch targetMode {
	case config.LocalRuntimeOllama:
		origin := strings.TrimSuffix(strings.TrimRight(cleanEP, "/"), "/v1")
		reachable, models = probeOllamaLoopbackURL(ctx, client, origin+"/api/tags")
		emptyKey = "local_ollama_empty"
	case config.LocalRuntimeLMStudio:
		reachable, authReq, models, _ = probeOpenAIModelsLoopbackDetailed(ctx, client, strings.TrimRight(cleanEP, "/")+"/models", nil)
		emptyKey = "local_lmstudio_empty"
	case config.LocalRuntimeLemonade:
		origin := strings.TrimSuffix(strings.TrimSuffix(strings.TrimRight(cleanEP, "/"), "/api/v1"), "/v1")
		reachable, authReq, models, _ = probeLemonadeLoopback(ctx, client, origin, tok)
		emptyKey = "local_lemonade_empty"
	case config.LocalRuntimeOMLX:
		reachable, authReq, models, _ = probeOpenAIModelsLoopbackDetailed(ctx, client, strings.TrimRight(cleanEP, "/")+"/models", tok)
		emptyKey = "local_omlx_empty"
	}
	return reachable, authReq, models, emptyKey
}

func (a *DesktopApp) probeOnboardingLocalBackend(backend, endpoint, apiKey string) {
	if a == nil || a.Dispatcher == nil {
		return
	}
	mode, ok := parseOnboardingLocalMode(backend)
	if !ok || mode == config.LocalRuntimeEmbedded {
		return
	}
	seq := a.localProbeSeq.Add(1)
	selSeq := a.providerSelectionSeq.Load()
	isStale := func() bool {
		return a.localProbeSeq.Load() != seq || !a.isCurrentProviderSelectionSeq(selSeq)
	}
	postStatus := func(models []string, isErr bool, buildMsg func(Language) string) {
		if isStale() {
			return
		}
		a.Dispatcher.Post(WindowRoleOnboarding, func() {
			if isStale() || a.Onboarding == nil {
				return
			}
			lang := a.currentLangSnapshot()
			if a.Onboarding.Lang != nil {
				lang = a.Onboarding.Lang.Get()
			}
			if a.Onboarding.LocalDiscoveredModels != nil {
				a.Onboarding.LocalDiscoveredModels.Set(slices.Clone(models))
			}
			if len(models) > 0 && a.Onboarding.SelectedLocalModel != nil {
				cur := strings.TrimSpace(a.Onboarding.SelectedLocalModel.Peek())
				if cur == "" || !slices.Contains(models, cur) {
					a.Onboarding.SelectedLocalModel.Set(models[0])
				}
			}
			if a.Onboarding.LocalStatusError != nil {
				a.Onboarding.LocalStatusError.Set(isErr)
			}
			if a.Onboarding.LocalStatusText != nil {
				a.Onboarding.LocalStatusText.Set(buildMsg(lang))
			}
		})
	}
	ep, err := validateOnboardingLoopbackEndpoint(mode, endpoint)
	if err != nil {
		postStatus(nil, true, func(lang Language) string {
			return v071Label(lang, "local_err_bad_endpoint")
		})
		return
	}
	tokCopy := []byte(strings.TrimSpace(apiKey))
	go func(mySeq uint64, targetMode config.LocalRuntimeMode, cleanEP string, draftTok []byte) {
		defer config.ZeroBytes(draftTok)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		reachable, authReq, models, emptyKey := a.runOnboardingLocalLoopbackProbe(ctx, targetMode, cleanEP, draftTok)
		if isStale() {
			return
		}
		switch {
		case reachable && len(models) > 0:
			postStatus(models, false, func(lang Language) string {
				return fmt.Sprintf("%s · %d", v050Label(lang, "local_connected"), len(models))
			})
		case authReq:
			postStatus(nil, true, func(lang Language) string {
				return v050Label(lang, "local_auth_required")
			})
		case reachable:
			postStatus(nil, false, func(lang Language) string {
				return v050Label(lang, emptyKey)
			})
		default:
			postStatus(nil, true, func(lang Language) string {
				return v050Label(lang, "local_offline_hint")
			})
		}
	}(seq, mode, ep, tokCopy)
}

func (a *DesktopApp) applyOnboardingLocalBackend(backend, endpoint, apiKey, modelID string, syncQS func(), refreshTrayFn func()) {
	if a == nil || a.Core == nil {
		return
	}
	mode, ok := parseOnboardingLocalMode(backend)
	if !ok {
		return
	}
	selSeq := a.nextProviderSelectionSeq()
	a.localProbeSeq.Add(1)
	isStale := func() bool {
		return !a.isCurrentProviderSelectionSeq(selSeq)
	}
	cleanModel := strings.TrimSpace(modelID)
	rawKey := []byte(strings.TrimSpace(apiKey))
	postLocalStatus := func(isErr bool, markReady bool, clearDraft bool, buildMsg func(Language) string) {
		if isStale() || a.Dispatcher == nil {
			return
		}
		a.Dispatcher.Post(WindowRoleOnboarding, func() {
			if isStale() || a.Onboarding == nil {
				return
			}
			lang := a.currentLangSnapshot()
			if a.Onboarding.Lang != nil {
				lang = a.Onboarding.Lang.Get()
			}
			if markReady && a.Onboarding.ProviderReady != nil {
				a.Onboarding.ProviderReady.Set(true)
			}
			if clearDraft && a.Onboarding.LocalAPIKeyDraft != nil {
				a.Onboarding.LocalAPIKeyDraft.Set("")
			}
			if a.Onboarding.LocalStatusError != nil {
				a.Onboarding.LocalStatusError.Set(isErr)
			}
			if a.Onboarding.LocalStatusText != nil {
				a.Onboarding.LocalStatusText.Set(buildMsg(lang))
			}
		})
	}
	syncOnboardingAfterLocalCommit := func(latest config.Config) {
		if isStale() || a.Dispatcher == nil {
			return
		}
		a.Dispatcher.Post(WindowRoleOnboarding, func() {
			if isStale() || a.Onboarding == nil {
				return
			}
			a.Onboarding.SyncLocalEndpointsFromConfig(latest.LocalLLM)
			if a.Onboarding.SelectedCLIID != nil {
				a.Onboarding.SelectedCLIID.Set("")
			}
			if a.Onboarding.SelectedCLIModel != nil {
				a.Onboarding.SelectedCLIModel.Set("")
			}
			if a.Onboarding.AppliedCLIModel != nil {
				a.Onboarding.AppliedCLIModel.Set("")
			}
			if a.Onboarding.CustomCLIModelDraft != nil {
				a.Onboarding.CustomCLIModelDraft.Set("")
			}
			if a.Onboarding.CLIProbing != nil {
				a.Onboarding.CLIProbing.Set(false)
			}
		})
	}

	if mode == config.LocalRuntimeEmbedded {
		// Store / disabled-download builds fail closed BEFORE touching existing configuration.
		if buildflags.DisableExternalRuntimeDownload || buildflags.IsStoreBuild() {
			config.ZeroBytes(rawKey)
			postLocalStatus(true, false, false, func(lang Language) string {
				return storeLabel(lang, "local_err_store_disabled")
			})
			return
		}
		activeModelID := config.DefaultLocalModelID
		servedModel := config.DefaultOllamaVisionModel
		customGGUF := ""
		if spec, found := config.LookupLocalModel(cleanModel); found {
			activeModelID = spec.ID
			servedModel = spec.ServedModelName
		} else if strings.HasSuffix(strings.ToLower(cleanModel), ".gguf") {
			customGGUF = cleanModel
		} else if cleanModel != "" {
			activeModelID = cleanModel
			servedModel = cleanModel
		}
		commitEmbeddedConfig := func() (config.Config, error) {
			a.providerCommitMu.Lock()
			if isStale() {
				a.providerCommitMu.Unlock()
				return config.Config{}, errStalePlatformVerify
			}
			if _, err := a.Core.SaveConfigPatch(func(c *config.Config) {
				c.Profile = config.ProfileCustom
				c.Provider.Active = config.ProviderCustom
				c.Provider.CustomProtocol = config.CustomProtocolOpenAI
				c.Provider.OpenRouterRealtime = false
				c.Provider.OpenAIResponsesWS = false
				c.LocalLLM.Enabled = true
				c.LocalLLM.RuntimeMode = config.LocalRuntimeEmbedded
				c.LocalLLM.ActiveModelID = activeModelID
				if customGGUF != "" {
					c.LocalLLM.CustomGGUFPath = customGGUF
				}
				c.Provider.CustomBaseURL = c.LocalLLM.LoopbackBaseURLForMode(config.LocalRuntimeEmbedded)
				c.Provider.CustomModel = servedModel
				c.Decision.Strategy = config.DecisionStrategyLocalOnly
				c.Decision.Backend = config.DecisionBackendLocal
				c.Grounding.Enabled = false
				c.Planner.Enabled = false
				c.Planner.CLIBridge = config.CLIBridgeNone
				c.Planner.CLIBridgeModel = ""
				c.Planner.CLIBridgeTier2OptIn = false
				c.Fallback.Enabled = false
			}); err != nil {
				a.providerCommitMu.Unlock()
				return config.Config{}, err
			}
			a.providerCommitMu.Unlock()
			if isStale() {
				return config.Config{}, errStalePlatformVerify
			}
			latest := a.Core.Config()
			a.syncSettingsConfigAndKeys(latest)
			syncOnboardingAfterLocalCommit(latest)
			if syncQS != nil {
				syncQS()
			}
			if refreshTrayFn != nil {
				refreshTrayFn()
			}
			return latest, nil
		}
		go func() {
			defer config.ZeroBytes(rawKey)
			if a.Settings == nil || a.Settings.LocalLLM == nil {
				postLocalStatus(true, false, false, func(lang Language) string {
					return v050Label(lang, "local_no_launcher")
				})
				return
			}
			sec := a.Settings.LocalLLM
			statusCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			snap := LocalLLMSnapshot{PackageFlavor: "thin"}
			if sec.OnRefreshStatus != nil {
				if s, err := sec.OnRefreshStatus(statusCtx); err == nil {
					snap = s
				}
			}
			if isStale() {
				return
			}
			if snap.RuntimeInstalled && (customGGUF != "" || slices.Contains(snap.DownloadedModels, activeModelID)) {
				if _, err := commitEmbeddedConfig(); err != nil {
					if errors.Is(err, errStalePlatformVerify) || isStale() {
						return
					}
					postLocalStatus(true, false, false, func(lang Language) string {
						return localizedSettingsError(lang, err)
					})
					return
				}
				a.onboardingLocalDLSeq.CompareAndSwap(selSeq, 0)
				a.syncOnboardingLocalDownload(LocalLLMSnapshot{})
				postLocalStatus(false, true, false, func(lang Language) string {
					return v050Label(lang, "local_connected") + " · " + servedModel
				})
				return
			}
			a.ipcMu.Lock()
			lc := a.launcherClient
			a.ipcMu.Unlock()
			if lc == nil || sec.OnDownloadModel == nil {
				postLocalStatus(true, false, false, func(lang Language) string {
					return v050Label(lang, "local_no_launcher")
				})
				return
			}
			mirrorEnabled := a.Core.Config().LocalLLM.MirrorEnabled
			a.onboardingLocalDLSeq.Store(selSeq)
			a.syncOnboardingLocalDownload(LocalLLMSnapshot{DownloadingID: activeModelID, DownloadPercent: 0})
			dlCtx, dlCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer dlCancel()
			dlSnap, dlErr := sec.OnDownloadModel(dlCtx, activeModelID, mirrorEnabled)
			if isStale() {
				return
			}
			if dlErr != nil {
				a.onboardingLocalDLSeq.CompareAndSwap(selSeq, 0)
				a.syncOnboardingLocalDownload(LocalLLMSnapshot{})
				postLocalStatus(true, false, false, func(lang Language) string {
					return localizeLocalLLMError(lang, dlErr.Error())
				})
				return
			}
			if dlSnap.ErrorText != "" {
				a.onboardingLocalDLSeq.CompareAndSwap(selSeq, 0)
				a.syncOnboardingLocalDownload(dlSnap)
				postLocalStatus(true, false, false, func(lang Language) string {
					return localizeLocalLLMError(lang, dlSnap.ErrorText)
				})
				return
			}
			// Only persist embedded config AFTER runtime/model is ready or download started cleanly.
			if _, err := commitEmbeddedConfig(); err != nil {
				a.onboardingLocalDLSeq.CompareAndSwap(selSeq, 0)
				if errors.Is(err, errStalePlatformVerify) || isStale() {
					return
				}
				a.syncOnboardingLocalDownload(LocalLLMSnapshot{})
				postLocalStatus(true, false, false, func(lang Language) string {
					return localizedSettingsError(lang, err)
				})
				return
			}
			a.syncOnboardingLocalDownload(dlSnap)
			if dlSnap.DownloadingID != "" && a.Dispatcher != nil {
				sec.StartDownloadPolling(func(fn func()) {
					a.Dispatcher.Post(WindowRoleSettings, fn)
				})
			} else if dlSnap.ErrorText == "" {
				a.onboardingLocalDLSeq.CompareAndSwap(selSeq, 0)
				postLocalStatus(false, true, false, func(lang Language) string {
					return v050Label(lang, "local_connected") + " · " + servedModel
				})
			}
		}()
		return
	}

	ep, err := validateOnboardingLoopbackEndpoint(mode, endpoint)
	if err != nil {
		config.ZeroBytes(rawKey)
		postLocalStatus(true, false, false, func(lang Language) string {
			return v071Label(lang, "local_err_bad_endpoint")
		})
		return
	}
	effModel := cleanModel
	if effModel == "" {
		effModel = config.DefaultOllamaVisionModel
	}
	go func(targetMode config.LocalRuntimeMode, cleanEP, mdl string, tok []byte) {
		defer config.ZeroBytes(tok)
		// Verify loopback reachability before committing config or marking ProviderReady=true.
		probeCtx, probeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		reachable, authReq, _, _ := a.runOnboardingLocalLoopbackProbe(probeCtx, targetMode, cleanEP, tok)
		probeCancel()
		if isStale() {
			return
		}
		if authReq {
			postLocalStatus(true, false, false, func(lang Language) string {
				return v050Label(lang, "local_auth_required")
			})
			return
		}
		if !reachable {
			postLocalStatus(true, false, false, func(lang Language) string {
				return v050Label(lang, "local_offline_hint")
			})
			return
		}
		curLocal := a.Core.Config().LocalLLM
		var keySlot config.SecretKey
		savedEP := ""
		switch targetMode {
		case config.LocalRuntimeLemonade:
			keySlot = config.SecretKeyLocalLemonadeAPIKey
			savedEP = curLocal.EffectiveLemonadeBaseURL()
		case config.LocalRuntimeOMLX:
			keySlot = config.SecretKeyLocalOMLXAPIKey
			savedEP = curLocal.EffectiveOMLXBaseURL()
		}
		var updates map[config.SecretKey][]byte
		var deletes []config.SecretKey
		if keySlot != "" {
			if len(tok) > 0 {
				updates = map[config.SecretKey][]byte{keySlot: bytes.Clone(tok)}
			} else if prevOrig, nextOrig := normalizedOriginFromURL(savedEP), normalizedOriginFromURL(cleanEP); prevOrig != "" && nextOrig != "" && prevOrig != nextOrig {
				deletes = []config.SecretKey{keySlot}
			}
		}
		defer func() {
			for k, v := range updates {
				config.ZeroBytes(v)
				delete(updates, k)
			}
		}()
		a.providerCommitMu.Lock()
		if isStale() {
			a.providerCommitMu.Unlock()
			return
		}
		_, err := a.Core.CommitPlatformBundleFromLatest(func(latest config.Config) (config.Config, error) {
			if isStale() {
				return latest, errStalePlatformVerify
			}
			next := latest.Clone()
			next.Profile = config.ProfileCustom
			next.Provider.Active = config.ProviderCustom
			next.Provider.CustomProtocol = config.CustomProtocolOpenAI
			next.Provider.OpenRouterRealtime = false
			next.Provider.OpenAIResponsesWS = false
			next.LocalLLM.Enabled = true
			next.LocalLLM.RuntimeMode = targetMode
			switch targetMode {
			case config.LocalRuntimeOllama:
				next.LocalLLM.OllamaModel = mdl
				next.LocalLLM.OllamaBaseURL = cleanEP
				next.Provider.CustomBaseURL = next.LocalLLM.EffectiveOllamaBaseURL()
			case config.LocalRuntimeLMStudio:
				next.LocalLLM.LMStudioModel = mdl
				next.LocalLLM.LMStudioBaseURL = cleanEP
				next.Provider.CustomBaseURL = next.LocalLLM.EffectiveLMStudioBaseURL()
			case config.LocalRuntimeLemonade:
				next.LocalLLM.LemonadeModel = mdl
				next.LocalLLM.LemonadeBaseURL = cleanEP
				next.Provider.CustomBaseURL = next.LocalLLM.EffectiveLemonadeBaseURL()
			case config.LocalRuntimeOMLX:
				next.LocalLLM.OMLXModel = mdl
				next.LocalLLM.OMLXBaseURL = cleanEP
				next.Provider.CustomBaseURL = next.LocalLLM.EffectiveOMLXBaseURL()
			}
			next.Provider.CustomModel = mdl
			next.Decision.Strategy = config.DecisionStrategyLocalOnly
			next.Decision.Backend = config.DecisionBackendLocal
			next.Grounding.Enabled = false
			next.Planner.Enabled = false
			next.Planner.CLIBridge = config.CLIBridgeNone
			next.Planner.CLIBridgeModel = ""
			next.Planner.CLIBridgeTier2OptIn = false
			next.Fallback.Enabled = false
			return next, nil
		}, updates, deletes)
		a.providerCommitMu.Unlock()
		if err != nil {
			if errors.Is(err, errStalePlatformVerify) || isStale() {
				return
			}
			postLocalStatus(true, false, false, func(lang Language) string {
				return localizedSettingsError(lang, err)
			})
			return
		}
		if isStale() {
			return
		}
		latest := a.Core.Config()
		a.syncSettingsConfigAndKeys(latest)
		syncOnboardingAfterLocalCommit(latest)
		postLocalStatus(false, true, len(tok) > 0, func(lang Language) string {
			return v050Label(lang, "local_connected") + " · " + mdl
		})
		if syncQS != nil {
			syncQS()
		}
		if refreshTrayFn != nil {
			refreshTrayFn()
		}
	}(mode, ep, effModel, rawKey)
}

func summarizeActiveProvider(cfg config.Config) string {
	switch cfg.Provider.Active {
	case config.ProviderQwen:
		return "Bailian · " + cfg.Provider.ActiveModel()
	case config.ProviderGemini:
		return "Gemini · " + cfg.Provider.ActiveModel()
	case config.ProviderOpenAI:
		return "OpenAI · " + cfg.Provider.ActiveModel()
	case config.ProviderDoubao:
		return "Doubao · " + cfg.Provider.ActiveModel()
	case config.ProviderCustom:
		if config.IsLoopbackEndpoint(cfg.Provider.CustomBaseURL) {
			return "Local · " + cfg.Provider.ActiveModel()
		}
		return "Custom · " + cfg.Provider.ActiveModel()
	default:
		return ""
	}
}

func isProviderReadyForConfig(cfg config.Config, hasActiveKey bool) bool {
	if cfg.Provider.Active == config.ProviderMock {
		return false
	}
	if cfg.Provider.Active == config.ProviderCustom && config.IsLoopbackEndpoint(cfg.Provider.CustomBaseURL) {
		return true
	}
	return hasActiveKey
}

func deriveTrayState(lang Language, cfg config.Config, hasActiveKey bool, perms control.PermissionSnapshot, busy bool, shortcutLabel string, liveBarVisible *bool) TrayState {
	aiConfigured := isProviderReadyForConfig(cfg, hasActiveKey)
	summary := ""
	if aiConfigured {
		summary = summarizeActiveProvider(cfg)
	}
	needsPerms := strings.EqualFold(perms.ScreenRecording, "denied") ||
		strings.EqualFold(perms.ScreenRecording, "not_determined") ||
		(!perms.ScreenGranted() && !strings.EqualFold(perms.ScreenRecording, "not_required") && !strings.EqualFold(perms.ScreenRecording, "unknown"))
	return TrayState{
		Lang:                  lang,
		AIConfigured:          aiConfigured,
		AISummary:             summary,
		NeedsPermissionAction: needsPerms,
		Busy:                  busy,
		LiveBarVisible:        liveBarVisible,
		ShortcutLabel:         shortcutLabel,
	}
}

func buildQuickSettingsAIModelCards(lang Language, cfg config.Config, hasKeyFn func(config.SecretKey) bool) []QuickSettingsAIModelCard {
	cards := defaultQuickSettingsAIModelCards(lang)
	hasKey := func(sk config.SecretKey) bool {
		return hasKeyFn != nil && hasKeyFn(sk)
	}
	for i := range cards {
		switch cards[i].ID {
		case "bailian_qwen38":
			cards[i].Configured = hasKey(config.SecretKeyQwenAPIKey)
			cards[i].Active = cfg.Provider.Active == config.ProviderQwen
		case "gemini_4_live":
			cards[i].Configured = hasKey(config.SecretKeyGeminiAPIKey)
			cards[i].Active = cfg.Provider.Active == config.ProviderGemini
		case "openai_realtime":
			cards[i].Configured = hasKey(config.SecretKeyOpenAIAPIKey)
			cards[i].Active = cfg.Provider.Active == config.ProviderOpenAI
		}
	}
	return cards
}

func quickSettingsSkillsFromRegistry(reg *skills.Registry) []QuickSettingsSkillItem {
	if reg == nil {
		return nil
	}
	docs := reg.List()
	out := make([]QuickSettingsSkillItem, 0, len(docs))
	for _, doc := range docs {
		out = append(out, QuickSettingsSkillItem{
			ID:          doc.Name,
			Name:        doc.Name,
			Description: doc.Description,
			Community:   doc.Trust == skills.TrustUserLocal,
		})
	}
	return out
}

func (a *DesktopApp) currentTrayState(lang Language) TrayState {
	cfg := config.DefaultConfig()
	if a.Core != nil {
		cfg = a.Core.Config()
	}
	hasActiveKey := false
	if a.Core != nil {
		if sk := cfg.Provider.ActiveSecretKey(); sk != "" {
			if has, err := a.Core.HasAPIKey(sk); err == nil {
				hasActiveKey = has
			}
		}
	}
	perms := control.PermissionSnapshot{
		ScreenRecording: string(mygoadapter.PermissionUnknown),
		Microphone:      string(mygoadapter.PermissionUnknown),
	}
	if v, ok := a.lastPerms.Load().(control.PermissionSnapshot); ok {
		perms = v
	}
	busy := a.turnBusy.Load() || (a.Core != nil && a.Core.PTTLeaseSnapshot().Active)
	shortcut := formatShortcutDisplayLabel(cfg.UI.EffectiveTogglePTTHotkey())
	liveVisible := a.liveBarVisible.Load()
	st := deriveTrayState(lang, cfg, hasActiveKey, perms, busy, shortcut, &liveVisible)
	st.SessionCostSummary = a.sessionCostCompact(lang)
	a.execTaskStatusMu.Lock()
	st.ExecTaskRunning = a.execTaskRunning
	st.ExecTaskPhaseLabel = a.execTaskTrayLabel
	a.execTaskStatusMu.Unlock()
	return st
}

func (a *DesktopApp) handleLocalMute() {
	if a == nil || a.Core == nil {
		return
	}
	a.pttStateMu.Lock()
	wasOpeningHF := a.handsFreeOpening
	a.handsFreeSeq++
	a.handsFreeOpening = false
	a.pttStateMu.Unlock()

	lease := a.Core.PTTLeaseSnapshot()
	pol, hasPol := a.Core.ActivePolicy()
	liveActive := hasPol && a.Core.ActiveSandboxID() == ""
	cfg := a.Core.Config()
	wasHandsFree := wasOpeningHF ||
		(lease.Active && lease.Source == PTTSourceHandsFree) ||
		(liveActive && pol.HandsFreeAllowed() && cfg.Audio.HandsFreeEnabled)
	if wasHandsFree {
		a.handsFreeMutedByLocalCmd.Store(true)
	} else if lease.Active {
		a.handsFreeMutedByLocalCmd.Store(false)
	}
	a.Core.AbortPTT(PTTSourceAny, 0, false)
}

func (a *DesktopApp) handleLocalUnmute() {
	if a == nil || a.Core == nil {
		return
	}
	if a.Core.PTTLeaseSnapshot().Active {
		return
	}
	pol, hasPol := a.Core.ActivePolicy()
	liveActive := hasPol && a.Core.ActiveSandboxID() == ""
	cfg := a.Core.Config()
	hfWanted := a.handsFreeMutedByLocalCmd.Load() ||
		(liveActive && pol.HandsFreeAllowed() && cfg.Audio.HandsFreeEnabled)
	if hfWanted && liveActive && pol.HandsFreeAllowed() {
		a.pttStateMu.Lock()
		if a.handsFreeOpening {
			a.pttStateMu.Unlock()
			return
		}
		a.handsFreeSeq++
		seq := a.handsFreeSeq
		a.handsFreeOpening = true
		a.pttStateMu.Unlock()
		go a.startHandsFreeCapture(seq)
		return
	}
	a.handsFreeMutedByLocalCmd.Store(false)
	if a.QuickInput != nil && a.QuickInput.OnToggleMic != nil {
		a.QuickInput.OnToggleMic()
	}
}

func (a *DesktopApp) startHandsFreeCapture(seq uint64) bool {
	if a == nil || a.Core == nil {
		return false
	}
	clearOpening := func() {
		a.pttStateMu.Lock()
		if a.handsFreeSeq == seq {
			a.handsFreeOpening = false
		}
		a.pttStateMu.Unlock()
	}
	a.pttStateMu.Lock()
	cancelled := !a.handsFreeOpening || a.handsFreeSeq != seq
	a.pttStateMu.Unlock()
	if cancelled {
		return false
	}
	// Lease-first atomic start so a lease conflict never aborts another source's active mic.
	if err := a.Core.StartHandsFreeAtomic(); err != nil {
		clearOpening()
		if a.Dispatcher != nil {
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				if a.QuickInput != nil && a.QuickInput.ErrorText != nil {
					iss := control.ClassifyError(err)
					a.QuickInput.ErrorText.Set(iss.Title(string(a.QuickInput.Lang.Get())))
				}
			})
		}
		return false
	}
	a.pttStateMu.Lock()
	cancelledAfter := !a.handsFreeOpening || a.handsFreeSeq != seq
	if a.handsFreeSeq == seq {
		a.handsFreeOpening = false
	}
	a.pttStateMu.Unlock()
	if cancelledAfter {
		a.Core.AbortMicIfOwnedBy(PTTSourceHandsFree)
		return false
	}
	a.handsFreeMutedByLocalCmd.Store(false)
	return true
}

func (a *DesktopApp) switchAIModel(cardID string, openSetup func(config.PlatformID), syncQS func(), refreshTrayFn func()) {
	if a == nil || a.Core == nil || a.QuickInput == nil || a.QuickInput.QuickSettings == nil {
		return
	}
	qs := a.QuickInput.QuickSettings
	var targetPlatform config.PlatformID
	switch cardID {
	case "bailian_qwen38":
		targetPlatform = config.PlatformBailian
	case "gemini_4_live":
		targetPlatform = config.PlatformGemini
	case "openai_realtime":
		targetPlatform = config.PlatformOpenAI
	default:
		return
	}
	spec, ok := config.LookupPlatform(targetPlatform)
	if !ok {
		return
	}
	if syncQS == nil {
		syncQS = a.triggerQuickSettingsSync
	}
	if refreshTrayFn == nil {
		refreshTrayFn = a.triggerTrayRefresh
	}
	postNotice := func(msg string) {
		if a.Dispatcher == nil {
			return
		}
		a.Dispatcher.Post(WindowRoleQuickInput, func() {
			if qs.ActiveSwitchNotice != nil {
				qs.ActiveSwitchNotice.Set(msg)
			}
		})
	}
	postLocalizedNotice := func(build func(lang Language) string) {
		if a.Dispatcher == nil {
			return
		}
		a.Dispatcher.Post(WindowRoleQuickInput, func() {
			if qs.ActiveSwitchNotice == nil {
				return
			}
			lang := a.currentLangSnapshot()
			if qs.Lang != nil {
				lang = qs.Lang.Get()
			}
			qs.ActiveSwitchNotice.Set(build(lang))
		})
	}
	hasKey, _ := a.Core.HasAPIKey(spec.PrimaryKey)
	if !hasKey {
		postLocalizedNotice(func(lang Language) string {
			return fmt.Sprintf(v071Label(lang, "err_need_api_key_fmt"), spec.DisplayName)
		})
		if openSetup != nil {
			openSetup(targetPlatform)
		}
		return
	}
	curCfg := a.Core.Config()
	nextCfg, _, err := config.BuildPlatformConfigPatch(curCfg, targetPlatform, "", "", curCfg.Provider.WorkspaceID)
	if err != nil {
		postLocalizedNotice(func(lang Language) string {
			return localizedSettingsError(lang, err)
		})
		syncQS()
		return
	}
	// Validate and probe target candidate config BEFORE mutating persisted config or tearing down any live session.
	probeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, probeErr := a.Core.testProviderConnection(probeCtx, nextCfg, spec.PrimaryKey, nil, false); probeErr != nil {
		postLocalizedNotice(func(lang Language) string {
			sanitized := localizedSettingsError(lang, probeErr)
			return fmt.Sprintf(v071Label(lang, "err_switch_failed_fmt"), sanitized)
		})
		syncQS()
		return
	}

	needReauth, saveErr := a.Core.CommitPlatformBundleFromLatest(func(latest config.Config) (config.Config, error) {
		patched, _, patchErr := config.BuildPlatformConfigPatch(latest, targetPlatform, "", "", latest.Provider.WorkspaceID)
		if patchErr != nil {
			return latest, patchErr
		}
		return patched, nil
	}, nil, nil)
	if saveErr != nil {
		postLocalizedNotice(func(lang Language) string {
			sanitized := localizedSettingsError(lang, saveErr)
			return fmt.Sprintf(v071Label(lang, "err_switch_failed_fmt"), sanitized)
		})
		if syncQS != nil {
			syncQS()
		}
		return
	}
	if needReauth {
		if a.Dispatcher != nil {
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				if a.LiveBar != nil && a.LiveBar.Phase != nil && a.LiveBar.Phase.Get() != control.SessionPhaseStoppedForSafety {
					a.LiveBar.SetPhase(control.SessionPhaseStopped)
				}
			})
		}
		postLocalizedNotice(func(lang Language) string {
			return fmt.Sprintf(v071Label(lang, "status_switched_reconnect_fmt"), spec.DisplayName)
		})
		if syncQS != nil {
			syncQS()
		}
		if refreshTrayFn != nil {
			refreshTrayFn()
		}
		return
	}
	postNotice("")
	if syncQS != nil {
		syncQS()
	}
	if refreshTrayFn != nil {
		refreshTrayFn()
	}
}

func isVercelAIGatewayURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	if !strings.EqualFold(u.Hostname(), "ai-gateway.vercel.sh") {
		return false
	}
	p := u.Port()
	return p == "" || p == "443"
}

func (a *DesktopApp) currentLangSnapshot() Language {
	if v, ok := a.lastLang.Load().(Language); ok && v != "" {
		return v
	}
	return LangEN
}

func (a *DesktopApp) persistLiveBarState(anchorX, anchorY float64, edge string, collapsed bool) {
	if a == nil || a.Core == nil || a.opts.SmokeExit {
		return
	}
	if !isFiniteFloat64(anchorX) || !isFiniteFloat64(anchorY) {
		return
	}
	switch edge {
	case "", "top", "left", "right", "bottom":
	default:
		edge = ""
	}
	seq := a.liveBarAnchorSeq.Add(1)
	go func(mySeq uint64, x, y float64, e string, col bool) {
		a.prefSaveMu.Lock()
		defer a.prefSaveMu.Unlock()
		if a.liveBarAnchorSeq.Load() != mySeq {
			return
		}
		if err := a.Core.SaveUIPatch(func(u *config.UIConfig) {
			u.LiveBarAnchorX = x
			u.LiveBarAnchorY = y
			u.LiveBarAnchorSet = true
			u.LiveBarAnchorEdge = e
			u.LiveBarCollapsed = col
		}); err != nil {
			a.Logger.Warn("persist livebar anchor failed", "err", err)
		}
	}(seq, anchorX, anchorY, edge, collapsed)
}

func (a *DesktopApp) persistCustomInstructions(text string) {
	if a == nil || a.Core == nil || a.opts.SmokeExit {
		return
	}
	clamped := clampRunes(text, MaxCustomInstructionsRunes)
	seq := a.customInstrSeq.Add(1)
	a.customInstrTimerMu.Lock()
	if a.customInstrTimer != nil {
		a.customInstrTimer.Stop()
		a.customInstrTimer = nil
	}
	a.customInstrTimer = time.AfterFunc(400*time.Millisecond, func() {
		a.prefSaveMu.Lock()
		defer a.prefSaveMu.Unlock()
		if a.customInstrSeq.Load() != seq {
			return
		}
		if err := a.Core.SaveUIPatch(func(u *config.UIConfig) {
			u.CustomInstructions = clamped
		}); err != nil {
			a.Logger.Warn("persist custom instructions failed", "err", err)
			return
		}
		if a.Dispatcher != nil {
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				if a.customInstrSeq.Load() != seq {
					return
				}
				if a.QuickInput != nil && a.QuickInput.QuickSettings != nil {
					a.QuickInput.QuickSettings.MarkCustomInstructionsApplied(clamped)
				}
			})
		}
	})
	a.customInstrTimerMu.Unlock()
}

func isWaylandSession() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(os.Getenv("XDG_SESSION_TYPE")), "wayland") ||
		strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) != ""
}

func shouldShowTrayForShowInMode(goos string, mode QuickSettingsShowIn) bool {
	if goos != "darwin" {
		return true
	}
	return mode != ShowInDock
}

func applyShowInModeOnMain(mode QuickSettingsShowIn, tray *mygo.Tray) {
	if runtime.GOOS == "darwin" {
		if mode == ShowInMenuBar {
			mygo.App.SetActivationPolicy(mygo.ActivationPolicyAccessory)
		} else {
			mygo.App.SetActivationPolicy(mygo.ActivationPolicyRegular)
		}
	}
	if tray != nil {
		tray.SetVisible(shouldShowTrayForShowInMode(runtime.GOOS, mode))
	}
}

// Run launches the MyGo native GPU desktop event loop wired to all protected windows,
// dynamic multi-display Overlay rebuild, System Tray, and Carbon/Win32 GlobalShortcut.
func (a *DesktopApp) Run() error {
	defer a.Close()

	// Declare all 8 supported languages before native OS locale lookup / Run() (Issue #11).
	mygo.App.SetLanguages("en", "zh-Hans", "zh-Hant", "ja", "de", "ko", "es", "fr")

	if !a.opts.SmokeExit {
		// Audit P1-1: Honor persisted ShowInMode ("menubar" -> Accessory, "dock"/"both" -> Regular)
		// while dive-launcher stays LSUIElement and dive-approval runs as ActivationPolicyAccessory.
		initShowIn := QuickSettingsShowIn(a.Core.Config().UI.EffectiveShowInMode())
		if initShowIn == ShowInMenuBar {
			mygo.App.SetActivationPolicy(mygo.ActivationPolicyAccessory)
		} else {
			mygo.App.SetActivationPolicy(mygo.ActivationPolicyRegular)
		}
		// Audit P1-2: Enforce single desktop instance; secondary launches forward focus to the existing window.
		if !mygo.App.RequestSingleInstanceLock() {
			a.Logger.Info("another Dive Makeup desktop instance is already running; handing off focus")
			return nil
		}
	}

	var quitting atomic.Bool
	offBeforeQuit := mygo.App.OnBeforeQuit(func(_ *mygo.QuitEvent) {
		quitting.Store(true)
		a.companionQuitting.Store(true)
		a.cancelCursorCompanionAsync()
		a.Settings.ClearDraft()
		mygo.GlobalShortcut.UnregisterAll()
	})
	defer offBeforeQuit()
	offQuitCanceled := mygo.App.OnQuitCanceled(func() {
		quitting.Store(false)
		a.companionQuitting.Store(false)
	})
	defer offQuitCanceled()

	mygo.App.WhenReady(func() {
		// Wire live OS cursor screen-point source for the Option 1A 60fps mouse-following AI cursor
		// companion. MyGo's Screen.CursorScreenPoint dispatches safely via onMainValue and returns
		// logical DIPs on macOS, Windows, and Linux X11; Wayland forbids global pointer queries.
		if runtime.GOOS == "linux" && strings.EqualFold(os.Getenv("XDG_SESSION_TYPE"), "wayland") {
			a.setCursorPointFn(nil)
		} else {
			a.setCursorPointFn(func() (domain.Point, bool) {
				if quitting.Load() || a.companionQuitting.Load() {
					return domain.Point{}, false
				}
				pt := mygo.Screen.CursorScreenPoint()
				p := domain.Point{X: float64(pt.X), Y: float64(pt.Y)}
				if !p.Valid() {
					return domain.Point{}, false
				}
				return p, true
			})
		}
		// Declare all 8 supported languages to MyGo so native OS locale matching works cross-platform.
		mygo.App.SetLanguages("en", "zh-Hans", "zh-Hant", "ja", "de", "ko", "es", "fr")
		queryOSLocales := func() []string {
			locs := mygo.App.PreferredLanguages()
			if cur := strings.TrimSpace(mygo.App.Locale()); cur != "" {
				locs = append(locs, cur)
			}
			locs = append(locs, detectEnvLocales()...)
			return locs
		}
		// Immediately sync UI language to OS preferred language whenever effective preference is "system"
		// (either persisted "system" when no -lang override, OR explicit "-lang system"; Astra R11/P3-1).
		if !a.opts.SmokeExit {
			followSystem := (!a.opts.LangExplicit && NormalizeLanguagePref(a.Core.Config().UI.Language) == LangSystem) ||
				(a.opts.LangExplicit && a.opts.Lang == LangSystem)
			if followSystem {
				osLang := ResolveSystemLanguage(queryOSLocales()...)
				a.lastLang.Store(osLang)
				a.Core.SetEffectiveLanguage(osLang)
				a.LiveBar.Lang.Set(osLang)
				a.LiveBar.StatusText.Set(a.LiveBar.effectiveStatusText(osLang, a.LiveBar.Phase.Get()))
				a.triggerQuickSettingsSync()
				a.triggerTrayRefresh()
			}
		}

		// Set native Dock icon (macOS dev/bundled runs) and initialize window protection mode.
		if rawIcon := appIconPNGBytes(); len(rawIcon) > 0 {
			_ = mygo.App.Dock.SetIcon(rawIcon)
		}
		hideFromShare := a.Core.Config().Privacy.HideWindowsFromScreenShare
		a.hideFromScreenShare.Store(hideFromShare)

		activeWorkAreaForPoint := func(x, y int) domain.Rect {
			displays := mygo.Screen.Displays()
			if len(displays) == 0 {
				return domain.Rect{X: 0, Y: 0, Width: 1280, Height: 720}
			}
			target := displays[0]
			found := false
			for _, d := range displays {
				if d.Primary && !found {
					target = d
				}
				if x >= d.Bounds.X && x < d.Bounds.X+d.Bounds.Width && y >= d.Bounds.Y && y < d.Bounds.Y+d.Bounds.Height {
					target = d
					found = true
					break
				}
			}
			wa := domain.Rect{
				X: float64(target.WorkArea.X), Y: float64(target.WorkArea.Y),
				Width: float64(target.WorkArea.Width), Height: float64(target.WorkArea.Height),
			}
			if !wa.Valid() {
				wa = domain.Rect{
					X: float64(target.Bounds.X), Y: float64(target.Bounds.Y),
					Width: float64(target.Bounds.Width), Height: float64(target.Bounds.Height),
				}
			}
			if !wa.Valid() {
				return domain.Rect{X: 0, Y: 0, Width: 1280, Height: 720}
			}
			return wa
		}
		activeWorkAreaForRect := func(x, y, w, h int) domain.Rect {
			displays := mygo.Screen.Displays()
			if len(displays) == 0 {
				return domain.Rect{X: 0, Y: 0, Width: 1280, Height: 720}
			}
			if w <= 0 || h <= 0 {
				return activeWorkAreaForPoint(x, y)
			}
			bestIdx := -1
			bestArea := 0.0
			winRect := domain.Rect{X: float64(x), Y: float64(y), Width: float64(w), Height: float64(h)}
			for i, d := range displays {
				b := domain.Rect{
					X: float64(d.Bounds.X), Y: float64(d.Bounds.Y),
					Width: float64(d.Bounds.Width), Height: float64(d.Bounds.Height),
				}
				inter := intersectRect(winRect, b)
				if inter.Valid() {
					area := inter.Width * inter.Height
					if area > bestArea {
						bestArea = area
						bestIdx = i
					}
				}
			}
			if bestIdx < 0 {
				return activeWorkAreaForPoint(x+w/2, y+h/2)
			}
			target := displays[bestIdx]
			wa := domain.Rect{
				X: float64(target.WorkArea.X), Y: float64(target.WorkArea.Y),
				Width: float64(target.WorkArea.Width), Height: float64(target.WorkArea.Height),
			}
			if !wa.Valid() {
				wa = domain.Rect{
					X: float64(target.Bounds.X), Y: float64(target.Bounds.Y),
					Width: float64(target.Bounds.Width), Height: float64(target.Bounds.Height),
				}
			}
			if !wa.Valid() {
				return domain.Rect{X: 0, Y: 0, Width: 1280, Height: 720}
			}
			return wa
		}

		// 1. LiveBar (compact 260×44 non-focusing floating island, 44×44 mini-orb collapsible)
		// anchored cleanly via saved anchor or ComputeLiveBarAnchor respecting WorkArea-first semantics.
		liveOpts := LiveBarWindowOptions(a.LiveBar)
		computePrimaryLiveBarPos := func(dock config.LiveBarDock, w, h int) *mygo.Point {
			initDisplays := mygo.Screen.Displays()
			if len(initDisplays) == 0 {
				return nil
			}
			prim := initDisplays[0]
			for _, d := range initDisplays {
				if d.Primary {
					prim = d
					break
				}
			}
			waRect := domain.Rect{
				X: float64(prim.WorkArea.X), Y: float64(prim.WorkArea.Y),
				Width: float64(prim.WorkArea.Width), Height: float64(prim.WorkArea.Height),
			}
			boundsRect := domain.Rect{
				X: float64(prim.Bounds.X), Y: float64(prim.Bounds.Y),
				Width: float64(prim.Bounds.Width), Height: float64(prim.Bounds.Height),
			}
			pt := ComputeLiveBarAnchor(dock, float64(w), float64(h), waRect, boundsRect, runtime.GOOS)
			return &mygo.Point{X: int(pt.X), Y: int(pt.Y)}
		}
		startUICfg := a.Core.Config().UI
		if !a.opts.SmokeExit && startUICfg.LiveBarAnchorSet {
			wa := activeWorkAreaForPoint(int(startUICfg.LiveBarAnchorX), int(startUICfg.LiveBarAnchorY))
			cx, cy, _ := SnapLiveBarAnchorWithInset(startUICfg.LiveBarAnchorX, startUICfg.LiveBarAnchorY, float64(liveOpts.Width), float64(liveOpts.Height), wa, liveBarSnapEdgeInsetPx)
			liveOpts.Position = &mygo.Point{X: int(cx), Y: int(cy)}
		} else if pos := computePrimaryLiveBarPos(startUICfg.EffectiveLiveBarDock(), liveOpts.Width, liveOpts.Height); pos != nil {
			liveOpts.Position = pos
		}
		liveWin := mygo.NewWindow(liveOpts)
		applyWindowAppIcon(liveWin)
		applyNormalWindowProtection(liveWin, hideFromShare, false)
		liveWin.SetVisibleOnAllWorkspaces(true)
		a.liveBarVisible.Store(!liveOpts.Hidden)

		var inputWin *mygo.Window
		setLiveBarPos := func(x, y int) {
			if a.islandHandoff.ShouldSkipLiveBarWindowOps() {
				return
			}
			a.lastProgrammaticMoveNs.Store(time.Now().UnixNano())
			liveWin.SetPosition(x, y)
		}
		a.LiveBar.DisableManualPointerDrag = isWaylandSession()
		a.LiveBar.OnGetCursorScreenPoint = func() mygo.Point {
			return mygo.Screen.CursorScreenPoint()
		}
		a.LiveBar.OnGetWindowPos = func() (int, int) {
			return liveWin.Position()
		}
		a.LiveBar.OnMoveWindow = func(x, y int) {
			if quitting.Load() || a.islandHandoff.ShouldSkipLiveBarWindowOps() {
				return
			}
			a.cancelLiveBarGlide()
			lw, lh := liveWin.Size()
			if lw <= 0 || lh <= 0 {
				lw, lh = a.LiveBar.DesiredSize()
			}
			wa := activeWorkAreaForRect(x, y, lw, lh)
			cx, cy := float64(x), float64(y)
			maxX := wa.X + wa.Width - float64(lw)
			if maxX < wa.X {
				cx = wa.X
			} else {
				cx = math.Max(wa.X, math.Min(cx, maxX))
			}
			maxY := wa.Y + wa.Height - float64(lh)
			if maxY < wa.Y {
				cy = wa.Y
			} else {
				cy = math.Max(wa.Y, math.Min(cy, maxY))
			}
			setLiveBarPos(int(math.Round(cx)), int(math.Round(cy)))
		}
		a.LiveBar.OnCommitWindowDrag = func(x, y int) {
			if quitting.Load() || a.islandHandoff.ShouldSkipLiveBarWindowOps() {
				return
			}
			a.cancelLiveBarGlide()
			lw, lh := liveWin.Size()
			if lw <= 0 || lh <= 0 {
				lw, lh = a.LiveBar.DesiredSize()
			}
			wa := activeWorkAreaForRect(x, y, lw, lh)
			cx, cy, edge := SnapLiveBarAnchorWithInset(float64(x), float64(y), float64(lw), float64(lh), wa, liveBarSnapEdgeInsetPx)
			curX, curY := liveWin.Position()
			if int(cx) != curX || int(cy) != curY {
				setLiveBarPos(int(cx), int(cy))
			}
			collapsed := a.LiveBar.CollapsedMini != nil && a.LiveBar.CollapsedMini.Peek()
			a.persistLiveBarState(cx, cy, edge, collapsed)
		}
		showLiveBar := func() {
			if a.islandHandoff.ShouldSkipLiveBarWindowOps() {
				return
			}
			liveWin.Show()
			a.liveBarVisible.Store(true)
			a.triggerTrayRefresh()
		}
		hideLiveBar := func() {
			liveWin.Hide()
			a.liveBarVisible.Store(false)
			a.triggerTrayRefresh()
		}
		positionIslandFlushWithLiveBar := func(iw, ih int) {
			if inputWin == nil {
				return
			}
			if iw <= 0 || ih <= 0 {
				iw, ih = a.QuickInput.DesiredSize()
			}
			fallbackWA := activeWorkAreaForPoint(0, 0)
			if cx, cy, ok := a.islandHandoff.AnchoredIslandPos(iw, ih, fallbackWA); ok {
				inputWin.SetPosition(cx, cy)
				return
			}
			lx, ly := liveWin.Position()
			lw, lh := liveWin.Size()
			if lw <= 0 || lh <= 0 {
				lw, lh = a.LiveBar.DesiredSize()
			}
			wa := activeWorkAreaForPoint(lx+lw/2, ly+lh/2)
			iw, ih = clampIslandSizeToWorkArea(iw, ih, wa)
			targetX := float64(lx) + float64(lw-iw)/2.0
			cx, cy, _ := SnapAnchorToWorkArea(targetX, float64(ly), float64(iw), float64(ih), wa)
			inputWin.SetPosition(int(cx), int(cy))
		}
		reclampLiveBarAndIsland := func() {
			a.cancelLiveBarGlide()
			refreshIslandAnchor := func(iw, ih int) {
				if centerX, anchorY, _, ok := a.islandHandoff.PeekAnchor(); ok {
					wa := activeWorkAreaForPoint(int(centerX), int(anchorY))
					a.islandHandoff.RecordAnchor(centerX, anchorY, wa)
					return
				}
				if inputWin != nil {
					ix, iy := inputWin.Position()
					wa := activeWorkAreaForPoint(ix+iw/2, iy+ih/2)
					a.islandHandoff.RecordAnchor(float64(ix)+float64(iw)/2.0, float64(iy), wa)
				}
			}
			if a.islandHandoff.ShouldSkipLiveBarWindowOps() {
				if inputWin != nil {
					iw, ih := a.QuickInput.DesiredSize()
					refreshIslandAnchor(iw, ih)
					positionIslandFlushWithLiveBar(iw, ih)
				}
				return
			}
			lx, ly := liveWin.Position()
			lw, lh := liveWin.Size()
			if lw <= 0 || lh <= 0 {
				lw, lh = a.LiveBar.DesiredSize()
			}
			wa := activeWorkAreaForPoint(lx+lw/2, ly+lh/2)
			cx, cy, _ := SnapLiveBarAnchorWithInset(float64(lx), float64(ly), float64(lw), float64(lh), wa, liveBarSnapEdgeInsetPx)
			if int(cx) != lx || int(cy) != ly {
				setLiveBarPos(int(cx), int(cy))
			}
			if a.islandHandoff.IsActive() && inputWin != nil {
				iw, ih := a.QuickInput.DesiredSize()
				a.islandHandoff.RecordAnchor(cx+float64(lw)/2.0, cy, wa)
				positionIslandFlushWithLiveBar(iw, ih)
			}
		}

		a.onLiveBarDockChangeFunc.Store(func(dock config.LiveBarDock) {
			mygo.RunOnMain(func() {
				a.cancelLiveBarGlide()
				if a.islandHandoff.ShouldSkipLiveBarWindowOps() {
					w, h := a.LiveBar.DesiredSize()
					if pos := computePrimaryLiveBarPos(dock, w, h); pos != nil {
						wa := activeWorkAreaForPoint(pos.X+w/2, pos.Y+h/2)
						cx, cy, edge := SnapLiveBarAnchorWithInset(float64(pos.X), float64(pos.Y), float64(w), float64(h), wa, liveBarSnapEdgeInsetPx)
						a.islandHandoff.RecordAnchor(cx+float64(w)/2.0, cy, wa)
						if inputWin != nil {
							iw, ih := a.QuickInput.DesiredSize()
							positionIslandFlushWithLiveBar(iw, ih)
						}
						collapsed := a.LiveBar.CollapsedMini != nil && a.LiveBar.CollapsedMini.Peek()
						a.persistLiveBarState(cx, cy, edge, collapsed)
					}
					return
				}
				w, h := liveWin.Size()
				if w <= 0 || h <= 0 {
					w, h = a.LiveBar.DesiredSize()
				}
				if pos := computePrimaryLiveBarPos(dock, w, h); pos != nil {
					wa := activeWorkAreaForPoint(pos.X+w/2, pos.Y+h/2)
					cx, cy, edge := SnapLiveBarAnchorWithInset(float64(pos.X), float64(pos.Y), float64(w), float64(h), wa, liveBarSnapEdgeInsetPx)
					setLiveBarPos(int(cx), int(cy))
					collapsed := a.LiveBar.CollapsedMini != nil && a.LiveBar.CollapsedMini.Peek()
					a.persistLiveBarState(cx, cy, edge, collapsed)
					if a.islandHandoff.IsActive() && inputWin != nil {
						iw, ih := a.QuickInput.DesiredSize()
						positionIslandFlushWithLiveBar(iw, ih)
					}
				}
			})
		})
		startLiveBarGlide := func(fromX, fromY, toX, toY float64) {
			if a.islandHandoff.ShouldSkipLiveBarWindowOps() {
				return
			}
			a.cancelLiveBarGlide()
			reduceMotion := a.LiveBar.ReduceMotion != nil && a.LiveBar.ReduceMotion.Peek()
			glideGen := a.liveBarGlide.Start(fromX, fromY, toX, toY, 220*time.Millisecond, reduceMotion, time.Now())
			if glideGen == 0 {
				return
			}
			mySeq := a.liveBarGlideSeq.Add(1)
			x, y, active := a.liveBarGlide.Step(time.Now())
			setLiveBarPos(int(math.Round(x)), int(math.Round(y)))
			if a.islandHandoff.IsActive() && inputWin != nil {
				iw, ih := a.QuickInput.DesiredSize()
				positionIslandFlushWithLiveBar(iw, ih)
			}
			if !active {
				return
			}
			stopCh := make(chan struct{})
			a.liveBarGlideMu.Lock()
			a.liveBarGlideStop = stopCh
			a.liveBarGlideMu.Unlock()
			go func(seq uint64, ch chan struct{}) {
				ticker := time.NewTicker(16 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-ch:
						return
					case <-ticker.C:
						if quitting.Load() || a.liveBarGlideSeq.Load() != seq || a.islandHandoff.ShouldSkipLiveBarWindowOps() {
							return
						}
						doneCh := make(chan bool, 1)
						mygo.RunOnMain(func() {
							if quitting.Load() || a.liveBarGlideSeq.Load() != seq || a.islandHandoff.ShouldSkipLiveBarWindowOps() {
								doneCh <- true
								return
							}
							nx, ny, stillActive := a.liveBarGlide.Step(time.Now())
							setLiveBarPos(int(math.Round(nx)), int(math.Round(ny)))
							if a.islandHandoff.IsActive() && inputWin != nil {
								iw, ih := a.QuickInput.DesiredSize()
								positionIslandFlushWithLiveBar(iw, ih)
							}
							doneCh <- !stillActive
						})
						select {
						case <-ch:
							return
						case finished := <-doneCh:
							if finished {
								a.liveBarGlideMu.Lock()
								if a.liveBarGlideStop == ch {
									a.liveBarGlideStop = nil
								}
								a.liveBarGlideMu.Unlock()
								return
							}
						}
					}
				}
			}(mySeq, stopCh)
		}
		a.onVisualDodgeActionFunc.Store(func(displayID string, inset domain.Point, cmds []dsl.AnnotationCommand) {
			mygo.RunOnMain(func() {
				if a.islandHandoff.ShouldSkipLiveBarWindowOps() {
					return
				}
				displays := mygo.Screen.Displays()
				if len(displays) == 0 {
					return
				}
				target := displays[0]
				matched := false
				for _, d := range displays {
					if d.Primary && !matched {
						target = d
					}
					if displayID != "" && canonicalDisplayID(runtime.GOOS, d.ID, d.Label) == displayID {
						target = d
						matched = true
						break
					}
				}
				origin := domain.Point{X: float64(target.Bounds.X), Y: float64(target.Bounds.Y)}
				acts := annotationVisualDodgeActions(origin, inset, cmds)
				if len(acts) == 0 {
					return
				}
				lx, ly := liveWin.Position()
				lw, lh := liveWin.Size()
				if lw <= 0 || lh <= 0 {
					lw, lh = a.LiveBar.DesiredSize()
				}
				panelRect := domain.Rect{X: float64(lx), Y: float64(ly), Width: float64(lw), Height: float64(lh)}
				waRect := domain.Rect{
					X: float64(target.WorkArea.X), Y: float64(target.WorkArea.Y),
					Width: float64(target.WorkArea.Width), Height: float64(target.WorkArea.Height),
				}
				if !waRect.Valid() {
					waRect = domain.Rect{
						X: float64(target.Bounds.X), Y: float64(target.Bounds.Y),
						Width: float64(target.Bounds.Width), Height: float64(target.Bounds.Height),
					}
				}
				if newPos, dodged := ComputeDodgePositionForActions(panelRect, acts, waRect, waRect); dodged {
					startLiveBarGlide(float64(lx), float64(ly), newPos.X, newPos.Y)
				}
			})
		})
		a.OverlayManager.SetOnBatchApplied(func(displayID string, inset domain.Point, cmds []dsl.AnnotationCommand) {
			if len(cmds) == 0 {
				return
			}
			if fn, ok := a.onVisualDodgeActionFunc.Load().(func(string, domain.Point, []dsl.AnnotationCommand)); ok && fn != nil {
				fn(displayID, inset, cmds)
			}
		})
		a.LiveBar.OnDesiredSize = func(w, h int) {
			if a.islandHandoff.ShouldSkipLiveBarWindowOps() {
				return
			}
			a.cancelLiveBarGlide()
			if w < liveBarMiniSize {
				w = liveBarMiniSize
			}
			if h < liveBarMiniSize {
				h = liveBarMiniSize
			}
			lx, ly := liveWin.Position()
			oldW, oldH := liveWin.Size()
			if oldW <= 0 {
				oldW = w
			}
			if oldH <= 0 {
				oldH = h
			}
			wa := activeWorkAreaForRect(lx, ly, oldW, oldH)
			targetX := float64(lx) + float64(oldW-w)/2.0
			cx, cy, edge := SnapLiveBarAnchorWithInset(targetX, float64(ly), float64(w), float64(h), wa, liveBarSnapEdgeInsetPx)
			liveWin.SetSize(w, h)
			setLiveBarPos(int(cx), int(cy))
			collapsed := a.LiveBar.CollapsedMini != nil && a.LiveBar.CollapsedMini.Peek()
			a.persistLiveBarState(cx, cy, edge, collapsed)
		}
		a.LiveBar.OnDesiredHeight = func(h int) {
			if a.islandHandoff.ShouldSkipLiveBarWindowOps() {
				return
			}
			w, _ := a.LiveBar.DesiredSize()
			if a.LiveBar.OnDesiredSize != nil {
				a.LiveBar.OnDesiredSize(w, h)
				return
			}
			if h < liveBarCompactHeight {
				h = liveBarCompactHeight
			}
			liveWin.SetSize(w, h)
		}
		liveWin.OnMove(func() {
			if quitting.Load() || a.islandHandoff.ShouldSkipLiveBarWindowOps() || a.LiveBar.IsManualDragging() {
				return
			}
			lastProg := a.lastProgrammaticMoveNs.Load()
			if lastProg != 0 && time.Now().UnixNano()-lastProg < int64(150*time.Millisecond) {
				return
			}
			a.cancelLiveBarGlide()
			lx, ly := liveWin.Position()
			lw, lh := liveWin.Size()
			if lw <= 0 || lh <= 0 {
				lw, lh = a.LiveBar.DesiredSize()
			}
			wa := activeWorkAreaForRect(lx, ly, lw, lh)
			cx, cy, edge := SnapLiveBarAnchorWithInset(float64(lx), float64(ly), float64(lw), float64(lh), wa, liveBarSnapEdgeInsetPx)
			collapsed := a.LiveBar.CollapsedMini != nil && a.LiveBar.CollapsedMini.Peek()
			a.persistLiveBarState(cx, cy, edge, collapsed)
		})
		a.LiveBar.OnHide = hideLiveBar
		a.LiveBar.OnQuit = func() {
			mygo.App.Quit()
		}
		liveWin.OnShow(func() {
			a.liveBarVisible.Store(true)
			a.triggerTrayRefresh()
		})
		liveWin.OnBlur(func() {
			if a.barDodging.Load() {
				return
			}
			a.LiveBar.CancelActiveDrag()
			ignoreBlur := a.islandHandoff.ShouldIgnoreLiveBarBlur()
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				a.handleLiveBarBlur(ignoreBlur)
			})
		})
		liveWin.OnHide(func() {
			if a.barDodging.Load() {
				return
			}
			a.LiveBar.CancelActiveDrag()
			a.cancelLiveBarGlide()
			ignoreHide := a.islandHandoff.ShouldIgnoreLiveBarBlur()
			if !ignoreHide {
				a.liveBarVisible.Store(false)
				a.triggerTrayRefresh()
			}
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				a.handleLiveBarBlur(ignoreHide)
			})
		})

		// 2. Compact pixel-flush focusable IslandSheet window (QuickInput + Streaming Reply + 8-row QuickSettings).
		inputWin = mygo.NewWindow(IslandSheetWindowOptions(a.QuickInput))
		applyWindowAppIcon(inputWin)
		applyNormalWindowProtection(inputWin, hideFromShare, false)
		closeIslandSheetWithMode := func(hideBar bool) {
			wasActive := a.islandHandoff.IsActive()
			a.islandHandoff.BeginClose()
			centerX, anchorY, anchorWA, hasAnchor := a.islandHandoff.TakeAnchor()
			a.cancelQuickInputPTT()
			inputWin.Hide()
			if hideBar {
				a.liveBarVisible.Store(false)
				a.triggerTrayRefresh()
			} else if wasActive && !quitting.Load() {
				lw, lh := a.LiveBar.DesiredSize()
				if lw < liveBarMiniSize {
					lw = liveBarMiniSize
				}
				if lh < liveBarMiniSize {
					lh = liveBarMiniSize
				}
				liveWin.SetSize(lw, lh)
				if hasAnchor {
					wa := anchorWA
					if !wa.Valid() {
						wa = activeWorkAreaForPoint(int(centerX), int(anchorY))
					}
					targetX := centerX - float64(lw)/2.0
					cx, cy, _ := SnapLiveBarAnchorWithInset(targetX, anchorY, float64(lw), float64(lh), wa, liveBarSnapEdgeInsetPx)
					setLiveBarPos(int(cx), int(cy))
				}
				liveWin.ShowInactive()
				a.liveBarVisible.Store(true)
				a.triggerTrayRefresh()
			}
			a.islandHandoff.FinishClose()
		}
		closeIslandSheet := func() {
			closeIslandSheetWithMode(false)
		}
		openIslandSheetWithOptions := func(initialMode IslandSheetMode, clearTransient bool) {
			a.islandOpenGen.Add(1)
			a.cancelIslandDoneTimer()
			wasActive := a.islandHandoff.IsActive()
			if !wasActive {
				a.cancelLiveBarGlide()
				lx, ly := liveWin.Position()
				lw, lh := liveWin.Size()
				if lw <= 0 || lh <= 0 {
					lw, lh = a.LiveBar.DesiredSize()
				}
				wa := activeWorkAreaForPoint(lx+lw/2, ly+lh/2)
				a.islandHandoff.RecordAnchor(float64(lx)+float64(lw)/2.0, float64(ly), wa)
			}
			a.islandHandoff.BeginOpen()
			a.LiveBar.CancelActiveDrag()
			if !wasActive {
				liveWin.Hide()
			}
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				if clearTransient {
					if a.QuickInput.ErrorText != nil {
						a.QuickInput.ErrorText.Set("")
					}
					if a.QuickInput.StatusHint != nil {
						a.QuickInput.StatusHint.Set("")
					}
					if a.QuickInput.AINotConnected != nil {
						a.QuickInput.AINotConnected.Set(false)
					}
				}
				if a.QuickInput.Mode != nil {
					a.QuickInput.Mode.Set(initialMode)
				}
				if initialMode == IslandModeSettings && a.QuickInput.QuickSettings != nil && a.QuickInput.QuickSettings.Page != nil {
					a.QuickInput.QuickSettings.Page.Set(QSRoot)
				}
				if initialMode == IslandModePrompt {
					a.QuickInput.FocusInput()
				}
			})
			if initialMode == IslandModeSettings {
				a.triggerQuickSettingsSync()
			}
			iw, ih := a.QuickInput.DesiredSizePeek()
			var wa domain.Rect
			if cx, ay, anchorWA, ok := a.islandHandoff.PeekAnchor(); ok && anchorWA.Valid() {
				wa = anchorWA
			} else if ok {
				wa = activeWorkAreaForPoint(int(cx), int(ay))
			} else {
				wa = activeWorkAreaForPoint(0, 0)
			}
			iw, ih = clampIslandSizeToWorkArea(iw, ih, wa)
			inputWin.SetSize(iw, ih)
			positionIslandFlushWithLiveBar(iw, ih)
			inputWin.SetTitle(copyFor(a.QuickInput.Lang.Peek()).InputTitle)
			inputWin.Show()
			inputWin.Focus()
			a.liveBarVisible.Store(true)
			a.islandHandoff.FinishOpen()
			if !wasActive {
				a.triggerTrayRefresh()
			}
		}
		openIslandSheet := func(initialMode IslandSheetMode) {
			openIslandSheetWithOptions(initialMode, true)
		}
		a.QuickInput.OnDesiredSize = func(w, h int) {
			var wa domain.Rect
			if cx, ay, anchorWA, ok := a.islandHandoff.PeekAnchor(); ok && anchorWA.Valid() {
				wa = anchorWA
			} else if ok {
				wa = activeWorkAreaForPoint(int(cx), int(ay))
			} else {
				lx, ly := liveWin.Position()
				lw, lh := liveWin.Size()
				wa = activeWorkAreaForPoint(lx+lw/2, ly+lh/2)
			}
			w, h = clampIslandSizeToWorkArea(w, h, wa)
			inputWin.SetSize(w, h)
			if a.islandHandoff.IsActive() {
				positionIslandFlushWithLiveBar(w, h)
			}
		}
		inputWin.OnFocus(func() {
			a.cancelIslandDoneTimer()
		})
		inputWin.OnBlur(func() {
			if a.islandHandoff.ShouldIgnoreInputBlur(quitting.Load()) || a.shouldKeepIslandOpenOnBlur() {
				return
			}
			closeIslandSheet()
		})
		a.onCollapseIslandSheetFunc.Store(func() {
			myOpenGen := a.islandOpenGen.Load()
			mygo.RunOnMain(func() {
				if quitting.Load() || !a.islandHandoff.IsActive() || a.islandOpenGen.Load() != myOpenGen {
					return
				}
				if a.isExecTaskActiveOrSubmitting() || a.turnBusy.Load() || a.islandBusy.Load() {
					return
				}
				if a.QuickInput != nil {
					if a.QuickInput.Draft != nil && strings.TrimSpace(a.QuickInput.Draft.Peek()) != "" {
						return
					}
					if a.QuickInput.Listening != nil && a.QuickInput.Listening.Peek() {
						return
					}
					if a.QuickInput.ErrorText != nil && strings.TrimSpace(a.QuickInput.ErrorText.Peek()) != "" {
						return
					}
					if a.QuickInput.Mode != nil && a.QuickInput.Mode.Peek() == IslandModeSettings {
						return
					}
				}
				closeIslandSheet()
			})
		})
		a.onBarDodgeClickFunc.Store(func(tx, ty float64) {
			mygo.RunOnMain(func() {
				if quitting.Load() {
					return
				}
				var win *mygo.Window
				if a.islandHandoff.IsActive() && inputWin != nil {
					win = inputWin
				} else if a.liveBarVisible.Load() && liveWin != nil {
					win = liveWin
				}
				if win == nil {
					return
				}
				wx, wy := win.Position()
				ww, wh := win.Size()
				if !ShouldDodgeBarForPoint(tx, ty, wx, wy, ww, wh, BarClickDodgeMarginPx) {
					return
				}
				a.barDodgeMu.Lock()
				a.barDodgeGen++
				myGen := a.barDodgeGen
				prev := a.barDodgeTimer
				a.barDodgeMu.Unlock()
				if prev != nil {
					prev.Stop()
				}
				a.barDodging.Store(true)
				win.Hide()
				var tm *time.Timer
				tm = time.AfterFunc(BarClickDodgeDuration, func() {
					mygo.RunOnMain(func() {
						a.barDodgeMu.Lock()
						if a.barDodgeGen != myGen {
							a.barDodgeMu.Unlock()
							return
						}
						a.barDodgeTimer = nil
						a.barDodgeMu.Unlock()
						a.barDodging.Store(false)
						if quitting.Load() {
							return
						}
						if win == inputWin && a.islandHandoff.IsActive() {
							win.ShowInactive()
						} else if win == liveWin && !a.islandHandoff.IsActive() && a.liveBarVisible.Load() {
							win.ShowInactive()
						}
					})
				})
				a.barDodgeMu.Lock()
				if a.barDodgeGen == myGen {
					a.barDodgeTimer = tm
				} else {
					tm.Stop()
				}
				a.barDodgeMu.Unlock()
			})
		})
		inputWin.OnHide(func() {
			a.handleInputHide()
		})
		inputWin.OnClose(func(e *mygo.CloseEvent) {
			if quitting.Load() {
				a.islandHandoff.active.Store(false)
				a.cancelQuickInputPTT()
				return
			}
			e.PreventDefault()
			if a.islandHandoff.IsActive() {
				closeIslandSheet()
				return
			}
			a.islandHandoff.active.Store(false)
			a.cancelQuickInputPTT()
			inputWin.Hide()
		})

		// 3. Settings window (Password(true) key inputs + explicit SetContentProtection(true) + draft clear on close; Pi P1-5, P2-5).
		// Anchor cleanly below the always-on-top LiveBar on compact laptop displays (e.g. 1280x800) so LiveBar never overlaps Settings.
		settingsOpts := SettingsWindowOptions(a.Settings)
		if initDisplays := mygo.Screen.Displays(); len(initDisplays) > 0 {
			prim := initDisplays[0]
			for _, d := range initDisplays {
				if d.Primary {
					prim = d
					break
				}
			}
			wa := selectOverlayBounds(prim)
			topClearance := wa.Y + 96
			availH := (wa.Y + wa.Height) - topClearance - 16
			if availH >= 420 && settingsOpts.Height > availH {
				settingsOpts.Height = availH
			}
			sx := wa.X + (wa.Width-settingsOpts.Width)/2
			if sx < wa.X+12 {
				sx = wa.X + 12
			}
			sy := wa.Y + (wa.Height-settingsOpts.Height)/2
			if sy < topClearance {
				sy = topClearance
			}
			settingsOpts.Position = &mygo.Point{X: sx, Y: sy}
		}
		settingsWin := mygo.NewWindow(settingsOpts)
		applyWindowAppIcon(settingsWin)
		applyNormalWindowProtection(settingsWin, hideFromShare, false)
		settingsWin.OnHide(func() {
			a.settingsVisible.Store(false)
			if a.Core != nil {
				a.Core.AbortMicIfOwnedBy(PTTSourceSettings)
			}
			if a.Settings != nil {
				if a.Settings.V041 != nil {
					a.Settings.V041.CancelPendingUpdateCheck()
				}
				if a.Settings.LocalLLM != nil {
					a.Settings.LocalLLM.StopPolling()
				}
				if a.Settings.LocalSTT != nil {
					a.Settings.LocalSTT.StopPolling()
				}
				a.Settings.ClearDraft()
			}
		})
		settingsWin.OnClose(func(e *mygo.CloseEvent) {
			a.settingsVisible.Store(false)
			if a.Core != nil {
				a.Core.AbortMicIfOwnedBy(PTTSourceSettings)
			}
			if a.Settings != nil {
				if a.Settings.V041 != nil {
					a.Settings.V041.CancelPendingUpdateCheck()
				}
				if a.Settings.LocalLLM != nil {
					a.Settings.LocalLLM.StopPolling()
				}
				if a.Settings.LocalSTT != nil {
					a.Settings.LocalSTT.StopPolling()
				}
				a.Settings.ClearDraft()
			}
			if quitting.Load() {
				return
			}
			e.PreventDefault()
			settingsWin.Hide()
		})

		// 4. Onboarding wizard window with explicit SetContentProtection(true) (Pi P1-5).
		// Anchor cleanly below LiveBar on compact displays (1280x800) so LiveBar never covers the title bar.
		onbOpts := OnboardingWindowOptions(a.Onboarding)
		if initDisplays := mygo.Screen.Displays(); len(initDisplays) > 0 {
			prim := initDisplays[0]
			for _, d := range initDisplays {
				if d.Primary {
					prim = d
					break
				}
			}
			wa := selectOverlayBounds(prim)
			topClearance := wa.Y + 96
			ox := wa.X + (wa.Width-onbOpts.Width)/2
			if ox < wa.X+12 {
				ox = wa.X + 12
			}
			oy := wa.Y + (wa.Height-onbOpts.Height)/2
			if oy < topClearance {
				oy = topClearance
			}
			onbOpts.Position = &mygo.Point{X: ox, Y: oy}
		}
		onbWin := mygo.NewWindow(onbOpts)
		applyWindowAppIcon(onbWin)
		applyNormalWindowProtection(onbWin, hideFromShare, false)
		onbWin.OnHide(func() {
			a.onboardingVisible.Store(false)
		})
		onbWin.OnClose(func(e *mygo.CloseEvent) {
			a.onboardingVisible.Store(false)
			if quitting.Load() {
				return
			}
			e.PreventDefault()
			onbWin.Hide()
		})

		// 4b. Built-in 100% Native GPU Replay timeline window (capture-side exclusion + optional stealth).
		replayWin := NewReplayWindow(a.Replay)
		applyNormalWindowProtection(replayWin, hideFromShare, false)
		closeReplay := func() {
			a.replayVisible.Store(false)
			a.replayLoadGen.Add(1) // Invalidate any in-flight async Replay load (Codex P2-07).
			a.Core.SetReplayVisible(false)
			a.OverlayManager.ClearAll(a.Epochs.Current())
			replayWin.Hide()
		}
		replayWin.OnHide(func() {
			a.replayVisible.Store(false)
		})
		replayWin.OnClose(func(e *mygo.CloseEvent) {
			if quitting.Load() {
				return
			}
			e.PreventDefault()
			closeReplay()
		})
		a.Replay.OnClose = closeReplay

		// 4c. Interactive offline visual Sandbox Preview window (Audit P0-6).
		sandboxWin := mygo.NewWindow(SandboxWindowOptions(a.SandboxPreview))
		applyWindowAppIcon(sandboxWin)
		applyNormalWindowProtection(sandboxWin, hideFromShare, false)
		sandboxWin.OnHide(func() {
			a.sandboxVisible.Store(false)
		})
		sandboxWin.OnClose(func(e *mygo.CloseEvent) {
			a.sandboxVisible.Store(false)
			if quitting.Load() {
				return
			}
			e.PreventDefault()
			sandboxWin.Hide()
		})
		a.SandboxPreview.OnClose = func() {
			a.sandboxVisible.Store(false)
			sandboxWin.Hide()
		}

		// 5. Dynamic per-display Overlay windows with complete destroy + security-flag rebuild (Pi P1-7)
		// and on-demand Show/Hide so idle startup NEVER places a full-screen window over user apps.
		overlayWins := make(map[string]*mygo.Window)
		var overlayUnsubs []func()
		clearOverlaySubscriptions := func() {
			for _, unsub := range overlayUnsubs {
				if unsub != nil {
					unsub()
				}
			}
			overlayUnsubs = nil
		}
		bindOverlayWindow := func(did string, bounds mygo.Rectangle, st *OverlayStore) *mygo.Window {
			w := mygo.NewWindow(OverlayWindowOptions(did, bounds, st))
			applyOverlayWindowProtection(w, a.hideFromScreenShare.Load())
			w.SetVisibleOnAllWorkspaces(true)
			w.SetIgnoreMouseEvents(true)
			overlayWins[did] = w

			var shown atomic.Bool
			if st.ShouldShow() {
				applyOverlayWindowProtection(w, a.hideFromScreenShare.Load())
				w.SetVisibleOnAllWorkspaces(true)
				w.SetIgnoreMouseEvents(true)
				w.Show()
				shown.Store(true)
			}
			var syncQueued atomic.Bool
			var scheduleSync func()
			scheduleSync = func() {
				if quitting.Load() {
					return
				}
				if !syncQueued.CompareAndSwap(false, true) {
					return
				}
				go func() {
					mygo.RunOnMain(func() {
						if quitting.Load() || overlayWins[did] != w {
							syncQueued.Store(false)
							return
						}
						curWant := st.ShouldShow()
						if curWant != shown.Load() {
							if curWant {
								applyOverlayWindowProtection(w, a.hideFromScreenShare.Load())
								w.SetVisibleOnAllWorkspaces(true)
								w.SetIgnoreMouseEvents(true)
								w.Show()
								shown.Store(true)
							} else {
								w.Hide()
								shown.Store(false)
							}
						}
						syncQueued.Store(false)
						if !quitting.Load() && overlayWins[did] == w && st.ShouldShow() != shown.Load() {
							scheduleSync()
						}
					})
				}()
			}
			unsub := st.Subscribe(scheduleSync)
			overlayUnsubs = append(overlayUnsubs, unsub)
			if shown.Load() {
				st.notifySubscribers()
			}
			return w
		}

		// Broadcast Privacy.HideWindowsFromScreenShare / live-sharing protection changes live,
		// deduplicated on (hide, liveAct) and skipped once quitting starts (ZCode P2-1 / Pi S2 P2-9).
		// Read lock-free atomics inside RunOnMain so the UI thread never acquires SessionCore.opMu.
		var protMu sync.Mutex
		lastProtInit := false
		lastProtHide := hideFromShare
		lastProtLive := false
		applyProtectionOnMain := func(hide, liveAct bool) {
			if quitting.Load() {
				return
			}
			for _, nw := range []*mygo.Window{liveWin, inputWin, settingsWin, onbWin, replayWin, sandboxWin} {
				applyNormalWindowProtection(nw, hide, liveAct)
			}
			for _, ow := range overlayWins {
				applyOverlayWindowProtection(ow, hide)
			}
		}
		updateProtectionState := func(hide, liveAct bool) bool {
			protMu.Lock()
			if lastProtInit && lastProtHide == hide && lastProtLive == liveAct {
				protMu.Unlock()
				return false
			}
			lastProtInit = true
			lastProtHide = hide
			lastProtLive = liveAct
			protMu.Unlock()
			return true
		}
		a.onProtectionChangeFunc.Store(func(hide, liveAct bool) {
			if quitting.Load() {
				return
			}
			if !updateProtectionState(hide, liveAct) {
				return
			}
			go func() {
				mygo.RunOnMain(func() {
					applyProtectionOnMain(a.hideFromScreenShare.Load(), a.effectiveLiveCaptureActive())
				})
			}()
		})
		a.onPrepareLiveCaptureProtectionFunc.Store(func(active bool) bool {
			if quitting.Load() {
				return false
			}
			a.livePreProbeActive.Store(active)
			hide := a.hideFromScreenShare.Load()
			updateProtectionState(hide, a.effectiveLiveCaptureActive())
			done := make(chan struct{})
			var once sync.Once
			go func() {
				mygo.RunOnMain(func() {
					defer once.Do(func() { close(done) })
					applyProtectionOnMain(a.hideFromScreenShare.Load(), a.effectiveLiveCaptureActive())
				})
			}()
			select {
			case <-done:
				return !quitting.Load()
			case <-time.After(2 * time.Second):
				a.Logger.Warn("timed out applying window capture protection before live capture", "active", active)
				return false
			}
		})

		// Post-runloop Keychain refresh: ensures macOS Keychain is queried AFTER Cocoa NSApplication
		// has finished launching so saved API keys never falsely report "Not Set" on reopen.
		if !a.opts.SmokeExit {
			go func() {
				a.Core.InvalidateSecretCache()
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.Settings != nil {
						a.Settings.refreshAllKeyStatuses()
					}
				})
			}()
		}

		rebuildOverlaysOnMain := func() {
			clearOverlaySubscriptions()
			for id, w := range overlayWins {
				if w != nil {
					w.Destroy()
				}
				delete(overlayWins, id)
			}

			displays := mygo.Screen.Displays()
			geoms := make([]tutor.OverlayGeometry, 0, len(displays)+3)
			choices := make([]DisplayChoice, 0, len(displays))

			var primaryBounds mygo.Rectangle
			var primaryInset domain.Point
			if len(displays) > 0 {
				prim := displays[0]
				for _, d := range displays {
					if d.Primary {
						prim = d
						break
					}
				}
				primaryBounds = selectOverlayBounds(prim)
				primaryInset = domain.Point{
					X: float64(primaryBounds.X - prim.Bounds.X),
					Y: float64(primaryBounds.Y - prim.Bounds.Y),
				}
				a.sandboxMu.Lock()
				a.sandboxInset = primaryInset
				a.primaryDisplayID = displayIDString(prim)
				a.sandboxMu.Unlock()
			} else {
				primaryBounds = mygo.Rectangle{X: 0, Y: 0, Width: tutor.SandboxFlyerWidth, Height: tutor.SandboxFlyerHeight}
				a.sandboxMu.Lock()
				a.primaryDisplayID = ""
				a.sandboxMu.Unlock()
			}

			for _, sb := range tutor.AllSandboxes() {
				geoms = append(geoms, tutor.OverlayGeometry{
					DisplayID:    sb.DisplayID,
					LogicalSize:  sb.LogicalSize,
					OverlayInset: domain.Point{},
				})
			}

			metas := make(map[string]overlayDisplayMeta, len(displays))
			for _, d := range displays {
				did := displayIDString(d)
				ovBounds := selectOverlayBounds(d)
				inset := domain.Point{
					X: float64(ovBounds.X - d.Bounds.X),
					Y: float64(ovBounds.Y - d.Bounds.Y),
				}
				scale := d.ScaleFactor
				if !isFiniteFloat64(scale) || scale <= 0 {
					scale = 1.0
				}
				metas[did] = overlayDisplayMeta{
					Origin: domain.Point{X: float64(d.Bounds.X), Y: float64(d.Bounds.Y)},
					Size:   domain.Size{Width: float64(d.Bounds.Width), Height: float64(d.Bounds.Height)},
					Scale:  scale,
					Inset:  inset,
				}
				geoms = append(geoms, tutor.OverlayGeometry{
					DisplayID:    did,
					LogicalSize:  domain.Size{Width: float64(d.Bounds.Width), Height: float64(d.Bounds.Height)},
					OverlayInset: inset,
				})
				lbl := strings.TrimSpace(d.Label)
				if lbl == "" {
					lbl = fmt.Sprintf("Display %s", did)
				}
				choices = append(choices, DisplayChoice{
					ID:      did,
					Label:   lbl,
					Primary: d.Primary,
					Width:   d.Bounds.Width,
					Height:  d.Bounds.Height,
				})
			}
			a.sandboxMu.Lock()
			a.displayMetas = metas
			a.sandboxMu.Unlock()

			a.Core.HandleDisplaysChanged(geoms)
			a.lastDisplaysMu.Lock()
			a.lastDisplays = slices.Clone(choices)
			a.lastDisplaysMu.Unlock()
			a.Settings.SetDisplays(choices)

			if len(displays) == 0 {
				if st, ok := a.OverlayManager.StoreFor(tutor.SandboxFlyerDisplayID); ok {
					a.Overlay = st
					bindOverlayWindow(tutor.SandboxFlyerDisplayID, primaryBounds, st)
				}
				reclampLiveBarAndIsland()
				return
			}
			for _, d := range displays {
				did := displayIDString(d)
				st, ok := a.OverlayManager.StoreFor(did)
				if !ok {
					continue
				}
				ovBounds := selectOverlayBounds(d)
				bindOverlayWindow(did, ovBounds, st)
				if d.Primary {
					a.Overlay = st
					a.sandboxMu.Lock()
					a.primaryDisplayID = did
					a.sandboxMu.Unlock()
				}
			}
			reclampLiveBarAndIsland()
		}

		rebuildOverlaysOnMain()
		a.syncSystemFluidCursor()
		_ = mygo.Screen.OnDisplaysChanged(func() {
			rebuildOverlaysOnMain()
			a.syncSystemFluidCursor()
		})

		var refreshPermissionsUI func(explicitRecheck bool)
		openControlCenter := func(tab SettingsTab) {
			cfg := a.Core.Config()
			keySet := a.Settings.KeyConfigured != nil && a.Settings.KeyConfigured.Get()
			a.Settings.SyncFromConfig(cfg, keySet)
			if a.Settings.ActiveTab != nil {
				a.Settings.ActiveTab.Set(tab)
			}
			a.Settings.SetCompletedSandboxes(a.Core.OnboardingState().CompletedSandboxes)
			if tab == TabScreenPerms && refreshPermissionsUI != nil {
				refreshPermissionsUI(false)
			}
			// Async Keychain cache invalidation & refresh so opening Settings never blocks UI thread (Pi S2 P2-8).
			if !a.opts.SmokeExit {
				go func() {
					a.Core.InvalidateSecretCache()
					a.Dispatcher.Post(WindowRoleSettings, func() {
						if a.Settings != nil {
							a.Settings.refreshAllKeyStatuses()
						}
					})
				}()
			}
			if tab == TabModels && a.Settings != nil && a.Settings.LocalLLM != nil && !a.opts.SmokeExit {
				sec := a.Settings.LocalLLM
				prevSnap := sec.Snapshot()
				gen := sec.NextSnapshotGen()
				omlxURL := signalStr(sec.OMLXBaseURL)
				savedOMLX := sec.SavedOMLXBaseURL
				embPort := sec.Port
				go func() {
					pCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					snap := prevSnap
					if sec.OnRefreshStatus != nil {
						if s, err := sec.OnRefreshStatus(pCtx); err == nil {
							snap = s
						}
					}
					ext := ProbeExternalLocalServersWithOptions(pCtx, omlxURL, savedOMLX, embPort, sec.OnReadLocalToken)
					ApplyExternalProbes(&snap, ext)
					a.Dispatcher.Post(WindowRoleSettings, func() {
						if a.Settings != nil && a.Settings.LocalLLM != nil {
							if a.Settings.LocalLLM.SetSnapshotIfLatest(gen, snap) {
								a.syncOnboardingLocalDownload(snap)
								if strings.TrimSpace(ext.LemonadeBaseURL) != "" && a.Settings.LocalLLM.LemonadeBaseURL != nil {
									a.Settings.LocalLLM.LemonadeBaseURL.Set(ext.LemonadeBaseURL)
								}
								if snap.DownloadingID != "" {
									a.Settings.LocalLLM.StartDownloadPolling(func(fn func()) {
										a.Dispatcher.Post(WindowRoleSettings, fn)
									})
								}
							}
						}
					})
				}()
			}
			settingsWin.SetTitle(copyFor(a.Settings.Lang.Get()).SettingsTitle)
			a.settingsVisible.Store(true)
			settingsWin.Show()
			settingsWin.Focus()
		}
		openSettings := func() {
			openControlCenter(TabModels)
		}
		openAbout := func() {
			openControlCenter(TabAbout)
		}
		openOnboarding := func() {
			alreadyOpen := a.onboardingVisible.Swap(true)
			if a.Core != nil {
				cfg := a.Core.Config()
				localCfg := cfg.LocalLLM
				a.Dispatcher.Post(WindowRoleOnboarding, func() {
					if a.Onboarding != nil {
						a.Onboarding.SyncLocalEndpointsFromConfig(localCfg)
						if !alreadyOpen {
							a.Onboarding.syncHelpModeFromConfig(cfg.Execution)
						}
					}
				})
			}
			onbWin.SetTitle(copyFor(a.Onboarding.Lang.Get()).OnbTitle)
			onbWin.Show()
			onbWin.Focus()
		}
		openReplay := func() {
			gen := a.replayLoadGen.Add(1)
			a.ipcMu.Lock()
			bc := a.brokerClient
			a.ipcMu.Unlock()
			showReplayOnUI := func(taskID, title string, steps []ReplayStep) {
				if a.replayLoadGen.Load() != gen {
					return
				}
				// Codex P1-1 / P1-25 / P2-07: Mark Replay visible under opMu FIRST so no concurrent
				// StartLiveSession can begin while RefreshFromStore validates capture exclusion.
				// If RefreshFromStore fails closed, roll back replayVisible to false and keep hidden!
				a.Core.SetReplayVisible(true)
				a.Replay.Store.Load(taskID, title, steps)
				if !a.Replay.RefreshFromStore() {
					a.Core.SetReplayVisible(false)
					replayWin.Hide()
					return
				}
				a.Replay.TaskHeader.Set(title)
				a.replayVisible.Store(true)
				replayWin.Show()
				replayWin.Focus()
			}
			if bc == nil {
				tid, title, steps := buildOfflineSandboxReplaySteps(a.Replay.Lang.Get())
				a.Dispatcher.Post(WindowRoleReplay, func() { showReplayOnUI(tid, title, steps) })
				return
			}
			go func(client *uiclient.BrokerReadClient) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				tasks, err := client.ListTasks(ctx, 20)
				if err != nil {
					a.Logger.Warn("load broker tasks for replay failed", "err", err)
					a.Dispatcher.Post(WindowRoleReplay, func() {
						showReplayOnUI("error", copyFor(a.Replay.Lang.Get()).ReplayBrokerUnavail, nil)
					})
					return
				}
				if len(tasks) == 0 {
					tid, title, steps := buildOfflineSandboxReplaySteps(a.Replay.Lang.Get())
					a.Dispatcher.Post(WindowRoleReplay, func() { showReplayOnUI(tid, title, steps) })
					return
				}
				latest := tasks[0]
				page, err := client.ListTaskSteps(ctx, latest.ID, 0, 50)
				if err != nil {
					a.Logger.Warn("load broker task steps for replay failed", "err", err)
					a.Dispatcher.Post(WindowRoleReplay, func() {
						showReplayOnUI("error", copyFor(a.Replay.Lang.Get()).ReplayLoadFailed, nil)
					})
					return
				}
				steps := make([]ReplayStep, 0, len(page.Steps))
				for _, st := range page.Steps {
					steps = append(steps, ReplayStep{
						Seq:         st.Seq,
						ActionID:    st.ActionID,
						ActionKind:  st.ActionKind,
						Summary:     st.Summary,
						Outcome:     st.Outcome,
						Verified:    st.Verified,
						LatencyMS:   st.LatencyMS,
						Annotations: st.Annotations,
					})
				}
				a.Dispatcher.Post(WindowRoleReplay, func() {
					header := formatReplayTaskHeader(a.Replay.Lang.Get(), latest.Title, latest.Status, page.HasMore)
					showReplayOnUI(latest.ID, header, steps)
				})
			}(bc)
		}
		refreshPermissionsUI = func(explicitRecheck bool) {
			go func() {
				perms, _ := mygoPermissionAdapter{}.CheckAll()
				a.lastPerms.Store(perms)
				ts := time.Now().Format("15:04:05")
				needsRestart := runtime.GOOS == "darwin" && !perms.ScreenGranted()
				a.Dispatcher.Post(WindowRoleOnboarding, func() {
					a.Onboarding.ScreenPermStatus.Set(perms.ScreenRecording)
					a.Onboarding.MicPermStatus.Set(perms.Microphone)
					// Always show macOS "Restart to Apply" when Screen Recording is ungranted
					// so users who already toggled the switch in System Settings are NEVER stuck.
					a.Onboarding.ShowRestartButton.Set(needsRestart)
					c := copyFor(a.Onboarding.Lang.Get())
					if perms.ScreenGranted() {
						if explicitRecheck || strings.TrimSpace(a.Onboarding.StatusMessage.Get()) != "" {
							a.Onboarding.StatusMessage.Set(fmt.Sprintf("[%s] %s", ts, c.OnbRecheckGranted))
						}
					} else if explicitRecheck {
						if runtime.GOOS == "darwin" {
							a.Onboarding.StatusMessage.Set(fmt.Sprintf("[%s] %s", ts, c.OnbRecheckNeedsRestart))
						} else {
							a.Onboarding.StatusMessage.Set(fmt.Sprintf("[%s] %s", ts, c.OnbRecheckStillDenied))
						}
					}
				})
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.Settings == nil {
						return
					}
					a.Settings.ScreenPermStatus.Set(perms.ScreenRecording)
					a.Settings.MicPermStatus.Set(perms.Microphone)
					a.Settings.ShowRestartButton.Set(needsRestart)
					c := copyFor(a.Settings.Lang.Get())
					if perms.ScreenGranted() {
						if explicitRecheck || strings.TrimSpace(a.Settings.PermStatusMsg.Get()) != "" {
							a.Settings.PermStatusMsg.Set(fmt.Sprintf("[%s] %s", ts, c.OnbRecheckGranted))
						}
					} else if explicitRecheck {
						if runtime.GOOS == "darwin" {
							a.Settings.PermStatusMsg.Set(fmt.Sprintf("[%s] %s", ts, c.OnbRecheckNeedsRestart))
						} else {
							a.Settings.PermStatusMsg.Set(fmt.Sprintf("[%s] %s", ts, c.OnbRecheckStillDenied))
						}
					}
				})
				// Auto-clear stale Screen Recording issue banners once permission is granted.
				if perms.ScreenGranted() {
					a.Dispatcher.Post(WindowRoleLiveBar, func() {
						if cur := a.LiveBar.ActiveIssue.Get(); cur != nil &&
							(cur.Code == control.IssueScreenPermissionRequired || cur.Code == control.IssueScreenPermissionRestartNeeded) {
							a.LiveBar.SetIssue(nil)
						}
					})
				}
				a.Dispatcher.Post(WindowRoleQuickInput, func() {
					if a.QuickInput != nil && a.QuickInput.QuickSettings != nil {
						a.QuickInput.QuickSettings.ScreenPermissionOK.Set(perms.ScreenGranted())
						a.QuickInput.QuickSettings.MicPermissionOK.Set(perms.MicGranted())
					}
				})
				a.triggerTrayRefresh()
			}()
		}
		// Auto-refresh permission statuses whenever Onboarding or Control Center regains focus.
		onbWin.OnFocus(func() {
			refreshPermissionsUI(false)
		})
		settingsWin.OnFocus(func() {
			if a.Settings.ActiveTab != nil && a.Settings.ActiveTab.Get() == TabScreenPerms {
				refreshPermissionsUI(false)
			}
		})
		runTogglePTT := func() {
			// Guaranteed LiveBar restore on global hotkey (Way 3 of 4-way recovery).
			a.handleTogglePTTHotkey(
				func() { mygo.RunOnMain(func() { showLiveBar() }) },
				func() { mygo.RunOnMain(func() { openIslandSheet(IslandModePrompt) }) },
			)
		}

		executeIssueAction := func(action control.IssueActionKind) {
			switch action {
			case control.ActionOpenScreenSettings:
				a.guidedToScreen.Store(true)
				a.Core.RecordScreenPermissionPrompt()
				go func() {
					// Audit P0-1 & P0-3: On macOS, invoke CGRequestScreenCaptureAccess first so Dive Makeup
					// registers in System Settings -> Screen Recording before deep-linking to the pane.
					if runtime.GOOS == "darwin" {
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						_, _ = mygoadapter.RequestM1Permission(ctx, mygoadapter.PermissionScreenRecording)
						cancel()
					}
					_ = mygoadapter.OpenM1PermissionSettings(mygoadapter.PermissionScreenRecording)
					a.Dispatcher.Post(WindowRoleOnboarding, func() {
						a.Onboarding.StatusMessage.Set(copyFor(a.Onboarding.Lang.Get()).OnbScreenRequestedHint)
					})
					a.Dispatcher.Post(WindowRoleSettings, func() {
						if a.Settings != nil {
							a.Settings.PermStatusMsg.Set(copyFor(a.Settings.Lang.Get()).OnbScreenRequestedHint)
						}
					})
					refreshPermissionsUI(false)
				}()
			case control.ActionOpenMicSettings:
				a.Core.RecordMicPermissionPrompt()
				go func() {
					// Audit P0-3: Request native OS mic prompt first when NotDetermined; open Settings when Denied.
					cur, _ := mygoadapter.CheckM1Permission(mygoadapter.PermissionMicrophone)
					if cur == mygoadapter.PermissionNotDetermined {
						ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
						_, _ = mygoadapter.RequestM1Permission(ctx, mygoadapter.PermissionMicrophone)
						cancel()
						a.Dispatcher.Post(WindowRoleOnboarding, func() {
							a.Onboarding.StatusMessage.Set(copyFor(a.Onboarding.Lang.Get()).OnbMicRequestedHint)
						})
						a.Dispatcher.Post(WindowRoleSettings, func() {
							if a.Settings != nil {
								a.Settings.PermStatusMsg.Set(copyFor(a.Settings.Lang.Get()).OnbMicRequestedHint)
							}
						})
					} else {
						_ = mygoadapter.OpenM1PermissionSettings(mygoadapter.PermissionMicrophone)
					}
					refreshPermissionsUI(false)
				}()
			case control.ActionRecheckPermissions:
				refreshPermissionsUI(true)
			case control.ActionRestartAfterTCC:
				// Audit P0-1 & P1-2: Explicit user clicks on "Restart to Apply" persist pending_tcc_restart
				// without permanent single-use lockout, and preserve user flags cleanly on Relaunch.
				// Inside macOS App Sandbox (MAS-12), /usr/bin/open -n self-relaunch is unreliable;
				// cleanly quit so the user can reopen Dive Makeup from Applications.
				if a.Core.PrepareManualTCCRestart() {
					if buildflags.DisableSelfRelaunch {
						mygo.App.Quit()
					} else {
						mygo.App.Relaunch(a.relaunchArgs()...)
					}
				}
			case control.ActionOpenSettings, control.ActionSwitchProvider:
				openSettings()
			case control.ActionTryOfflineSandbox:
				go func() { _ = a.StartSandbox(context.Background(), tutor.SandboxFlyerAnnotateID) }()
			case control.ActionRetrySession, control.ActionResumeWhenSafe:
				a.enqueueSessionAction(func() {
					a.retryLiveSessionWithDraftSync(context.Background(), func() {
						a.Dispatcher.Post(WindowRoleSettings, openSettings)
					})
				})
			case control.ActionEndSession:
				a.clearLastSubmittedDraftAndUI()
				a.propagateEmergencyStop("Issue Banner End Session")
				a.cancelControlledExecTaskIfActive()
				a.enqueueSessionAction(func() {
					a.Core.StopSession(control.StopSourceLiveBarButton, "user clicked issue End Session")
				})
			case control.ActionContinueTextOnly, control.ActionDismiss:
				a.LiveBar.SetIssue(nil)
			}
		}

		var tray *mygo.Tray
		var refreshTray func()
		trayCB := TrayCallbacks{
			OnShowLiveBar: func() {
				if a.islandHandoff.IsActive() {
					closeIslandSheet()
					return
				}
				showLiveBar()
			},
			OnHideLiveBar: func() {
				if a.islandHandoff.IsActive() {
					closeIslandSheetWithMode(true)
					return
				}
				hideLiveBar()
			},
			OnStartLive: func() {
				if a.aiNotConnected() {
					a.showAINotConnected()
					return
				}
				a.enqueueSessionAction(func() { _ = a.Core.StartLiveSession(context.Background()) })
			},
			OnTogglePTT: runTogglePTT,
			OnInterrupt: func() {
				a.clearLastSubmittedDraftAndUI()
				a.Core.InterruptReply(control.StopSourceTrayInterrupt, "tray interrupt")
			},
			OnStopSession: func() {
				a.playEarcon(EarconStop)
				a.clearLastSubmittedDraftAndUI()
				a.propagateEmergencyStop("Tray Stop Session")
				a.cancelControlledExecTaskIfActive()
				a.enqueueSessionAction(func() {
					a.Core.StopSession(control.StopSourceTrayQuit, "tray end session")
					if refreshTray != nil {
						refreshTray()
					}
				})
			},
			OnOpenSettings:   openSettings,
			OnOpenOnboarding: openOnboarding,
			OnOpenReplay:     openReplay,
			OnOpenAbout:      openAbout,
			OnQuit:           func() { mygo.App.Quit() },
		}
		buildTrayState := func(lang Language) TrayState {
			st := a.currentTrayState(lang)
			st.OnOpenSetup = func() {
				a.Dispatcher.Post(WindowRoleOnboarding, func() {
					a.Onboarding.Step.Set(control.OnboardingStepProviderSetup)
				})
				openOnboarding()
			}
			st.OnFixPermissions = func() {
				openControlCenter(TabScreenPerms)
			}
			st.OnOpenQuickSettings = func() {
				openIslandSheet(IslandModeSettings)
			}
			return st
		}
		var lastAppMenuLang Language
		var lastAppMenuVis atomic.Int32 // 0=unset, 1=hidden, 2=shown
		applyNativeMenus := func(lang Language, force bool) {
			if a.opts.SmokeExit {
				return
			}
			vis := a.liveBarVisible.Load()
			visCode := int32(1)
			if vis {
				visCode = 2
			}
			if !force && lastAppMenuLang == lang && lastAppMenuVis.Load() == visCode {
				return
			}
			lastAppMenuLang = lang
			lastAppMenuVis.Store(visCode)
			mygo.App.SetMenu(BuildAppMenuWithVisibility(lang, &vis, trayCB))
			if force {
				mygo.App.Dock.SetMenu(BuildDockMenu(lang, trayCB))
			}
		}
		refreshTray = func() {
			if tray == nil {
				return
			}
			mygo.RunOnMain(func() {
				if quitting.Load() || tray == nil {
					return
				}
				lang := a.currentLangSnapshot()
				RefreshTrayMenu(tray, buildTrayState(lang), trayCB)
				applyNativeMenus(lang, false)
			})
		}
		a.onRefreshTrayFunc.Store(refreshTray)
		if t, err := SetupTrayWithState(buildTrayState(a.LiveBar.Lang.Get()), trayCB); err == nil {
			tray = t
			if !a.opts.SmokeExit {
				initMode := QuickSettingsShowIn(a.Core.Config().UI.EffectiveShowInMode())
				tray.SetVisible(shouldShowTrayForShowInMode(runtime.GOOS, initMode))
			}
		} else {
			a.Logger.Warn("system tray unavailable on host", "err", err)
		}

		applyNativeMenus(a.LiveBar.Lang.Get(), true)

		// Declare all 8 supported languages before native OS locale lookup / Run() (Issue #11).
		// (kept once at top of Run() and inside WhenReady)
		if !a.opts.SmokeExit {
			// 4-way LiveBar recovery: Dock click, App activation with no secondary window open,
			// Dock right-click menu, Native App Menu Bar, Global Hotkey, Control Center General tab, and System Tray.
			mygo.App.OnActivate(func(_ bool) {
				showLiveBar()
			})
			mygo.App.OnDidBecomeActive(func() {
				if !a.settingsVisible.Load() && !a.onboardingVisible.Load() && !a.replayVisible.Load() && !a.sandboxVisible.Load() {
					showLiveBar()
				}
			})
			mygo.App.OnSecondInstance(func(args []string, _ string) {
				showLiveBar()
				for _, arg := range args {
					if arg == "-after-tcc-restart" || arg == "--after-tcc-restart" {
						refreshPermissionsUI(true)
						openOnboarding()
						break
					}
				}
			})
		}

		applyResolvedLanguage := func(lang Language, persistPref Language, shouldPersist bool) {
			a.lastLang.Store(lang)
			a.Core.SetEffectiveLanguage(lang)
			c := copyFor(lang)
			a.LiveBar.Lang.Set(lang)
			a.LiveBar.StatusText.Set(a.LiveBar.effectiveStatusText(lang, a.LiveBar.Phase.Get()))
			// Clear stale localized transient feedback banners so switching language never leaves old-locale text behind.
			if a.Settings != nil {
				a.Settings.setFeedback("", false)
				a.Settings.setConnResult("", false)
				a.Settings.setDecisionConnResult("", false)
				a.Settings.setPlannerConnResult("", false)
				if a.Settings.PermStatusMsg != nil {
					a.Settings.PermStatusMsg.Set("")
				}
				if a.Settings.V041 != nil {
					if a.Settings.V041.ShortcutStatusText != nil {
						a.Settings.V041.ShortcutStatusText.Set("")
					}
					if a.Settings.V041.UpdateStatusText != nil {
						a.Settings.V041.UpdateStatusText.Set("")
					}
				}
				if a.Settings.LocalLLM != nil && a.Settings.LocalLLM.StatusMessage != nil {
					a.Settings.LocalLLM.StatusMessage.Set("")
				}
			}
			if a.Onboarding != nil && a.Onboarding.StatusMessage != nil {
				a.Onboarding.StatusMessage.Set("")
			}
			inputWin.SetTitle(c.InputTitle)
			settingsWin.SetTitle(c.SettingsTitle)
			onbWin.SetTitle(c.OnbTitle)
			replayWin.SetTitle(c.ReplayTitle)
			sandboxWin.SetTitle(c.OnbSandboxWindowTitle)
			if tray != nil {
				refreshTray()
			}
			a.triggerQuickSettingsSync()
			applyNativeMenus(lang, true)
			if !shouldPersist {
				return
			}
			// Persist language choice in strict latest-wins order so rapid toggles never invert on disk (Codex P2-2).
			seq := a.langSeq.Add(1)
			go func(mySeq uint64, l string) {
				a.prefSaveMu.Lock()
				defer a.prefSaveMu.Unlock()
				if a.langSeq.Load() != mySeq {
					return
				}
				if err := a.Core.SaveLanguage(l); err != nil {
					a.Logger.Warn("persist language preference failed", "err", err)
				}
			}(seq, string(persistPref))
		}

		if !a.opts.SmokeExit {
			mygo.App.OnLocaleChanged(func(_ string) {
				if a.Settings != nil && a.Settings.LangPref != nil && a.Settings.LangPref.Get() == LangSystem {
					next := ResolveSystemLanguage(queryOSLocales()...)
					mygo.RunOnMain(func() {
						applyResolvedLanguage(next, LangSystem, false)
					})
				}
			})
		}

		a.LiveBar.OnLangChange = func(lang Language) {
			if a.Settings != nil && a.Settings.LangPref != nil {
				a.Settings.LangPref.Set(lang)
			}
			applyResolvedLanguage(lang, lang, true)
		}
		a.LiveBar.OnOpenIslandSheet = func(initialMode IslandSheetMode) {
			wasActive := a.islandHandoff.IsActive()
			openIslandSheet(initialMode)
			if initialMode == IslandModePrompt && !wasActive && a.Core.Config().Audio.MicEnabled &&
				!a.isExecTaskActiveOrSubmitting() && !a.islandBusy.Load() && !a.aiNotConnected() &&
				!a.Core.PTTLeaseSnapshot().Active &&
				(a.QuickInput.Draft == nil || strings.TrimSpace(a.QuickInput.Draft.Peek()) == "") {
				a.handleQuickInputToggleMic()
			}
		}
		a.LiveBar.OnOpenInput = func() {
			a.LiveBar.OnOpenIslandSheet(IslandModePrompt)
		}
		a.onShowQuickInputWithDraftFunc.Store(func(draft string) {
			mygo.RunOnMain(func() {
				clearTransient := true
				if a.QuickInput != nil && a.QuickInput.Draft != nil && strings.TrimSpace(a.QuickInput.Draft.Peek()) != "" {
					clearTransient = false
				}
				a.Dispatcher.Post(WindowRoleQuickInput, func() {
					if a.QuickInput == nil {
						return
					}
					a.QuickInput.ErrorText.Set("")
					if a.QuickInput.Draft != nil && strings.TrimSpace(a.QuickInput.Draft.Peek()) == "" {
						a.QuickInput.Draft.Set(draft)
					} else if a.QuickInput.StatusHint != nil && strings.TrimSpace(draft) != "" {
						a.QuickInput.StatusHint.Set(draft)
					}
				})
				openIslandSheetWithOptions(IslandModePrompt, clearTransient)
			})
		})
		a.onShowQuickInputForClarifyFunc.Store(func(question string) {
			mygo.RunOnMain(func() {
				a.Dispatcher.Post(WindowRoleQuickInput, func() {
					lang := a.QuickInput.Lang.Get()
					if a.QuickInput.ErrorText != nil {
						a.QuickInput.ErrorText.Set("")
					}
					if a.QuickInput.Busy != nil {
						a.QuickInput.Busy.Set(false)
					}
					if a.QuickInput.PlaceholderOverride != nil {
						a.QuickInput.PlaceholderOverride.Set(v078For(lang).ClarifyReplyHint)
					}
					if a.QuickInput.StatusHint != nil {
						a.QuickInput.StatusHint.Set("❓ " + question)
					}
				})
				openIslandSheetWithOptions(IslandModePrompt, false)
			})
		})
		a.onOpenLocalVoiceFallbackFunc.Store(func() {
			mygo.RunOnMain(func() {
				openIslandSheetWithOptions(IslandModePrompt, false)
			})
		})
		a.onOpenLocalVoiceSetupFunc.Store(func() {
			mygo.RunOnMain(func() {
				if a.Settings != nil && a.Settings.ModelsSub != nil {
					a.Settings.ModelsSub.Set(ModelsSubSpeech)
				}
				if a.Settings != nil && a.Settings.V030 != nil {
					if a.Settings.V030.STTEnabled != nil {
						a.Settings.V030.STTEnabled.Set(true)
					}
					if a.Settings.V030.STTProvider != nil && (a.Settings.V030.STTProvider.Peek() == "" || a.Settings.V030.STTProvider.Peek() == string(config.SpeechSTTNone)) {
						a.Settings.V030.STTProvider.Set(string(config.SpeechSTTLocalWhisper))
					}
				}
				if a.QuickInput != nil && a.QuickInput.StatusHint != nil {
					a.QuickInput.StatusHint.Set(v078For(a.QuickInput.Lang.Get()).LocalVoiceEnablingHint)
				}
				if a.QuickInput != nil && a.QuickInput.ActionHintLabel != nil {
					a.QuickInput.ActionHintLabel.Set("")
				}
			})
			go func() {
				_, err := a.Core.SaveConfigPatch(func(c *config.Config) {
					c.Speech.STTEnabled = true
					if c.Speech.STTProvider == "" || c.Speech.STTProvider == config.SpeechSTTNone {
						c.Speech.STTProvider = config.SpeechSTTLocalWhisper
					}
				})
				saved := a.Core.Config()
				a.triggerQuickSettingsSync()
				a.triggerTrayRefresh()
				if err != nil {
					a.Dispatcher.Post(WindowRoleQuickInput, func() {
						if a.QuickInput != nil && a.QuickInput.ErrorText != nil {
							iss := control.ClassifyError(err)
							a.QuickInput.ErrorText.Set(iss.Title(string(a.QuickInput.Lang.Get())))
						}
					})
					return
				}
				if strings.TrimSpace(saved.Speech.STTBaseURL) != "" {
					a.Dispatcher.Post(WindowRoleQuickInput, func() {
						if a.QuickInput != nil && a.QuickInput.StatusHint != nil {
							a.QuickInput.StatusHint.Set(v078For(a.QuickInput.Lang.Get()).LocalVoiceEnabledHint)
						}
					})
					return
				}
				a.Dispatcher.Post(WindowRoleQuickInput, func() {
					if a.QuickInput != nil && a.QuickInput.StatusHint != nil {
						a.QuickInput.StatusHint.Set(v078For(a.QuickInput.Lang.Get()).LocalVoiceNeedModelHint)
					}
				})
				mygo.RunOnMain(func() {
					openControlCenter(TabModels)
				})
			}()
		})
		a.QuickInput.OnActionHint = func() {
			if fn, ok := a.onOpenLocalVoiceSetupFunc.Load().(func()); ok && fn != nil {
				fn()
			}
		}
		a.onShowAINotConnectedFunc.Store(func() {
			mygo.RunOnMain(func() {
				openIslandSheetWithOptions(IslandModePrompt, false)
				a.Dispatcher.Post(WindowRoleQuickInput, func() {
					a.QuickInput.AINotConnected.Set(true)
				})
			})
		})
		a.QuickInput.OnConnectAI = func() {
			closeIslandSheet()
			openControlCenter(TabModels)
		}
		a.QuickInput.OnOpenPractice = func() {
			if a.QuickInput.OnLocalCommand != nil {
				a.QuickInput.OnLocalCommand(LocalCmdOpenSandbox)
			}
		}
		a.LiveBar.OnOpenSetting = openSettings
		a.LiveBar.OnOpenPermissions = func() {
			openControlCenter(TabScreenPerms)
		}
		a.LiveBar.OnOpenGuide = func() {
			refreshPermissionsUI(false)
			openOnboarding()
		}
		a.LiveBar.OnOpenReplay = openReplay
		a.LiveBar.OnIssueAction = executeIssueAction

		// Wire Control Center tabs & instant preferences cleanly onto authoritative handlers.
		a.Settings.OnLangPrefChange = func(pref Language) {
			resolved := ResolveEffectiveLanguage(pref, queryOSLocales()...)
			applyResolvedLanguage(resolved, pref, true)
		}
		a.Settings.OnLangChange = func(lang Language) {
			applyResolvedLanguage(lang, lang, true)
		}
		a.Settings.OnShowLiveBar = func() {
			if a.islandHandoff.IsActive() {
				closeIslandSheet()
				return
			}
			showLiveBar()
		}
		a.Settings.OnThemeChange = func(mode ThemeMode) {
			a.broadcastTheme(mode)
			seq := a.themeSeq.Add(1)
			go func(mySeq uint64, t string) {
				a.prefSaveMu.Lock()
				defer a.prefSaveMu.Unlock()
				if a.themeSeq.Load() != mySeq {
					return
				}
				if err := a.Core.SaveTheme(t); err != nil {
					a.Logger.Warn("persist theme preference failed", "err", err)
				}
			}(seq, string(mode))
		}
		a.Settings.OnOpenScreenSetting = func() { executeIssueAction(control.ActionOpenScreenSettings) }
		a.Settings.OnOpenMicSetting = func() { executeIssueAction(control.ActionOpenMicSettings) }
		a.Settings.OnRecheckPerms = func() { refreshPermissionsUI(true) }
		a.Settings.OnRunSelfCheck = func() { a.runSelfCheckAsync() }
		a.Settings.OnRestartAfterTCC = func() { executeIssueAction(control.ActionRestartAfterTCC) }
		a.Settings.OnOpenReplay = openReplay
		buildSupportReport := func() SanitizedSupportReport {
			cfg := a.Core.Config()
			perms := control.PermissionSnapshot{
				ScreenRecording: "unknown",
				Microphone:      "unknown",
			}
			if a.Settings.ScreenPermStatus != nil {
				perms.ScreenRecording = a.Settings.ScreenPermStatus.Get()
			}
			if a.Settings.MicPermStatus != nil {
				perms.Microphone = a.Settings.MicPermStatus.Get()
			}
			displayCount := 0
			if a.Settings.Displays != nil && a.Settings.Displays.Get() != nil {
				displayCount = len(*a.Settings.Displays.Get())
			}
			return BuildSanitizedSupportReport(cfg, perms, displayCount, func(sk config.SecretKey) bool {
				ok, _ := a.Core.HasAPIKey(sk)
				return ok
			}, nil)
		}
		a.Settings.OnBuildSupportReport = func() (string, error) {
			raw, err := FormatSupportReportJSON(buildSupportReport())
			if err != nil {
				return "", err
			}
			return string(raw), nil
		}
		a.Settings.OnExportSupportReport = func() (string, string, error) {
			rep := buildSupportReport()
			raw, err := FormatSupportReportJSON(rep)
			if err != nil {
				return "", "", err
			}
			dir := ""
			if cfgPath, pErr := config.DefaultConfigPath(); pErr == nil && strings.TrimSpace(cfgPath) != "" {
				dir = filepath.Dir(cfgPath)
			}
			if strings.TrimSpace(dir) == "" {
				dir = os.TempDir()
			}
			name := fmt.Sprintf("dive-support-%s.json", time.Now().UTC().Format("20060102T150405Z"))
			outPath := filepath.Join(dir, "diagnostics", name)
			if err := ExportSanitizedSupportReport(outPath, rep); err != nil {
				return "", "", err
			}
			return string(raw), telemetry.RedactUserHomePath(outPath), nil
		}

		// Wire two-step user consent mode switching strictly through dive-launcher's local control socket (ADR-0004).
		requestEnableExec := func() {
			if buildflags.DisableControlledExecution {
				return
			}
			a.Dispatcher.Post(WindowRoleLiveBar, func() {
				if a.LiveBar.CollapsedMini != nil {
					a.LiveBar.CollapsedMini.Set(false)
				}
				if a.LiveBar.ExecMode != nil && !a.LiveBar.ExecMode.Get() {
					a.LiveBar.ConsentPending.Set(true)
				}
			})
			showLiveBar()
		}
		quickToggleExec := func() {
			if buildflags.DisableControlledExecution {
				return
			}
			targetMode, targetTier := nextQuickToggleExecPolicy(a.isExecModeActive(), a.currentExecTier(), a.Core.Config().Execution)
			a.applyExecutionPolicy(targetMode, targetTier)
		}
		openExecPermSettings := func(target string) {
			if buildflags.DisableControlledExecution {
				return
			}
			if target != "accessibility" && target != "input_monitoring" {
				return
			}
			a.ipcMu.Lock()
			lc := a.launcherClient
			a.ipcMu.Unlock()
			if lc == nil {
				return
			}
			go func(client *uiclient.LauncherClient, tgt string) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := client.OpenOSExecutionSettings(ctx, tgt); err != nil && a.Logger != nil {
					a.Logger.Warn("open OS execution settings failed", "target", tgt, "err", err)
				}
			}(lc, target)
		}
		retryEnableExec := func() {
			if buildflags.DisableControlledExecution {
				return
			}
			mode, tier := resolveRestoreExecPolicy(a.Core.Config().Execution)
			a.applyExecutionPolicy(mode, tier)
		}

		a.LiveBar.OnRequestEnableExec = requestEnableExec
		a.Settings.OnRequestEnableExec = requestEnableExec
		a.LiveBar.OnQuickToggleExec = quickToggleExec
		a.LiveBar.OnOpenExecPermSettings = openExecPermSettings
		a.LiveBar.OnRetryEnableExec = retryEnableExec
		a.LiveBar.OnDismissExecPerm = a.clearExecPermNeeded
		a.QuickInput.OnQuickToggleExec = quickToggleExec
		a.QuickInput.OnOpenExecPermSettings = openExecPermSettings
		a.QuickInput.OnRetryEnableExec = retryEnableExec
		a.QuickInput.OnDismissExecPerm = a.clearExecPermNeeded
		a.Settings.OnApplyExecSettings = a.applyExecutionPolicy
		a.Settings.OnMouseTakeoverModeChange = func(mode string) {
			if a.Core == nil {
				return
			}
			prev := a.Core.Config().UI.EffectiveMouseTakeoverMode()
			norm := config.NormalizeMouseTakeoverMode(mode)
			seq := a.mouseTakeoverSeq.Add(1)
			go func(mySeq uint64, prevMode, nextMode string) {
				a.prefSaveMu.Lock()
				defer a.prefSaveMu.Unlock()
				if a.mouseTakeoverSeq.Load() != mySeq {
					return
				}
				if _, err := a.Core.SaveConfigPatch(func(c *config.Config) {
					c.UI.MouseTakeoverMode = nextMode
				}); err != nil {
					if a.Logger != nil {
						a.Logger.Warn("persist mouse takeover mode failed", "err", err)
					}
					if a.mouseTakeoverSeq.Load() != mySeq {
						return
					}
					if a.Dispatcher != nil && a.Settings != nil {
						a.Dispatcher.Post(WindowRoleSettings, func() {
							if a.Settings == nil || a.mouseTakeoverSeq.Load() != mySeq {
								return
							}
							if a.Settings.MouseTakeoverMode != nil {
								a.Settings.MouseTakeoverMode.Set(prevMode)
							}
							if a.Settings.FeedbackError != nil {
								a.Settings.FeedbackError.Set(true)
							}
							if a.Settings.FeedbackText != nil {
								a.Settings.FeedbackText.Set(err.Error())
							}
						})
					}
				}
			}(seq, prev, norm)
		}
		a.Settings.OnOpenExecPermSettings = openExecPermSettings
		a.Settings.OnRetryEnableExec = retryEnableExec
		a.LiveBar.OnConfirmEnableExec = func() {
			if buildflags.DisableControlledExecution {
				a.setExecStatus(false, "", "", "")
				return
			}
			a.ipcMu.Lock()
			lc := a.launcherClient
			a.ipcMu.Unlock()
			if lc == nil {
				a.setExecStatus(false, a.currentExecTier(), "", copyFor(a.LiveBar.Lang.Get()).ExecErrGeneric)
				return
			}
			tier := a.Core.Config().Execution.EffectiveApprovalTier()
			if tier == config.ApprovalPolicyFullAuto {
				tier = config.ApprovalPolicyRelaxedSafe
			}
			seq := a.execPolicySeq.Add(1)
			isCurrent := func() bool { return a.execPolicySeq.Load() == seq }
			go func(client *uiclient.LauncherClient, wantTier config.ApprovalPolicyTier) {
				a.execPolicyMu.Lock()
				defer a.execPolicyMu.Unlock()
				if !isCurrent() {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				st, err := client.EnableExecutionWithTier(ctx, true, string(wantTier))
				if err != nil {
					a.Logger.Warn("enable controlled execution failed", "err", err)
					permTarget := classifyExecPermTarget(err.Error())
					if isCurrent() {
						a.setExecStatus(false, string(wantTier), permTarget, formatExecEnableError(a.lastLanguageOrDefault(), err))
					}
					return
				}
				if st.ApprovalPID > 0 {
					a.Core.SetExtraExcludePIDs([]int{st.ApprovalPID})
				}
				if st.BrokerTicketPath == "" {
					// Codex P1-24 / P1-11: Roll back execution plane if RoleUI read ticket is missing;
					// only clear ApprovalPID capture exclusion when DisableExecution succeeds.
					rbErr := a.rollbackExecution(client, "confirm enable missing broker ticket")
					if isCurrent() {
						hint := copyFor(a.lastLanguageOrDefault()).ExecErrTicketMissing
						if rbErr != nil {
							hint = copyFor(a.lastLanguageOrDefault()).ExecErrCleanup
						}
						a.setExecStatus(false, string(wantTier), "", hint)
					}
					return
				}
				bc, bErr := uiclient.DialBrokerTicket(ctx, st.BrokerTicketPath)
				if bErr != nil {
					a.Logger.Warn("connect RoleUI broker read client failed; rolling back execution", "err", bErr)
					rbErr := a.rollbackExecution(client, "confirm enable broker dial failed")
					if isCurrent() {
						hint := copyFor(a.lastLanguageOrDefault()).ExecErrAuth
						if rbErr != nil {
							hint = copyFor(a.lastLanguageOrDefault()).ExecErrCleanup
						}
						a.setExecStatus(false, string(wantTier), "", hint)
					}
					return
				}
				if !isCurrent() {
					_ = bc.Close()
					return
				}
				a.attachBrokerReadClient(bc)
				appliedTier := normalizeKnownApprovalTier(st.ApprovalTier)
				if appliedTier == "" {
					appliedTier = string(wantTier)
				}
				a.execModeActive.Store(true)
				a.execTierAtomic.Store(appliedTier)
				if isCurrent() {
					a.setExecStatus(true, appliedTier, "", "")
				}
			}(lc, tier)
		}
		a.LiveBar.OnDisableExec = func() {
			a.applyExecutionPolicy(config.ExecutionModeReadOnly, config.ApprovalPolicyTier(a.currentExecTier()))
		}
		a.Settings.OnRequestDisableExec = func() {
			if a.LiveBar.OnDisableExec != nil {
				a.LiveBar.OnDisableExec()
			}
		}

		// Connect to dive-launcher control socket when spawned under dive-launcher (optional; standalone cmd/dive stays pure M1).
		if a.opts.LauncherTicketPointer != "" || a.opts.LauncherTicketPath != "" {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				var lc *uiclient.LauncherClient
				var err error
				if a.opts.LauncherTicketPointer != "" {
					lc, err = uiclient.DialLauncherTicketPointer(ctx, a.opts.LauncherTicketPointer, 8*time.Second)
				} else {
					lc, err = uiclient.DialLauncherTicket(ctx, a.opts.LauncherTicketPath)
				}
				if err != nil {
					a.Logger.Warn("connect to dive-launcher control IPC failed; staying in pure read-only tutor mode", "err", err)
					return
				}
				// Codex P1-24: Verify first authenticated Status response BEFORE publishing LauncherConnected=true!
				st, sErr := lc.Status(ctx)
				if sErr != nil {
					_ = lc.Close()
					a.Logger.Warn("launcher mutual auth status check failed; staying in pure read-only tutor mode", "err", sErr)
					return
				}
				a.ipcMu.Lock()
				a.launcherClient = lc
				a.ipcMu.Unlock()
				a.syncLauncherConnected(true)
				startSeq := a.execPolicySeq.Load()

				if st.Mode == "starting" {
					a.Dispatcher.Post(WindowRoleLiveBar, func() {
						if a.LiveBar != nil && a.LiveBar.ExecStarting != nil {
							a.LiveBar.ExecStarting.Set(true)
						}
					})
					pollDeadline := time.Now().Add(25 * time.Second)
					ticker := time.NewTicker(150 * time.Millisecond)
					for st.Mode == "starting" && time.Now().Before(pollDeadline) {
						select {
						case <-a.done:
							ticker.Stop()
							return
						case <-lc.Done():
							st.Mode = ""
						case <-ticker.C:
							pollCtx, pollCancel := context.WithTimeout(context.Background(), 2*time.Second)
							nextSt, pErr := lc.Status(pollCtx)
							pollCancel()
							if pErr != nil {
								a.Logger.Warn("poll launcher startup status failed", "err", pErr)
								continue
							}
							st = nextSt
						}
					}
					ticker.Stop()
				}

				// Guard startup status reconciliation under execPolicyMu and release before blocking on <-lc.Done().
				func() {
					a.execPolicyMu.Lock()
					defer a.execPolicyMu.Unlock()
					if a.execPolicySeq.Load() != startSeq {
						return
					}
					a.applyLauncherLocalSTT(st)
					a.applyWindowLockState(st.WindowLockEnabled, st.LockedAppLabel)
					cfgTier := config.ApprovalPolicyRelaxedSafe
					if a.Core != nil {
						cfgTier = a.Core.Config().Execution.EffectiveApprovalTier()
					}
					lang := a.lastLanguageOrDefault()

					switch st.Mode {
					case "controlled_exec":
						if strings.TrimSpace(st.BrokerTicketPath) == "" {
							ticketCtx, ticketCancel := context.WithTimeout(context.Background(), 5*time.Second)
							ticketSt, tErr := lc.StatusWithBrokerTicket(ticketCtx)
							ticketCancel()
							if tErr != nil {
								a.Logger.Warn("fetch startup RoleUI broker ticket failed", "err", tErr)
							} else {
								if strings.TrimSpace(ticketSt.BrokerTicketPath) != "" {
									st.BrokerTicketPath = ticketSt.BrokerTicketPath
								}
								if ticketSt.ApprovalPID > 0 {
									st.ApprovalPID = ticketSt.ApprovalPID
								}
								if strings.TrimSpace(ticketSt.ApprovalTier) != "" {
									st.ApprovalTier = ticketSt.ApprovalTier
								}
							}
						}
						if a.execPolicySeq.Load() != startSeq {
							return
						}
						if st.ApprovalPID > 0 && a.Core != nil {
							a.Core.SetExtraExcludePIDs([]int{st.ApprovalPID})
						}
						a.ipcMu.Lock()
						hasBC := a.brokerClient != nil
						a.ipcMu.Unlock()
						if !hasBC {
							if strings.TrimSpace(st.BrokerTicketPath) == "" {
								rbErr := a.rollbackExecution(lc, "startup missing broker ticket")
								if a.execPolicySeq.Load() == startSeq {
									hint := copyFor(lang).ExecErrTicketMissing
									if rbErr != nil {
										hint = copyFor(lang).ExecErrCleanup
									}
									a.setExecStatus(false, string(cfgTier), "", hint)
								}
								return
							}
							dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
							bc, bErr := uiclient.DialBrokerTicket(dialCtx, st.BrokerTicketPath)
							dialCancel()
							if bErr != nil {
								a.Logger.Warn("connect RoleUI broker read client on startup failed; rolling back execution", "err", bErr)
								rbErr := a.rollbackExecution(lc, "startup broker dial failed")
								if a.execPolicySeq.Load() == startSeq {
									hint := copyFor(lang).ExecErrAuth
									if rbErr != nil {
										hint = copyFor(lang).ExecErrCleanup
									}
									a.setExecStatus(false, string(cfgTier), "", hint)
								}
								return
							}
							if a.execPolicySeq.Load() != startSeq {
								_ = bc.Close()
								return
							}
							a.attachBrokerReadClient(bc)
						}
						if a.execPolicySeq.Load() != startSeq {
							return
						}
						appliedTier := normalizeKnownApprovalTier(st.ApprovalTier)
						if appliedTier == "" {
							appliedTier = string(cfgTier)
						}
						a.setExecStatus(true, appliedTier, "", "")
					case "failed":
						a.setExecStatus(false, string(cfgTier), "", copyFor(lang).ExecErrCleanup)
					case "starting":
						a.setExecStatus(false, string(cfgTier), "", copyFor(lang).ExecErrGeneric)
					default:
						if strings.TrimSpace(st.LastErrorCode) != "" {
							permTarget := classifyExecPermTarget(st.LastErrorCode)
							a.setExecStatus(false, string(cfgTier), permTarget, formatExecEnableError(lang, errors.New(st.LastErrorCode)))
						} else {
							a.setExecStatus(false, string(cfgTier), "", "")
						}
					}
				}()
				<-lc.Done()
				a.ipcMu.Lock()
				if a.launcherClient == lc {
					a.launcherClient = nil
				}
				bc := a.brokerClient
				a.brokerClient = nil
				a.ipcMu.Unlock()
				a.stopExecTaskPoller()
				a.clearExecTaskUIState(false)
				a.stopExecutionVisualPoller()
				if a.OverlayManager != nil {
					a.OverlayManager.ClearExecutionVisual()
				}
				if bc != nil {
					_ = bc.Close()
				}
				// Codex P1-16 & Audit P1-1: Stop active screen sharing AND exit cleanly if parent dive-launcher dies unexpectedly
				// so `dive` never stays behind as a macOS orphan process.
				a.clearLastSubmittedDraftAndUI()
				a.Core.StopSession(control.StopSourceDisconnect, "dive-launcher control connection closed")
				a.syncLauncherConnected(false)
				a.setExecStatus(false, a.currentExecTier(), "", "")
				if !quitting.Load() {
					a.Logger.Info("dive-launcher exited; terminating companion UI process cleanly")
					mygo.App.Quit()
				}
			}()
		}

		a.QuickInput.OnClose = closeIslandSheet
		a.QuickInput.OnHideBar = func() {
			closeIslandSheetWithMode(true)
		}
		a.QuickInput.OnStop = func() {
			a.playEarcon(EarconStop)
			a.clearLastSubmittedDraftAndUI()
			a.propagateEmergencyStop("IslandSheet Stop button")
			a.cancelControlledExecTaskIfActive()
			a.enqueueSessionAction(func() {
				a.Core.StopSession(control.StopSourceLiveBarButton, "user clicked Stop in IslandSheet")
				a.triggerTrayRefresh()
			})
		}
		a.QuickInput.OnDraftNonEmpty = func() {
			a.cancelIslandDoneTimer()
			a.cancelPendingRealtimeVoiceExec()
		}
		a.QuickInput.OnToggleMic = func() {
			if a.aiNotConnected() {
				a.showAINotConnected()
				return
			}
			a.handleQuickInputToggleMic()
		}
		a.QuickInput.OnCancelMic = a.handleCancelUnifiedMic
		a.QuickInput.OnLocalCommand = func(cmd LocalCommandAction) bool {
			switch cmd {
			case LocalCmdNextStep:
				if !a.hasActiveSkillRun() || a.Settings == nil || a.Settings.Skills == nil || a.Settings.Skills.OnNextStep == nil {
					if a.QuickInput.ErrorText != nil {
						a.QuickInput.ErrorText.Set(v071Label(a.QuickInput.Lang.Get(), "err_no_active_skill_next"))
					}
					return false
				}
				a.Settings.Skills.OnNextStep()
				return true
			case LocalCmdPrevStep:
				if !a.hasActiveSkillRun() || a.Settings == nil || a.Settings.Skills == nil || a.Settings.Skills.OnPrevStep == nil {
					if a.QuickInput.ErrorText != nil {
						a.QuickInput.ErrorText.Set(v071Label(a.QuickInput.Lang.Get(), "err_no_active_skill_prev"))
					}
					return false
				}
				a.Settings.Skills.OnPrevStep()
				return true
			case LocalCmdReplayMarks:
				hasSkill := a.hasActiveSkillRun() && a.Settings != nil && a.Settings.Skills != nil && a.Settings.Skills.OnRedrawCue != nil
				if !hasSkill && !overlayManagerHasAnnotations(a.OverlayManager) {
					if a.QuickInput.ErrorText != nil {
						a.QuickInput.ErrorText.Set(v071Label(a.QuickInput.Lang.Get(), "err_no_annotations_replay"))
					}
					return false
				}
				if hasSkill {
					a.Settings.Skills.OnRedrawCue()
				}
				return true
			case LocalCmdClearMarks:
				a.clearNumberBadges()
				if a.OverlayManager != nil {
					a.OverlayManager.NotifyNewTurnStarted()
				}
				return true
			case LocalCmdShowNumbers:
				return a.handleShowNumberBadges()
			case LocalCmdHideNumbers:
				a.clearNumberBadges()
				if a.QuickInput != nil && a.QuickInput.StatusHint != nil {
					a.QuickInput.StatusHint.Set(v078For(a.QuickInput.Lang.Get()).NumberBadgeClearedHint)
				}
				return true
			case LocalCmdLockWindow:
				return a.toggleWindowLockWithFeedback(true)
			case LocalCmdUnlockWindow:
				return a.toggleWindowLockWithFeedback(false)
			case LocalCmdPause:
				a.clearLastSubmittedDraftAndUI()
				a.Core.InterruptReply(control.StopSourceLiveBarButton, "local command pause")
				return true
			case LocalCmdResume:
				a.enqueueSessionAction(func() {
					resumed, err := a.Core.ResumePausedSession()
					if err != nil {
						a.Logger.Warn("resume paused session failed", "err", err)
						return
					}
					if resumed {
						return
					}
					if _, active := a.Core.ActivePolicy(); active {
						a.Dispatcher.Post(WindowRoleQuickInput, func() {
							if a.QuickInput != nil && a.QuickInput.StatusHint != nil {
								a.QuickInput.StatusHint.Set(v071Label(a.QuickInput.Lang.Get(), "status_session_already_active"))
							}
						})
						return
					}
					if err := a.Core.StartLiveSession(context.Background()); err != nil {
						a.Logger.Warn("start live session from resume failed", "err", err)
					}
				})
				return true
			case LocalCmdMute:
				a.handleLocalMute()
				return true
			case LocalCmdUnmute:
				a.handleLocalUnmute()
				return true
			case LocalCmdOpenSkills:
				closeIslandSheet()
				openControlCenter(TabPracticeReplay)
				return true
			case LocalCmdOpenSettings:
				closeIslandSheet()
				openSettings()
				return true
			case LocalCmdSwitchDisplay:
				displays := mygo.Screen.Displays()
				if len(displays) == 0 {
					return false
				}
				go func() {
					_, _ = a.Core.SaveConfigPatch(func(c *config.Config) {
						curID := ""
						if len(c.Share.AuthorizedDisplayIDs) > 0 {
							curID = c.Share.AuthorizedDisplayIDs[0]
						}
						nextIdx := 0
						for i, d := range displays {
							if displayIDString(d) == curID {
								nextIdx = (i + 1) % len(displays)
								break
							}
						}
						nextID := displayIDString(displays[nextIdx])
						c.Share.DefaultShareMode = domain.SharePinnedDisplay
						c.Share.AuthorizedDisplayIDs = []string{nextID}
					})
					a.triggerQuickSettingsSync()
					a.triggerTrayRefresh()
				}()
				return true
			case LocalCmdOpenSandbox:
				closeIslandSheet()
				a.Dispatcher.Post(WindowRoleSandbox, func() {
					a.SandboxPreview.SandboxID.Set(tutor.SandboxFlyerAnnotateID)
					a.SandboxPreview.PassedText.Set("")
					sandboxWin.SetTitle(copyFor(a.SandboxPreview.Lang.Get()).OnbSandboxWindowTitle)
					a.sandboxVisible.Store(true)
					sandboxWin.Show()
					sandboxWin.Focus()
				})
				go func() {
					if err := a.StartSandbox(context.Background(), tutor.SandboxFlyerAnnotateID); err == nil {
						if spec, ok := tutor.SandboxByID(tutor.SandboxFlyerAnnotateID); ok {
							_, _ = a.SubmitSandboxPrompt(context.Background(), spec.PromptEN)
						}
					}
				}()
				return true
			case LocalCmdStop:
				a.playEarcon(EarconStop)
				a.clearLastSubmittedDraftAndUI()
				a.applyWindowLockState(false, "")
				a.propagateEmergencyStop("LocalCommand Stop")
				a.cancelControlledExecTaskIfActive()
				a.enqueueSessionAction(func() {
					a.Core.StopSession(control.StopSourceLiveBarButton, "local command stop")
					a.triggerTrayRefresh()
				})
				return true
			default:
				return false
			}
		}
		a.QuickInput.OnSubmit = func(text string) {
			a.cancelIslandDoneTimer()
			a.QuickInput.ErrorText.Set("")
			resolved, handledLocal, hint := a.resolveFollowUpOrBadgePrompt(text)
			if handledLocal {
				if a.QuickInput.LastSubmittedText != nil {
					a.QuickInput.LastSubmittedText.Set("")
				}
				if hint != "" && a.QuickInput.StatusHint != nil {
					a.QuickInput.StatusHint.Set(hint)
				}
				return
			}
			a.islandBusy.Store(true)
			a.turnBusy.Store(true)
			a.triggerTrayRefresh()
			a.setLiveBarOrbThinking()
			if a.QuickInput.Busy != nil {
				a.QuickInput.Busy.Set(true)
			}
			if a.isExecModeActive() {
				// Opensky BAR-3: immediately yield keyboard focus back to the previous foreground app
				// before observing/acting, while keeping non-focusable LiveBar visible at top-center with Stop.
				closeIslandSheet()
			} else if a.QuickInput.Mode != nil {
				a.QuickInput.Mode.Set(IslandModeReply)
			}
			go func(origPrompt, execPrompt string) {
				turnID, err := a.submitActivePromptWithOrigin(context.Background(), execPrompt, origPrompt)
				if err != nil {
					if errors.Is(err, errExecTaskBusy) {
						a.Logger.Warn("prompt submission rejected: controlled execution task busy", "epoch", a.Epochs.Current())
						a.Dispatcher.Post(WindowRoleQuickInput, func() {
							a.QuickInput.ErrorText.Set(copyFor(a.QuickInput.Lang.Get()).ExecErrTaskBusy)
							openIslandSheetWithOptions(IslandModePrompt, false)
						})
						return
					}
					if errors.Is(err, ErrThirdPartyAIConsentRequired) {
						a.islandBusy.Store(false)
						a.turnBusy.Store(false)
						a.resetLiveBarOrb()
						a.triggerTrayRefresh()
						a.Dispatcher.Post(WindowRoleQuickInput, func() {
							if a.QuickInput.Busy != nil {
								a.QuickInput.Busy.Set(false)
							}
							if a.QuickInput.ErrorText != nil {
								a.QuickInput.ErrorText.Set("")
							}
							closeIslandSheet()
						})
						return
					}
					if errors.Is(err, context.Canceled) && a.isExecModeActive() {
						a.islandBusy.Store(false)
						a.Logger.Info("controlled execution submission cancelled", "epoch", a.Epochs.Current())
						return
					}
					a.islandBusy.Store(false)
					a.turnBusy.Store(false)
					a.triggerTrayRefresh()
					a.resetLiveBarOrb()
					a.Logger.Warn("prompt submission rejected", "epoch", a.Epochs.Current(), "err", err)
					// Audit P0-7 + Shard B P1-1: Never silently drop a failed prompt — restore Draft,
					// preserve ErrorText while re-opening IslandSheet, and set localized error cleanly.
					a.Dispatcher.Post(WindowRoleQuickInput, func() {
						if a.QuickInput.Busy != nil {
							a.QuickInput.Busy.Set(false)
						}
						if a.QuickInput.Draft != nil && strings.TrimSpace(a.QuickInput.Draft.Peek()) == "" {
							a.QuickInput.Draft.Set(origPrompt)
						}
						switch {
						case errors.Is(err, errAINotConnected):
							a.QuickInput.AINotConnected.Set(true)
						case errors.Is(err, errExecNoLauncher):
							a.QuickInput.ErrorText.Set(copyFor(a.QuickInput.Lang.Get()).ExecErrNoLauncher)
						case errors.Is(err, errExecShareDisabled):
							a.QuickInput.ErrorText.Set(copyFor(a.QuickInput.Lang.Get()).ExecErrShareDisabled)
						default:
							iss := control.ClassifyError(err)
							a.QuickInput.ErrorText.Set(iss.Title(string(a.QuickInput.Lang.Get())))
						}
						openIslandSheetWithOptions(IslandModePrompt, false)
					})
					return
				}
				a.Logger.Info("turn submitted", "epoch", a.Epochs.Current(), "turn", turnID, "len", len(execPrompt))
			}(text, resolved)
		}

		// Sync & wire 8-row instant-apply QuickSettings drawer (ZERO Save button).
		syncQuickSettings := func() {
			if a.QuickInput == nil || a.QuickInput.QuickSettings == nil {
				return
			}
			cfg := a.Core.Config()
			hasActiveKey := false
			if sk := cfg.Provider.ActiveSecretKey(); sk != "" {
				if has, err := a.Core.HasAPIKey(sk); err == nil {
					hasActiveKey = has
				}
			}
			ready := isProviderReadyForConfig(cfg, hasActiveKey)
			summary := ""
			if ready {
				summary = summarizeActiveProvider(cfg)
			}
			lang := a.currentLangSnapshot()
			cards := buildQuickSettingsAIModelCards(lang, cfg, func(sk config.SecretKey) bool {
				has, err := a.Core.HasAPIKey(sk)
				return err == nil && has
			})
			a.skillsMu.Lock()
			reg := a.skillsReg
			a.skillsMu.Unlock()
			skillItems := quickSettingsSkillsFromRegistry(reg)
			var perms control.PermissionSnapshot
			if v, ok := a.lastPerms.Load().(control.PermissionSnapshot); ok {
				perms = v
			}
			shortcutDisp := formatShortcutDisplayLabel(cfg.UI.EffectiveTogglePTTHotkey())
			consentSummary := strings.Join(cfg.Privacy.ConsentedAIProviders, ", ")
			routingPreset := routingPresetForConfig(cfg)
			costCompact := a.sessionCostCompact(lang)
			budgetSummary := formatSessionBudgetSummary(lang, cfg.Budget)
			if costCompact != "" {
				budgetSummary = costCompact + " · " + budgetSummary
			}
			if !a.opts.SmokeExit {
				mygo.RunOnMain(func() {
					openLogin := mygo.App.OpenAtLogin()
					a.Dispatcher.Post(WindowRoleQuickInput, func() {
						if a.QuickInput != nil && a.QuickInput.QuickSettings != nil && a.QuickInput.QuickSettings.OpenAtLogin != nil {
							a.QuickInput.QuickSettings.OpenAtLogin.Set(openLogin)
						}
					})
				})
			}
			a.ipcMu.Lock()
			lcConnected := a.launcherClient != nil
			a.ipcMu.Unlock()
			execActive := a.isExecModeActive()
			execTier := a.currentExecTier()
			if execTier == "" {
				execTier = string(cfg.Execution.EffectiveApprovalTier())
			}
			execPerm := a.currentExecPermNeeded()
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				if a.QuickInput != nil {
					if a.QuickInput.LauncherConnected != nil {
						a.QuickInput.LauncherConnected.Set(lcConnected)
					}
					if a.QuickInput.ExecMode != nil {
						a.QuickInput.ExecMode.Set(execActive)
					}
					if a.QuickInput.ApprovalTier != nil {
						a.QuickInput.ApprovalTier.Set(execTier)
					}
					if a.QuickInput.ExecPermNeeded != nil {
						a.QuickInput.ExecPermNeeded.Set(execPerm)
					}
				}
				if cfg.Provider.Active != config.ProviderMock && a.QuickInput.AINotConnected != nil {
					a.QuickInput.AINotConnected.Set(false)
				}
				qs := a.QuickInput.QuickSettings
				qs.AIConfigured.Set(ready)
				qs.AISummary.Set(summary)
				qs.RoutingPreset.Set(routingPreset)
				qs.ModelCards.Set(cards)
				qs.VoiceEnabled.Set(cfg.Audio.MicEnabled)
				qs.AutoListen.Set(cfg.Audio.HandsFreeEnabled)
				qs.EarconsEnabled.Set(cfg.UI.EffectiveEarconsEnabled())
				if qs.ActionMotionMode != nil {
					qs.ActionMotionMode.Set(cfg.UI.EffectiveActionFeedbackMotion())
				}
				if qs.LauncherConnected != nil {
					qs.LauncherConnected.Set(lcConnected)
				}
				if qs.ExecMode != nil {
					qs.ExecMode.Set(execActive)
				}
				if qs.ApprovalTier != nil {
					qs.ApprovalTier.Set(execTier)
				}
				if qs.ExecPermNeeded != nil {
					qs.ExecPermNeeded.Set(execPerm)
				}
				qs.CloudConsentActive.Set(len(cfg.Privacy.ConsentedAIProviders) > 0)
				qs.CloudConsentSummary.Set(consentSummary)
				qs.SessionBudgetSummary.Set(budgetSummary)
				if qs.WindowLockEnabled != nil {
					qs.WindowLockEnabled.Set(a.windowLockEnabled.Load())
				}
				if qs.LockedAppLabel != nil {
					qs.LockedAppLabel.Set(a.currentLockedAppLabel())
				}
				qs.ShortcutLabel.Set(shortcutDisp)
				qs.ShowIn.Set(QuickSettingsShowIn(cfg.UI.EffectiveShowInMode()))
				if a.opts.SmokeExit {
					qs.OpenAtLogin.Set(false)
				}
				if qs.CustomInstructions != nil && qs.CustomInstructions.Peek() == qs.lastAppliedInstructions {
					qs.CustomInstructions.Set(cfg.UI.CustomInstructions)
					qs.MarkCustomInstructionsApplied(cfg.UI.CustomInstructions)
				}
				if skillItems != nil {
					qs.Skills.Set(skillItems)
					qs.AvailableSkillCount.Set(len(skillItems))
				}
				qs.ScreenPermissionOK.Set(perms.ScreenGranted())
				qs.MicPermissionOK.Set(perms.MicGranted())
			})
			a.Dispatcher.Post(WindowRoleOnboarding, func() {
				if a.Onboarding != nil {
					if a.Onboarding.ShortcutLabel != nil {
						a.Onboarding.ShortcutLabel.Set(shortcutDisp)
					}
					if a.Onboarding.TextOnlyMode != nil {
						a.Onboarding.TextOnlyMode.Set(!cfg.Audio.MicEnabled)
					}
				}
			})
			a.Dispatcher.Post(WindowRoleSettings, func() {
				if a.Settings != nil && a.Settings.SessionCostText != nil {
					a.Settings.SessionCostText.Set(costCompact)
				}
			})
		}
		a.onSyncQuickSettingsFunc.Store(syncQuickSettings)
		if qs := a.QuickInput.QuickSettings; qs != nil {
			if !a.opts.SmokeExit {
				qs.OpenAtLogin.Set(mygo.App.OpenAtLogin())
			}
			qs.OnSwitchAIModel = func(cardID string) {
				go a.switchAIModel(cardID, func(targetPlatform config.PlatformID) {
					mygo.RunOnMain(func() {
						a.Dispatcher.Post(WindowRoleOnboarding, func() {
							setOnboardingPlatform(a.Onboarding, targetPlatform)
							a.Onboarding.ChooseAISubview.Set(onboardingSubviewForPlatform(targetPlatform))
							a.Onboarding.Step.Set(control.OnboardingStepProviderSetup)
						})
						openOnboarding()
					})
				}, syncQuickSettings, refreshTray)
			}
			qs.OnRoutingPresetChange = func(preset string) {
				seq := a.routingPresetSeq.Add(1)
				go func(mySeq uint64, p string) {
					a.prefSaveMu.Lock()
					defer a.prefSaveMu.Unlock()
					if a.routingPresetSeq.Load() != mySeq {
						return
					}
					if _, err := a.Core.SaveConfigPatch(func(c *config.Config) {
						switch p {
						case "fast":
							c.Audio.TurnStyle = config.TurnStyleConciseFast
							c.Decision.VerifyMode = config.VerifyModeOSOnly
						case "smart":
							c.Audio.TurnStyle = config.TurnStyleTutorPatient
							c.Decision.VerifyMode = config.VerifyModeOSThenVLM
						default:
							c.Audio.TurnStyle = config.TurnStyleTutorPatient
							c.Decision.VerifyMode = config.VerifyModeOSOnly
						}
					}); err != nil {
						a.Logger.Warn("persist routing preset failed", "preset", p, "err", err)
						actual := routingPresetForConfig(a.Core.Config())
						a.Dispatcher.Post(WindowRoleQuickInput, func() {
							if a.routingPresetSeq.Load() != mySeq || a.QuickInput == nil || a.QuickInput.QuickSettings == nil {
								return
							}
							a.QuickInput.QuickSettings.RoutingPreset.Set(actual)
						})
						return
					}
					if a.routingPresetSeq.Load() == mySeq {
						syncQuickSettings()
					}
				}(seq, preset)
			}
			qs.OnOpenAISetup = func() {
				closeIslandSheet()
				a.Dispatcher.Post(WindowRoleOnboarding, func() {
					a.Onboarding.ChooseAISubview.Set("apikey")
					a.Onboarding.Step.Set(control.OnboardingStepProviderSetup)
				})
				openOnboarding()
			}
			qs.OnRunSkill = func(skillID string) {
				if a.Settings != nil && a.Settings.Skills != nil && a.Settings.Skills.OnStartSkill != nil {
					a.Settings.Skills.OnStartSkill(skillID)
				}
				closeIslandSheet()
			}
			qs.OnStartSkillRecorder = func() {
				closeIslandSheet()
				openControlCenter(TabPracticeReplay)
				a.Dispatcher.Post(WindowRoleSettings, func() {
					if a.Settings != nil && a.Settings.Skills != nil && a.Settings.Skills.OnStartRecord != nil {
						a.Settings.Skills.BeginRecording()
						a.Settings.Skills.OnStartRecord()
					}
				})
			}
			qs.OnOpenSkillsManager = func() {
				closeIslandSheet()
				openControlCenter(TabPracticeReplay)
			}
			qs.OnVoiceEnabledChange = func(enabled bool) {
				seq := a.voiceEnabledSeq.Add(1)
				go func(mySeq uint64, val bool) {
					a.prefSaveMu.Lock()
					defer a.prefSaveMu.Unlock()
					if a.voiceEnabledSeq.Load() != mySeq {
						return
					}
					if _, err := a.Core.SaveConfigPatch(func(c *config.Config) {
						c.Audio.MicEnabled = val
					}); err != nil {
						a.Logger.Warn("persist voice enabled failed", "err", err)
						actual := a.Core.Config().Audio.MicEnabled
						a.Dispatcher.Post(WindowRoleQuickInput, func() {
							if a.voiceEnabledSeq.Load() != mySeq || a.QuickInput == nil || a.QuickInput.QuickSettings == nil {
								return
							}
							a.QuickInput.QuickSettings.VoiceEnabled.Set(actual)
						})
						return
					}
					if a.voiceEnabledSeq.Load() == mySeq {
						syncQuickSettings()
					}
				}(seq, enabled)
			}
			qs.OnAutoListenChange = func(enabled bool) {
				seq := a.autoListenSeq.Add(1)
				go func(mySeq uint64, val bool) {
					a.prefSaveMu.Lock()
					defer a.prefSaveMu.Unlock()
					if a.autoListenSeq.Load() != mySeq {
						return
					}
					if _, err := a.Core.SaveConfigPatch(func(c *config.Config) {
						c.Audio.HandsFreeEnabled = val
					}); err != nil {
						a.Logger.Warn("persist auto listen failed", "err", err)
						actual := a.Core.Config().Audio.HandsFreeEnabled
						a.Dispatcher.Post(WindowRoleQuickInput, func() {
							if a.autoListenSeq.Load() != mySeq || a.QuickInput == nil || a.QuickInput.QuickSettings == nil {
								return
							}
							a.QuickInput.QuickSettings.AutoListen.Set(actual)
						})
						return
					}
					if a.autoListenSeq.Load() == mySeq {
						syncQuickSettings()
					}
				}(seq, enabled)
			}
			qs.OnEarconsChange = func(enabled bool) {
				seq := a.earconsSeq.Add(1)
				v := enabled
				go func(mySeq uint64, val bool) {
					a.prefSaveMu.Lock()
					defer a.prefSaveMu.Unlock()
					if a.earconsSeq.Load() != mySeq {
						return
					}
					if err := a.Core.SaveUIPatch(func(u *config.UIConfig) {
						u.EarconsEnabled = &val
					}); err != nil {
						a.Logger.Warn("persist earcons enabled failed", "err", err)
						actual := a.Core.Config().UI.EffectiveEarconsEnabled()
						a.Dispatcher.Post(WindowRoleQuickInput, func() {
							if a.earconsSeq.Load() != mySeq || a.QuickInput == nil || a.QuickInput.QuickSettings == nil {
								return
							}
							a.QuickInput.QuickSettings.EarconsEnabled.Set(actual)
						})
					}
				}(seq, v)
			}
			qs.OnSetActionMotionMode = func(mode config.ActionMotionMode) {
				seq := a.actionMotionSeq.Add(1)
				if a.OverlayManager != nil {
					a.OverlayManager.SetActionMotionMode(mode)
				}
				if mode == config.ActionMotionOff {
					a.cancelCursorCompanionAsync()
				}
				go func(mySeq uint64, m config.ActionMotionMode) {
					a.prefSaveMu.Lock()
					defer a.prefSaveMu.Unlock()
					if a.actionMotionSeq.Load() != mySeq {
						return
					}
					if err := a.Core.SaveUIPatch(func(u *config.UIConfig) {
						u.ActionFeedbackMotion = m
					}); err != nil {
						a.Logger.Warn("persist action feedback motion failed", "err", err)
						actual := a.Core.Config().UI.EffectiveActionFeedbackMotion()
						if a.OverlayManager != nil {
							a.OverlayManager.SetActionMotionMode(actual)
						}
						a.syncSystemFluidCursor()
						a.Dispatcher.Post(WindowRoleQuickInput, func() {
							if a.actionMotionSeq.Load() != mySeq || a.QuickInput == nil || a.QuickInput.QuickSettings == nil || a.QuickInput.QuickSettings.ActionMotionMode == nil {
								return
							}
							a.QuickInput.QuickSettings.ActionMotionMode.Set(actual)
						})
						return
					}
					a.syncSystemFluidCursor()
				}(seq, mode)
			}
			qs.OnLangChange = func(lang Language) {
				if a.Settings != nil && a.Settings.LangPref != nil {
					a.Settings.LangPref.Set(lang)
				}
				applyResolvedLanguage(lang, lang, true)
			}
			qs.OnRevokeAIConsent = func() {
				go func() {
					if _, err := a.Core.RevokeAllThirdPartyAIConsents(); err != nil {
						a.Logger.Warn("revoke third-party AI consents failed", "err", err)
						syncQuickSettings()
						refreshTray()
						return
					}
					a.Dispatcher.Post(WindowRoleLiveBar, func() {
						if a.LiveBar != nil {
							a.LiveBar.SetAIConsentPending(nil)
						}
					})
					syncQuickSettings()
					refreshTray()
				}()
			}
			qs.OnSelectExecPreset = a.applyExecutionPolicy
			qs.OnToggleWindowLock = func(enabled bool) {
				a.toggleWindowLockWithFeedback(enabled)
			}
			qs.OnRunSelfCheck = func() {
				a.runSelfCheckAsync()
			}
			qs.OnOpenExecPermSettings = openExecPermSettings
			qs.OnRetryEnableExec = retryEnableExec
			qs.OnOpenOSSettings = func(target string) {
				if target == "mic" {
					executeIssueAction(control.ActionOpenMicSettings)
					return
				}
				executeIssueAction(control.ActionOpenScreenSettings)
			}
			qs.OnRevealAppInFinder = func() {
				a.ipcMu.Lock()
				lc := a.launcherClient
				a.ipcMu.Unlock()
				if lc == nil {
					return
				}
				go func(client *uiclient.LauncherClient) {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					if err := client.RevealAppInFinder(ctx); err != nil {
						a.Logger.Warn("reveal app in Finder failed", "err", err)
					}
				}(lc)
			}
			qs.OnRefreshPermissions = func() {
				refreshPermissionsUI(true)
			}
			qs.OnOpenShortcutEditor = func() {
				closeIslandSheet()
				openControlCenter(TabGeneral)
			}
			qs.OnShowInChange = func(mode QuickSettingsShowIn) {
				seq := a.showInSeq.Add(1)
				val := string(mode)
				go func(mySeq uint64, m QuickSettingsShowIn, raw string) {
					a.prefSaveMu.Lock()
					defer a.prefSaveMu.Unlock()
					if a.showInSeq.Load() != mySeq {
						return
					}
					if err := a.Core.SaveUIPatch(func(u *config.UIConfig) {
						u.ShowInMode = raw
					}); err != nil {
						a.Logger.Warn("persist show-in mode failed", "mode", raw, "err", err)
						actual := QuickSettingsShowIn(a.Core.Config().UI.EffectiveShowInMode())
						a.Dispatcher.Post(WindowRoleQuickInput, func() {
							if a.showInSeq.Load() != mySeq || a.QuickInput == nil || a.QuickInput.QuickSettings == nil {
								return
							}
							a.QuickInput.QuickSettings.ShowIn.Set(actual)
						})
						return
					}
					if !a.opts.SmokeExit && a.showInSeq.Load() == mySeq {
						mygo.RunOnMain(func() {
							if a.showInSeq.Load() != mySeq {
								return
							}
							applyShowInModeOnMain(m, tray)
						})
					}
				}(seq, mode, val)
			}
			qs.OnOpenAtLoginChange = func(enabled bool) {
				if a.opts.SmokeExit {
					return
				}
				if err := mygo.App.SetOpenAtLogin(enabled); err != nil {
					a.Logger.Warn("update open-at-login failed", "err", err)
					actual := mygo.App.OpenAtLogin()
					a.Dispatcher.Post(WindowRoleQuickInput, func() {
						qs.OpenAtLogin.Set(actual)
					})
				}
			}
			qs.OnCustomInstructionsChange = func(text string) {
				a.persistCustomInstructions(text)
			}
			qs.OnOpenFullSettings = func() {
				closeIslandSheet()
				openSettings()
			}
			qs.OnCheckUpdates = func() {
				closeIslandSheet()
				openAbout()
			}
			qs.OnRerunOnboarding = func() {
				closeIslandSheet()
				if a.Onboarding.OnResetGuide != nil {
					a.Onboarding.OnResetGuide()
				} else {
					a.nextProviderSelectionSeq()
					a.platformVerifySeq.Add(1)
					a.cliDiscoverSeq.Add(1)
					a.cliProbeSeq.Add(1)
					a.localProbeSeq.Add(1)
					a.onboardingLocalDLSeq.Store(0)
					st := a.Core.ResetOnboarding()
					a.Dispatcher.Post(WindowRoleOnboarding, func() {
						a.Onboarding.ResetTransientForOnboarding()
						a.Onboarding.SetCompletedSandboxes(st.CompletedSandboxes)
						a.Onboarding.Step.Set(st.Step)
					})
				}
				openOnboarding()
			}
		}
		a.Settings.OnClose = func() {
			a.settingsVisible.Store(false)
			if a.Core != nil {
				a.Core.AbortMicIfOwnedBy(PTTSourceSettings)
			}
			a.Settings.ClearDraft()
			if a.Settings.V041 != nil {
				a.Settings.V041.CancelPendingUpdateCheck()
			}
			settingsWin.Hide()
		}

		runVisualSandboxWithCallback := func(sandboxID string, onResult func(err error)) {
			a.Dispatcher.Post(WindowRoleSandbox, func() {
				a.SandboxPreview.SandboxID.Set(sandboxID)
				a.SandboxPreview.PassedText.Set("")
				sandboxWin.SetTitle(copyFor(a.SandboxPreview.Lang.Get()).OnbSandboxWindowTitle)
				a.sandboxVisible.Store(true)
				sandboxWin.Show()
				sandboxWin.Focus()
			})
			go func(id string) {
				if err := a.StartSandbox(context.Background(), id); err != nil {
					a.Logger.Warn("start visual sandbox failed", "sandbox", id, "err", err)
					if onResult != nil {
						onResult(err)
					}
					return
				}
				if onResult != nil {
					onResult(nil)
				}
				if spec, ok := tutor.SandboxByID(id); ok {
					_, _ = a.SubmitSandboxPrompt(context.Background(), spec.PromptEN)
				}
			}(sandboxID)
		}
		runVisualSandbox := func(sandboxID string) {
			runVisualSandboxWithCallback(sandboxID, nil)
		}
		a.SandboxPreview.OnRerun = runVisualSandbox
		a.Settings.OnRunSandbox = runVisualSandbox

		a.Onboarding.OnOpenExecPermSettings = openExecPermSettings
		a.Onboarding.OnStart = func() {
			a.applyOnboardingHelpMode(a.Onboarding.HelpMode.Peek())
			step := a.Core.AdvanceOnboardingFromWelcome()
			a.Onboarding.StatusMessage.Set("")
			a.Onboarding.Step.Set(step)
			refreshPermissionsUI(false)
		}
		a.Onboarding.OnBack = func() {
			step := a.Core.GoBackOnboarding()
			a.Onboarding.StatusMessage.Set("")
			a.Onboarding.Step.Set(step)
			if step == control.OnboardingStepPermissions {
				refreshPermissionsUI(false)
			}
		}
		a.Onboarding.OnOpenScreenSetting = func() { executeIssueAction(control.ActionOpenScreenSettings) }
		a.Onboarding.OnOpenMicSetting = func() { executeIssueAction(control.ActionOpenMicSettings) }
		a.Onboarding.OnRecheckPerms = func() {
			refreshPermissionsUI(true)
			a.retryOnboardingExecution()
		}
		a.Onboarding.OnRestartAfterTCC = func() { executeIssueAction(control.ActionRestartAfterTCC) }
		a.Onboarding.OnSkipOffline = func() {
			_, _ = a.Core.CheckAndAdvanceOnboardingPermissions(false, true)
			step := a.Core.AdvanceOnboardingFromProvider(true)
			a.Onboarding.StatusMessage.Set("")
			a.Onboarding.Step.Set(step)
		}
		a.Onboarding.OnContinuePerms = func() {
			ok, advisory := a.Core.CheckAndAdvanceOnboardingPermissions(a.guidedToScreen.Load(), false)
			if ok {
				a.Onboarding.StatusMessage.Set("")
				a.Onboarding.Step.Set(a.Core.OnboardingState().Step)
			} else if advisory != nil {
				a.Onboarding.StatusMessage.Set(advisory.Summary(string(a.Onboarding.Lang.Get())))
			}
			refreshPermissionsUI(false)
			a.retryOnboardingExecution()
		}
		a.Onboarding.OnOpenSettings = openSettings
		a.Onboarding.OnContinueProvider = func() {
			a.Onboarding.StatusMessage.Set("")
			a.Onboarding.Step.Set(a.Core.AdvanceOnboardingFromProvider(false))
		}
		a.Onboarding.OnSkipProvider = func() {
			a.Onboarding.StatusMessage.Set("")
			a.Onboarding.Step.Set(a.Core.AdvanceOnboardingFromProvider(true))
		}
		a.Onboarding.OnRunSandbox = runVisualSandbox
		a.Onboarding.OnTrySandbox = func() {
			runVisualSandbox(tutor.SandboxFlyerAnnotateID)
		}
		a.Onboarding.OnTextOnlyModeChange = func(textOnly bool) {
			micEnabled := !textOnly
			go func() {
				if _, err := a.Core.SaveConfigPatch(func(c *config.Config) {
					c.Audio.MicEnabled = micEnabled
				}); err != nil {
					a.Logger.Warn("persist text-only mode failed", "err", err)
					actual := !a.Core.Config().Audio.MicEnabled
					a.Dispatcher.Post(WindowRoleOnboarding, func() {
						if a.Onboarding != nil && a.Onboarding.TextOnlyMode != nil {
							a.Onboarding.TextOnlyMode.Set(actual)
						}
					})
					return
				}
				syncQuickSettings()
				refreshTray()
			}()
		}
		verifyPlatform := func(platform config.PlatformID, primaryKey, secondaryKey, region, workspaceID, customURL, selectedModel string) {
			selSeq := a.nextProviderSelectionSeq()
			seq := a.platformVerifySeq.Add(1)
			a.Onboarding.ProbeBusy.Set(true)
			a.Onboarding.ProbeStatusText.Set("")
			go a.verifyAndApplyOnboardingPlatformWithGen(seq, selSeq, platform, primaryKey, secondaryKey, region, workspaceID, customURL, selectedModel, syncQuickSettings, refreshTray)
		}
		a.Onboarding.OnVerifyAndApplyPlatformWithModel = verifyPlatform
		a.Onboarding.OnVerifyAndApplyPlatform = func(platform config.PlatformID, primaryKey, secondaryKey, region, workspaceID, customURL string) {
			verifyPlatform(platform, primaryKey, secondaryKey, region, workspaceID, customURL, "")
		}
		a.Onboarding.OnContinueLocalBackground = func() {
			a.Onboarding.StatusMessage.Set("")
			a.Onboarding.Step.Set(a.Core.AdvanceOnboardingFromProvider(true))
		}
		a.Onboarding.OnProbeLocalBackend = func(backend, endpoint, apiKey string) {
			a.probeOnboardingLocalBackend(backend, endpoint, apiKey)
		}
		a.Onboarding.OnApplyLocalBackend = func(backend, endpoint, apiKey, modelID string) {
			a.applyOnboardingLocalBackend(backend, endpoint, apiKey, modelID, syncQuickSettings, refreshTray)
		}
		a.Onboarding.OnDiscoverCLI = a.discoverCLIAgents
		a.Onboarding.OnSelectCLI = func(agentID string, allowTier2 bool) {
			a.selectCLIAgent(agentID, allowTier2, "", refreshTray)
		}
		a.Onboarding.OnSelectCLIWithModel = func(agentID string, allowTier2 bool, modelID string) {
			a.selectCLIAgent(agentID, allowTier2, modelID, refreshTray)
		}
		if a.Settings != nil && a.Settings.V030 != nil {
			a.Settings.V030.OnDiscoverCLIBridge = a.discoverCLIAgents
			a.Settings.V030.OnSelectCLIBridge = func(agentID string, allowTier2 bool, modelID string) {
				a.selectCLIAgent(agentID, allowTier2, modelID, refreshTray)
			}
		}
		a.Onboarding.OnRevealAppInFinder = func() {
			a.ipcMu.Lock()
			lc := a.launcherClient
			a.ipcMu.Unlock()
			if lc == nil {
				return
			}
			go func(client *uiclient.LauncherClient) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := client.RevealAppInFinder(ctx); err != nil {
					a.Logger.Warn("reveal app in Finder failed", "err", err)
				}
			}(lc)
		}
		a.Onboarding.OnPollPermissions = func() {
			refreshPermissionsUI(false)
		}
		a.Onboarding.OnRunCoachTask = func(taskID string) {
			postCoachDone := func(setDone func()) {
				a.Dispatcher.Post(WindowRoleOnboarding, func() {
					if a.Onboarding != nil {
						setDone()
					}
				})
			}
			postCoachErr := func(err error) {
				a.Dispatcher.Post(WindowRoleOnboarding, func() {
					if a.Onboarding != nil && a.Onboarding.StatusMessage != nil {
						a.Onboarding.StatusMessage.Set(localizedSettingsError(a.Onboarding.Lang.Get(), err))
					}
				})
			}
			switch taskID {
			case "circle":
				runVisualSandboxWithCallback(tutor.SandboxFlyerAnnotateID, func(err error) {
					if err != nil {
						postCoachErr(err)
					}
					// CoachTaskCircleDone is marked strictly inside OnSandboxVerified when res.Passed == true (Shard B P2-3).
				})
			case "skill":
				a.skillsMu.Lock()
				reg := a.skillsReg
				a.skillsMu.Unlock()
				if reg != nil && a.startSkillWithCB != nil {
					if docs := reg.List(); len(docs) > 0 {
						a.startSkillWithCB(docs[0].Name, func(err error) {
							if err != nil {
								postCoachErr(err)
								return
							}
							postCoachDone(func() { a.Onboarding.CoachTaskSkillDone.Set(true) })
						})
						return
					}
				}
				runVisualSandboxWithCallback(tutor.SandboxGuideFinderID, func(err error) {
					if err != nil {
						postCoachErr(err)
					}
					// CoachTaskSkillDone (sandbox fallback) is marked strictly inside OnSandboxVerified when res.Passed == true.
				})
			case "safety":
				runVisualSandboxWithCallback(tutor.SandboxMockFormID, func(err error) {
					if err != nil {
						postCoachErr(err)
					}
					// CoachTaskSafetyDone is marked strictly inside OnSandboxVerified when res.Passed == true (Shard B P2-3).
				})
			}
		}
		a.Onboarding.OnResetGuide = func() {
			a.nextProviderSelectionSeq()
			a.platformVerifySeq.Add(1)
			a.cliDiscoverSeq.Add(1)
			a.cliProbeSeq.Add(1)
			a.localProbeSeq.Add(1)
			a.onboardingLocalDLSeq.Store(0)
			st := a.Core.ResetOnboarding()
			execCfg := a.Core.Config().Execution
			a.Dispatcher.Post(WindowRoleOnboarding, func() {
				if a.Onboarding != nil {
					a.Onboarding.ResetTransientForOnboarding()
					a.Onboarding.syncHelpModeFromConfig(execCfg)
					a.Onboarding.SetCompletedSandboxes(st.CompletedSandboxes)
					a.Onboarding.Step.Set(st.Step)
				}
			})
			refreshPermissionsUI(false)
		}
		a.Onboarding.OnFinish = func() {
			a.onboardingVisible.Store(false)
			a.Core.CompleteOnboarding()
			a.Onboarding.Step.Set(control.OnboardingStepComplete)
			onbWin.Hide()
			sandboxWin.Hide()
			showLiveBar()
		}

		var (
			shortcutMu      sync.Mutex
			activePTTAcc    string
			activeStopAcc   string
			recordingDepth  int
			pausedForRecord bool
		)
		runEmergencyStop := func() {
			a.playEarcon(EarconStop)
			a.clearLastSubmittedDraftAndUI()
			a.propagateEmergencyStop("Global Emergency Stop Shortcut")
			a.cancelControlledExecTaskIfActive()
			go func() {
				a.Core.StopSession(control.StopSourceGlobalHotkey, "global emergency stop shortcut")
				a.triggerTrayRefresh()
			}()
		}
		// Pause OS global shortcuts while ui.ShortcutRecorder is actively capturing keys (Pi Shard 3 P1-2).
		if a.Settings != nil && a.Settings.V041 != nil {
			a.Settings.V041.OnShortcutRecording = func(recording bool) {
				if a.opts.SmokeExit {
					return
				}
				shortcutMu.Lock()
				defer shortcutMu.Unlock()
				reg := mygoShortcutRegistrar{}
				if recording {
					recordingDepth++
					if !pausedForRecord {
						if activePTTAcc != "" {
							reg.Unregister(activePTTAcc)
						}
						if activeStopAcc != "" {
							reg.Unregister(activeStopAcc)
						}
						pausedForRecord = true
					}
					return
				}
				if recordingDepth > 0 {
					recordingDepth--
				}
				if recordingDepth == 0 && pausedForRecord {
					if activePTTAcc != "" {
						_ = reg.Register(activePTTAcc, runTogglePTT)
					}
					if activeStopAcc != "" {
						_ = reg.Register(activeStopAcc, runEmergencyStop)
					}
					pausedForRecord = false
				}
			}
		}

		applyGlobalShortcutsOnMain := func(wantPTT, wantStop string) error {
			if a.opts.SmokeExit {
				return nil
			}
			shortcutMu.Lock()
			defer shortcutMu.Unlock()
			reg := mygoShortcutRegistrar{}
			nextPTT, nextStop, err := RebindGlobalShortcutPairAtomically(
				reg, activePTTAcc, activeStopAcc, wantPTT, wantStop, runTogglePTT, runEmergencyStop,
			)
			if err != nil {
				a.Logger.Warn("failed to atomically rebind global shortcuts", "ptt", wantPTT, "stop", wantStop, "err", err)
				iss := control.NewIssue(control.IssueHotkeyUnavailable)
				a.LiveBar.SetIssue(&iss)
				return err
			}
			activePTTAcc = nextPTT
			activeStopAcc = nextStop
			shortcutDisp := formatShortcutDisplayLabel(nextPTT)
			a.Dispatcher.Post(WindowRoleQuickInput, func() {
				if a.QuickInput != nil && a.QuickInput.QuickSettings != nil {
					a.QuickInput.QuickSettings.ShortcutLabel.Set(shortcutDisp)
				}
			})
			a.Dispatcher.Post(WindowRoleOnboarding, func() {
				if a.Onboarding != nil && a.Onboarding.ShortcutLabel != nil {
					a.Onboarding.ShortcutLabel.Set(shortcutDisp)
				}
			})
			a.triggerTrayRefresh()
			return nil
		}

		rollbackGlobalShortcutsOnMain := func(prevPTT, prevStop string) {
			if a.opts.SmokeExit {
				return
			}
			shortcutMu.Lock()
			defer shortcutMu.Unlock()
			reg := mygoShortcutRegistrar{}
			if prevPTT == "" && activePTTAcc != "" {
				reg.Unregister(activePTTAcc)
				activePTTAcc = ""
			}
			if prevStop == "" && activeStopAcc != "" {
				reg.Unregister(activeStopAcc)
				activeStopAcc = ""
			}
			if prevPTT != "" && prevStop != "" {
				if p, s, err := RebindGlobalShortcutPairAtomically(reg, activePTTAcc, activeStopAcc, prevPTT, prevStop, runTogglePTT, runEmergencyStop); err == nil {
					activePTTAcc, activeStopAcc = p, s
				}
			} else {
				if prevPTT != "" {
					if p, err := RebindGlobalShortcutAtomically(reg, activePTTAcc, prevPTT, runTogglePTT); err == nil {
						activePTTAcc = p
					}
				}
				if prevStop != "" {
					if s, err := RebindGlobalShortcutAtomically(reg, activeStopAcc, prevStop, runEmergencyStop); err == nil {
						activeStopAcc = s
					}
				}
			}
		}

		// Override OnSaveConfig cleanly so configured global shortcuts rebind transactionally when
		// supported, while NEVER blocking config.json or API key persistence when hotkeys are unchanged
		// or the OS/Wayland desktop portal declines global shortcuts (Issue #7).
		baseOnSaveConfig := a.Settings.OnSaveConfig
		a.Settings.OnSaveConfig = func(cfg config.Config) error {
			prevCfg := a.Core.Config()
			return saveConfigWithGlobalShortcuts(
				prevCfg,
				cfg,
				a.opts.SmokeExit,
				func() (string, string) {
					shortcutMu.Lock()
					defer shortcutMu.Unlock()
					return activePTTAcc, activeStopAcc
				},
				func(wantPTT, wantStop string) error {
					errCh := make(chan error, 1)
					mygo.RunOnMain(func() {
						errCh <- applyGlobalShortcutsOnMain(wantPTT, wantStop)
					})
					select {
					case err := <-errCh:
						return err
					case <-time.After(3 * time.Second):
						return errors.New("timed out waiting for UI thread to rebind global shortcuts")
					}
				},
				func(prevPTT, prevStop string) {
					doneCh := make(chan struct{}, 1)
					mygo.RunOnMain(func() {
						rollbackGlobalShortcutsOnMain(prevPTT, prevStop)
						doneCh <- struct{}{}
					})
					select {
					case <-doneCh:
					case <-time.After(2 * time.Second):
					}
				},
				baseOnSaveConfig,
			)
		}

		if !a.opts.SmokeExit {
			initCfg := a.Core.Config()
			_ = applyGlobalShortcutsOnMain(initCfg.UI.EffectiveTogglePTTHotkey(), initCfg.UI.EffectiveEmergencyStopHotkey())
			a.startConfigSyncWatcher(defaultConfigSyncInterval)
		}

		if !a.opts.SmokeExit && (!a.Core.OnboardingState().Completed || a.opts.AfterTCCRestart) {
			a.Core.RecordOnboardingShown()
			refreshPermissionsUI(a.opts.AfterTCCRestart)
			openOnboarding()
		}

		// Offline-only --smoke-exit: zero disk/network touch, polls pure read-only GradeSandbox (Pi P1-4, P2-9).
		if a.opts.SmokeExit {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				targetSandbox := a.Core.ActiveSandboxID()
				if targetSandbox == "" {
					targetSandbox = tutor.SandboxFlyerAnnotateID
				}
				if _, err := a.SubmitSandboxPrompt(ctx, "smoke verify "+targetSandbox); err != nil {
					a.smokeErr.Store(err)
					mygo.App.Quit()
					return
				}
				deadline := time.Now().Add(4 * time.Second)
				for time.Now().Before(deadline) {
					res := a.Core.GradeSandbox(targetSandbox, domain.Point{})
					if res.Passed {
						mygo.App.Quit()
						return
					}
					time.Sleep(25 * time.Millisecond)
				}
				a.smokeErr.Store(fmt.Errorf("smoke-exit: %s deterministic verification did not pass in time", targetSandbox))
				mygo.App.Quit()
			}()
		}
	})

	if err := mygo.App.Run(); err != nil {
		return err
	}
	if v := a.smokeErr.Load(); v != nil {
		if err, ok := v.(error); ok && err != nil {
			return err
		}
	}
	return nil
}

func emptyVoiceHintLabel(lang Language) string {
	switch lang {
	case LangZH:
		return "未听清有效语音，请重试"
	case LangZHTW:
		return "未聽清有效語音，請重試"
	case LangJA:
		return "音声を聞き取れませんでした。もう一度お試しください"
	case LangDE:
		return "Keine Sprache erkannt — bitte erneut versuchen"
	case LangKO:
		return "음성이 인식되지 않았습니다. 다시 시도해 주세요"
	case LangES:
		return "No se detectó voz — inténtalo de nuevo"
	case LangFR:
		return "Aucune voix détectée — veuillez réessayer"
	default:
		return "No speech detected — please try again"
	}
}

// annotationVisualDodgeActions translates ALL committed visual overlay commands in a batch
// into global-screen-space synthetic point/segment queries for ComputeDodgePositionForActions
// (visual anti-occlusion only — adds both display origin and overlay inset; Codex B P2-7, Pi B P1-1).
func annotationVisualDodgeActions(displayOrigin, inset domain.Point, cmds []dsl.AnnotationCommand) []domain.Action {
	offset := func(p domain.Point) domain.Point {
		return domain.Point{
			X: displayOrigin.X + inset.X + p.X,
			Y: displayOrigin.Y + inset.Y + p.Y,
		}
	}
	var out []domain.Action
	for _, cmd := range cmds {
		if cmd.Op == dsl.AnnotClear || len(cmd.Points) == 0 {
			continue
		}
		switch cmd.Op {
		case dsl.AnnotLine, dsl.AnnotPolyline:
			if len(cmd.Points) >= 2 {
				for i := 0; i+1 < len(cmd.Points); i++ {
					out = append(out, domain.Action{
						Kind:        domain.ActionDrag,
						TargetPoint: offset(cmd.Points[i]),
						EndPoint:    offset(cmd.Points[i+1]),
					})
				}
				continue
			}
		case dsl.AnnotRect:
			if len(cmd.Points) >= 2 {
				p0, p1 := offset(cmd.Points[0]), offset(cmd.Points[1])
				tl := domain.Point{X: p0.X, Y: p0.Y}
				tr := domain.Point{X: p1.X, Y: p0.Y}
				br := domain.Point{X: p1.X, Y: p1.Y}
				bl := domain.Point{X: p0.X, Y: p1.Y}
				out = append(out,
					domain.Action{Kind: domain.ActionDrag, TargetPoint: tl, EndPoint: tr},
					domain.Action{Kind: domain.ActionDrag, TargetPoint: tr, EndPoint: br},
					domain.Action{Kind: domain.ActionDrag, TargetPoint: br, EndPoint: bl},
					domain.Action{Kind: domain.ActionDrag, TargetPoint: bl, EndPoint: tl},
					domain.Action{Kind: domain.ActionClick, TargetPoint: domain.Point{X: (p0.X + p1.X) / 2, Y: (p0.Y + p1.Y) / 2}},
				)
				continue
			}
		case dsl.AnnotCircle:
			center := offset(cmd.Points[0])
			out = append(out, domain.Action{Kind: domain.ActionClick, TargetPoint: center})
			if cmd.Radius > 0 {
				r := cmd.Radius
				out = append(out,
					domain.Action{Kind: domain.ActionClick, TargetPoint: domain.Point{X: center.X - r, Y: center.Y}},
					domain.Action{Kind: domain.ActionClick, TargetPoint: domain.Point{X: center.X + r, Y: center.Y}},
					domain.Action{Kind: domain.ActionClick, TargetPoint: domain.Point{X: center.X, Y: center.Y - r}},
					domain.Action{Kind: domain.ActionClick, TargetPoint: domain.Point{X: center.X, Y: center.Y + r}},
				)
			}
			continue
		}
		for _, pt := range cmd.Points {
			out = append(out, domain.Action{
				Kind:        domain.ActionClick,
				TargetPoint: offset(pt),
			})
		}
	}
	return out
}
