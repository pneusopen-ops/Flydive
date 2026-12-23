package ui

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mygoui "github.com/egoist/mygo/ui"

	"github.com/web-casa/divemakeup/internal/buildflags"
	"github.com/web-casa/divemakeup/internal/config"
	"github.com/web-casa/divemakeup/internal/control"
	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/engine/realtime"
	"github.com/web-casa/divemakeup/internal/engine/tutor"
	"github.com/web-casa/divemakeup/internal/telemetry"
	"github.com/web-casa/divemakeup/internal/uiclient"
)

type recordingAudioSink struct {
	lastPCM []byte
	turns   int
}

func (r *recordingAudioSink) BeginTurn(_ uint64) error {
	r.turns++
	return nil
}

func (r *recordingAudioSink) PushPCM16(_ uint64, pcm16 []byte) error {
	r.lastPCM = append([]byte(nil), pcm16...)
	return nil
}

func (r *recordingAudioSink) FinishTurn(_ uint64) {}

func (r *recordingAudioSink) Interrupt(_ uint64) error { return nil }

func (r *recordingAudioSink) PlayedDuration() time.Duration { return 0 }

func TestV0710_VersionBump(t *testing.T) {
	if AppVersion != "0.7.13" {
		t.Fatalf("AppVersion = %q, want 0.7.13", AppVersion)
	}
	if defaultQuickSettingsVer != "v0.7.13" {
		t.Fatalf("defaultQuickSettingsVer = %q, want v0.7.13", defaultQuickSettingsVer)
	}
}

func TestV0710_DuckingAudioSinkScalingAndRestore(t *testing.T) {
	inner := &recordingAudioSink{}
	sink := newDuckingAudioSink(inner)
	pcm := make([]byte, 4)
	binary.LittleEndian.PutUint16(pcm[0:2], uint16(int16(10000)))
	neg := int16(-10000)
	binary.LittleEndian.PutUint16(pcm[2:4], uint16(neg))

	// Full gain passes through verbatim.
	if err := sink.PushPCM16(1, pcm); err != nil {
		t.Fatalf("PushPCM16 full: %v", err)
	}
	if s0 := int16(binary.LittleEndian.Uint16(inner.lastPCM[0:2])); s0 != 10000 {
		t.Fatalf("full gain sample[0] = %d, want 10000", s0)
	}

	// Ducked gain (0.15) scales both positive and negative samples accurately.
	sink.SetGain(0.15)
	if err := sink.PushPCM16(1, pcm); err != nil {
		t.Fatalf("PushPCM16 ducked: %v", err)
	}
	s0 := int16(binary.LittleEndian.Uint16(inner.lastPCM[0:2]))
	s1 := int16(binary.LittleEndian.Uint16(inner.lastPCM[2:4]))
	if math.Abs(float64(s0-1500)) > 1 || math.Abs(float64(s1+1500)) > 1 {
		t.Fatalf("ducked samples = (%d, %d), want (~1500, ~-1500)", s0, s1)
	}

	// Interrupt automatically restores full gain to prevent muffled next turn.
	_ = sink.Interrupt(2)
	if got := sink.Gain(); got != 1.0 {
		t.Fatalf("Gain after Interrupt = %v, want 1.0", got)
	}
}

func TestV0710_SingleWindowLockUIAndLocalCommands(t *testing.T) {
	// Verify lock/unlock phrases match across locales.
	for _, phrase := range []string{"/use this window", "use this window", "/lock window", "仅限当前窗口", "/仅限当前窗口"} {
		act, ok := MatchLocalCommand(phrase)
		if !ok || act != LocalCmdLockWindow {
			t.Fatalf("MatchLocalCommand(%q) = (%v, %v), want LocalCmdLockWindow", phrase, act, ok)
		}
	}
	for _, phrase := range []string{"/unlock window", "unlock window", "解除窗口锁定", "/解除窗口锁定"} {
		act, ok := MatchLocalCommand(phrase)
		if !ok || act != LocalCmdUnlockWindow {
			t.Fatalf("MatchLocalCommand(%q) = (%v, %v), want LocalCmdUnlockWindow", phrase, act, ok)
		}
	}
	for _, lang := range all8GateLangs {
		if LocalCommandConfirmation(LocalCmdLockWindow, lang) == "" || LocalCommandConfirmation(LocalCmdUnlockWindow, lang) == "" {
			t.Fatalf("missing lock/unlock confirmation for lang %s", lang)
		}
		foundLock, foundUnlock := false, false
		for _, item := range LocalCommandCheatSheet(lang) {
			if item.Action == LocalCmdLockWindow {
				foundLock = true
			}
			if item.Action == LocalCmdUnlockWindow {
				foundUnlock = true
			}
		}
		if !foundLock || !foundUnlock {
			t.Fatalf("cheat sheet for %s missing lock/unlock entries", lang)
		}
	}

	// Verify LiveBar compact badge widens and renders locked app label.
	mygoui.TakeTurn(t)
	lb := NewCompactLiveBarState(LangZH, 1)
	lb.LauncherConnected.Set(true)
	lb.ExecMode.Set(true)
	baseW, _ := lb.DesiredSize()
	lb.SingleWin.Set(true)
	lb.LockedAppLabel.Set("Safari")
	lockedW, _ := lb.DesiredSize()
	if lockedW <= baseW {
		t.Fatalf("expected compact LiveBar to widen when SingleWin=true: base=%d locked=%d", baseW, lockedW)
	}
	tt := mygoui.NewTester(func() { RenderLiveBar(lb) }, float32(lockedW), liveBarCompactHeight)
	defer tt.Close()
	tt.Frame()
	if !tt.HasText("仅限 Safari") {
		t.Fatalf("expected LiveBar lock badge %q, texts=%v", "仅限 Safari", tt.Texts())
	}

	// Verify QuickSettings root renders One window only toggle and invokes callback.
	if !buildflags.DisableControlledExecution {
		qs := NewQuickSettingsState(LangEN)
		var gotLock bool
		qs.OnToggleWindowLock = func(enabled bool) { gotLock = enabled }
		qt := mygoui.NewTester(func() { RenderQuickSettings(qs) }, QuickSettingsDrawerWidth, 660)
		defer qt.Close()
		qt.Frame()
		if !qt.HasText("One window only") {
			t.Fatalf("QSRoot missing One window only toggle; texts=%v", qt.Texts())
		}
		if err := qt.Click("One window only"); err != nil {
			t.Fatalf("click One window only switch: %v", err)
		}
		qt.Frame()
		if !gotLock {
			t.Fatal("expected OnToggleWindowLock(true) after clicking switch")
		}
	}
}

