package ui

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mygoui "github.com/egoist/mygo/ui"

	"github.com/web-casa/divemakeup/internal/config"
	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/dsl"
	"github.com/web-casa/divemakeup/internal/engine/realtime"
	"github.com/web-casa/divemakeup/internal/engine/tutor"
	"github.com/web-casa/divemakeup/internal/platform/observe"
	"github.com/web-casa/divemakeup/internal/ports"
	"github.com/web-casa/divemakeup/internal/privacy"
	"github.com/web-casa/divemakeup/internal/uiclient"
)

type stubExecTaskClient struct {
	mu           sync.Mutex
	runPrompts   []string
	runShareMode string
	runDisplays  []string
	runMaxSteps  int
	statusQueue  []uiclient.ExecTaskStatus
	lastStatus   uiclient.ExecTaskStatus
	runHook      func(ctx context.Context, prompt, shareMode string, displayIDs []string, maxSteps int) (uiclient.ExecTaskStatus, error)
	steerJobs    []string
	steerPrompts []string
	steerHook    func(ctx context.Context, jobID, prompt string) (uiclient.ExecTaskStatus, error)
	cancelJobs   []string
	cancelHook   func(ctx context.Context, jobID string) (uiclient.ExecTaskStatus, error)
	stopCount    atomic.Int32
	stopCh       chan struct{}
	statusPolls  atomic.Int32
	onStatusPoll chan struct{}
}

func (s *stubExecTaskClient) RunExecTask(ctx context.Context, prompt, shareMode string, displayIDs []string, maxSteps int) (uiclient.ExecTaskStatus, error) {
	s.mu.Lock()
	s.runPrompts = append(s.runPrompts, prompt)
	s.runShareMode = shareMode
	s.runDisplays = append([]string(nil), displayIDs...)
	s.runMaxSteps = maxSteps
	hook := s.runHook
	s.mu.Unlock()
	if hook != nil {
		return hook(ctx, prompt, shareMode, displayIDs, maxSteps)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.statusQueue) > 0 {
		st := s.statusQueue[0]
		s.statusQueue = s.statusQueue[1:]
		s.lastStatus = st
		return st, nil
	}
	st := uiclient.ExecTaskStatus{TaskID: "task-1", JobID: "job-1", State: "running", StepCount: 0, MaxSteps: maxSteps}
	s.lastStatus = st
	return st, nil
}

func (s *stubExecTaskClient) ExecTaskStatus(_ context.Context, _ string) (uiclient.ExecTaskStatus, error) {
	s.statusPolls.Add(1)
	s.mu.Lock()
	var st uiclient.ExecTaskStatus
	if len(s.statusQueue) > 0 {
		st = s.statusQueue[0]
		s.statusQueue = s.statusQueue[1:]
		s.lastStatus = st
	} else {
		st = s.lastStatus
	}
	ch := s.onStatusPoll
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return st, nil
}

func (s *stubExecTaskClient) SteerExecTask(ctx context.Context, jobID, prompt string) (uiclient.ExecTaskStatus, error) {
	s.mu.Lock()
	s.steerJobs = append(s.steerJobs, jobID)
	s.steerPrompts = append(s.steerPrompts, prompt)
	hook := s.steerHook
	s.mu.Unlock()
	if hook != nil {
		return hook(ctx, jobID, prompt)
	}
	return uiclient.ExecTaskStatus{JobID: jobID, State: "running"}, nil
}

func (s *stubExecTaskClient) CancelExecTask(ctx context.Context, jobID string) (uiclient.ExecTaskStatus, error) {
	s.mu.Lock()
	s.cancelJobs = append(s.cancelJobs, jobID)
	hook := s.cancelHook
	s.mu.Unlock()
	if hook != nil {
		return hook(ctx, jobID)
	}
	return uiclient.ExecTaskStatus{JobID: jobID, State: "cancelled"}, nil
}

func (s *stubExecTaskClient) EmergencyStop(_ context.Context) (uiclient.LauncherState, error) {
	s.stopCount.Add(1)
	if s.stopCh != nil {
		select {
		case s.stopCh <- struct{}{}:
		default:
		}
	}
	return uiclient.LauncherState{Mode: "tutor"}, nil
}

type capturedLogRecord struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

type capturingLogHandler struct {
	mu      sync.Mutex
	records []capturedLogRecord
}

func (h *capturingLogHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *capturingLogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]string)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = fmt.Sprint(a.Value.Any())
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedLogRecord{
		level: r.Level,
		msg:   r.Message,
		attrs: attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *capturingLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *capturingLogHandler) WithGroup(string) slog.Handler      { return h }

func (h *capturingLogHandler) snapshot() []capturedLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]capturedLogRecord, len(h.records))
	copy(out, h.records)
	return out
}

type dynamicWindowObserver struct {
	mu      sync.Mutex
	active  domain.WindowIdentity
	dispRev uint64
	tgtRev  uint64
}

func (o *dynamicWindowObserver) DisplayRevision() uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return max(uint64(1), o.dispRev)
}

func (o *dynamicWindowObserver) Close() error { return nil }

func (o *dynamicWindowObserver) CaptureDetailed(_ context.Context, req ports.CaptureRequest) (observe.CaptureOutcome, error) {
	o.mu.Lock()
	win := o.active
	dispRev := max(uint64(1), o.dispRev)
	tgtRev := max(uint64(1), o.tgtRev)
	o.mu.Unlock()
	obs, err := tutor.BuildSandboxObservation(tutor.SandboxFlyerAnnotateID, tutor.FlyerObservationOptions{
		SessionID:       req.SessionID,
		Epoch:           req.Epoch,
		DisplayRevision: dispRev,
		TargetRevision:  tgtRev,
	})
	if err != nil {
		return observe.CaptureOutcome{}, err
	}
	obs.ActiveWindow = win
	if len(obs.Layout.Tiles) > 0 {
		obs.Layout.Tiles[0].DisplayID = "disp-1"
	}
	return observe.CaptureOutcome{
		DisplayRevision: dispRev,
		Exclusion:       privacy.ExclusionVerified,
		SelfPollution:   privacy.SelfPollutionResult{},
		Snapshot:        obs,
	}, nil
}

