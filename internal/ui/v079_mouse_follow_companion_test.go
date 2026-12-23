package ui

import (
	"context"
	"math"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	mygoui "github.com/egoist/mygo/ui"

	"github.com/web-casa/divemakeup/internal/config"
	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/engine/tutor"
	"github.com/web-casa/divemakeup/internal/uiclient"
)

func TestV079_CursorCompanionFollowsLiveMouseWhileThinking(t *testing.T) {
	stub := &stubExecTaskClient{}
	app, _, ovMgr, ovStore := newV078SkydiveTestApp(t, stub)
	ovMgr.SetActionMotionMode(config.ActionMotionFull)
	defer app.closeCursorCompanion()

	var ptMu sync.Mutex
	curPt := domain.Point{X: 300, Y: 220}
	app.setCursorPointFn(func() (domain.Point, bool) {
		ptMu.Lock()
		p := curPt
		ptMu.Unlock()
		return p, true
	})

	tok := app.showPreExecutionThinkingVisual("open safari")
	if tok == 0 {
		t.Fatal("expected non-zero thinking token")
	}
	fb := ovStore.VisualOptions().ActionFeedback
	if fb == nil || fb.Phase != "thinking" || !fb.CursorFollow {
		t.Fatalf("expected CursorFollow thinking feedback, got %+v", fb)
	}
	if fb.Target.X != 300 || fb.Target.Y != 220 {
		t.Fatalf("expected initial cursor-follow target (300, 220), got (%.1f, %.1f)", fb.Target.X, fb.Target.Y)
	}
	if !ovStore.ShouldShow() {
		t.Fatal("expected overlay ShouldShow()==true while thinking")
	}

	// Move cursor to (460, 340) and verify companion tracks it dynamically with trail & speed.
	ptMu.Lock()
	curPt = domain.Point{X: 460, Y: 340}
	ptMu.Unlock()

	deadline := time.Now().Add(800 * time.Millisecond)
	var fbMoved *ActionFeedbackVisual
	for time.Now().Before(deadline) {
		fbMoved = ovStore.VisualOptions().ActionFeedback
		if fbMoved != nil && fbMoved.Target.X == 460 && fbMoved.Target.Y == 340 && len(fbMoved.Trail) >= 2 && fbMoved.SpeedPxSec > 0 {
			break
		}
		time.Sleep(12 * time.Millisecond)
	}
	if fbMoved == nil || fbMoved.Phase != "thinking" || !fbMoved.CursorFollow {
		t.Fatalf("expected active CursorFollow thinking visual after move, got %+v", fbMoved)
	}
	if fbMoved.Target.X != 460 || fbMoved.Target.Y != 340 {
		t.Fatalf("expected companion target to follow mouse to (460, 340), got (%.1f, %.1f)", fbMoved.Target.X, fbMoved.Target.Y)
	}
	if len(fbMoved.Trail) < 2 || fbMoved.SpeedPxSec <= 0 {
		t.Fatalf("expected comet trail (>=2 pts) and positive SpeedPxSec, got len=%d speed=%.1f", len(fbMoved.Trail), fbMoved.SpeedPxSec)
	}

	// Render the companion overlay frame in headless MyGo tester across cursor-follow phases.
	tt := mygoui.NewTester(func() { RenderOverlay(ovStore) }, 1280, 720)
	defer tt.Close()
	tt.Frame()
	for _, kind := range []string{"open_url", "open_app", "type", "scroll", "hotkey"} {
		ovMgr.UpdateCursorFollowFrame(1, 0, "disp-main", &ActionFeedbackVisual{
			Phase:        "executing",
			ActionKind:   kind,
			Target:       domain.Point{X: 460, Y: 340},
			Trail:        []domain.Point{{X: 300, Y: 220}, {X: 380, Y: 280}, {X: 460, Y: 340}},
			SpeedPxSec:   620,
			Progress:     0.45,
			PillAlpha:    1.0,
			BadgeText:    kind,
			Lang:         LangEN,
			CursorFollow: true,
		})
		tt.Frame()
	}

	// Subtle motion mode still follows cursor cleanly without trail errors.
	ovMgr.SetActionMotionMode(config.ActionMotionSubtle)
	ovMgr.UpdateCursorFollowFrame(1, 0, "disp-main", &ActionFeedbackVisual{
		Phase:        "thinking",
		Target:       domain.Point{X: 500, Y: 360},
		BadgeText:    "Thinking…",
		Lang:         LangEN,
		CursorFollow: true,
	})
	tt.Frame()

	// Cross-display handoff: moving cursor to a second monitor clears display 1 and moves companion to display 2.
	ovMgr.SetActionMotionMode(config.ActionMotionFull)
	secStore, err := ovMgr.BindDisplay("disp-sec", domain.Size{Width: 1280, Height: 720}, domain.Point{}, 0)
	if err != nil {
		t.Fatalf("BindDisplay disp-sec: %v", err)
	}
	app.sandboxMu.Lock()
	app.displayMetas = map[string]overlayDisplayMeta{
		"disp-main": {Origin: domain.Point{X: 0, Y: 0}, Size: domain.Size{Width: 1280, Height: 720}, Scale: 1.0},
		"disp-sec":  {Origin: domain.Point{X: 1280, Y: 0}, Size: domain.Size{Width: 1280, Height: 720}, Scale: 1.0},
	}
	app.sandboxMu.Unlock()

	ptMu.Lock()
	curPt = domain.Point{X: 1500, Y: 260}
	ptMu.Unlock()
	app.stepCursorCompanionOnce(time.Now().Add(20 * time.Millisecond))
	if ovStore.VisualOptions().ActionFeedback != nil {
		t.Fatalf("expected display 1 cleared after cross-display move, got %+v", ovStore.VisualOptions().ActionFeedback)
	}
	secFB := secStore.VisualOptions().ActionFeedback
	if secFB == nil || !secFB.CursorFollow || secFB.Target.X != 220 || secFB.Target.Y != 260 {
		t.Fatalf("expected display 2 companion at overlay (220, 260), got %+v", secFB)
	}
	if len(secFB.Trail) != 1 {
		t.Fatalf("expected reset trail on display switch (no cross-monitor stretch), got len=%d", len(secFB.Trail))
	}
	_ = tutor.OverlayGeometry{}
}