func TestV0710_SelfCheck5RowsReadOnlyAcrossLocales(t *testing.T) {
	deps := SelfCheckDeps{
		Lang: LangEN,
		Perms: control.PermissionSnapshot{
			ScreenRecording: "granted",
			Microphone:      "denied",
		},
		CaptureProbe: func(context.Context) (SelfCheckCaptureProbeResult, error) {
			return SelfCheckCaptureProbeResult{WidthPx: 1440, HeightPx: 900, LatencyMS: 12.4}, nil
		},
		DisplaysFn: func(context.Context) ([]domain.DisplayInfo, error) {
			return []domain.DisplayInfo{{
				ID:             "disp-1",
				IsPrimary:      true,
				ScaleFactor:    2.0,
				LogicalBounds:  domain.Rect{Width: 1440, Height: 900},
				PhysicalBounds: domain.Rect{Width: 2880, Height: 1800},
			}}, nil
		},
		ActiveWindowFn: func(context.Context) (domain.WindowIdentity, error) {
			return domain.WindowIdentity{Title: "Finder", AppID: "com.apple.finder"}, nil
		},
		CursorPointFn:  func() (domain.Point, bool) { return domain.Point{X: 320, Y: 240}, true },
		ExecModeActive: false,
		MonitorHealthy: false,
		VoiceEnabled:   false,
	}
	rep := RunSelfCheck5(context.Background(), deps)
	if len(rep.Rows) != 5 {
		t.Fatalf("expected 5 self-check rows, got %d", len(rep.Rows))
	}
	if rep.Rows[0].Status != SelfCheckOK || !strings.Contains(rep.Rows[0].Detail, "1440x900") {
		t.Fatalf("unexpected capture row: %+v", rep.Rows[0])
	}
	if rep.Rows[3].Status != SelfCheckNeutral || !strings.Contains(rep.Rows[3].Detail, "Read-Only Mode") {
		t.Fatalf("expected honest Read-Only Mode on input row, got %+v", rep.Rows[3])
	}
	if rep.Rows[4].Status != SelfCheckNeutral || !strings.Contains(rep.Rows[4].Detail, "Text-Only Mode") {
		t.Fatalf("expected honest Text-Only Mode on mic row, got %+v", rep.Rows[4])
	}
	if !rep.AllOK {
		t.Fatalf("expected AllOK=true when no warn rows, got %+v", rep.Rows)
	}

	// Render inside QSAccess (compact) in Chinese and verify all 5 labels appear.
	depsZH := deps
	depsZH.Lang = LangZH
	repZH := RunSelfCheck5(context.Background(), depsZH)
	mygoui.TakeTurn(t)
	qs := NewQuickSettingsState(LangZH)
	qs.Page.Set(QSAccess)
	qs.SelfCheckReport.Set(&repZH)
	tt := mygoui.NewTester(func() { RenderQuickSettings(qs) }, QuickSettingsDrawerWidth, 560)
	defer tt.Close()
	tt.Frame()
	for _, want := range []string{"检测我的电脑", "屏幕采集", "显示器拓扑", "窗口焦点与无障碍", "键鼠与接管监控", "麦克风与语音", "纯文字模式"} {
		if !tt.HasText(want) {
			t.Fatalf("QSAccess missing %q; texts=%v", want, tt.Texts())
		}
	}
}