func TestV075_All8LocalesExecTaskStringsAndFormatStages(t *testing.T) {
	langs := AllConcreteLanguages()
	if len(langs) != 8 {
		t.Fatalf("expected 8 concrete locales, got %d", len(langs))
	}
	for _, lang := range langs {
		c := copyFor(lang)
		fields := map[string]string{
			"ExecErrNoLauncher":         c.ExecErrNoLauncher,
			"ExecErrShareDisabled":      c.ExecErrShareDisabled,
			"ExecErrTaskBusy":           c.ExecErrTaskBusy,
			"ExecStagePlanning":         c.ExecStagePlanning,
			"ExecStageAwaitingApproval": c.ExecStageAwaitingApproval,
			"ExecStageExecuting":        c.ExecStageExecuting,
			"ExecStageExecutingStep":    c.ExecStageExecutingStep,
			"ExecStageCompleted":        c.ExecStageCompleted,
			"ExecStagePaused":           c.ExecStagePaused,
			"ExecStageCancelled":        c.ExecStageCancelled,
			"ExecStageFailed":           c.ExecStageFailed,
			"ModeSwitchTooltipToExec":   c.ModeSwitchTooltipToExec,
			"ModeSwitchTooltipToTutor":  c.ModeSwitchTooltipToTutor,
		}
		for name, val := range fields {
			if strings.TrimSpace(val) == "" {
				t.Fatalf("lang=%s field %s is empty", lang, name)
			}
		}

		if got := formatExecTaskStage(lang, uiclient.ExecTaskStatus{State: "running"}); got != c.ExecStagePlanning {
			t.Fatalf("lang=%s running step 0 = %q, want %q", lang, got, c.ExecStagePlanning)
		}
		if got := formatExecTaskStage(lang, uiclient.ExecTaskStatus{State: "running", StepCount: 2, MaxSteps: 12}); got != fmt.Sprintf(c.ExecStageExecutingStep, 2, 12) {
			t.Fatalf("lang=%s running step 2/12 = %q", lang, got)
		}
		if got := formatExecTaskStage(lang, uiclient.ExecTaskStatus{State: "running", StepCount: 3}); !strings.Contains(got, c.ExecStageExecuting) || !strings.Contains(got, "3") {
			t.Fatalf("lang=%s running step 3 no max = %q", lang, got)
		}
		if got := formatExecTaskStage(lang, uiclient.ExecTaskStatus{State: "awaiting_approval"}); got != c.ExecStageAwaitingApproval {
			t.Fatalf("lang=%s awaiting_approval = %q, want %q", lang, got, c.ExecStageAwaitingApproval)
		}
		if got := formatExecTaskStage(lang, uiclient.ExecTaskStatus{State: "completed"}); got != c.ExecStageCompleted {
			t.Fatalf("lang=%s completed empty = %q, want %q", lang, got, c.ExecStageCompleted)
		}
		if got := formatExecTaskStage(lang, uiclient.ExecTaskStatus{State: "completed", Summary: "Opened\nSettings\tTab"}); strings.ContainsAny(got, "\n\t") || !strings.HasPrefix(got, c.ExecStageCompleted+": ") {
			t.Fatalf("lang=%s completed sanitized = %q", lang, got)
		}
		if got := formatExecTaskStage(lang, uiclient.ExecTaskStatus{State: "paused", ClarifyQuestion: "Which folder should I open?", Detail: "generic clarify detail", Summary: "fallback summary"}); got != c.ExecStagePaused+": Which folder should I open?" {
			t.Fatalf("lang=%s paused clarify = %q, want %q", lang, got, c.ExecStagePaused+": Which folder should I open?")
		}
		if got := formatExecTaskStage(lang, uiclient.ExecTaskStatus{State: "paused", Detail: "user paused"}); got != c.ExecStagePaused+": user paused" {
			t.Fatalf("lang=%s paused = %q", lang, got)
		}
		if got := formatExecTaskStage(lang, uiclient.ExecTaskStatus{State: "paused", Summary: "waiting on user"}); got != c.ExecStagePaused+": waiting on user" {
			t.Fatalf("lang=%s paused summary = %q", lang, got)
		}
		if got := formatExecTaskStage(lang, uiclient.ExecTaskStatus{State: "cancelled"}); got != c.ExecStageCancelled {
			t.Fatalf("lang=%s cancelled = %q", lang, got)
		}
		if got := formatExecTaskStage(lang, uiclient.ExecTaskStatus{State: "failed", Detail: "timeout"}); got != c.ExecStageFailed+": timeout" {
			t.Fatalf("lang=%s failed = %q", lang, got)
		}
	}
}

