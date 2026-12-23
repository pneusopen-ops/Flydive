package ui

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	mygoui "github.com/egoist/mygo/ui"

	"github.com/web-casa/divemakeup/internal/config"
	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/engine/tutor"
	"github.com/web-casa/divemakeup/internal/uiclient"
)

func newV077RealtimeVoiceTestApp(t *testing.T) (*DesktopApp, *UIDispatcher, *stubExecTaskClient) {
	t.Helper()
	dir := t.TempDir()
	cfgStore, err := config.NewStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	cfg := config.DefaultConfig()
	cfg.Share.DefaultShareMode = domain.SharePinnedDisplay
	cfg.Share.AuthorizedDisplayIDs = []string{"disp-main"}
	if err := cfgStore.Save(cfg); err != nil {
		t.Fatalf("cfgStore.Save: %v", err)
	}
	epochs := domain.NewEpochController()
	core := NewSessionCore(SessionCoreOptions{
		ConfigStore: cfgStore,
		Secrets:     newFakeSecretStore(),
		Epochs:      epochs,
	})
	disp := NewUIDispatcher()
	langSig := mygoui.NewSignal(LangEN)
	lb := NewCompactLiveBarStateWithLang(langSig, 1)
	qi := NewQuickInputStateWithLang(langSig)
	st := NewSettingsState(langSig, cfg, false, nil)
	stub := &stubExecTaskClient{
		statusQueue: []uiclient.ExecTaskStatus{
			{TaskID: "t-rt-1", JobID: "job-rt-1", State: "completed", StepCount: 1, MaxSteps: 12, Summary: "Done"},
		},
	}
	app := &DesktopApp{
		Core:                   core,
		Dispatcher:             disp,
		LiveBar:                lb,
		QuickInput:             qi,
		Settings:               st,
		Logger:                 slog.New(&capturingLogHandler{}),
		Epochs:                 epochs,
		execTaskClientOverride: stub,
		execVoiceSettleDelay:   40 * time.Millisecond,
		done:                   make(chan struct{}),
		closeDone:              make(chan struct{}),
	}
	close(app.closeDone)
	app.lastLang.Store(LangEN)
	t.Cleanup(app.Close)
	return app, disp, stub
}

func TestV077_RealtimeVoiceMergeUserTranscriptChunk(t *testing.T) {
	cases := []struct {
		name string
		prev string
		next string
		want string
	}{
		{"empty_prev", "", "open settings", "open settings"},
		{"empty_next", "open settings", "   ", "open settings"},
		{"exact_dup", "open", "open", "open"},
		{"en_delta_completed", "open", "open google.com", "open google.com"},
		{"en_stale_shorter", "open google.com", "open", "open google.com"},
		{"zh_delta_completed", "打开", "打开浏览器", "打开浏览器"},
		{"zh_stale_shorter", "打开浏览器", "打开", "打开浏览器"},
		{"zh_suffix_dup", "请打开浏览器", "浏览器", "请打开浏览器"},
		{"zh_concat_no_space", "打开", "浏览器", "打开浏览器"},
		{"zh_no_1char_overlap_corruption", "打开", "开始", "打开开始"},
		{"en_no_2char_overlap_corruption", "into", "today", "into today"},
		{"en_no_1char_overlap_corruption", "go", "open", "go open"},
		{"en_word_overlap_3plus", "click the save", "the save button", "click the save button"},
		{"en_ascii_join_space", "please open", "settings", "please open settings"},
		{"en_punct_join_space", "Hello.", "Open", "Hello. Open"},
		{"mixed_zh_ascii_no_space", "请打开", "Chrome", "请打开Chrome"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mergeUserTranscriptChunk(tc.prev, tc.next); got != tc.want {
				t.Fatalf("mergeUserTranscriptChunk(%q, %q) = %q, want %q", tc.prev, tc.next, got, tc.want)
			}
		})
	}
}