func TestV0710_MCPQuickCopyTrayCostAndOpenAITierFallback(t *testing.T) {
	// MCP snippets must match zero-secret contract and never inject --accept-execution-consent.
	for _, host := range []string{"antigravity", "claude", "cursor", "opencode"} {
		snip := mcpConfigSnippetForHost("/Applications/Dive Makeup.app/Contents/MacOS/dive-launcher", host)
		if strings.Contains(snip, "--accept-execution-consent") && !strings.Contains(snip, "_note") {
			t.Fatalf("host %s unexpectedly injected consent flag: %s", host, snip)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(snip), &parsed); err != nil {
			t.Fatalf("host %s invalid JSON: %v\n%s", host, err, snip)
		}
	}
	codexSnip := mcpConfigSnippetForHost("/usr/local/bin/dive-launcher", "codex")
	if !strings.Contains(codexSnip, "[mcp_servers.divemakeup]") {
		t.Fatalf("unexpected codex TOML snippet: %s", codexSnip)
	}

	// Render General tab MCP card & verify copy button hook.
	if !buildflags.IsStoreBuild() {
		mygoui.TakeTurn(t)
		cfg := config.DefaultConfig()
		st := NewSettingsState(mygoui.NewSignal(LangEN), cfg, false, nil)
		st.ActiveTab.Set(TabGeneral)
		st.MCPLauncherPath = "/bin/dive-launcher"
		var copied string
		st.OnCopyMCPConfig = func(snip string) error {
			copied = snip
			return nil
		}
		tt := mygoui.NewTester(func() { RenderSettings(st) }, 920, 1280)
		defer tt.Close()
		tt.Frame()
		if !tt.HasText("Antigravity (agy)") || !tt.HasText("Copy config") {
			t.Fatalf("General tab missing MCP card; texts=%v", tt.Texts())
		}
		if err := tt.Click("Copy config"); err != nil {
			t.Fatalf("click Copy config: %v", err)
		}
		tt.Frame()
		if !strings.Contains(copied, "mcpServers") || !tt.HasText("Copied to clipboard") {
			t.Fatalf("expected copied snippet & toast, got copied=%q texts=%v", copied, tt.Texts())
		}
	}

	// Verify Tray cost readout and tooltip.
	tr := telemetry.NewCostTracker()
	unknownCompact := tr.FormatCompact(v0710Label(LangZH, "cost_unknown"))
	if !strings.HasPrefix(unknownCompact, "未知") {
		t.Fatalf("expected localized unknown cost prefix, got %q", unknownCompact)
	}
	menu := BuildTrayMenuWithState(TrayState{
		Lang:               LangEN,
		AIConfigured:       true,
		SessionCostSummary: "~$0.014 · 12.0k tok",
	}, TrayCallbacks{})
	if menu == nil {
		t.Fatal("expected non-nil tray menu")
	}
	foundCost := false
	for _, it := range menu.Items() {
		if it.ID == "session_cost" && strings.Contains(it.Label, "~$0.014") {
			foundCost = true
		}
	}
	if !foundCost {
		t.Fatal("expected read-only session_cost item in tray menu")
	}

	// Verify OpenAI Priority tier + Fallback model/cooldown round-trip through SettingsState.BuildConfig.
	cfg := config.DefaultConfig()
	cfg.Provider.Active = config.ProviderOpenAI
	cfg.Provider.OpenAIServiceTier = "priority"
	cfg.Fallback.Enabled = true
	cfg.Fallback.FallbackModel = "gpt-5-mini"
	cfg.Fallback.CooldownSeconds = 30
	st := NewSettingsState(mygoui.NewSignal(LangEN), cfg, true, nil)
	built, err := st.BuildConfig()
	if err != nil {
		t.Fatalf("BuildConfig failed: %v", err)
	}
	if built.Provider.EffectiveOpenAIServiceTier() != "priority" {
		t.Fatalf("OpenAIServiceTier = %q, want priority", built.Provider.OpenAIServiceTier)
	}
	if !built.Fallback.Enabled || built.Fallback.FallbackModel != "gpt-5-mini" || built.Fallback.CooldownSeconds != 30 {
		t.Fatalf("unexpected Fallback config: %+v", built.Fallback)
	}
}