func TestV075_SubmitActivePromptExecModeLifecycleAndCancel(t *testing.T) {
	baseGoroutines := runtime.NumGoroutine()
	dir := t.TempDir()
	cfgStore, err := config.NewStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	cfg := config.DefaultConfig()
	cfg.Planner.Enabled = true
	cfg.Planner.BaseURL = "http://127.0.0.1:11434/v1"
	cfg.Planner.Model = "qwen2.5-vl"
	cfg.Share.DefaultShareMode = domain.SharePinnedDisplay
	cfg.Share.AuthorizedDisplayIDs = []string{"disp-main"}
	if err := cfgStore.Save(cfg); err != nil {
		t.Fatalf("cfgStore.Save: %v", err)
	}

	core := NewSessionCore(SessionCoreOptions{
		ConfigStore: cfgStore,
		Secrets:     newFakeSecretStore(),
	})
	disp := NewUIDispatcher()
	langSig := mygoui.NewSignal(LangEN)
	lb := NewCompactLiveBarStateWithLang(langSig, 1)
	qi := NewQuickInputStateWithLang(langSig)
	st := NewSettingsState(langSig, cfg, false, nil)
	app := &DesktopApp{
		Core:       core,
		Dispatcher: disp,
		LiveBar:    lb,
		QuickInput: qi,
		Settings:   st,
		Logger:     slog.New(&capturingLogHandler{}),
		Epochs:     domain.NewEpochController(),
		done:       make(chan struct{}),
		closeDone:  make(chan struct{}),
	}
	close(app.closeDone)
	app.lastLang.Store(LangEN)
	lb.OnCancelExecTask = func() { app.cancelControlledExecTask() }
	defer app.Close()

	// 1. ExecMode active without launcher returns explicit errExecNoLauncher.
	app.setExecMode(true, "")
	flushUIDispatcher(disp, WindowRoleLiveBar)
	flushUIDispatcher(disp, WindowRoleSettings)
	if !lb.ExecMode.Get() || !st.ExecMode.Get() {
		t.Fatalf("expected ExecMode synced true on LiveBar and Settings")
	}
	if _, err := app.SubmitActivePrompt(context.Background(), "open settings"); !errors.Is(err, errExecNoLauncher) {
		t.Fatalf("expected errExecNoLauncher, got %v", err)
	}

	// 2. Attach stub client and walk running -> awaiting_approval -> completed.
	pollCh := make(chan struct{}, 8)
	stub := &stubExecTaskClient{
		onStatusPoll: pollCh,
		statusQueue: []uiclient.ExecTaskStatus{
			{TaskID: "t-42", JobID: "job-42", State: "running", StepCount: 0, MaxSteps: 12},
			{TaskID: "t-42", JobID: "job-42", State: "awaiting_approval", StepCount: 1, MaxSteps: 12},
			{TaskID: "t-42", JobID: "job-42", State: "completed", StepCount: 2, MaxSteps: 12, Summary: "Wi-Fi enabled"},
		},
	}
	app.execTaskClientOverride = stub

	taskID, err := app.SubmitActivePrompt(context.Background(), "enable Wi-Fi")
	if err != nil {
		t.Fatalf("SubmitActivePrompt exec mode failed: %v", err)
	}
	if taskID != "t-42" {
		t.Fatalf("taskID = %q, want t-42", taskID)
	}
	stub.mu.Lock()
	if len(stub.runPrompts) != 1 || stub.runPrompts[0] != "enable Wi-Fi" || stub.runShareMode != domain.SharePinnedDisplay.String() || stub.runMaxSteps != 12 {
		t.Fatalf("unexpected RunExecTask args: prompts=%v share=%q max=%d", stub.runPrompts, stub.runShareMode, stub.runMaxSteps)
	}
	if len(stub.runDisplays) != 1 || stub.runDisplays[0] != "disp-main" {
		t.Fatalf("unexpected RunExecTask displayIDs: %v", stub.runDisplays)
	}
	stub.mu.Unlock()

	flushUIDispatcher(disp, WindowRoleLiveBar)
	flushUIDispatcher(disp, WindowRoleQuickInput)
	c := copyFor(LangEN)
	if !lb.ExecTaskActive.Get() || lb.ExecTaskStage.Get() != c.ExecStagePlanning {
		t.Fatalf("initial running state mismatch: active=%v stage=%q", lb.ExecTaskActive.Get(), lb.ExecTaskStage.Get())
	}

	waitForDispatchedState := func(timeout time.Duration, cond func() bool) bool {
		deadline := time.Now().Add(timeout)
		for {
			flushUIDispatcher(disp, WindowRoleLiveBar)
			flushUIDispatcher(disp, WindowRoleQuickInput)
			if cond() {
				return true
			}
			if time.Now().After(deadline) {
				return false
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// Wait for awaiting_approval poll and UI dispatch.
	select {
	case <-pollCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for awaiting_approval poll")
	}
	if !waitForDispatchedState(2*time.Second, func() bool {
		return lb.ExecTaskActive.Get() && lb.ExecTaskStage.Get() == c.ExecStageAwaitingApproval
	}) {
		t.Fatalf("awaiting_approval state mismatch: active=%v stage=%q", lb.ExecTaskActive.Get(), lb.ExecTaskStage.Get())
	}

	// Wait for completed poll and UI dispatch.
	select {
	case <-pollCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for completed poll")
	}
	wantDone := c.ExecStageCompleted + ": Wi-Fi enabled"
	if !waitForDispatchedState(2*time.Second, func() bool {
		return !lb.ExecTaskActive.Get() && lb.ExecTaskStage.Get() == "" &&
			lb.TranscriptText.Get() == wantDone &&
			strings.Join(qi.ReplyParagraphs.Get(), "\n") == wantDone &&
			!qi.Busy.Get()
	}) {
		gotQIReply := strings.Join(qi.ReplyParagraphs.Get(), "\n")
		t.Fatalf("completed state mismatch: active=%v stage=%q live=%q qi=%q busy=%v want=%q",
			lb.ExecTaskActive.Get(), lb.ExecTaskStage.Get(), lb.TranscriptText.Get(), gotQIReply, qi.Busy.Get(), wantDone)
	}

	// 3. Cancel active task via LiveBar.OnCancelExecTask.
	cancelDone := make(chan struct{}, 1)
	stub.mu.Lock()
	stub.statusQueue = []uiclient.ExecTaskStatus{
		{TaskID: "t-99", JobID: "job-99", State: "running", StepCount: 1, MaxSteps: 12},
	}
	stub.cancelHook = func(_ context.Context, jobID string) (uiclient.ExecTaskStatus, error) {
		select {
		case cancelDone <- struct{}{}:
		default:
		}
		return uiclient.ExecTaskStatus{JobID: jobID, State: "cancelled"}, nil
	}
	stub.mu.Unlock()

	if _, err := app.SubmitActivePrompt(context.Background(), "long task"); err != nil {
		t.Fatalf("SubmitActivePrompt second task: %v", err)
	}
	flushUIDispatcher(disp, WindowRoleLiveBar)
	if !lb.ExecTaskActive.Get() {
		t.Fatal("expected ExecTaskActive=true for second task")
	}
	lb.OnCancelExecTask()
	flushUIDispatcher(disp, WindowRoleLiveBar)
	flushUIDispatcher(disp, WindowRoleQuickInput)
	if lb.ExecTaskActive.Get() || lb.ExecTaskStage.Get() != "" {
		t.Fatalf("expected active/stage cleared immediately on cancel: active=%v stage=%q", lb.ExecTaskActive.Get(), lb.ExecTaskStage.Get())
	}
	select {
	case <-cancelDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for CancelExecTask RPC")
	}
	stub.mu.Lock()
	if len(stub.cancelJobs) != 1 || stub.cancelJobs[0] != "job-99" {
		t.Fatalf("unexpected cancelJobs: %v", stub.cancelJobs)
	}
	stub.mu.Unlock()

	app.Close()
	// Give short runtime settle window for goroutines to exit cleanly.
	time.Sleep(50 * time.Millisecond)
	if got := runtime.NumGoroutine(); got > baseGoroutines+6 {
		t.Fatalf("possible goroutine leak: base=%d after=%d", baseGoroutines, got)
	}
}

func TestV075_StopTriggersEmergencyStopWithoutWaitingForCancel(t *testing.T) {
	dir := t.TempDir()
	cfgStore, err := config.NewStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	cfg := config.DefaultConfig()
	cfg.Planner.Enabled = true
	cfg.Planner.BaseURL = "http://127.0.0.1:11434/v1"
	cfg.Planner.Model = "qwen2.5-vl"
	cfg.Share.DefaultShareMode = domain.SharePinnedDisplay
	cfg.Share.AuthorizedDisplayIDs = []string{"disp-main"}
	if err := cfgStore.Save(cfg); err != nil {
		t.Fatalf("cfgStore.Save: %v", err)
	}
	core := NewSessionCore(SessionCoreOptions{
		ConfigStore: cfgStore,
		Secrets:     newFakeSecretStore(),
	})
	disp := NewUIDispatcher()
	langSig := mygoui.NewSignal(LangEN)
	lb := NewCompactLiveBarStateWithLang(langSig, 1)
	qi := NewQuickInputStateWithLang(langSig)
	app := &DesktopApp{
		Core:       core,
		Dispatcher: disp,
		LiveBar:    lb,
		QuickInput: qi,
		Logger:     slog.New(&capturingLogHandler{}),
		Epochs:     domain.NewEpochController(),
		done:       make(chan struct{}),
		closeDone:  make(chan struct{}),
	}
	close(app.closeDone)
	app.lastLang.Store(LangEN)
	defer app.Close()

	releaseCancel := make(chan struct{})
	cancelEntered := make(chan struct{}, 1)
	stopCh := make(chan struct{}, 1)
	stub := &stubExecTaskClient{
		stopCh: stopCh,
		statusQueue: []uiclient.ExecTaskStatus{
			{TaskID: "t-stop", JobID: "job-stop", State: "running", StepCount: 1, MaxSteps: 12},
		},
		cancelHook: func(ctx context.Context, jobID string) (uiclient.ExecTaskStatus, error) {
			select {
			case cancelEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseCancel:
			case <-ctx.Done():
			}
			return uiclient.ExecTaskStatus{JobID: jobID, State: "cancelled"}, nil
		},
	}
	app.execTaskClientOverride = stub
	app.setExecMode(true, "")
	if _, err := app.SubmitActivePrompt(context.Background(), "click deploy"); err != nil {
		t.Fatalf("SubmitActivePrompt: %v", err)
	}

	// Simulate Stop path: EmergencyStop MUST fire immediately even while CancelExecTask is blocked.
	app.propagateEmergencyStop("test Stop button")
	app.cancelControlledExecTaskIfActive()

	select {
	case <-stopCh:
	case <-time.After(1 * time.Second):
		t.Fatal("EmergencyStop did not fire promptly while CancelExecTask was blocked")
	}
	select {
	case <-cancelEntered:
	case <-time.After(1 * time.Second):
		t.Fatal("CancelExecTask was not dispatched after EmergencyStop")
	}
	close(releaseCancel)
}

func TestV075_ControlCenterModePillTogglesEnableDisableCallbacks(t *testing.T) {
	langSig := mygoui.NewSignal(LangEN)
	st := NewSettingsState(langSig, config.DefaultConfig(), false, nil)
	var enableCalls, disableCalls int
	st.OnRequestEnableExec = func() { enableCalls++ }
	st.OnRequestDisableExec = func() { disableCalls++ }

	tt := mygoui.NewTester(func() { RenderSettings(st) }, 960, 680)
	defer tt.Close()

	// Tutor mode across all 8 locales renders ModeTutor and clicking calls OnRequestEnableExec.
	for _, lang := range AllConcreteLanguages() {
		st.Lang.Set(lang)
		st.ExecMode.Set(false)
		tt.Frame()
		c := copyFor(lang)
		if !tt.HasText(c.ModeTutor) {
			t.Fatalf("lang=%s Control Center missing Tutor badge text %q", lang, c.ModeTutor)
		}
	}
	st.Lang.Set(LangEN)
	st.ExecMode.Set(false)
	tt.Frame()
	if err := tt.Click(copyFor(LangEN).ModeSwitchTooltipToExec); err != nil {
		t.Fatalf("click Tutor pill: %v", err)
	}
	if enableCalls != 1 || disableCalls != 0 {
		t.Fatalf("expected enableCalls=1 disableCalls=0, got %d/%d", enableCalls, disableCalls)
	}

	// Controlled Execution mode renders SidebarAuto / SidebarApproval and clicking calls OnRequestDisableExec.
	st.ExecMode.Set(true)
	st.ExecApprovalTier.Set(config.ApprovalPolicyRelaxedSafe)
	tt.Frame()
	cEN := copyFor(LangEN)
	v76EN := v076For(LangEN)
	if !tt.HasText(v76EN.SidebarAuto) {
		t.Fatalf("expected SidebarAuto badge %q", v76EN.SidebarAuto)
	}
	st.ExecApprovalTier.Set(config.ApprovalPolicyStandard)
	tt.Frame()
	if !tt.HasText(v76EN.SidebarApproval) {
		t.Fatalf("expected SidebarApproval badge %q", v76EN.SidebarApproval)
	}
	if err := tt.Click(cEN.ModeSwitchTooltipToTutor); err != nil {
		t.Fatalf("click Exec pill: %v", err)
	}
	if enableCalls != 1 || disableCalls != 1 {
		t.Fatalf("expected enableCalls=1 disableCalls=1, got %d/%d", enableCalls, disableCalls)
	}
}

func TestV075_DegradedNoticeAndWarningThrottledSanitizedLogs(t *testing.T) {
	handler := &capturingLogHandler{}
	logger := slog.New(handler)
	now := time.Now()
	var nowMu sync.Mutex
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	var gotNotices []tutor.DegradedNotice
	var gotTranscripts []string
	core := NewSessionCore(SessionCoreOptions{
		Logger: logger,
		NowFn:  nowFn,
		Callbacks: SessionCoreCallbacks{
			OnDegradedNotice: func(n tutor.DegradedNotice) {
				gotNotices = append(gotNotices, n)
			},
			OnUserTranscript: func(_ uint64, _, text string) {
				gotTranscripts = append(gotTranscripts, text)
			},
		},
	})
	defer core.Close()

	pol, err := config.BuildSessionPolicy(config.SessionPolicyInput{
		Config:          config.DefaultConfig(),
		SessionID:       "sess-diag-1",
		Epoch:           1,
		PinnedDisplayID: "disp-1",
		CreatedAt:       now,
	})
	if err != nil {
		t.Fatalf("BuildSessionPolicy: %v", err)
	}
	core.opMu.Lock()
	core.activePolicy = &pol
	core.opMu.Unlock()

	cbs := core.buildEngineCallbacks("", "sess-diag-1")

	// Two stale_geometry notices within 5s -> only 1 log entry, both delivered to callback.
	cbs.OnDegradedNotice(tutor.DegradedNotice{Code: "stale_geometry", Detail: "line1\nline2\t" + strings.Repeat("x", 220)})
	cbs.OnDegradedNotice(tutor.DegradedNotice{Code: "stale_geometry", Detail: "second"})
	// Different code -> logged immediately.
	cbs.OnDegradedNotice(tutor.DegradedNotice{Code: "annotation_invalid", Detail: "bad radius"})
	// Advance past throttle window -> stale_geometry logs again.
	advance(6 * time.Second)
	cbs.OnDegradedNotice(tutor.DegradedNotice{Code: "stale_geometry", Detail: "after window"})

	// Provider warning MUST log sanitized code only and NEVER leak detail secrets.
	cbs.OnWarning("session_tools_missing_annotate", "SECRET_DO_NOT_LOG_12345")
	cbs.OnWarning("session_tools_missing_annotate", "SECRET_DO_NOT_LOG_99999")
	cbs.OnUserTranscript(1, "turn-1", "open display settings")

	recs := handler.snapshot()
	var degradedLogs, warnLogs int
	for _, rec := range recs {
		if rec.msg == "tutor annotation degraded" {
			degradedLogs++
			det := rec.attrs["detail"]
			if strings.ContainsAny(det, "\r\n\t") || len([]rune(det)) > maxSanitizedDiagRunes {
				t.Fatalf("degraded detail was not sanitized/truncated: %q", det)
			}
		}
		if rec.msg == "tutor provider warning" {
			warnLogs++
			if rec.attrs["code"] != "session_tools_missing_annotate" {
				t.Fatalf("unexpected warning code: %q", rec.attrs["code"])
			}
			for k, v := range rec.attrs {
				if strings.Contains(v, "SECRET_DO_NOT_LOG") {
					t.Fatalf("secret leaked in warning log attr %s=%q", k, v)
				}
			}
		}
	}
	if degradedLogs != 3 {
		t.Fatalf("expected 3 throttled degraded logs, got %d (%+v)", degradedLogs, recs)
	}
	if warnLogs != 1 {
		t.Fatalf("expected 1 throttled provider warning log, got %d (%+v)", warnLogs, recs)
	}
	if len(gotNotices) != 4 {
		t.Fatalf("expected all 4 notices forwarded to callback, got %d", len(gotNotices))
	}
	if len(gotTranscripts) != 1 || gotTranscripts[0] != "open display settings" {
		t.Fatalf("unexpected forwarded transcripts: %v", gotTranscripts)
	}
}

func TestV075_UnderlyingTargetTrackingPreservesOnSameClearsOnSwitchOrUnverified(t *testing.T) {
	obs := &dynamicWindowObserver{
		active: domain.WindowIdentity{
			WindowID:             "win-a",
			PID:                  1001,
			ProcessStartUnixNano: 555,
			AppID:                "com.example.editor",
			Bounds:               domain.Rect{X: 0, Y: 0, Width: 1200, Height: 800},
			Integrity:            domain.IntegrityMedium,
		},
		dispRev: 1,
		tgtRev:  1,
	}
	mgr := NewOverlayManager(1, false)
	defer mgr.Close()
	if _, err := mgr.BindDisplay("disp-1", domain.Size{Width: 1280, Height: 720}, domain.Point{}, 1); err != nil {
		t.Fatalf("BindDisplay: %v", err)
	}
	excl := privacy.NewExclusionHealthMachine(time.Now)
	core := NewSessionCore(SessionCoreOptions{
		Observer:        obs,
		OverlayManager:  mgr,
		ExclusionHealth: excl,
	})
	defer core.Close()

	cfg := config.DefaultConfig()
	cfg.Share.AuthorizedDisplayIDs = []string{"disp-1"}
	pol, err := config.BuildSessionPolicy(config.SessionPolicyInput{
		Config:          cfg,
		SessionID:       "sess-track-1",
		Epoch:           1,
		PinnedDisplayID: "disp-1",
		CreatedAt:       time.Now(),
	})
	if err != nil {
		t.Fatalf("BuildSessionPolicy: %v", err)
	}
	if err := core.verifyExclusionHealth(context.Background(), pol, true); err != nil {
		t.Fatalf("verifyExclusionHealth: %v", err)
	}
	eng, err := tutor.NewTutorEngine(tutor.Options{
		Policy:          pol,
		Provider:        &stubSimpleProvider{},
		Epochs:          core.epochs,
		State:           core.state,
		Overlay:         mgr,
		Revisions:       mgr,
		ExclusionHealth: excl,
	})
	if err != nil {
		t.Fatalf("NewTutorEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	paint := func(tgtRev uint64) {
		dispRev, _ := mgr.CurrentRevisions()
		if err := mgr.ApplyBatch(eng.CurrentEpoch(), dispRev, tgtRev, []tutor.OverlayBatchItem{{
			DisplayID: "disp-1",
			Command: dsl.AnnotationCommand{
				ID:     "ring-1",
				Op:     dsl.AnnotCircle,
				Points: []domain.Point{{X: 200, Y: 200}},
				Radius: 24,
			},
		}}); err != nil {
			t.Fatalf("ApplyBatch: %v", err)
		}
	}

	// Turn 1: establishes verified underlying window win-a.
	snap1, err := core.capturePhysicalForTurn(context.Background(), pol, eng)
	if err != nil {
		t.Fatalf("turn 1 capture: %v", err)
	}
	paint(snap1.TargetRevision)

	// Turn 2: same underlying window win-a, shifted 2 DIPs (Dive briefly focused & excluded) -> PRESERVE!
	obs.mu.Lock()
	obs.active.Bounds = domain.Rect{X: 2, Y: 0, Width: 1200, Height: 800}
	obs.mu.Unlock()
	snap2, err := core.capturePhysicalForTurn(context.Background(), pol, eng)
	if err != nil {
		t.Fatalf("turn 2 capture: %v", err)
	}
	if snap2.TargetRevision != snap1.TargetRevision {
		t.Fatalf("expected same target revision on verified same window, got %d vs %d", snap2.TargetRevision, snap1.TargetRevision)
	}
	if _, items, _ := mgr.SnapshotDisplay("disp-1"); len(items) != 1 {
		t.Fatalf("expected annotation preserved when underlying target unchanged, got %d", len(items))
	}

	// Turn 3: different app win-b at IDENTICAL bounds -> FAIL-CLOSED clear + bump TargetRevision!
	obs.mu.Lock()
	obs.active = domain.WindowIdentity{
		WindowID:             "win-b",
		PID:                  2002,
		ProcessStartUnixNano: 777,
		AppID:                "com.example.browser",
		Bounds:               domain.Rect{X: 2, Y: 0, Width: 1200, Height: 800},
		Integrity:            domain.IntegrityMedium,
	}
	obs.mu.Unlock()
	snap3, err := core.capturePhysicalForTurn(context.Background(), pol, eng)
	if err != nil {
		t.Fatalf("turn 3 capture: %v", err)
	}
	if snap3.TargetRevision <= snap2.TargetRevision {
		t.Fatalf("expected bumped target revision on app switch, got %d <= %d", snap3.TargetRevision, snap2.TargetRevision)
	}
	if _, items, _ := mgr.SnapshotDisplay("disp-1"); len(items) != 0 {
		t.Fatalf("expected annotations cleared on app switch with identical bounds, got %d", len(items))
	}

	// Turn 4: repaint on win-b, then underlying target becomes secure-input -> FAIL-CLOSED clear!
	paint(snap3.TargetRevision)
	obs.mu.Lock()
	obs.active.IsSecureInput = true
	obs.mu.Unlock()
	snap4, err := core.capturePhysicalForTurn(context.Background(), pol, eng)
	if err != nil {
		t.Fatalf("turn 4 capture: %v", err)
	}
	if snap4.TargetRevision <= snap3.TargetRevision {
		t.Fatalf("expected bumped target revision on secure input, got %d <= %d", snap4.TargetRevision, snap3.TargetRevision)
	}
	if _, items, _ := mgr.SnapshotDisplay("disp-1"); len(items) != 0 {
		t.Fatalf("expected annotations cleared on unverified/secure target, got %d", len(items))
	}
}

type stubSimpleProvider struct{}

func (p *stubSimpleProvider) Name() string { return string(config.ProviderMock) }
func (p *stubSimpleProvider) Capabilities() realtime.ProviderCapabilities {
	return realtime.ProviderCapabilities{SupportsOnDemandTurnImage: true}
}
func (p *stubSimpleProvider) Connect(context.Context, config.SessionPolicy) error  { return nil }
func (p *stubSimpleProvider) Events() <-chan realtime.Event                        { return nil }
func (p *stubSimpleProvider) SubmitTurn(context.Context, realtime.TurnInput) error { return nil }
func (p *stubSimpleProvider) CancelTurn(context.Context, uint64, uint64) error     { return nil }
func (p *stubSimpleProvider) Close() error                                         { return nil }

func TestV075_SandboxZeroInsetAndActiveLanguageProviderBuilder(t *testing.T) {
	// 1. DefaultProviderBuilder passes concrete Language to mock.Provider across locales.
	for _, tc := range []struct {
		lang     Language
		wantText string
	}{
		{lang: LangJA, wantText: "チラシ"},
		{lang: LangZH, wantText: "海报"},
	} {
		pol, err := config.BuildSessionPolicy(config.SessionPolicyInput{
			Config:           config.DefaultConfig(),
			SessionID:        "sess-mock-" + string(tc.lang),
			Epoch:            1,
			PinnedDisplayID:  tutor.SandboxFlyerDisplayID,
			ResponseLanguage: string(tc.lang),
			CreatedAt:        time.Now(),
		})
		if err != nil {
			t.Fatalf("BuildSessionPolicy(%s): %v", tc.lang, err)
		}
		prov, err := DefaultProviderBuilder(pol, nil, nil)
		if err != nil {
			t.Fatalf("DefaultProviderBuilder(%s): %v", tc.lang, err)
		}
		if err := prov.Connect(context.Background(), pol); err != nil {
			_ = prov.Close()
			t.Fatalf("Connect(%s): %v", tc.lang, err)
		}
		obs, err := tutor.BuildSandboxObservation(tutor.SandboxFlyerAnnotateID, tutor.FlyerObservationOptions{
			SessionID:       pol.SessionID(),
			Epoch:           1,
			DisplayRevision: 1,
			TargetRevision:  1,
		})
		if err != nil {
			_ = prov.Close()
			t.Fatalf("BuildSandboxObservation: %v", err)
		}
		if err := prov.SubmitTurn(context.Background(), realtime.TurnInput{
			Epoch:       1,
			TurnID:      "t1",
			Text:        "guide me",
			Observation: &obs,
		}); err != nil {
			_ = prov.Close()
			t.Fatalf("SubmitTurn(%s): %v", tc.lang, err)
		}
		var transcript strings.Builder
		deadline := time.After(2 * time.Second)
	collect:
		for {
			select {
			case ev := <-prov.Events():
				if ev.Kind == realtime.EventTranscriptDelta {
					transcript.WriteString(ev.Text)
				}
				if ev.Kind == realtime.EventTranscriptDone {
					if transcript.Len() == 0 {
						transcript.WriteString(ev.Text)
					}
					break collect
				}
			case <-deadline:
				_ = prov.Close()
				t.Fatalf("timed out waiting for mock reply in %s", tc.lang)
			}
		}
		_ = prov.Close()
		if transcript.Len() == 0 {
			t.Fatalf("expected non-empty mock reply for %s", tc.lang)
		}
		if tc.lang == LangJA && !strings.ContainsAny(transcript.String(), "あいうえおかきくけこアイウエオのください") {
			t.Fatalf("expected Japanese mock reply, got %q", transcript.String())
		}
		if tc.lang == LangZH && !strings.ContainsAny(transcript.String(), "请点击的按钮海报标题日期") {
			t.Fatalf("expected Chinese mock reply, got %q", transcript.String())
		}
		_ = tc.wantText
	}

	// 2. Sandbox uses zero inset (0,0) even when DesktopApp.sandboxInset holds macOS 25px menu bar inset.
	mgr := NewOverlayManager(1, false)
	defer mgr.Close()
	for _, sb := range tutor.AllSandboxes() {
		if _, err := mgr.BindDisplay(sb.DisplayID, sb.LogicalSize, domain.Point{}, 0); err != nil {
			t.Fatalf("BindDisplay(%s): %v", sb.DisplayID, err)
		}
	}
	dir := t.TempDir()
	cfgStore, err := config.NewStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	core := NewSessionCore(SessionCoreOptions{
		ConfigStore:    cfgStore,
		OverlayManager: mgr,
		Secrets:        newFakeSecretStore(),
	})
	defer core.Close()
	core.SetEffectiveLanguage(LangJA)

	app := &DesktopApp{
		Core:           core,
		OverlayManager: mgr,
		Epochs:         core.epochs,
		sandboxInset:   domain.Point{X: 0, Y: 25}, // Simulated macOS menu bar inset must NOT shift sandbox!
	}

	if _, err := app.SubmitSandboxPrompt(context.Background(), "help with flyer"); err != nil {
		t.Fatalf("SubmitSandboxPrompt: %v", err)
	}
	pol, ok := core.ActivePolicy()
	if !ok {
		t.Fatal("expected active sandbox policy")
	}
	if pol.ResponseLanguage() != string(LangJA) {
		t.Fatalf("sandbox policy ResponseLanguage = %q, want %q", pol.ResponseLanguage(), LangJA)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if res := core.GradeSandbox(tutor.SandboxFlyerAnnotateID, domain.Point{}); res.Passed {
			// Verify SubmitActivePrompt also routes sandbox with zero inset while the practice window is open.
			app.sandboxVisible.Store(true)
			if _, err := app.SubmitActivePrompt(context.Background(), "check flyer again"); err != nil {
				t.Fatalf("SubmitActivePrompt (sandbox): %v", err)
			}
			deadline2 := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline2) {
				if res2 := core.GradeSandbox(tutor.SandboxFlyerAnnotateID, domain.Point{}); res2.Passed {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Fatal("SubmitActivePrompt sandbox annotations failed zero-inset GradeSandbox")
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("SubmitSandboxPrompt annotations failed zero-inset GradeSandbox (possible 25px inset leak)")
}

func newV075ExecTestApp(t *testing.T, shareCfg config.ShareConfig) (*DesktopApp, *UIDispatcher, *LiveBarState, *QuickInputState) {
	t.Helper()
	dir := t.TempDir()
	cfgStore, err := config.NewStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	cfg := config.DefaultConfig()
	cfg.Planner.Enabled = true
	cfg.Planner.BaseURL = "http://127.0.0.1:11434/v1"
	cfg.Planner.Model = "qwen2.5-vl"
	cfg.Share = shareCfg
	if err := cfgStore.Save(cfg); err != nil {
		t.Fatalf("cfgStore.Save: %v", err)
	}
	core := NewSessionCore(SessionCoreOptions{
		ConfigStore: cfgStore,
		Secrets:     newFakeSecretStore(),
	})
	disp := NewUIDispatcher()
	langSig := mygoui.NewSignal(LangEN)
	lb := NewCompactLiveBarStateWithLang(langSig, 1)
	qi := NewQuickInputStateWithLang(langSig)
	app := &DesktopApp{
		Core:       core,
		Dispatcher: disp,
		LiveBar:    lb,
		QuickInput: qi,
		Logger:     slog.New(&capturingLogHandler{}),
		Epochs:     domain.NewEpochController(),
		done:       make(chan struct{}),
		closeDone:  make(chan struct{}),
	}
	close(app.closeDone)
	app.lastLang.Store(LangEN)
	t.Cleanup(func() { app.Close() })
	return app, disp, lb, qi
}

func TestV075_StopDuringInFlightRunExecTaskCancelsAndReapsLateJob(t *testing.T) {
	app, disp, lb, _ := newV075ExecTestApp(t, config.ShareConfig{
		DefaultShareMode:     domain.SharePinnedDisplay,
		AuthorizedDisplayIDs: []string{"disp-main"},
	})
	runEntered := make(chan struct{}, 1)
	releaseRun := make(chan struct{})
	submitCtxCanceled := make(chan bool, 1)
	cancelCalled := make(chan string, 1)

	stub := &stubExecTaskClient{
		runHook: func(ctx context.Context, _ string, _ string, _ []string, _ int) (uiclient.ExecTaskStatus, error) {
			select {
			case runEntered <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				submitCtxCanceled <- true
			case <-time.After(2 * time.Second):
				submitCtxCanceled <- false
			}
			<-releaseRun
			// Simulate backend returning a committed job just as Stop fired.
			return uiclient.ExecTaskStatus{TaskID: "t-late", JobID: "job-late", State: "running", StepCount: 0, MaxSteps: 12}, nil
		},
		cancelHook: func(_ context.Context, jobID string) (uiclient.ExecTaskStatus, error) {
			cancelCalled <- jobID
			return uiclient.ExecTaskStatus{JobID: jobID, State: "cancelled"}, nil
		},
	}
	app.execTaskClientOverride = stub
	app.setExecMode(true, "")

	errCh := make(chan error, 1)
	go func() {
		_, err := app.SubmitActivePrompt(context.Background(), "open settings")
		errCh <- err
	}()

	select {
	case <-runEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RunExecTask to start")
	}

	// Single-flight: second concurrent submit must fail closed with errExecTaskBusy.
	if _, err := app.SubmitActivePrompt(context.Background(), "double click"); !errors.Is(err, errExecTaskBusy) {
		t.Fatalf("expected errExecTaskBusy while submitting, got %v", err)
	}

	// Cancel/Stop while RunExecTask is still in flight.
	app.cancelControlledExecTask()

	select {
	case wasCanceled := <-submitCtxCanceled:
		if !wasCanceled {
			t.Fatal("expected submitCtx to be cancelled when Stop fired")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for submitCtx cancellation")
	}

	close(releaseRun)

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from stale submission, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SubmitActivePrompt to return")
	}

	select {
	case id := <-cancelCalled:
		if id != "job-late" {
			t.Fatalf("late CancelExecTask jobID = %q, want job-late", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for late CancelExecTask on job-late")
	}

	// Ensure poller was NOT started and LiveBar stayed cancelled/inactive.
	time.Sleep(execTaskPollInterval + 50*time.Millisecond)
	if polls := stub.statusPolls.Load(); polls != 0 {
		t.Fatalf("expected 0 status polls for cancelled late job, got %d", polls)
	}
	flushUIDispatcher(disp, WindowRoleLiveBar)
	if lb.ExecTaskActive.Get() || lb.ExecTaskStage.Get() != "" {
		t.Fatalf("expected LiveBar inactive/empty after in-flight cancel: active=%v stage=%q", lb.ExecTaskActive.Get(), lb.ExecTaskStage.Get())
	}
}

func TestV075_StaleCancelResponseDoesNotClobberNewerTask(t *testing.T) {
	app, disp, lb, _ := newV075ExecTestApp(t, config.ShareConfig{
		DefaultShareMode:     domain.SharePinnedDisplay,
		AuthorizedDisplayIDs: []string{"disp-main"},
	})
	cancelEntered := make(chan struct{}, 1)
	releaseCancel := make(chan struct{})
	stub := &stubExecTaskClient{
		statusQueue: []uiclient.ExecTaskStatus{
			{TaskID: "t-old", JobID: "job-old", State: "running", StepCount: 1, MaxSteps: 12},
			{TaskID: "t-new", JobID: "job-new", State: "running", StepCount: 2, MaxSteps: 12},
		},
		cancelHook: func(_ context.Context, jobID string) (uiclient.ExecTaskStatus, error) {
			if jobID == "job-old" {
				cancelEntered <- struct{}{}
				<-releaseCancel
				return uiclient.ExecTaskStatus{JobID: "job-old", State: "cancelled"}, nil
			}
			return uiclient.ExecTaskStatus{JobID: jobID, State: "cancelled"}, nil
		},
	}
	app.execTaskClientOverride = stub
	app.setExecMode(true, "")

	if _, err := app.SubmitActivePrompt(context.Background(), "first task"); err != nil {
		t.Fatalf("submit first task: %v", err)
	}
	app.cancelControlledExecTask()
	<-cancelEntered

	// Start a newer task before job-old's cancel RPC returns.
	if _, err := app.SubmitActivePrompt(context.Background(), "second task"); err != nil {
		t.Fatalf("submit second task: %v", err)
	}
	flushUIDispatcher(disp, WindowRoleLiveBar)
	wantStage := fmt.Sprintf(copyFor(LangEN).ExecStageExecutingStep, 2, 12)
	if !lb.ExecTaskActive.Get() || lb.ExecTaskStage.Get() != wantStage {
		t.Fatalf("new task UI mismatch: active=%v stage=%q want=%q", lb.ExecTaskActive.Get(), lb.ExecTaskStage.Get(), wantStage)
	}

	// Release stale cancel response for job-old; UI MUST stay on job-new!
	close(releaseCancel)
	time.Sleep(50 * time.Millisecond)
	flushUIDispatcher(disp, WindowRoleLiveBar)
	if !lb.ExecTaskActive.Get() || lb.ExecTaskStage.Get() != wantStage {
		t.Fatalf("stale cancel clobbered newer task UI: active=%v stage=%q want=%q", lb.ExecTaskActive.Get(), lb.ExecTaskStage.Get(), wantStage)
	}
}

func TestV075_ShareDisabledAndEmptyAuthorizedDisplaysFailClosed(t *testing.T) {
	cases := []struct {
		name  string
		share config.ShareConfig
	}{
		{
			name: "share_disabled",
			share: config.ShareConfig{
				DefaultShareMode:     domain.ShareDisabled,
				AuthorizedDisplayIDs: []string{"disp-main"},
			},
		},
		{
			name: "pinned_empty_displays",
			share: config.ShareConfig{
				DefaultShareMode:     domain.SharePinnedDisplay,
				AuthorizedDisplayIDs: []string{},
			},
		},
		{
			name: "explicit_empty_displays",
			share: config.ShareConfig{
				DefaultShareMode:     domain.ShareExplicitDisplays,
				AuthorizedDisplayIDs: []string{},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, _, _, _ := newV075ExecTestApp(t, tc.share)
			stub := &stubExecTaskClient{}
			app.execTaskClientOverride = stub
			app.setExecMode(true, "")
			if _, err := app.SubmitActivePrompt(context.Background(), "click save"); !errors.Is(err, errExecShareDisabled) {
				t.Fatalf("expected errExecShareDisabled, got %v", err)
			}
			stub.mu.Lock()
			called := len(stub.runPrompts)
			stub.mu.Unlock()
			if called != 0 {
				t.Fatalf("expected RunExecTask not called, got %d calls", called)
			}
		})
	}

	// follow_active with empty AuthorizedDisplayIDs is explicitly allowed.
	app, _, _, _ := newV075ExecTestApp(t, config.ShareConfig{
		DefaultShareMode:     domain.ShareFollowActive,
		AuthorizedDisplayIDs: nil,
	})
	stub := &stubExecTaskClient{}
	app.execTaskClientOverride = stub
	app.setExecMode(true, "")
	if _, err := app.SubmitActivePrompt(context.Background(), "click save"); err != nil {
		t.Fatalf("follow_active unexpectedly rejected: %v", err)
	}
	stub.mu.Lock()
	if stub.runShareMode != domain.ShareFollowActive.String() || len(stub.runDisplays) != 0 {
		t.Fatalf("unexpected follow_active args: mode=%q displays=%v", stub.runShareMode, stub.runDisplays)
	}
	stub.mu.Unlock()
}

func TestV075_TargetIdentityEmptyWindowIDAndInvalidBoundsFailClosed(t *testing.T) {
	obs := &dynamicWindowObserver{
		active: domain.WindowIdentity{
			WindowID:             "",
			PID:                  3001,
			ProcessStartUnixNano: 999,
			AppID:                "com.example.notes",
			Bounds:               domain.Rect{X: 10, Y: 10, Width: 800, Height: 600},
			Integrity:            domain.IntegrityMedium,
		},
		dispRev: 1,
		tgtRev:  1,
	}
	mgr := NewOverlayManager(1, false)
	defer mgr.Close()
	if _, err := mgr.BindDisplay("disp-1", domain.Size{Width: 1280, Height: 720}, domain.Point{}, 1); err != nil {
		t.Fatalf("BindDisplay: %v", err)
	}
	excl := privacy.NewExclusionHealthMachine(time.Now)
	core := NewSessionCore(SessionCoreOptions{
		Observer:        obs,
		OverlayManager:  mgr,
		ExclusionHealth: excl,
	})
	defer core.Close()

	cfg := config.DefaultConfig()
	cfg.Share.AuthorizedDisplayIDs = []string{"disp-1"}
	pol, err := config.BuildSessionPolicy(config.SessionPolicyInput{
		Config:          cfg,
		SessionID:       "sess-winid-1",
		Epoch:           1,
		PinnedDisplayID: "disp-1",
		CreatedAt:       time.Now(),
	})
	if err != nil {
		t.Fatalf("BuildSessionPolicy: %v", err)
	}
	if err := core.verifyExclusionHealth(context.Background(), pol, true); err != nil {
		t.Fatalf("verifyExclusionHealth: %v", err)
	}
	eng, err := tutor.NewTutorEngine(tutor.Options{
		Policy:          pol,
		Provider:        &stubSimpleProvider{},
		Epochs:          core.epochs,
		State:           core.state,
		Overlay:         mgr,
		Revisions:       mgr,
		ExclusionHealth: excl,
	})
	if err != nil {
		t.Fatalf("NewTutorEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	paint := func(tgtRev uint64) {
		dispRev, _ := mgr.CurrentRevisions()
		if err := mgr.ApplyBatch(eng.CurrentEpoch(), dispRev, tgtRev, []tutor.OverlayBatchItem{{
			DisplayID: "disp-1",
			Command: dsl.AnnotationCommand{
				ID:     "ring-1",
				Op:     dsl.AnnotCircle,
				Points: []domain.Point{{X: 200, Y: 200}},
				Radius: 24,
			},
		}}); err != nil {
			t.Fatalf("ApplyBatch: %v", err)
		}
	}

	// 1. Empty WindowID + identical bounds -> paint & preserve on same bounds.
	snap1, err := core.capturePhysicalForTurn(context.Background(), pol, eng)
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	paint(snap1.TargetRevision)

	// 2. Empty WindowID + bounds moved > 6 DIPs -> advance TargetRevision & clear!
	obs.mu.Lock()
	obs.active.Bounds = domain.Rect{X: 30, Y: 10, Width: 800, Height: 600}
	obs.mu.Unlock()
	snap2, err := core.capturePhysicalForTurn(context.Background(), pol, eng)
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if snap2.TargetRevision <= snap1.TargetRevision {
		t.Fatalf("expected bumped TargetRevision on empty-WindowID bounds change, got %d <= %d", snap2.TargetRevision, snap1.TargetRevision)
	}
	if _, items, _ := mgr.SnapshotDisplay("disp-1"); len(items) != 0 {
		t.Fatalf("expected annotations cleared on empty-WindowID bounds change, got %d", len(items))
	}

	// 3. Mismatched WindowID presence (empty -> non-empty) -> advance TargetRevision & clear!
	paint(snap2.TargetRevision)
	obs.mu.Lock()
	obs.active.WindowID = "win-concrete"
	obs.mu.Unlock()
	snap3, err := core.capturePhysicalForTurn(context.Background(), pol, eng)
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}
	if snap3.TargetRevision <= snap2.TargetRevision {
		t.Fatalf("expected bumped TargetRevision on WindowID mismatch, got %d <= %d", snap3.TargetRevision, snap2.TargetRevision)
	}
	if _, items, _ := mgr.SnapshotDisplay("disp-1"); len(items) != 0 {
		t.Fatalf("expected annotations cleared on WindowID mismatch, got %d", len(items))
	}

	// 4. Previously verified window becomes minimized/invalid bounds -> clear & reset prevTargetWin/prevTargetRect!
	paint(snap3.TargetRevision)
	obs.mu.Lock()
	obs.active.Bounds = domain.Rect{}
	obs.mu.Unlock()
	snap4, err := core.capturePhysicalForTurn(context.Background(), pol, eng)
	if err != nil {
		t.Fatalf("turn 4: %v", err)
	}
	if snap4.TargetRevision <= snap3.TargetRevision {
		t.Fatalf("expected bumped TargetRevision on invalid/minimized bounds, got %d <= %d", snap4.TargetRevision, snap3.TargetRevision)
	}
	if _, items, _ := mgr.SnapshotDisplay("disp-1"); len(items) != 0 {
		t.Fatalf("expected annotations cleared on invalid/minimized bounds, got %d", len(items))
	}
	core.opMu.Lock()
	prevWin := core.prevTargetWin
	prevRect := core.prevTargetRect
	core.opMu.Unlock()
	if prevWin != (domain.WindowIdentity{}) || prevRect != (domain.Rect{}) {
		t.Fatalf("expected prevTargetWin/prevTargetRect reset on invalid bounds, got win=%+v rect=%+v", prevWin, prevRect)
	}
}