func TestV077_RealtimeVoiceExecMergeAndInterrupt(t *testing.T) {
	app, disp, stub := newV077RealtimeVoiceTestApp(t)
	if err := app.Core.StartSandboxSession(context.Background(), tutor.SandboxFlyerAnnotateID); err != nil {
		t.Fatalf("StartSandboxSession: %v", err)
	}
	if app.Core.IsStandaloneSTTSession() {
		t.Fatal("expected non-standalone session for sandbox/realtime test")
	}
	app.setExecMode(true, "")
	epochBefore := app.Epochs.Current()
	// Simulate read-only Realtime tutor actively replying while the user speaks.
	app.turnBusy.Store(true)

	// Send delta + completed + suffix repeat + continuation in the same turn.
	app.handleUserTranscript(epochBefore, "turn-1", "open")
	time.Sleep(10 * time.Millisecond)
	app.handleUserTranscript(epochBefore, "turn-1", "open google.com")
	time.Sleep(10 * time.Millisecond)
	app.handleUserTranscript(epochBefore, "turn-1", "google.com")
	time.Sleep(10 * time.Millisecond)
	app.handleUserTranscript(epochBefore, "turn-1", "please")

	deadline := time.Now().Add(2 * time.Second)
	for {
		stub.mu.Lock()
		n := len(stub.runPrompts)
		var gotPrompt string
		if n > 0 {
			gotPrompt = stub.runPrompts[0]
		}
		stub.mu.Unlock()
		if n > 0 {
			if n != 1 || gotPrompt != "open google.com please" {
				t.Fatalf("unexpected RunExecTask prompts: %v", stub.runPrompts)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for debounced realtime voice exec task")
		}
		time.Sleep(10 * time.Millisecond)
	}
	flushUIDispatcher(disp, WindowRoleLiveBar)
	if gotEpoch := app.Epochs.Current(); gotEpoch <= epochBefore {
		t.Fatalf("expected InterruptReply to advance epoch past %d, got %d", epochBefore, gotEpoch)
	}
}

func TestV077_RealtimeVoiceExecZHDeltaCompletedNoDup(t *testing.T) {
	app, _, stub := newV077RealtimeVoiceTestApp(t)
	app.setExecMode(true, "")
	app.handleUserTranscript(1, "turn-zh", "打开")
	app.handleUserTranscript(1, "turn-zh", "打开浏览器")

	deadline := time.Now().Add(2 * time.Second)
	for {
		stub.mu.Lock()
		n := len(stub.runPrompts)
		var got string
		if n > 0 {
			got = stub.runPrompts[0]
		}
		stub.mu.Unlock()
		if n > 0 {
			if n != 1 || got != "打开浏览器" {
				t.Fatalf("expected single merged prompt 打开浏览器, got %v", stub.runPrompts)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for ZH realtime voice exec task")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestV077_RealtimeVoiceExecCanceledByModeSwitchEmergencyStopAndStaleEpoch(t *testing.T) {
	t.Run("mode_switch_readonly_cancels_pending", func(t *testing.T) {
		app, _, stub := newV077RealtimeVoiceTestApp(t)
		app.setExecMode(true, "")
		app.handleUserTranscript(1, "turn-1", "open settings")
		app.setExecMode(false, "")
		time.Sleep(120 * time.Millisecond)
		stub.mu.Lock()
		n := len(stub.runPrompts)
		stub.mu.Unlock()
		if n != 0 {
			t.Fatalf("expected 0 tasks after switching to read-only, got %d", n)
		}
	})

	t.Run("emergency_stop_cancels_pending", func(t *testing.T) {
		app, _, stub := newV077RealtimeVoiceTestApp(t)
		app.setExecMode(true, "")
		app.handleUserTranscript(1, "turn-1", "delete file")
		app.propagateEmergencyStop("esc")
		time.Sleep(120 * time.Millisecond)
		stub.mu.Lock()
		n := len(stub.runPrompts)
		stub.mu.Unlock()
		if n != 0 {
			t.Fatalf("expected 0 tasks after emergency stop, got %d", n)
		}
	})

	t.Run("stale_epoch_dropped_on_flush", func(t *testing.T) {
		app, _, stub := newV077RealtimeVoiceTestApp(t)
		app.setExecMode(true, "")
		ep := app.Epochs.Current()
		if ep == 0 {
			ep = app.Epochs.Revoke(domain.RevokeEscPause, "seed").NewEpoch
		}
		app.handleUserTranscript(ep, "turn-1", "open terminal")
		app.Epochs.Revoke(domain.RevokeEscPause, "interrupt")
		time.Sleep(120 * time.Millisecond)
		stub.mu.Lock()
		n := len(stub.runPrompts)
		stub.mu.Unlock()
		if n != 0 {
			t.Fatalf("expected 0 tasks after epoch advanced, got %d", n)
		}
	})

	t.Run("readonly_ignored_and_active_task_steered", func(t *testing.T) {
		app, _, stub := newV077RealtimeVoiceTestApp(t)
		// Read-only mode must ignore voice transcripts.
		app.handleUserTranscript(1, "turn-1", "open settings")
		time.Sleep(120 * time.Millisecond)
		// A final voice goal during controlled execution updates the existing job.
		app.setExecMode(true, "")
		app.execTaskMu.Lock()
		app.execTaskJobID = "job-live"
		app.execTaskMu.Unlock()
		app.handleUserTranscript(2, "turn-2", "click ok")
		time.Sleep(120 * time.Millisecond)
		stub.mu.Lock()
		defer stub.mu.Unlock()
		if len(stub.runPrompts) != 0 {
			t.Fatalf("voice goal update started a second task: %v", stub.runPrompts)
		}
		if len(stub.steerJobs) != 1 || stub.steerJobs[0] != "job-live" {
			t.Fatalf("voice goal was not routed to active job: %v", stub.steerJobs)
		}
	})
}

func TestV077_ActiveControlledTaskPromptSteersInsteadOfStartingAnotherTask(t *testing.T) {
	app, _, stub := newV077RealtimeVoiceTestApp(t)
	app.setExecMode(true, "")
	app.execTaskMu.Lock()
	app.execTaskJobID = "job-live"
	app.execTaskCancel = func() {}
	app.execTaskMu.Unlock()

	taskID, err := app.submitControlledExecTaskWithOrigin(context.Background(), "change the goal to open settings", nil, "change the goal to open settings")
	if err != nil {
		t.Fatalf("live goal update failed: %v", err)
	}
	if taskID != "t-rt-1" && taskID != "job-live" {
		t.Fatalf("unexpected task id for live update: %q", taskID)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.runPrompts) != 0 {
		t.Fatalf("live goal update started a second execution task: %v", stub.runPrompts)
	}
	if len(stub.steerJobs) != 1 || stub.steerJobs[0] != "job-live" {
		t.Fatalf("steer job routing = %v, want job-live", stub.steerJobs)
	}
	if len(stub.steerPrompts) != 1 || stub.steerPrompts[0] != "change the goal to open settings" {
		t.Fatalf("steer prompt routing = %v", stub.steerPrompts)
	}
}