func TestV0710_SenseVoiceLocalSTTUIAndErrorMapping(t *testing.T) {
	// Preset catalog must include local_sensevoice.
	foundPreset := false
	for _, p := range config.SpeechSTTPresets() {
		if p.ID == "local_sensevoice" && p.Provider == config.SpeechSTTLocalSenseVoice {
			foundPreset = true
		}
	}
	if !foundPreset {
		t.Fatal("SpeechSTTPresets missing local_sensevoice")
	}

	// Error mapping must never leak raw error strings.
	for _, lang := range all8GateLangs {
		got := localizeLocalSTTError(lang, "local_stt_err:sha256_mismatch")
		if got == "" || strings.HasPrefix(got, "local_stt_err:") {
			t.Fatalf("unlocalized local_stt_err for %s: %q", lang, got)
		}
		httpMsg := localizeLocalSTTError(lang, "local_stt_err:http_status:404")
		if !strings.Contains(httpMsg, "404") {
			t.Fatalf("expected HTTP status code preserved for %s, got %q", lang, httpMsg)
		}
		fallback := localizeLocalSTTError(lang, "unexpected raw secret text")
		if strings.Contains(fallback, "secret") {
			t.Fatalf("error mapper leaked raw text for %s: %q", lang, fallback)
		}
	}

	// Ephemeral token stays strictly in SessionCore memory and clears on empty URL.
	core := NewSessionCore(SessionCoreOptions{})
	defer core.Close()
	tok := []byte("ephemeral-local-stt-token")
	core.SetLocalSTTRuntime("http://127.0.0.1:18999/v1", "sensevoice-small-int8", tok)
	if core.LocalSTTRuntimeURL() != "http://127.0.0.1:18999/v1" {
		t.Fatalf("LocalSTTRuntimeURL = %q", core.LocalSTTRuntimeURL())
	}
	if core.Config().Speech.STTBaseURL == "http://127.0.0.1:18999/v1" {
		t.Fatal("ephemeral local STT URL must not mutate persisted config")
	}
	core.SetLocalSTTRuntime("", "", nil)
	if core.LocalSTTRuntimeURL() != "" {
		t.Fatalf("expected cleared LocalSTTRuntimeURL, got %q", core.LocalSTTRuntimeURL())
	}

	// Render Speech pane with local_sensevoice selected and verify license disclosure + download/cancel.
	if !buildflags.IsStoreBuild() {
		mygoui.TakeTurn(t)
		cfg := config.DefaultConfig()
		cfg.Speech.STTEnabled = true
		cfg.Speech.STTProvider = config.SpeechSTTLocalSenseVoice
		cfg.Speech.STTModel = config.DefaultLocalSTTModelID
		st := NewSettingsState(mygoui.NewSignal(LangZH), cfg, false, nil)
		st.ActiveTab.Set(TabModels)
		st.ModelsSub.Set(ModelsSubSpeech)
		st.LocalSTT.LauncherConnected.Set(true)
		dlCh := make(chan string, 1)
		st.LocalSTT.OnDownload = func(_ context.Context, modelID string) (LocalSTTSnapshot, error) {
			dlCh <- modelID
			return LocalSTTSnapshot{
				Supported:         true,
				LauncherConnected: true,
				DownloadingID:     modelID,
				DownloadPercent:   42,
			}, nil
		}
		st.LocalSTT.OnCancelDownload = func(context.Context) (LocalSTTSnapshot, error) {
			return LocalSTTSnapshot{Supported: true, LauncherConnected: true}, errors.New("canceled")
		}
		tt := mygoui.NewTester(func() { RenderSettings(st) }, 960, 760)
		defer tt.Close()
		tt.Frame()
		for _, want := range []string{"SenseVoice-Small int8", "sherpa-onnx", "FunASR Model License", "下载并启用"} {
			found := false
			for _, txt := range tt.Texts() {
				if strings.Contains(txt, want) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("Speech pane missing %q; texts=%v", want, tt.Texts())
			}
		}
		if err := tt.Click("下载并启用"); err != nil {
			t.Fatalf("click 下载并启用: %v", err)
		}
		select {
		case downloadedID := <-dlCh:
			if downloadedID != config.DefaultLocalSTTModelID {
				t.Fatalf("downloadedID = %q, want %q", downloadedID, config.DefaultLocalSTTModelID)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for OnDownload callback")
		}
	}
}

type stubNonCustomProvider struct {
	mu       sync.Mutex
	name     string
	lastText string
	events   chan realtime.Event
	closed   bool
}

func newStubNonCustomProvider(name string) *stubNonCustomProvider {
	if name == "" {
		name = "openai"
	}
	return &stubNonCustomProvider{name: name, events: make(chan realtime.Event, 8)}
}

func (p *stubNonCustomProvider) Name() string { return p.name }
func (p *stubNonCustomProvider) Capabilities() realtime.ProviderCapabilities {
	return realtime.ProviderCapabilities{SupportsTextTurn: true}
}
func (p *stubNonCustomProvider) Connect(context.Context, config.SessionPolicy) error { return nil }
func (p *stubNonCustomProvider) SubmitTurn(_ context.Context, in realtime.TurnInput) error {
	p.mu.Lock()
	p.lastText = in.Text
	p.mu.Unlock()
	return nil
}
func (p *stubNonCustomProvider) CancelTurn(context.Context, uint64, uint64) error { return nil }
func (p *stubNonCustomProvider) Events() <-chan realtime.Event                    { return p.events }
func (p *stubNonCustomProvider) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.closed = true
		close(p.events)
	}
	return nil
}

func TestV0710_FallbackMockClearAndCooldownNormalize(t *testing.T) {
	cfg := config.DefaultConfig()
	if cfg.Fallback.FallbackProvider != config.ProviderMock {
		t.Fatalf("expected default FallbackProvider=mock, got %q", cfg.Fallback.FallbackProvider)
	}
	st := NewSettingsState(mygoui.NewSignal(LangEN), cfg, false, nil)
	st.V030.FallbackEnabled.Set(true)
	st.V030.FallbackModel.Set("gpt-5-mini")
	st.V030.FallbackCooldownSecs.Set("-15")

	built, err := st.BuildConfig()
	if err != nil {
		t.Fatalf("BuildConfig failed: %v", err)
	}
	if built.Fallback.FallbackProvider != "" {
		t.Fatalf("expected ProviderMock cleared to empty on fallback save, got %q", built.Fallback.FallbackProvider)
	}
	if built.Fallback.CooldownSeconds != 0 {
		t.Fatalf("expected negative cooldown clamped to 0, got %d", built.Fallback.CooldownSeconds)
	}
	if got := st.V030.FallbackCooldownSecs.Get(); got != "0" {
		t.Fatalf("expected UI cooldown signal normalized to %q, got %q", "0", got)
	}

	st.V030.FallbackCooldownSecs.Set("not-a-number")
	built2, err := st.BuildConfig()
	if err != nil {
		t.Fatalf("BuildConfig invalid cooldown failed: %v", err)
	}
	if built2.Fallback.CooldownSeconds != 0 || st.V030.FallbackCooldownSecs.Get() != "0" {
		t.Fatalf("expected invalid cooldown clamped to 0 and normalized, got cfg=%d ui=%q", built2.Fallback.CooldownSeconds, st.V030.FallbackCooldownSecs.Get())
	}
}