func TestV079_FastPointerClickShowsTargetWithoutFollowingLiveCursorAndClearsWhenIdle(t *testing.T) {
	if cursorCompanionTrailDuration > 50*time.Millisecond {
		t.Fatalf("cursor companion trail = %s, want at most 50ms", cursorCompanionTrailDuration)
	}
	if pointerActionTargetHold > 250*time.Millisecond || fastActionTargetHold > 250*time.Millisecond {
		t.Fatalf("pointer feedback hold is too long: pointer=%s fast=%s", pointerActionTargetHold, fastActionTargetHold)
	}
	stub := &stubExecTaskClient{}
	app, _, ovMgr, ovStore := newV078SkydiveTestApp(t, stub)
	ovMgr.SetActionMotionMode(config.ActionMotionFull)
	defer app.closeCursorCompanion()

	var ptMu sync.Mutex
	curPt := domain.Point{X: 460, Y: 340}
	app.setCursorPointFn(func() (domain.Point, bool) {
		ptMu.Lock()
		p := curPt
		ptMu.Unlock()
		return p, true
	})

	// Seed live thinking at (460, 340).
	app.showPreExecutionThinkingVisual("click save")
	if fb := ovStore.VisualOptions().ActionFeedback; fb == nil || fb.Target.X != 460 || fb.Target.Y != 340 {
		t.Fatalf("expected thinking at (460, 340), got %+v", fb)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Simulate a fast <5ms AXPress click jumping straight to Phase:"completed" without prior "executing".
	ok := app.applyExecutionVisualStatus(ctx, uiclient.BrokerStatus{
		ActionVisual: &uiclient.ActionVisualFeedback{
			Seq:        2,
			Epoch:      1,
			DisplayID:  "disp-main",
			Phase:      "completed",
			ActionKind: "click",
			TargetX:    820,
			TargetY:    510,
		},
	})
	if !ok {
		t.Fatal("expected fast completed click to apply")
	}

	// Must immediately synthesize "executing" feedback at the action target.
	execFB := ovStore.VisualOptions().ActionFeedback
	if execFB == nil || execFB.Phase != "executing" || execFB.ActionKind != "click" {
		t.Fatalf("expected synthesized executing click, got %+v", execFB)
	}
	if execFB.CursorFollow {
		t.Fatal("targeted pointer click must hold target, not CursorFollow")
	}
	if execFB.GlideOrigin != nil {
		t.Fatalf("target feedback must not animate from the user's live cursor, got %+v", execFB.GlideOrigin)
	}
	if execFB.Target.X != 820 || execFB.Target.Y != 510 {
		t.Fatalf("expected Target=(820, 510), got (%.1f, %.1f)", execFB.Target.X, execFB.Target.Y)
	}

	// Even if the user moves the physical cursor, the planned target stays visible.
	ptMu.Lock()
	curPt = domain.Point{X: 500, Y: 300}
	ptMu.Unlock()
	app.stepCursorCompanionOnce(time.Now().Add(40 * time.Millisecond))
	if cur := ovStore.VisualOptions().ActionFeedback; cur == nil || cur.Target.X != 820 || cur.Target.Y != 510 {
		t.Fatalf("companion must hold target (820, 510) during click hold window, got %+v", cur)
	}

	// After 200ms synth + 650ms completed TTL, overlay clears cleanly to ShouldShow()==false when idle.
	deadline := time.Now().Add(1800 * time.Millisecond)
	sawCompleted := false
	for time.Now().Before(deadline) {
		cur := ovStore.VisualOptions().ActionFeedback
		if cur != nil && cur.Phase == "completed" {
			sawCompleted = true
		}
		if cur == nil && !ovStore.ShouldShow() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !sawCompleted {
		t.Fatal("expected synthesized executing click to transition into completed phase")
	}
	if ovStore.VisualOptions().ActionFeedback != nil || ovStore.ShouldShow() {
		t.Fatalf("expected idle overlay cleared with ShouldShow()==false, fb=%+v show=%v", ovStore.VisualOptions().ActionFeedback, ovStore.ShouldShow())
	}
}

func TestV079_EscClearExecutionVisualStopsCompanionZeroMsNoLeak(t *testing.T) {
	stub := &stubExecTaskClient{}
	app, _, ovMgr, ovStore := newV078SkydiveTestApp(t, stub)
	ovMgr.SetActionMotionMode(config.ActionMotionFull)
	defer app.closeCursorCompanion()

	beforeG := runtime.NumGoroutine()
	var ptMu sync.Mutex
	curPt := domain.Point{X: 310, Y: 210}
	app.setCursorPointFn(func() (domain.Point, bool) {
		ptMu.Lock()
		p := curPt
		ptMu.Unlock()
		return p, true
	})

	app.showPreExecutionThinkingVisual("open notes")
	if !ovStore.ShouldShow() {
		t.Fatal("expected overlay visible while thinking")
	}

	// Esc / emergency stop clears immediately at 0ms and stops companion goroutine cleanly.
	app.propagateEmergencyStop("test esc")
	if ovStore.VisualOptions().ActionFeedback != nil || ovStore.ShouldShow() {
		t.Fatalf("expected 0ms clear on Esc, fb=%+v show=%v", ovStore.VisualOptions().ActionFeedback, ovStore.ShouldShow())
	}

	// Moving cursor after Esc must NOT resurrect overlay.
	ptMu.Lock()
	curPt = domain.Point{X: 600, Y: 400}
	ptMu.Unlock()
	time.Sleep(120 * time.Millisecond)
	if ovStore.VisualOptions().ActionFeedback != nil || ovStore.ShouldShow() {
		t.Fatalf("overlay must remain hidden after Esc, fb=%+v show=%v", ovStore.VisualOptions().ActionFeedback, ovStore.ShouldShow())
	}
	afterG := runtime.NumGoroutine()
	if afterG > beforeG+1 {
		t.Fatalf("possible goroutine leak after Esc stopped companion: before=%d after=%d", beforeG, afterG)
	}
}

func TestV079_NonPointerActionsFollowCursorAndTakeoverStaysCalmTopCenter(t *testing.T) {
	stub := &stubExecTaskClient{}
	app, _, ovMgr, ovStore := newV078SkydiveTestApp(t, stub)
	ovMgr.SetActionMotionMode(config.ActionMotionFull)
	defer app.closeCursorCompanion()

	app.setCursorPointFn(func() (domain.Point, bool) {
		return domain.Point{X: 420, Y: 290}, true
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Non-pointer actions with TargetX==0 && TargetY==0 must attach to live mouse cursor instead of dead-center.
	seq := uint64(1)
	for _, kind := range []string{"open_url", "open_app", "type", "press", "hotkey", "scroll"} {
		ok := app.applyExecutionVisualStatus(ctx, uiclient.BrokerStatus{
			ActionVisual: &uiclient.ActionVisualFeedback{
				Seq:        seq,
				Epoch:      1,
				DisplayID:  "disp-main",
				Phase:      "executing",
				ActionKind: kind,
				BadgeText:  "⌘K",
			},
		})
		seq++
		if !ok {
			t.Fatalf("kind=%s failed to apply", kind)
		}
		fb := ovStore.VisualOptions().ActionFeedback
		if fb == nil || !fb.CursorFollow || fb.Target.X != 420 || fb.Target.Y != 290 {
			t.Fatalf("kind=%s expected CursorFollow at (420, 290), got %+v", kind, fb)
		}
	}

	// Takeover must stay at calm top-center amber toast with CursorFollow==false and no trail.
	if !app.applyExecutionVisualStatus(ctx, uiclient.BrokerStatus{
		ActionVisual: &uiclient.ActionVisualFeedback{
			Seq:       seq,
			Epoch:     1,
			DisplayID: "disp-main",
			Phase:     "takeover",
		},
	}) {
		t.Fatal("takeover event failed to apply")
	}
	fbTO := ovStore.VisualOptions().ActionFeedback
	if fbTO == nil || fbTO.Phase != "takeover" || fbTO.CursorFollow || len(fbTO.Trail) != 0 {
		t.Fatalf("takeover must be calm non-following toast with zero trail, got %+v", fbTO)
	}
	if math.Abs(fbTO.Target.X-640) > 1 || fbTO.Target.Y != takeoverToastTopY {
		t.Fatalf("takeover must anchor top-center (640, %.0f), got (%.1f, %.1f)", takeoverToastTopY, fbTO.Target.X, fbTO.Target.Y)
	}

	// Switching action motion to "off" disables companion immediately.
	app.stopCursorCompanion()
	ovMgr.SetActionMotionMode(config.ActionMotionOff)
	if tok := app.showPreExecutionThinkingVisual("should stay off"); tok != 0 {
		t.Fatalf("expected thinking visual suppressed when motion is off, got tok=%d", tok)
	}
	if ovStore.VisualOptions().ActionFeedback != nil {
		t.Fatalf("expected nil ActionFeedback when motion is off, got %+v", ovStore.VisualOptions().ActionFeedback)
	}
}

func TestV079_WindowsLogicalCursorPointIgnoresPhysicalDPIScale(t *testing.T) {
	stub := &stubExecTaskClient{}
	app, _, ovMgr, ovStore := newV078SkydiveTestApp(t, stub)
	ovMgr.SetActionMotionMode(config.ActionMotionFull)
	defer app.closeCursorCompanion()

	// Simulate 200% DPI Windows monitor metadata (Origin/Size are logical DIPs, Scale=2.0).
	app.sandboxMu.Lock()
	app.displayMetas = map[string]overlayDisplayMeta{
		"disp-main": {Origin: domain.Point{X: 0, Y: 0}, Size: domain.Size{Width: 1280, Height: 720}, Scale: 2.0},
	}
	app.sandboxMu.Unlock()
	app.setCursorPointFn(func() (domain.Point, bool) {
		return domain.Point{X: 600, Y: 400}, true
	})

	app.showPreExecutionThinkingVisual("windows dpi")
	fb := ovStore.VisualOptions().ActionFeedback
	if fb == nil || fb.Target.X != 600 || fb.Target.Y != 400 {
		t.Fatalf("logical DIP cursor point must NOT be divided by physical DPI scale, got %+v", fb)
	}
}

func TestV079_FullAutoDisclosureAllEightLocales(t *testing.T) {
	wantHints := map[Language][]string{
		LangZH:   {"遮罩", "VM", "Esc"},
		LangZHTW: {"遮罩", "VM", "Esc"},
		LangEN:   {"masking", "VM", "Esc"},
		LangJA:   {"マスク", "VM", "Esc"},
		LangDE:   {"Maskierung", "VM", "Esc"},
		LangKO:   {"가림", "VM", "Esc"},
		LangES:   {"ocultamiento", "VM", "Esc"},
		LangFR:   {"masquage", "VM", "Échap"},
	}
	enBody := v078For(LangEN).FullAutoConfirmBody
	for lang, tokens := range wantHints {
		body := v078For(lang).FullAutoConfirmBody
		if lang != LangEN && body == enBody {
			t.Fatalf("lang=%s FullAutoConfirmBody fell back to English", lang)
		}
		for _, tok := range tokens {
			if !strings.Contains(body, tok) {
				t.Fatalf("lang=%s FullAutoConfirmBody %q missing disclosure token %q", lang, body, tok)
			}
		}
	}
}

func TestV079_TaskFailureClearsThinkingCursorCompanionAndCleansSlogDetail(t *testing.T) {
	stub := &stubExecTaskClient{}
	app, _, ovMgr, ovStore := newV078SkydiveTestApp(t, stub)
	ovMgr.SetActionMotionMode(config.ActionMotionFull)
	defer app.closeCursorCompanion()

	app.setCursorPointFn(func() (domain.Point, bool) {
		return domain.Point{X: 520, Y: 360}, true
	})

	// Simulate an active poller cancel function + active job ID (the exact real-OS state inside startExecTaskPoller).
	_, pollerCancel := context.WithCancel(context.Background())
	defer pollerCancel()
	app.execTaskMu.Lock()
	app.execTaskGen = 7
	app.execTaskJobID = "job-fail-1"
	app.execTaskCancel = pollerCancel
	app.execTaskMu.Unlock()

	app.showPreExecutionThinkingVisual("点击筛选结果")
	if !ovStore.ShouldShow() || ovStore.VisualOptions().ActionFeedback == nil {
		t.Fatal("expected thinking cursor companion visible before task failure")
	}

	// Applying terminal failed status while execTaskCancel was non-nil must clear the thinking visual AND stop the companion.
	app.applyExecTaskStatusForGen(7, uiclient.ExecTaskStatus{
		JobID:  "job-fail-1",
		State:  "failed",
		Detail: `time=2026-12-21T16:43:39.757+08:00 level=ERROR msg="resolve classic planner configuration failed" err="classic planner: API key missing"`,
	})
	time.Sleep(50 * time.Millisecond)

	if ovStore.VisualOptions().ActionFeedback != nil || ovStore.ShouldShow() {
		t.Fatalf("expected thinking cursor companion cleared immediately on terminal failure, got fb=%+v show=%v", ovStore.VisualOptions().ActionFeedback, ovStore.ShouldShow())
	}
	keep, _ := app.stepCursorCompanionOnce(time.Now())
	if keep {
		t.Fatal("expected stepCursorCompanionOnce to stop (keep=false) after terminal task failure")
	}

	gotStage := formatExecTaskStage(LangZH, uiclient.ExecTaskStatus{
		State:  "failed",
		Detail: `time=2026-12-21T16:43:39.757+08:00 level=ERROR msg="resolve classic planner configuration failed" err="classic planner: API key missing"`,
	})
	if strings.Contains(gotStage, "level=ERROR") || strings.Contains(gotStage, "time=2026") || !strings.Contains(gotStage, "classic planner: API key missing") {
		t.Fatalf("expected clean human-readable error stage without raw slog envelope, got %q", gotStage)
	}
}