func TestV0710_CrossProcessExecCostFoldingAndSessionReset(t *testing.T) {
	telemetry.DefaultSessionCostTracker().Reset()
	t.Cleanup(func() { telemetry.DefaultSessionCostTracker().Reset() })

	disp := NewUIDispatcher()
	langSig := mygoui.NewSignal(LangEN)
	st := NewSettingsState(langSig, config.DefaultConfig(), false, nil)
	app := &DesktopApp{
		Dispatcher: disp,
		Settings:   st,
		Epochs:     domain.NewEpochController(),
		done:       make(chan struct{}),
		closeDone:  make(chan struct{}),
	}
	app.lastLang.Store(LangEN)

	// Fold positive deltas monotonically per JobID; duplicates & regressions must be ignored.
	app.foldExecTaskCost(uiclient.ExecTaskStatus{JobID: "job-cost-1", CostNanoUSD: 10_000_000, CostTokens: 1000, CostPricedReqs: 1})
	app.foldExecTaskCost(uiclient.ExecTaskStatus{JobID: "job-cost-1", CostNanoUSD: 10_000_000, CostTokens: 1000, CostPricedReqs: 1})
	app.foldExecTaskCost(uiclient.ExecTaskStatus{JobID: "job-cost-1", CostNanoUSD: 5_000_000, CostTokens: 500, CostPricedReqs: 0})
	app.foldExecTaskCost(uiclient.ExecTaskStatus{JobID: "job-cost-1", CostNanoUSD: 25_000_000, CostTokens: 2500, CostPricedReqs: 2, CostUnpricedReqs: 1})
	app.foldExecTaskCost(uiclient.ExecTaskStatus{JobID: "job-cost-2", CostNanoUSD: 5_000_000, CostTokens: 300, CostPricedReqs: 1})

	snap := telemetry.DefaultSessionCostTracker().Snapshot()
	if snap.TotalNanoUSD != 30_000_000 || snap.InputTokens != 2800 || snap.PricedRequests != 3 || snap.UnpricedRequests != 1 {
		t.Fatalf("unexpected folded cost snapshot: %+v", snap)
	}
	flushUIDispatcher(disp, WindowRoleSettings)
	if !strings.Contains(st.SessionCostText.Get(), "$0.03") {
		t.Fatalf("expected Settings SessionCostText updated with $0.03, got %q", st.SessionCostText.Get())
	}

	// Verify SessionCore.recordSessionCostDelta multiplies ImageFrames by 765 and resets on new sessionID.
	core := NewSessionCore(SessionCoreOptions{})
	defer core.Close()
	cfg := config.DefaultConfig()
	cfg.Provider.Active = config.ProviderOpenAI
	pol1, err := config.BuildSessionPolicy(config.SessionPolicyInput{
		Config:          cfg,
		SessionID:       "sess-a",
		Epoch:           1,
		PinnedDisplayID: "disp-main",
	})
	if err != nil {
		t.Fatalf("BuildSessionPolicy 1: %v", err)
	}
	budget1 := buildSessionBudget(pol1)
	if err := budget1.RecordMedia(0, 0, 2); err != nil {
		t.Fatalf("RecordMedia 1: %v", err)
	}
	eng1, err := tutor.NewTutorEngine(tutor.Options{
		Policy:   pol1,
		Provider: newStubNonCustomProvider("openai"),
		Epochs:   core.epochs,
		State:    core.state,
		Budget:   budget1,
		Overlay:  core.overlays,
	})
	if err != nil {
		t.Fatalf("NewTutorEngine 1: %v", err)
	}
	core.opMu.Lock()
	core.activeEngine = eng1
	core.activePolicy = &pol1
	core.opMu.Unlock()

	core.recordSessionCostDelta("sess-a")
	snapA := telemetry.DefaultSessionCostTracker().Snapshot()
	if snapA.ImageTokens != 2*765 {
		t.Fatalf("expected ImageTokens=%d for 2 frames, got %d (snap=%+v)", 2*765, snapA.ImageTokens, snapA)
	}
	if snapA.Requests != 1 || snapA.TotalNanoUSD >= 30_000_000 {
		t.Fatalf("expected tracker reset on new sessionID, got %+v", snapA)
	}

	// Switching to sess-b must reset accumulated cost back to sess-b only.
	pol2, err := config.BuildSessionPolicy(config.SessionPolicyInput{Config: cfg, SessionID: "sess-b", Epoch: 2, PinnedDisplayID: "disp-main"})
	if err != nil {
		t.Fatalf("BuildSessionPolicy 2: %v", err)
	}
	budget2 := buildSessionBudget(pol2)
	if err := budget2.RecordMedia(0, 0, 1); err != nil {
		t.Fatalf("RecordMedia 2: %v", err)
	}
	eng2, _ := tutor.NewTutorEngine(tutor.Options{
		Policy:   pol2,
		Provider: newStubNonCustomProvider("openai"),
		Epochs:   core.epochs,
		State:    core.state,
		Budget:   budget2,
		Overlay:  core.overlays,
	})
	core.opMu.Lock()
	core.activeEngine = eng2
	core.activePolicy = &pol2
	core.opMu.Unlock()
	core.recordSessionCostDelta("sess-b")
	snapB := telemetry.DefaultSessionCostTracker().Snapshot()
	if snapB.ImageTokens != 765 {
		t.Fatalf("expected reset ImageTokens=765 on sess-b, got %d (snap=%+v)", snapB.ImageTokens, snapB)
	}
}

func TestV0710_MCPLauncherPathAndNoRootNoteKeys(t *testing.T) {
	disp := NewUIDispatcher()
	st := NewSettingsState(mygoui.NewSignal(LangEN), config.DefaultConfig(), false, nil)
	app := &DesktopApp{Dispatcher: disp, Settings: st}
	app.applyLauncherLocalSTT(uiclient.LauncherState{
		LauncherExePath: "/opt/DiveMakeup/bin/dive-launcher",
	})
	flushUIDispatcher(disp, WindowRoleSettings)
	if st.MCPLauncherPath != "/opt/DiveMakeup/bin/dive-launcher" || st.MCPLauncherPathSig.Get() != "/opt/DiveMakeup/bin/dive-launcher" {
		t.Fatalf("expected MCPLauncherPath injected from LauncherState, got field=%q sig=%q", st.MCPLauncherPath, st.MCPLauncherPathSig.Get())
	}

	for _, host := range []string{"antigravity", "claude", "cursor", "opencode", "codex"} {
		snip := mcpConfigSnippetForHost("/opt/DiveMakeup/dive-launcher", host)
		prev := mcpConfigPreviewSnippetForHost("/opt/DiveMakeup/dive-launcher", host)
		if snip != prev {
			t.Fatalf("host %s preview mismatch with copied snippet:\ncopy=%q\nprev=%q", host, snip, prev)
		}
		if strings.Contains(snip, "_note") || strings.Contains(snip, "--accept-execution-consent") {
			t.Fatalf("host %s snippet contains forbidden _note or consent flag: %s", host, snip)
		}
	}
}

func TestV0710_SelfCheckMicSTTWarningAndNoRawTitle(t *testing.T) {
	rep := RunSelfCheck5(context.Background(), SelfCheckDeps{
		Lang:  LangEN,
		Perms: control.PermissionSnapshot{ScreenRecording: "granted", Microphone: "granted"},
		DisplaysFn: func(context.Context) ([]domain.DisplayInfo, error) {
			return []domain.DisplayInfo{{IsPrimary: true, LogicalBounds: domain.Rect{Width: 1280, Height: 720}}}, nil
		},
		ActiveWindowFn: func(context.Context) (domain.WindowIdentity, error) {
			return domain.WindowIdentity{Title: "TOP-SECRET-TITLE", AppID: "org.example.editor", PID: 42, Integrity: domain.IntegrityMedium}, nil
		},
		VoiceEnabled: true,
		STTReady:     false,
	})
	if rep.Rows[2].Status != SelfCheckOK || strings.Contains(rep.Rows[2].Detail, "TOP-SECRET-TITLE") || !strings.Contains(rep.Rows[2].Detail, "org.example.editor") || !strings.Contains(rep.Rows[2].Detail, "Standard") {
		t.Fatalf("unexpected row 3 (must sanitize AppID+integrity, never leak Title): %+v", rep.Rows[2])
	}
	repZH := RunSelfCheck5(context.Background(), SelfCheckDeps{
		Lang:  LangZH,
		Perms: control.PermissionSnapshot{ScreenRecording: "granted"},
		ActiveWindowFn: func(context.Context) (domain.WindowIdentity, error) {
			return domain.WindowIdentity{Title: "TOP-SECRET-TITLE", AppID: "Safari", PID: 42, Integrity: domain.IntegrityMedium}, nil
		},
	})
	if strings.Contains(repZH.Rows[2].Detail, "medium") || !strings.Contains(repZH.Rows[2].Detail, "Safari (标准)") {
		t.Fatalf("expected localized Chinese integrity tier label without English 'medium', got %+v", repZH.Rows[2])
	}
	if rep.Rows[4].Status != SelfCheckWarn || rep.Rows[4].Detail != v0710Label(LangEN, "selfcheck_mic_stt_unconfigured") {
		t.Fatalf("expected SelfCheckWarn for MicGranted && !STTReady, got %+v", rep.Rows[4])
	}
	if rep.AllOK {
		t.Fatal("expected AllOK=false when mic row warns")
	}

	// Native live audio mode stays OK when mic is granted even without standalone STT.
	repNative := RunSelfCheck5(context.Background(), SelfCheckDeps{
		Lang:            LangEN,
		Perms:           control.PermissionSnapshot{ScreenRecording: "granted", Microphone: "granted"},
		VoiceEnabled:    true,
		STTReady:        false,
		NativeAudioMode: true,
	})
	if repNative.Rows[4].Status != SelfCheckOK {
		t.Fatalf("expected SelfCheckOK when NativeAudioMode=true, got %+v", repNative.Rows[4])
	}
}

func TestV0710_WindowLockSwitchRollbackAndViewportClamp(t *testing.T) {
	disp := NewUIDispatcher()
	langSig := mygoui.NewSignal(LangEN)
	lb := NewCompactLiveBarStateWithLang(langSig, 1)
	qi := NewQuickInputStateWithLang(langSig)
	app := &DesktopApp{
		Dispatcher: disp,
		LiveBar:    lb,
		QuickInput: qi,
		Epochs:     domain.NewEpochController(),
		done:       make(chan struct{}),
		closeDone:  make(chan struct{}),
	}
	// Simulate UI switch already flipped to true by user before SetWindowLock fails with prevEnabled==false.
	qi.QuickSettings.WindowLockEnabled.Set(true)
	lb.SingleWin.Set(true)
	app.applyWindowLockState(false, "")
	flushUIDispatcher(disp, WindowRoleLiveBar)
	flushUIDispatcher(disp, WindowRoleQuickInput)
	if qi.QuickSettings.WindowLockEnabled.Get() || lb.SingleWin.Get() {
		t.Fatalf("expected forced rollback to OFF when applyWindowLockState(false) runs with prevEnabled==false: qs=%v lb=%v",
			qi.QuickSettings.WindowLockEnabled.Get(), lb.SingleWin.Get())
	}

	// Small viewport clamping (780x560 and 1280x720) must bound drawer height below work area.
	w560, h560 := clampIslandSizeToWorkArea(368, 756, domain.Rect{X: 0, Y: 0, Width: 780, Height: 560})
	if w560 != 368 || h560 > 544 {
		t.Fatalf("780x560 clamp failed: got %dx%d", w560, h560)
	}
	w720, h720 := clampIslandSizeToWorkArea(368, 756, domain.Rect{X: 0, Y: 0, Width: 1280, Height: 720})
	if w720 != 368 || h720 > 704 {
		t.Fatalf("1280x720 clamp failed: got %dx%d", w720, h720)
	}

	// Render IslandModeSettings inside a 368x560 viewport cleanly (ScrollView keeps rows reachable).
	mygoui.TakeTurn(t)
	qi.Mode.Set(IslandModeSettings)
	tt := mygoui.NewTester(func() { RenderQuickInput(qi) }, 368, 560)
	defer tt.Close()
	tt.Frame()
}

func TestV0710_PTTOnsetReleaseAndLocalSTTAtomicNonCustom(t *testing.T) {
	// Verify local STT provider wrapper binds atomic (URL, model, token) across non-custom providers
	// and stops sending old token if endpoint/token changes.
	var sawAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"hello local"}`))
	}))
	defer srv.Close()

	stub := newStubNonCustomProvider("openai")
	core := NewSessionCore(SessionCoreOptions{
		ProviderBuilder: func(config.SessionPolicy, config.SecretReader, *control.SessionBudget) (realtime.Provider, error) {
			return stub, nil
		},
	})
	defer core.Close()

	// Nil buildProv guard returns clean error instead of panicking.
	nilCore := NewSessionCore(SessionCoreOptions{})
	nilCore.buildProv = nil
	cfg := config.DefaultConfig()
	cfg.Provider.Active = config.ProviderOpenAI
	cfg.Speech.STTEnabled = true
	cfg.Speech.STTProvider = config.SpeechSTTLocalSenseVoice
	cfg.Speech.STTModel = config.DefaultLocalSTTModelID
	pol, err := config.BuildSessionPolicy(config.SessionPolicyInput{Config: cfg, SessionID: "s-nil", Epoch: 1, PinnedDisplayID: "disp-main"})
	if err != nil {
		t.Fatalf("BuildSessionPolicy: %v", err)
	}
	if _, err := nilCore.buildProviderForPolicy(pol, nil, nil); err == nil {
		t.Fatal("expected clean error for nil buildProv")
	}
	nilCore.Close()

	core.SetLocalSTTRuntime(srv.URL+"/v1", config.DefaultLocalSTTModelID, []byte("tok-v1"))
	prov, err := core.buildProviderForPolicy(pol, nil, nil)
	if err != nil {
		t.Fatalf("buildProviderForPolicy non-custom: %v", err)
	}
	defer prov.Close()
	if err := prov.SubmitTurn(context.Background(), realtime.TurnInput{
		SessionID:  "s-1",
		Epoch:      1,
		TurnID:     "t-1",
		AudioPCM16: [][]byte{make([]byte, 320)},
	}); err != nil {
		t.Fatalf("SubmitTurn via localSTT wrapper: %v", err)
	}
	if got, _ := sawAuth.Load().(string); got != "Bearer tok-v1" {
		t.Fatalf("Authorization = %q, want %q", got, "Bearer tok-v1")
	}
	stub.mu.Lock()
	gotTxt := stub.lastText
	stub.mu.Unlock()
	if gotTxt != "hello local" {
		t.Fatalf("inner provider received text %q, want %q", gotTxt, "hello local")
	}

	// Token rotation must prevent old wrapper from sending either old or new token.
	core.SetLocalSTTRuntime(srv.URL+"/v1", config.DefaultLocalSTTModelID, []byte("tok-v2"))
	if err := prov.SubmitTurn(context.Background(), realtime.TurnInput{
		SessionID:  "s-1",
		Epoch:      1,
		TurnID:     "t-2",
		AudioPCM16: [][]byte{make([]byte, 320)},
	}); err == nil {
		t.Fatal("expected SubmitTurn to fail closed after local STT token rotation")
	}

	// PTT onset release restores ducked audio to 1.0.
	var lastDuck atomic.Int32
	lastDuck.Store(100)
	var coreRef *SessionCore
	app := &DesktopApp{
		Epochs:    domain.NewEpochController(),
		done:      make(chan struct{}),
		closeDone: make(chan struct{}),
	}
	core2 := NewSessionCore(SessionCoreOptions{
		Callbacks: SessionCoreCallbacks{
			OnAudioDuck: func(_ bool, gain float32) {
				lastDuck.Store(int32(math.Round(float64(gain * 100))))
			},
		},
	})
	defer core2.Close()
	coreRef = core2
	app.Core = coreRef
	polDuck, err := config.BuildSessionPolicy(config.SessionPolicyInput{Config: config.DefaultConfig(), SessionID: "s-duck", Epoch: 1, PinnedDisplayID: "disp-main"})
	if err != nil {
		t.Fatalf("BuildSessionPolicy duck: %v", err)
	}
	engDuck, err := tutor.NewTutorEngine(tutor.Options{
		Policy:   polDuck,
		Provider: newStubNonCustomProvider("mock"),
		Epochs:   core2.epochs,
		State:    core2.state,
		Overlay:  core2.overlays,
		Callbacks: tutor.Callbacks{
			OnAudioDuck: func(_ bool, gain float32) {
				lastDuck.Store(int32(math.Round(float64(gain * 100))))
			},
		},
	})
	if err != nil {
		t.Fatalf("NewTutorEngine duck: %v", err)
	}
	core2.opMu.Lock()
	core2.activeEngine = engDuck
	core2.activePolicy = &polDuck
	core2.opMu.Unlock()
	engDuck.BeginPendingAction("s-duck", engDuck.CurrentEpoch(), "act-1")
	tok := core2.HandleSpeechOnset()
	if tok == 0 || !core2.IsOnsetLocked() {
		t.Fatalf("expected onset locked after HandleSpeechOnset, tok=%d locked=%v", tok, core2.IsOnsetLocked())
	}
	app.recordPTTOnset(PTTSourceQuickInput, tok)
	app.releasePTTOnset(PTTSourceQuickInput)
	deadline := time.Now().Add(2 * time.Second)
	for (core2.IsOnsetLocked() || lastDuck.Load() != 100) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if core2.IsOnsetLocked() {
		t.Fatal("expected IsOnsetLocked=false after releasePTTOnset")
	}
	if got := lastDuck.Load(); got != 100 {
		t.Fatalf("expected audio gain restored to 1.00 (100), got %d", got)
	}
}

func TestV0710_PausedClarifyNoHonestFailureAndCancelResolves(t *testing.T) {
	var notices []string
	var nMu sync.Mutex
	stub := &stubExecTaskClient{}
	app, disp, _, _ := newV078SkydiveTestApp(t, stub)
	app.setExecMode(true, "")
	pol, err := config.BuildSessionPolicy(config.SessionPolicyInput{Config: config.DefaultConfig(), SessionID: "s-paused", Epoch: app.Epochs.Current(), PinnedDisplayID: "disp-main"})
	if err != nil {
		t.Fatalf("BuildSessionPolicy paused: %v", err)
	}
	eng, err := tutor.NewTutorEngine(tutor.Options{
		Policy:   pol,
		Provider: newStubNonCustomProvider("mock"),
		Epochs:   app.Core.epochs,
		State:    app.Core.state,
		Overlay:  app.Core.overlays,
		Callbacks: tutor.Callbacks{
			OnHonestActionNotice: func(n string) {
				nMu.Lock()
				notices = append(notices, n)
				nMu.Unlock()
			},
		},
	})
	if err != nil {
		t.Fatalf("NewTutorEngine: %v", err)
	}
	app.Core.opMu.Lock()
	app.Core.activeEngine = eng
	app.Core.activePolicy = &pol
	app.Core.opMu.Unlock()

	// "paused" with ClarifyQuestion must emit the question, NOT voice_honest_action_failed.
	app.Core.BeginPendingAction("job-pause")
	app.execTaskMu.Lock()
	app.execTaskGen = 10
	app.execTaskJobID = "job-pause"
	app.execTaskMu.Unlock()
	app.applyExecTaskStatusForGen(10, uiclient.ExecTaskStatus{
		JobID:           "job-pause",
		State:           "paused",
		ClarifyQuestion: "Which browser tab?",
	})
	flushUIDispatcher(disp, WindowRoleQuickInput)
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		nMu.Lock()
		gotLen := len(notices)
		nMu.Unlock()
		if gotLen > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	nMu.Lock()
	gotNotices := append([]string(nil), notices...)
	nMu.Unlock()
	if len(gotNotices) == 0 || strings.Contains(gotNotices[0], "Action did not complete") || !strings.Contains(gotNotices[0], "Which browser tab?") {
		t.Fatalf("expected clarifying question notice instead of honest failure, got %v", gotNotices)
	}

	// Mid-flight voice revision steers the active job and preserves verified step summaries.
	app.execTaskMu.Lock()
	app.execTaskGen = 11
	app.execTaskJobID = "job-orig"
	app.execTaskLastPrompt = "Open Settings"
	app.execTaskStepSummaries = []string{"Clicked gear icon"}
	app.execTaskMu.Unlock()
	app.handleUserTranscript(1, "turn-rev", "wait, click Display instead")
	deadline = time.Now().Add(2 * time.Second)
	var gotMerged string
	var gotJob string
	var runCount int
	for time.Now().Before(deadline) {
		stub.mu.Lock()
		if len(stub.steerPrompts) > 0 {
			gotMerged = stub.steerPrompts[0]
			gotJob = stub.steerJobs[0]
		}
		runCount = len(stub.runPrompts)
		stub.mu.Unlock()
		if gotMerged != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if gotMerged == "" {
		t.Fatal("timed out waiting for active voice goal to be steered")
	}
	if gotJob != "job-orig" {
		t.Fatalf("voice revision steered job %q, want job-orig", gotJob)
	}
	if runCount != 0 {
		t.Fatalf("voice revision started a replacement task: %d", runCount)
	}
	if !strings.Contains(gotMerged, "Open Settings") || !strings.Contains(gotMerged, "Display") || !strings.Contains(gotMerged, "Clicked gear icon") {
		t.Fatalf("expected merged revised goal preserving original goal & step summary, got %q", gotMerged)
	}
}
