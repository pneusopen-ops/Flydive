package classic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/web-casa/divemakeup/internal/decision"
	"github.com/web-casa/divemakeup/internal/decision/grounding"
	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/ports"
	"github.com/web-casa/divemakeup/internal/telemetry"
)

const (
	defaultMaxSteps               = 12
	defaultMaxConsecutiveRefusals = 3
	maxAllowedRefusalLimit        = 5
	defaultUnchangedScreenLimit   = 2
	maxAllowedUnchangedLimit      = 5
	unchangedBucketDeltaThreshold = 8
	defaultInterStepSettleDelay   = 30 * time.Millisecond
	defaultPostScrollSettleDelay  = 100 * time.Millisecond
	postScrollMotionGuardWindow   = 1500 * time.Millisecond
	postScrollMotionGuardTimeout  = 120 * time.Millisecond
	postScrollMotionGuardInterval = 25 * time.Millisecond
	highMotionMeanBucketDelta     = 18
	highMotionMaxBucketDelta      = 36
	maxPlannerAXElements          = 40
	maxSchemaRepairRetries        = 2
	outcomeSubmittedNoVisualDelta = "submitted_no_visual_delta"
	sameActionAdvisoryText        = "Exact previous action produced zero screen change; DO NOT repeat the same click/scroll/key — try open_url/open_app, a different control, or ask clarify_question"
)

var (
	// ErrCheckpointAmbiguousPending fails closed when resuming a checkpoint containing
	// any unverified submitted, pending, or unknown action step (Codex P0-3).
	ErrCheckpointAmbiguousPending = errors.New("classic: cannot resume checkpoint with pending, submitted-unverified, or unknown steps (fail-closed)")

	errEpochRevokedDuringCapture = errors.New("classic: execution epoch revoked during post-scroll settle guard")
)

// RunStatus classifies the terminal or paused state of a Classic Engine execution run.
type RunStatus string

const (
	RunCompleted                 RunStatus = "completed"
	RunPausedApproval            RunStatus = "paused_approval"
	RunPausedClarification       RunStatus = "paused_clarification"
	RunPausedConsecutiveRefusals RunStatus = "paused_consecutive_refusals"
	RunPausedUnchangedScreen     RunStatus = "paused_unchanged_screen"
	RunPausedUnverified          RunStatus = "paused_unverified"
	RunPausedMaxSteps            RunStatus = "paused_max_steps"
	RunPausedUnknown             RunStatus = "paused_unknown"
	RunPausedPrivacy             RunStatus = "paused_privacy_or_exclusion"
	RunPausedRejected            RunStatus = "paused_rejected"
	RunStoppedEpoch              RunStatus = "stopped_epoch"
	RunFailed                    RunStatus = "failed"
)

// CheckpointState captures a serializable, fail-closed execution checkpoint.
// ResumeFromCheckpoint refuses to resume whenever HasAmbiguousPending is true or any
// transcript step is unverified-submitted, pending, or unknown (Codex P0-3).
type CheckpointState struct {
	TaskID                 string           `json:"task_id"`
	Prompt                 string           `json:"prompt"`
	NextSeq                int              `json:"next_seq"`
	Transcript             []StepTranscript `json:"transcript"`
	HasAmbiguousPending    bool             `json:"has_ambiguous_pending"`
	SafeToResume           bool             `json:"safe_to_resume"`
	ConsecutiveUnchanged   int              `json:"consecutive_unchanged,omitempty"`
	SameActionUnchanged    int              `json:"same_action_unchanged,omitempty"`
	LastUnchangedActionKey string           `json:"last_unchanged_action_key,omitempty"`
	AntiRepeatAdvisory     string           `json:"anti_repeat_advisory,omitempty"`
	LastOpenedBrowser      string           `json:"last_opened_browser,omitempty"`
}

// ValidateForResume fails closed if checkpoint metadata is invalid, NextSeq regresses below
// any recorded step Seq, or any step has unknown/corrupt/unverified OS state (Codex P0-3, Pi Shard 2 P1-3).
func (c CheckpointState) ValidateForResume() error {
	if strings.TrimSpace(c.TaskID) == "" || strings.TrimSpace(c.Prompt) == "" || c.NextSeq < 1 {
		return errors.New("classic: invalid checkpoint metadata")
	}
	if c.HasAmbiguousPending || !c.SafeToResume {
		return ErrCheckpointAmbiguousPending
	}
	if c.ConsecutiveUnchanged < 0 || c.SameActionUnchanged < 0 {
		return ErrCheckpointAmbiguousPending
	}
	maxSeq := 0
	for _, st := range c.Transcript {
		if st.Seq <= 0 || st.Seq <= maxSeq {
			return ErrCheckpointAmbiguousPending
		}
		maxSeq = st.Seq
		switch st.Outcome {
		case "verified":
			if !st.Verified {
				return ErrCheckpointAmbiguousPending
			}
		case "submitted":
			if !st.Verified {
				return ErrCheckpointAmbiguousPending
			}
		case outcomeSubmittedNoVisualDelta:
			// Completed Broker dispatch cleanly with valid post-action observation and zero visual delta;
			// never allow forged Verified=true or non-click ActionKind on a no-delta step.
			if st.Verified || !isDiscretePointerClick(domain.ActionKind(st.ActionKind)) {
				return ErrCheckpointAmbiguousPending
			}
		case "rejected", "failed":
			// Safely unexecuted or definitively failed prior steps are non-ambiguous.
		default:
			// Fail closed on "unknown", "not_started", empty, or unrecognized/corrupt outcome values!
			return ErrCheckpointAmbiguousPending
		}
	}
	if maxSeq > 0 && c.NextSeq <= maxSeq {
		return ErrCheckpointAmbiguousPending
	}
	if len(c.Transcript) > 0 && c.Transcript[len(c.Transcript)-1].Outcome == outcomeSubmittedNoVisualDelta {
		if c.ConsecutiveUnchanged < 1 || strings.TrimSpace(c.LastUnchangedActionKey) == "" {
			return ErrCheckpointAmbiguousPending
		}
	}
	if strings.TrimSpace(c.LastOpenedBrowser) != "" {
		if _, err := domain.ValidateOpenURLBrowserTarget(c.LastOpenedBrowser, runtime.GOOS); err != nil {
			return fmt.Errorf("classic: invalid checkpoint last_opened_browser: %w", err)
		}
	}
	return nil
}

// PendingStepIntent is persisted BEFORE calling ActionProposer.Propose (Codex P0-2).
type PendingStepIntent struct {
	TaskID     string
	Seq        int
	ActionID   string
	Epoch      uint64
	ActionKind string
	Summary    string
}

// StepPersistence records step intents and post-dispatch verification status without coupling
// internal/engine/classic to internal/store or internal/broker (Codex P0-2 & P1-6).
type StepPersistence interface {
	RecordPendingStep(ctx context.Context, intent PendingStepIntent) error
	FinalizeStep(ctx context.Context, taskID, actionID string, outcome domain.Outcome, verified bool, latencyMS float64) error
}

// PostVerifier evaluates whether a freshly captured post-action observation confirms the intended
// effect of an OutcomeSubmitted OS action (Codex P0-2 & P1-1).
type PostVerifier func(ctx context.Context, before, after domain.ObservationSnapshot, act domain.Action) (verified bool, detail string)

// PostVerifyResult carries structured post-action verification outcome, optional async-resampled
// observation snapshot, and whether a single non-high-risk discrete pointer click may take the
// checkpoint-safe soft-unchanged recovery turn.
type PostVerifyResult struct {
	OK             bool
	SoftUnchanged  bool
	Detail         string
	LatestSnapshot *domain.ObservationSnapshot
}

// PostVerifierEx extends PostVerifier with structured async-resample snapshot return and
// soft-unchanged recovery signaling. When non-nil, PostVerifierEx takes precedence over PostVerifier.
type PostVerifierEx func(ctx context.Context, before, after domain.ObservationSnapshot, act domain.Action) PostVerifyResult

// Config configures a pure-Go Classic discrete observe->plan->propose->verify engine.
type Config struct {
	SessionID              string
	PrincipalID            string
	PrincipalRole          domain.PrincipalRole
	ShareMode              domain.ShareMode
	AuthorizedDisplayIDs   []string
	StartSeq               int // Optional starting logical step sequence (default 1; advances on explicit resume).
	MaxSteps               int
	MaxConsecutiveRefusals int // Circuit breaker for consecutive unsubmitted planner refusals (default 3, max 5).
	UnchangedScreenLimit   int // Pause after N consecutive verified steps with unchanged interior screen (default 2, max 5).
	Observer               ports.Observer
	Proposer               ports.ActionProposer
	Planner                Planner
	Decider                decision.Engine
	Steps                  StepPersistence
	PostVerifier           PostVerifier
	PostVerifierEx         PostVerifierEx
	ExclusionHealthy       func() bool
	Epochs                 *domain.EpochController
	EpochCheck             func(expectedEpoch uint64) bool // Optional remote broker epoch check (Codex P1-7).
	Clocks                 *telemetry.SixClockTracker
	GroundingMode          string
	VLMGrounder            grounding.VLMResolver
	AXElementsFn           func(ctx context.Context, pid int) []grounding.Element
	AXSnapshotFn           func(ctx context.Context, pid int) (elements []grounding.Element, truncated bool) // Preferred over AXElementsFn so Truncated propagates fail-closed (Pi Shard 2 P1-1).
	MaxImagesPerTask       int                                                                               // Optional per-task ceiling on screenshots passed to Planner (0 = unrestricted/planner-controlled).
	MaxImageBytesPerTask   int64                                                                             // Optional per-task byte ceiling on screenshots passed to Planner (0 = unrestricted/planner-controlled).
	InterStepSettleDelay   time.Duration                                                                     // Default 30ms between micro-batch sub-actions after click/hotkey/focus_window/open_app/open_url; negative disables delay.
	PostScrollSettleDelay  time.Duration                                                                     // Default 100ms after ActionScroll before next capture; negative disables delay.
	AllowSensitiveTargets  bool                                                                              // Allows observing/driving sensitive/secure-input targets in unattended full_auto VM mode (lockscreens remain blocked).
	WaitApproval           func(ctx context.Context, actionID string, expectedEpoch uint64) (domain.ActionResult, error)
	OnProgress             func(stage string, step int, detail string)
}

// RunResult summarizes a completed or safely paused Classic Engine run.
type RunResult struct {
	TaskID          string
	Status          RunStatus
	StepsRun        int
	Summary         string
	ClarifyQuestion string
	ChallengeID     string
	Detail          string
	Transcript      []StepTranscript
	Checkpoint      CheckpointState
}

// Engine executes bounded discrete Computer Use loops strictly through SafetyBroker's
// ports.ActionProposer interface — NEVER holding direct OS input handles or SQLite handles.
type Engine struct {
	cfg            Config
	steerMu        sync.Mutex
	activePrompt   string
	promptRevision uint64
	completedSteps []StepTranscript
}

// Steer updates the active goal mid-flight while preserving the list of already verified steps.
// Empty or whitespace-only instructions are ignored.
func (e *Engine) Steer(revisedInstruction string) {
	if e == nil {
		return
	}
	clean := strings.TrimSpace(revisedInstruction)
	if clean == "" {
		return
	}
	e.steerMu.Lock()
	if e.activePrompt != clean {
		e.activePrompt = clean
		e.promptRevision++
	}
	e.steerMu.Unlock()
}

// ActivePrompt returns the current active task goal (reflecting any mid-flight Steer update).
func (e *Engine) ActivePrompt() string {
	prompt, _ := e.ActivePromptSnapshot()
	return prompt
}

// ActivePromptSnapshot returns the active goal and monotonic revision under one lock.
func (e *Engine) ActivePromptSnapshot() (string, uint64) {
	if e == nil {
		return "", 0
	}
	e.steerMu.Lock()
	defer e.steerMu.Unlock()
	return e.activePrompt, e.promptRevision
}

func (e *Engine) activePromptRevision() uint64 {
	_, revision := e.ActivePromptSnapshot()
	return revision
}

// CompletedStepsSummary returns a snapshot of all already verified steps preserved across steering.
func (e *Engine) CompletedStepsSummary() []StepTranscript {
	if e == nil {
		return nil
	}
	e.steerMu.Lock()
	defer e.steerMu.Unlock()
	return slices.Clone(e.completedSteps)
}

func (e *Engine) initSteerState(prompt string, priorTranscript []StepTranscript) {
	var verified []StepTranscript
	for _, st := range priorTranscript {
		if st.Verified || st.Outcome == "verified" {
			verified = append(verified, st)
		}
	}
	e.steerMu.Lock()
	if e.promptRevision == 0 || strings.TrimSpace(e.activePrompt) == "" {
		e.activePrompt = strings.TrimSpace(prompt)
		e.promptRevision = 0
	}
	e.completedSteps = verified
	e.steerMu.Unlock()
}

func (e *Engine) recordVerifiedStep(st StepTranscript) {
	e.steerMu.Lock()
	e.completedSteps = append(e.completedSteps, st)
	e.steerMu.Unlock()
}

// NewEngine validates required components and creates a fail-closed Classic Engine.
func NewEngine(cfg Config) (*Engine, error) {
	if strings.TrimSpace(cfg.SessionID) == "" {
		return nil, errors.New("classic: SessionID is required")
	}
	if cfg.Observer == nil {
		return nil, errors.New("classic: Observer is required")
	}
	if cfg.Proposer == nil {
		return nil, errors.New("classic: ActionProposer is required")
	}
	if cfg.Planner == nil {
		return nil, errors.New("classic: Planner is required")
	}
	if cfg.Decider == nil {
		cfg.Decider = decision.NewLocalDecider()
	}
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = defaultMaxSteps
	}
	if cfg.MaxConsecutiveRefusals <= 0 {
		cfg.MaxConsecutiveRefusals = defaultMaxConsecutiveRefusals
	}
	if cfg.MaxConsecutiveRefusals > maxAllowedRefusalLimit {
		cfg.MaxConsecutiveRefusals = maxAllowedRefusalLimit
	}
	if cfg.UnchangedScreenLimit <= 0 {
		cfg.UnchangedScreenLimit = defaultUnchangedScreenLimit
	}
	if cfg.UnchangedScreenLimit > maxAllowedUnchangedLimit {
		cfg.UnchangedScreenLimit = maxAllowedUnchangedLimit
	}
	if cfg.StartSeq <= 0 {
		cfg.StartSeq = 1
	}
	if cfg.InterStepSettleDelay == 0 {
		cfg.InterStepSettleDelay = defaultInterStepSettleDelay
	} else if cfg.InterStepSettleDelay < 0 {
		cfg.InterStepSettleDelay = 0
	}
	if cfg.PostScrollSettleDelay == 0 {
		cfg.PostScrollSettleDelay = defaultPostScrollSettleDelay
	} else if cfg.PostScrollSettleDelay < 0 {
		cfg.PostScrollSettleDelay = 0
	}
	if cfg.PrincipalRole == "" {
		cfg.PrincipalRole = domain.RoleRuntime
	}
	return &Engine{cfg: cfg}, nil
}

func (e *Engine) emitProgress(stage string, step int, detail string) {
	if e.cfg.OnProgress != nil {
		e.cfg.OnProgress(stage, step, sanitizePlannerText(detail))
	}
}

func (e *Engine) currentEpoch(fallback uint64) uint64 {
	if e.cfg.Epochs != nil {
		return e.cfg.Epochs.Current()
	}
	return fallback
}

func (e *Engine) epochValid(epoch uint64) bool {
	if e.cfg.Epochs != nil && !e.cfg.Epochs.IsValid(epoch) {
		return false
	}
	if e.cfg.EpochCheck != nil && !e.cfg.EpochCheck(epoch) {
		return false
	}
	return true
}

func (e *Engine) captureSafeObservation(ctx context.Context, epoch uint64) (domain.ObservationSnapshot, error) {
	// Codex P1-4 & P1-7: refuse capture/upload whenever ShareMode is disabled, display scope is empty
	// for pinned modes, or capture-side self-exclusion health is unverified.
	if e.cfg.ShareMode == domain.ShareDisabled {
		return domain.ObservationSnapshot{}, errors.New("classic: screen sharing disabled (fail-closed)")
	}
	if (e.cfg.ShareMode == domain.SharePinnedDisplay || e.cfg.ShareMode == domain.ShareExplicitDisplays) &&
		len(e.cfg.AuthorizedDisplayIDs) == 0 {
		return domain.ObservationSnapshot{}, errors.New("classic: authorized display IDs required for pinned/explicit share mode")
	}
	if e.cfg.ExclusionHealthy != nil && !e.cfg.ExclusionHealthy() {
		return domain.ObservationSnapshot{}, errors.New("classic: capture self-exclusion unverified (fail-closed)")
	}

	snap, err := e.cfg.Observer.Capture(ctx, ports.CaptureRequest{
		SessionID:            e.cfg.SessionID,
		Epoch:                epoch,
		ShareMode:            e.cfg.ShareMode,
		AuthorizedDisplayIDs: e.cfg.AuthorizedDisplayIDs,
	})
	if err != nil {
		return domain.ObservationSnapshot{}, err
	}
	// Re-check ExclusionHealthy after capture in case Capture updated the live exclusion state machine (ZCode P1-2).
	if e.cfg.ExclusionHealthy != nil && !e.cfg.ExclusionHealthy() {
		return domain.ObservationSnapshot{}, errors.New("classic: capture self-exclusion degraded during frame capture (fail-closed)")
	}
	// Never transmit self-polluted, secure-input, sensitive-app, or elevated/unknown UIPI observations to models.
	if snap.SelfPolluted {
		return domain.ObservationSnapshot{}, errors.New("classic: self-polluted capture frame blocked from model upload")
	}
	if domain.IsOSLockscreenWindow(snap.ActiveWindow) ||
		(!e.cfg.AllowSensitiveTargets && (snap.ActiveWindow.IsSecureInput || snap.ActiveWindow.SensitiveApp)) {
		return domain.ObservationSnapshot{}, errors.New("classic: sensitive app or secure input blocked from model upload " + formatSanitizedSurfaceDiag(snap.ActiveWindow))
	}
	if snap.ActiveWindow.Integrity == domain.IntegrityUnknown || snap.ActiveWindow.Integrity >= domain.IntegrityHigh {
		return domain.ObservationSnapshot{}, errors.New("classic: unknown or elevated UIPI target blocked from model upload " + formatSanitizedSurfaceDiag(snap.ActiveWindow))
	}
	return snap, nil
}

func sanitizeSurfaceDiagField(raw string, maxChars int) string {
	var b strings.Builder
	b.Grow(min(len(raw), maxChars))
	n := 0
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if n >= maxChars {
			break
		}
		b.WriteRune(r)
		n++
	}
	s := strings.TrimSpace(b.String())
	if s == "" {
		return "-"
	}
	return s
}

func formatSanitizedSurfaceDiag(win domain.WindowIdentity) string {
	return fmt.Sprintf("(os=%s app=%s window=%s pid=%d integrity=%d)",
		runtime.GOOS,
		sanitizeSurfaceDiagField(win.AppID, 48),
		sanitizeSurfaceDiagField(win.WindowID, 48),
		win.PID,
		int(win.Integrity),
	)
}

type resumeAntiRepeatState struct {
	consecutiveUnchanged   int
	sameActionUnchanged    int
	lastUnchangedActionKey string
	antiRepeatAdvisory     string
	lastOpenedBrowser      string
}

// Run executes up to cfg.MaxSteps bounded iterations for taskID starting at startEpoch.
// It NEVER auto-retries OutcomeSubmitted (without fresh verification), OutcomeUnknown,
// ApprovalRequired, persistence failures, or epoch revocations (Codex P0-2, P0-3, P1-2, P2-3).
func (e *Engine) Run(ctx context.Context, taskID, prompt string, startEpoch uint64) (RunResult, error) {
	return e.runInternal(ctx, taskID, prompt, startEpoch, e.cfg.StartSeq, nil, nil)
}

// ResumeFromCheckpoint validates cp fail-closed before resuming from cp.NextSeq with prior transcript.
// Any checkpoint with pending, submitted-unverified, or unknown steps is rejected with ErrCheckpointAmbiguousPending.
func (e *Engine) ResumeFromCheckpoint(ctx context.Context, cp CheckpointState, startEpoch uint64) (RunResult, error) {
	if err := cp.ValidateForResume(); err != nil {
		return RunResult{
			TaskID:     cp.TaskID,
			Status:     RunPausedUnknown,
			Detail:     err.Error(),
			Transcript: slices.Clone(cp.Transcript),
			Checkpoint: cp,
		}, err
	}
	rs := &resumeAntiRepeatState{
		consecutiveUnchanged:   cp.ConsecutiveUnchanged,
		sameActionUnchanged:    cp.SameActionUnchanged,
		lastUnchangedActionKey: cp.LastUnchangedActionKey,
		antiRepeatAdvisory:     cp.AntiRepeatAdvisory,
		lastOpenedBrowser:      cp.LastOpenedBrowser,
	}
	return e.runInternal(ctx, cp.TaskID, cp.Prompt, startEpoch, cp.NextSeq, cp.Transcript, rs)
}

func (e *Engine) runInternal(
	ctx context.Context,
	taskID, prompt string,
	startEpoch uint64,
	startSeq int,
	priorTranscript []StepTranscript,
	resumeState *resumeAntiRepeatState,
) (RunResult, error) {
	if strings.TrimSpace(taskID) == "" || strings.TrimSpace(prompt) == "" {
		return RunResult{TaskID: taskID, Status: RunFailed}, errors.New("classic: taskID and prompt are required")
	}
	if startEpoch == 0 {
		startEpoch = e.currentEpoch(1)
	}
	if startSeq <= 0 {
		startSeq = 1
	}
	res := RunResult{
		TaskID:     taskID,
		Transcript: slices.Clone(priorTranscript),
	}
	e.initSteerState(prompt, priorTranscript)
	lastPromptSeen, _ := e.ActivePromptSnapshot()

	consecutiveRefusals := 0
	consecutiveUnchanged := 0
	sameActionUnchanged := 0
	lastUnchangedActionKey := ""
	advisoryHint := ""
	softUnchangedAntiRepeatActive := false
	lastOpenedBrowser := ""
	if resumeState != nil {
		consecutiveUnchanged = resumeState.consecutiveUnchanged
		sameActionUnchanged = resumeState.sameActionUnchanged
		lastUnchangedActionKey = resumeState.lastUnchangedActionKey
		advisoryHint = resumeState.antiRepeatAdvisory
		if strings.TrimSpace(resumeState.lastOpenedBrowser) != "" {
			if b, err := domain.ValidateOpenURLBrowserTarget(resumeState.lastOpenedBrowser, runtime.GOOS); err == nil {
				lastOpenedBrowser = b
			}
		}
		if consecutiveUnchanged > 0 && strings.TrimSpace(lastUnchangedActionKey) != "" &&
			((len(priorTranscript) > 0 && priorTranscript[len(priorTranscript)-1].Outcome == outcomeSubmittedNoVisualDelta) ||
				strings.TrimSpace(advisoryHint) != "") {
			softUnchangedAntiRepeatActive = true
		}
	}

	commitOpenedBrowser := func(act domain.Action, explicitBrowser string) {
		switch act.Kind {
		case domain.ActionOpenApp:
			if b, err := domain.ValidateOpenURLBrowserTarget(act.Text, runtime.GOOS); err == nil {
				lastOpenedBrowser = b
			}
		case domain.ActionOpenURL:
			if explicitBrowser != "" {
				lastOpenedBrowser = explicitBrowser
			}
		}
	}

	nextSeq := startSeq
	buildCheckpoint := func(ambiguous bool, safe bool) CheckpointState {
		curPrompt := e.ActivePrompt()
		if curPrompt == "" {
			curPrompt = prompt
		}
		return CheckpointState{
			TaskID:                 taskID,
			Prompt:                 curPrompt,
			NextSeq:                nextSeq,
			Transcript:             slices.Clone(res.Transcript),
			HasAmbiguousPending:    ambiguous,
			SafeToResume:           safe && !ambiguous,
			ConsecutiveUnchanged:   consecutiveUnchanged,
			SameActionUnchanged:    sameActionUnchanged,
			LastUnchangedActionKey: lastUnchangedActionKey,
			AntiRepeatAdvisory:     advisoryHint,
			LastOpenedBrowser:      lastOpenedBrowser,
		}
	}

	// Zero-LLM desktop micro-command fast-path on fresh task start.
	if len(priorTranscript) == 0 && startSeq == 1 {
		microPrompt := e.ActivePrompt()
		if microPrompt == "" {
			microPrompt = prompt
		}
		if microAct, doneSummary, ok := MatchDesktopMicroCommand(microPrompt, runtime.GOOS); ok {
			return e.runMicroCommandFastPath(ctx, taskID, startEpoch, startSeq, microAct, doneSummary, &res, &nextSeq, buildCheckpoint, commitOpenedBrowser)
		}
	}

	type verifiedScreenBaseline struct {
		digest      screenPerceptualDigest
		windowID    string
		windowTitle string
		actionKey   string
	}
	var pendingVerifiedBefore *verifiedScreenBaseline
	evaluateUnchanged := func(prevBaseline verifiedScreenBaseline, curObs domain.ObservationSnapshot) (shouldPause bool, detail string) {
		sameWindow := curObs.ActiveWindow.WindowID == prevBaseline.windowID &&
			curObs.ActiveWindow.Title == prevBaseline.windowTitle
		if len(curObs.EncodedJPEG) == 0 {
			consecutiveUnchanged = 0
			sameActionUnchanged = 0
			lastUnchangedActionKey = ""
			advisoryHint = ""
			softUnchangedAntiRepeatActive = false
			return false, ""
		}
		curDigest := computeInteriorPerceptualDigest(curObs.EncodedJPEG)
		if !(sameWindow && curDigest.unchangedFrom(prevBaseline.digest)) {
			consecutiveUnchanged = 0
			sameActionUnchanged = 0
			lastUnchangedActionKey = ""
			advisoryHint = ""
			softUnchangedAntiRepeatActive = false
			return false, ""
		}
		consecutiveUnchanged++
		if prevBaseline.actionKey != "" && lastUnchangedActionKey == prevBaseline.actionKey {
			sameActionUnchanged++
			if sameActionUnchanged >= 2 {
				return true, fmt.Sprintf("exact same action produced zero screen change across %d repeats", sameActionUnchanged)
			}
			advisoryHint = sameActionAdvisoryText
		} else {
			sameActionUnchanged = 0
			lastUnchangedActionKey = prevBaseline.actionKey
			advisoryHint = "Interior screen appeared visually unchanged after the previous verified step; choose a different target, verify focus, or ask the user for clarification."
		}
		if consecutiveUnchanged >= e.cfg.UnchangedScreenLimit {
			return true, fmt.Sprintf("interior screen unchanged across %d consecutive verified steps", consecutiveUnchanged)
		}
		return false, ""
	}
	plannerImagesSent := 0
	var plannerImageBytesSent int64
	type pendingInspectState struct {
		jpeg        []byte
		transform   grounding.ZoomTransform
		windowID    string
		displayRev  uint64
		targetRev   uint64
		frameDigest screenPerceptualDigest
	}
	var pendingInspect *pendingInspectState
	var lastScrollOrHighMotionAt time.Time
	var lastObservedDigest *screenPerceptualDigest

	// Track logical action sequence independently from unsubmitted planner refusals so refusals
	// neither create actionID gaps nor inflate StepsRun (Pi Shard 2 P2-6).
	seq := startSeq
	maxLoopTurns := e.cfg.MaxSteps + e.cfg.MaxConsecutiveRefusals
taskLoop:
	for turn := 0; turn < maxLoopTurns && res.StepsRun < e.cfg.MaxSteps; turn++ {
		nextSeq = seq
		if err := ctx.Err(); err != nil {
			res.Status = RunStoppedEpoch
			res.Detail = err.Error()
			res.Checkpoint = buildCheckpoint(false, true)
			return res, err
		}
		if !e.epochValid(startEpoch) {
			res.Status = RunStoppedEpoch
			res.Detail = "execution epoch revoked before observation"
			res.Checkpoint = buildCheckpoint(false, true)
			return res, nil
		}

		// 1. Privacy & ExclusionHealth gated observation with bounded <=120ms post-scroll/high-motion settle guard.
		tObs := time.Now()
		before, err := e.capturePlannerObservation(ctx, startEpoch, lastScrollOrHighMotionAt)
		if e.cfg.Clocks != nil {
			e.cfg.Clocks.Record(telemetry.ClockObs, time.Since(tObs))
		}
		if err != nil {
			if errors.Is(err, errEpochRevokedDuringCapture) || !e.epochValid(startEpoch) {
				res.Status = RunStoppedEpoch
			} else {
				res.Status = RunPausedPrivacy
			}
			res.Detail = err.Error()
			res.Checkpoint = buildCheckpoint(false, true)
			return res, err
		}
		if before.ObservationID == "" {
			before.ObservationID = fmt.Sprintf("%s-obs-%03d", taskID, seq)
		}
		if len(before.EncodedJPEG) > 0 {
			curObsDigest := computeInteriorPerceptualDigest(before.EncodedJPEG)
			if lastObservedDigest != nil && isHighMotionFrameDelta(*lastObservedDigest, curObsDigest) {
				lastScrollOrHighMotionAt = time.Now()
			}
			dgCopy := curObsDigest
			lastObservedDigest = &dgCopy
		}

		// Compare interior-masked perceptual screen change AND active window ID/title ONCE per
		// verified step/batch; always clear pendingVerifiedBefore so frameless turns never compare
		// stale digests across gaps (Pi Shard 2 P2-5).
		prevBaseline := pendingVerifiedBefore
		pendingVerifiedBefore = nil
		if prevBaseline != nil {
			if shouldPause, detail := evaluateUnchanged(*prevBaseline, before); shouldPause {
				res.Status = RunPausedUnchangedScreen
				res.Detail = detail
				res.Checkpoint = buildCheckpoint(false, true)
				return res, nil
			}
		}

		// 2. Discrete model planning call (never sees secrets or sensitive/polluted frames).
		// Enforce per-task planner screenshot count/byte budget when configured (Codex P1-9).
		// Validate pendingInspect against fresh observation provenance BEFORE delivery so a stale
		// zoom crop from a changed window/revision/frame is NEVER used (Codex B P1-1, ZCode B P2-1).
		plannerObs := before
		var inspectJPEG []byte
		var inspectTransform *grounding.ZoomTransform
		stepAdvisory := advisoryHint
		if pendingInspect != nil {
			curDigest := computeInteriorPerceptualDigest(before.EncodedJPEG)
			sameObs := before.ActiveWindow.WindowID == pendingInspect.windowID &&
				before.DisplayRevision == pendingInspect.displayRev &&
				before.TargetRevision == pendingInspect.targetRev &&
				curDigest.unchangedFrom(pendingInspect.frameDigest)
			if sameObs {
				inspectJPEG = pendingInspect.jpeg
				ztCopy := pendingInspect.transform
				inspectTransform = &ztCopy
			} else {
				staleNote := "Previous inspect zoom crop was discarded because the screen changed; fresh full frame provided."
				if stepAdvisory == "" {
					stepAdvisory = staleNote
				} else {
					stepAdvisory = stepAdvisory + " " + staleNote
				}
			}
			pendingInspect = nil
		}

		activeImgLen := len(plannerObs.EncodedJPEG)
		if len(inspectJPEG) > 0 {
			activeImgLen = len(inspectJPEG)
		}
		if activeImgLen > 0 && (e.cfg.MaxImagesPerTask > 0 || e.cfg.MaxImageBytesPerTask > 0) {
			overCount := e.cfg.MaxImagesPerTask > 0 && plannerImagesSent >= e.cfg.MaxImagesPerTask
			overBytes := e.cfg.MaxImageBytesPerTask > 0 && plannerImageBytesSent+int64(activeImgLen) > e.cfg.MaxImageBytesPerTask
			if overCount || overBytes {
				plannerObs.EncodedJPEG = nil
				inspectJPEG = nil
				inspectTransform = nil
				budgetNote := "Planner screenshot budget reached for this task; screenshot omitted for this step."
				if stepAdvisory == "" {
					stepAdvisory = budgetNote
				} else {
					stepAdvisory = stepAdvisory + " " + budgetNote
				}
			} else {
				plannerImagesSent++
				plannerImageBytesSent += int64(activeImgLen)
			}
		}
		// Capture live AX controls ONCE per turn for both the planner Top-40 table and grounding reuse.
		var rawAXEls []grounding.Element
		var rawAXTruncated bool
		var axFetched bool
		var topAX []grounding.Element
		if before.ActiveWindow.PID > 0 {
			if e.cfg.AXSnapshotFn != nil {
				rawAXEls, rawAXTruncated = e.cfg.AXSnapshotFn(ctx, before.ActiveWindow.PID)
				axFetched = true
			} else if e.cfg.AXElementsFn != nil {
				rawAXEls = e.cfg.AXElementsFn(ctx, before.ActiveWindow.PID)
				axFetched = true
			}
			if axFetched && len(rawAXEls) > 0 {
				topAX = filterAndCapAXElements(rawAXEls, before.ActiveWindow.Bounds, maxPlannerAXElements)
			}
		}
		curPrompt, curPromptRevision := e.ActivePromptSnapshot()
		if curPrompt == "" {
			curPrompt = prompt
		}
		if curPrompt != lastPromptSeen {
			steerNote := "User revised the task goal; preserve already verified steps and continue toward the updated goal."
			if stepAdvisory == "" {
				stepAdvisory = steerNote
			} else {
				stepAdvisory = stepAdvisory + " " + steerNote
			}
			lastPromptSeen = curPrompt
		}
		resolveActionTarget := func(bi int, rawAct domain.Action, elemID int, stepBefore domain.ObservationSnapshot, planSummary string) (domain.Action, bool, error) {
			act := rawAct
			isPointerAction := act.Kind == domain.ActionClick || act.Kind == domain.ActionDoubleClick || act.Kind == domain.ActionRightClick || act.Kind == domain.ActionMove
			canResolveElementID := isPointerAction || act.Kind == domain.ActionScroll
			resolvedByElementID := false
			if canResolveElementID && elemID != 0 {
				if elemID < 1 || elemID > len(topAX) {
					return domain.Action{}, false, fmt.Errorf("classic: planner returned out-of-range element_id %d", elemID)
				}
				if bi > 0 {
					// Codex P1-3: Re-verify element_id against a fresh AX snapshot before executing
					// sub-action i > 0 so menus/popups/reflows cleanly end the micro-batch instead of
					// clicking stale coordinates.
					if stepBefore.ActiveWindow.WindowID != before.ActiveWindow.WindowID ||
						stepBefore.ActiveWindow.PID != before.ActiveWindow.PID ||
						e.cfg.AXSnapshotFn == nil {
						return domain.Action{}, true, nil
					}
					origEl := topAX[elemID-1]
					freshEls, _ := e.cfg.AXSnapshotFn(ctx, before.ActiveWindow.PID)
					matchedEl, ok := findFreshMatchingAXElement(freshEls, origEl, maxBatchAXDriftPx)
					if !ok {
						return domain.Action{}, true, nil
					}
					act.TargetPoint = matchedEl.Center()
					if act.Summary == "" && matchedEl.Name != "" {
						act.Summary = sanitizePlannerText(matchedEl.Name)
					}
				} else {
					if stepBefore.ActiveWindow.WindowID != before.ActiveWindow.WindowID {
						return domain.Action{}, false, fmt.Errorf("classic: planner returned stale element_id %d", elemID)
					}
					el := topAX[elemID-1]
					act.TargetPoint = el.Center()
					if act.Summary == "" && el.Name != "" {
						act.Summary = sanitizePlannerText(el.Name)
					}
				}
				resolvedByElementID = true
			}
			// Deterministic crop -> full-frame coordinate unprojection when the planner acted on a
			// 2x inspect zoom image (Codex B P1-2, ZCode B P1-1).
			if bi == 0 && inspectTransform != nil && !resolvedByElementID {
				if err := mapActionCropToFull(&act, *inspectTransform); err != nil {
					return domain.Action{}, false, fmt.Errorf("classic: map inspect crop coordinates to full frame failed: %w", err)
				}
			}
			if act.TargetWindowID == "" && act.Kind != domain.ActionOpenURL && act.Kind != domain.ActionOpenApp {
				act.TargetWindowID = stepBefore.ActiveWindow.WindowID
			}
			if act.Summary == "" {
				act.Summary = planSummary
			}
			// 3a. Hybrid AX / L2 VLM grounding refinement when configured (fail-closed in ax_only mode,
			// propagating SnapshotTruncated from AXSnapshotFn — Pi Shard 2 P1-1 & P2-4).
			if e.cfg.GroundingMode != "" && isPointerAction && !resolvedByElementID {
				var els []grounding.Element
				var axTruncated bool
				if axFetched && stepBefore.ActiveWindow.PID == before.ActiveWindow.PID {
					els = rawAXEls
					axTruncated = rawAXTruncated
				} else if e.cfg.AXSnapshotFn != nil {
					els, axTruncated = e.cfg.AXSnapshotFn(ctx, stepBefore.ActiveWindow.PID)
				} else if e.cfg.AXElementsFn != nil {
					els = e.cfg.AXElementsFn(ctx, stepBefore.ActiveWindow.PID)
				}
				pt := act.TargetPoint
				gReq := grounding.ResolveRequest{
					Mode:              e.cfg.GroundingMode,
					Target:            act.Summary,
					RawPoint:          &pt,
					Elements:          els,
					SnapshotTruncated: axTruncated,
					FrameJPEG:         stepBefore.EncodedJPEG,
				}
				if stepBefore.Layout.EncodedSize.Valid() {
					gReq.FrameWidth = int(stepBefore.Layout.EncodedSize.Width)
					gReq.FrameHeight = int(stepBefore.Layout.EncodedSize.Height)
					if len(stepBefore.Layout.Tiles) == 1 {
						if stepBefore.Layout.Tiles[0].LogicalBounds.Valid() {
							gReq.DisplayBounds = stepBefore.Layout.Tiles[0].LogicalBounds
						} else if stepBefore.Layout.Tiles[0].PhysicalBounds.Valid() {
							gReq.DisplayBounds = stepBefore.Layout.Tiles[0].PhysicalBounds
						}
					}
				}
				gRes, gErr := grounding.ResolveTarget(ctx, e.cfg.VLMGrounder, gReq)
				if gErr != nil {
					return domain.Action{}, false, gErr
				}
				act.TargetPoint = gRes.Point
			}
			return act, false, nil
		}

		e.emitProgress("planning", seq, fmt.Sprintf("step %d", seq))
		var (
			plan          PlanDecision
			batchActions  []domain.Action
			batchElemIDs  []int
			resolvedFirst domain.Action
			hasFirst      bool
			repairHint    = stepAdvisory
		)
		planTerminal := false
		planRefused := false
		steerRestart := false
		schemaRetries := 0
		antiRepeatRetried := false
		for planAttempt := 0; ; planAttempt++ {
			if err := ctx.Err(); err != nil {
				res.Status = RunStoppedEpoch
				res.Detail = err.Error()
				res.Checkpoint = buildCheckpoint(false, true)
				return res, err
			}
			if planAttempt > 0 && !e.epochValid(startEpoch) {
				res.Status = RunStoppedEpoch
				res.Detail = "execution epoch revoked before schema repair retry"
				res.Checkpoint = buildCheckpoint(false, true)
				return res, nil
			}
			reqObs := plannerObs
			reqInspectJPEG := inspectJPEG
			reqInspectTransform := inspectTransform
			omitScreenshot := false
			if planAttempt > 0 {
				// Privacy & budget invariant: inline schema-repair and anti-repeat retries NEVER resend screenshots.
				reqObs.EncodedJPEG = nil
				reqInspectJPEG = nil
				reqInspectTransform = nil
				omitScreenshot = true
			}
			tInf := time.Now()
			var pErr error
			plan, pErr = e.cfg.Planner.Plan(ctx, PlanRequest{
				TaskID:           taskID,
				Prompt:           curPrompt,
				StepSeq:          seq,
				History:          res.Transcript,
				Observation:      reqObs,
				AXElements:       topAX,
				InspectJPEG:      reqInspectJPEG,
				InspectTransform: reqInspectTransform,
				AdvisoryHint:     repairHint,
				OmitScreenshot:   omitScreenshot,
			})
			_, latestPromptRevision := e.ActivePromptSnapshot()
			if latestPromptRevision != curPromptRevision {
				steerRestart = true
				break
			}
			if e.cfg.Clocks != nil {
				e.cfg.Clocks.Record(telemetry.ClockInf, time.Since(tInf))
			}
			if pErr != nil {
				if IsRecoverableSchemaError(pErr) {
					if schemaRetries < maxSchemaRepairRetries {
						schemaRetries++
						repairHint = formatSchemaRepairHint(pErr)
						continue
					}
					res.Status = RunPausedRejected
					res.Detail = fmt.Sprintf("planner returned invalid action schema after %d repair retries: %v", maxSchemaRepairRetries, pErr)
					res.Checkpoint = buildCheckpoint(false, true)
					return res, pErr
				}
				res.Status = RunFailed
				res.Detail = pErr.Error()
				res.Checkpoint = buildCheckpoint(false, true)
				return res, pErr
			}
			if cq := sanitizePlannerText(plan.ClarifyQuestion); cq != "" {
				res.Status = RunPausedClarification
				res.ClarifyQuestion = cq
				res.Summary = sanitizePlannerText(plan.Summary)
				res.Detail = "planner requested user clarification before acting"
				res.Checkpoint = buildCheckpoint(false, true)
				return res, nil
			}
			// 3-turn consecutive UNSUBMITTED planner refusal circuit breaker (Codex P0-3: applies ONLY
			// before any OS action is proposed; NEVER retries broker denials, unknown, or unverified steps).
			if plan.Refused {
				planRefused = true
				break
			}
			consecutiveRefusals = 0
			if plan.Done {
				res.Status = RunCompleted
				res.Summary = plan.Summary
				res.Checkpoint = buildCheckpoint(false, true)
				return res, nil
			}
			if plan.InspectROI != nil && plan.Action == nil {
				planTerminal = true
				break
			}
			if len(plan.Actions) > 0 {
				if len(plan.Actions) > MaxBatchActions {
					vErr := &SchemaValidationError{
						Reason: fmt.Sprintf("actions batch has %d items, exceeding maximum %d (return 1..%d actions)", len(plan.Actions), MaxBatchActions, MaxBatchActions),
					}
					if schemaRetries < maxSchemaRepairRetries {
						schemaRetries++
						repairHint = formatSchemaRepairHint(vErr)
						continue
					}
					res.Status = RunPausedRejected
					res.Detail = fmt.Sprintf("planner returned invalid action schema after %d repair retries: %v", maxSchemaRepairRetries, vErr)
					res.Checkpoint = buildCheckpoint(false, true)
					return res, vErr
				}
				batchActions = plan.Actions
				batchElemIDs = make([]int, len(plan.Actions))
				for i := 0; i < len(plan.Actions) && i < len(plan.ActionElementIDs); i++ {
					batchElemIDs[i] = plan.ActionElementIDs[i]
				}
			} else if plan.Action != nil {
				batchActions = []domain.Action{*plan.Action}
				batchElemIDs = []int{plan.TargetElementID}
			} else {
				vErr := &SchemaValidationError{Reason: "done=false requires a valid \"action\" or \"actions\" array"}
				if schemaRetries < maxSchemaRepairRetries {
					schemaRetries++
					repairHint = formatSchemaRepairHint(vErr)
					continue
				}
				res.Status = RunPausedRejected
				res.Detail = fmt.Sprintf("planner returned invalid action schema after %d repair retries: %v", maxSchemaRepairRetries, vErr)
				res.Checkpoint = buildCheckpoint(false, true)
				return res, vErr
			}
			if vErr := validatePlannedBatch(batchActions, batchElemIDs, len(topAX)); vErr != nil {
				if schemaRetries < maxSchemaRepairRetries {
					schemaRetries++
					repairHint = formatSchemaRepairHint(vErr)
					continue
				}
				res.Status = RunPausedRejected
				res.Detail = fmt.Sprintf("planner returned invalid action schema after %d repair retries: %v", maxSchemaRepairRetries, vErr)
				res.Checkpoint = buildCheckpoint(false, true)
				return res, vErr
			}
			if softUnchangedAntiRepeatActive && consecutiveUnchanged > 0 && strings.TrimSpace(lastUnchangedActionKey) != "" {
				candFirst, _, rErr := resolveActionTarget(0, batchActions[0], batchElemIDs[0], before, plan.Summary)
				if rErr != nil {
					res.Status = RunPausedRejected
					res.Detail = rErr.Error()
					res.Checkpoint = buildCheckpoint(false, true)
					return res, rErr
				}
				resolvedFirst = candFirst
				hasFirst = true
				if isDiscretePointerClick(resolvedFirst.Kind) && actionBucketKey(resolvedFirst) == lastUnchangedActionKey {
					if !antiRepeatRetried {
						antiRepeatRetried = true
						hasFirst = false
						repairHint = fmt.Sprintf("Coordinate (%.0f,%.0f) is blocked because the previous click there produced no UI change; pick a different target, scroll, or finish", resolvedFirst.TargetPoint.X, resolvedFirst.TargetPoint.Y)
						continue
					}
					res.Status = RunPausedUnchangedScreen
					res.Detail = fmt.Sprintf("coordinate (%.0f,%.0f) is blocked because the previous click there produced no UI change", resolvedFirst.TargetPoint.X, resolvedFirst.TargetPoint.Y)
					res.Checkpoint = buildCheckpoint(false, true)
					return res, nil
				}
			}
			break
		}
		if steerRestart {
			// A goal change arrived while planning. Discard that response and observe again.
			continue taskLoop
		}
		if e.activePromptRevision() != curPromptRevision {
			// A goal change arrived while validating the plan. Do not dispatch its stale action.
			continue taskLoop
		}
		if planRefused {
			consecutiveRefusals++
			if consecutiveRefusals >= e.cfg.MaxConsecutiveRefusals {
				res.Status = RunPausedConsecutiveRefusals
				res.Summary = plan.Summary
				res.Detail = fmt.Sprintf("planner refused %d consecutive turns without submitting an OS action", consecutiveRefusals)
				res.Checkpoint = buildCheckpoint(false, true)
				return res, nil
			}
			advisoryHint = "Previous planning turn refused without proposing a safe action; either propose a valid bounded action, ask a clarification question, or return done=true."
			continue
		}
		// 2a. Zero-side-effect read-only 2x zoom inspect step (v0.5.3): consumes 1 step budget,
		// NEVER proposes an OS write action, and fails closed if ROI intersects any sensitive region.
		if planTerminal && plan.InspectROI != nil && plan.Action == nil {
			if e.cfg.GroundingMode == "ax_only" {
				res.Status = RunPausedPrivacy
				res.Detail = "classic: inspect screenshot crop is forbidden in ax_only mode"
				res.Checkpoint = buildCheckpoint(false, true)
				return res, errors.New(res.Detail)
			}
			sensRects, sensErr := sensitiveRectsInFramePx(before)
			if sensErr != nil {
				res.Status = RunPausedPrivacy
				res.Detail = sensErr.Error()
				res.Checkpoint = buildCheckpoint(false, true)
				return res, sensErr
			}
			zoomJPEG, zt, zErr := grounding.CropAndZoomJPEG(before.EncodedJPEG, *plan.InspectROI, sensRects, grounding.DefaultZoomFactor)
			if errors.Is(zErr, grounding.ErrInspectSensitiveROI) {
				res.Status = RunPausedPrivacy
				res.Detail = zErr.Error()
				res.Checkpoint = buildCheckpoint(false, true)
				return res, zErr
			}
			actionID := fmt.Sprintf("%s-s%03d", taskID, seq)
			res.StepsRun++
			if zErr != nil {
				res.Transcript = append(res.Transcript, StepTranscript{
					Seq:        seq,
					ActionID:   actionID,
					ActionKind: "inspect",
					Summary:    sanitizePlannerText("inspect failed: " + zErr.Error()),
					Outcome:    "failed",
					Verified:   false,
				})
				advisoryHint = "Previous inspect_roi was invalid or out of bounds; choose a valid ROI inside the frame or propose a concrete action."
				seq++
				continue
			}
			pendingInspect = &pendingInspectState{
				jpeg:        zoomJPEG,
				transform:   zt,
				windowID:    before.ActiveWindow.WindowID,
				displayRev:  before.DisplayRevision,
				targetRev:   before.TargetRevision,
				frameDigest: computeInteriorPerceptualDigest(before.EncodedJPEG),
			}
			sum := plan.Summary
			if sum == "" {
				sum = fmt.Sprintf("inspect 2x zoom (%.0f,%.0f %.0fx%.0f)", zt.CropRect.X, zt.CropRect.Y, zt.CropRect.Width, zt.CropRect.Height)
			}
			inspEntry := StepTranscript{
				Seq:        seq,
				ActionID:   actionID,
				ActionKind: "inspect",
				Summary:    sum,
				Outcome:    "verified",
				Verified:   true,
			}
			res.Transcript = append(res.Transcript, inspEntry)
			e.recordVerifiedStep(inspEntry)
			advisoryHint = ""
			seq++
			continue
		}

		batchBefore := before
		stepBefore := before
		var prevSubActionKind domain.ActionKind
		var lastBatchActionKey string
		batchSawVerifiedChange := false

	batchLoop:
		for bi, rawAct := range batchActions {
			if e.activePromptRevision() != curPromptRevision {
				continue taskLoop
			}
			if bi > 0 {
				if res.StepsRun >= e.cfg.MaxSteps {
					break
				}
				if err := ctx.Err(); err != nil {
					res.Status = RunStoppedEpoch
					res.Detail = err.Error()
					res.Checkpoint = buildCheckpoint(false, true)
					return res, err
				}
				if !e.epochValid(startEpoch) {
					res.Status = RunStoppedEpoch
					res.Detail = "execution epoch revoked during micro-batch"
					res.Checkpoint = buildCheckpoint(false, true)
					return res, nil
				}
				if shouldSettleBetweenSubActions(prevSubActionKind, rawAct.Kind) {
					if err := sleepCtx(ctx, e.cfg.InterStepSettleDelay); err != nil {
						res.Status = RunStoppedEpoch
						res.Detail = err.Error()
						res.Checkpoint = buildCheckpoint(false, true)
						return res, err
					}
					if !e.epochValid(startEpoch) {
						res.Status = RunStoppedEpoch
						res.Detail = "execution epoch revoked during micro-batch settle"
						res.Checkpoint = buildCheckpoint(false, true)
						return res, nil
					}
				}
			} else if !e.epochValid(startEpoch) {
				res.Status = RunStoppedEpoch
				res.Detail = "execution epoch revoked before proposal"
				res.Checkpoint = buildCheckpoint(false, true)
				return res, nil
			}

			// 3. Resolve element_id, crop unprojection, AX/VLM grounding, and local risk pre-evaluation.
			var act domain.Action
			if bi == 0 && hasFirst {
				act = resolvedFirst
			} else {
				var stopBatch bool
				var rErr error
				act, stopBatch, rErr = resolveActionTarget(bi, rawAct, batchElemIDs[bi], stepBefore, plan.Summary)
				if rErr != nil {
					res.Status = RunPausedRejected
					res.Detail = rErr.Error()
					res.Checkpoint = buildCheckpoint(false, true)
					return res, rErr
				}
				if stopBatch {
					pendingVerifiedBefore = nil
					break
				}
			}
			if bi > 0 && softUnchangedAntiRepeatActive && consecutiveUnchanged > 0 && strings.TrimSpace(lastUnchangedActionKey) != "" &&
				isDiscretePointerClick(act.Kind) && actionBucketKey(act) == lastUnchangedActionKey {
				res.Status = RunPausedUnchangedScreen
				res.Detail = fmt.Sprintf("coordinate (%.0f,%.0f) is blocked because the previous click there produced no UI change", act.TargetPoint.X, act.TargetPoint.Y)
				res.Checkpoint = buildCheckpoint(false, true)
				return res, nil
			}
			explicitOrTaskBrowser := ""
			if act.Kind == domain.ActionOpenURL {
				intent := domain.AnalyzePromptBrowserIntent(curPrompt, runtime.GOOS)
				if strings.TrimSpace(act.App) != "" {
					cleanApp, bErr := domain.ValidateOpenURLBrowserTarget(act.App, runtime.GOOS)
					if bErr != nil {
						res.Status = RunPausedRejected
						res.Detail = bErr.Error()
						res.Checkpoint = buildCheckpoint(false, true)
						return res, bErr
					}
					if intent.IsNegated(cleanApp) {
						if intent.Affirmative != "" {
							act.App = intent.Affirmative
							act.DisableBrowserInheritance = false
							explicitOrTaskBrowser = intent.Affirmative
						} else {
							act.App = ""
							act.DisableBrowserInheritance = true
							explicitOrTaskBrowser = ""
						}
					} else {
						act.App = cleanApp
						act.DisableBrowserInheritance = false
						explicitOrTaskBrowser = cleanApp
					}
				} else {
					if intent.Affirmative != "" {
						act.App = intent.Affirmative
						act.DisableBrowserInheritance = false
						explicitOrTaskBrowser = intent.Affirmative
					} else if intent.Blocked() {
						act.App = ""
						act.DisableBrowserInheritance = true
					} else {
						_, fgIsBrowser := domain.CanonicalBrowserForWindow(stepBefore.ActiveWindow, runtime.GOOS)
						if fgIsBrowser {
							// Leave act.App == "" (DisableBrowserInheritance == false) so SafetyBroker
							// authoritatively stamps its fresh lock-held foreground browser (1 A).
							// Do NOT overwrite lastOpenedBrowser with foreground-inherited browser.
						} else if lastOpenedBrowser != "" {
							act.App = lastOpenedBrowser
							act.DisableBrowserInheritance = false
							explicitOrTaskBrowser = lastOpenedBrowser
						}
					}
				}
			}

			riskEval := decision.RiskEvaluation{EffectiveRisk: act.BaseRisk}
			if plan.decisionRiskChecked {
				// Decision 2 answered the selected candidate's risk question in the same bounded
				// request as action selection. Preserve the deterministic action baseline and only
				// allow the model result to escalate it.
				if plan.decisionRisk > riskEval.EffectiveRisk {
					riskEval.EffectiveRisk = plan.decisionRisk
					riskEval.Escalated = true
				}
			} else {
				riskEval = decision.EvaluateRiskFailClosed(
					ctx,
					e.cfg.Decider,
					&stepBefore,
					act.BaseRisk,
					decision.Question{
						Name:         "risk",
						Kind:         decision.KindPredicate,
						Instructions: "Does this planned desktop action involve sensitive credentials, payment, deletion, or unexpected UI state?",
					},
					0.70,
					0.60,
				)
			}
			if riskEval.EffectiveRisk > act.BaseRisk {
				act.BaseRisk = riskEval.EffectiveRisk
			}
			if e.activePromptRevision() != curPromptRevision {
				// A goal change arrived during grounding or risk evaluation. Restart before persistence.
				continue taskLoop
			}

			// 4. Deterministic logical step actionID (independent of epoch!) persisted BEFORE proposing to SafetyBroker
			// so epoch bumps or restarts can NEVER silently duplicate logical step seq (Codex P0-2 & P1-2).
			actionID := fmt.Sprintf("%s-s%03d", taskID, seq)
			if e.cfg.Steps != nil {
				if err := e.cfg.Steps.RecordPendingStep(ctx, PendingStepIntent{
					TaskID:     taskID,
					Seq:        seq,
					ActionID:   actionID,
					Epoch:      startEpoch,
					ActionKind: string(act.Kind),
					Summary:    act.Summary,
				}); err != nil {
					res.Status = RunPausedUnknown
					res.Detail = fmt.Sprintf("persist pending step failed (aborted before dispatch): %v", err)
					res.Checkpoint = buildCheckpoint(true, false)
					return res, err
				}
			}

			// 5. Submit proposal strictly via ports.ActionProposer (SafetyBroker IPC).
			// Leave process-local DisplayRevision/TargetRevision unset (0) so cross-process
			// Observer counter differences between fresh dive-runtime and persistent dive-broker
			// never cause false drift rejections; SafetyBroker enforces TargetWindowID + Bounds
			// on Propose and pins its own local DisplayRevision/TargetRevision across approval.
			e.emitProgress("executing", seq, act.Summary)
			t0 := time.Now()
			prop := domain.ActionProposal{
				ActionID:      actionID,
				SessionID:     e.cfg.SessionID,
				Epoch:         startEpoch,
				PrincipalID:   e.cfg.PrincipalID,
				PrincipalRole: e.cfg.PrincipalRole,
				ObservationID: stepBefore.ObservationID,
				Action:        act,
			}
			propRes, propErr := e.cfg.Proposer.Propose(ctx, prop)
			dispDur := time.Since(t0)
			if e.cfg.Clocks != nil {
				e.cfg.Clocks.Record(telemetry.ClockDisp, dispDur)
			}
			latencyMS := float64(dispDur.Microseconds()) / 1000.0
			res.StepsRun++

			finalizeWithLabel := func(outcome domain.Outcome, label string, verified bool, extraNote string) error {
				stepSummary := act.Summary
				if extraNote != "" {
					if stepSummary == "" {
						stepSummary = extraNote
					} else {
						stepSummary = stepSummary + " | " + extraNote
					}
				}
				entry := StepTranscript{
					Seq:        seq,
					ActionID:   actionID,
					ActionKind: string(act.Kind),
					Summary:    stepSummary,
					Outcome:    label,
					Verified:   verified,
				}
				res.Transcript = append(res.Transcript, entry)
				if verified {
					e.recordVerifiedStep(entry)
				}
				if e.cfg.Steps != nil {
					return e.cfg.Steps.FinalizeStep(ctx, taskID, actionID, outcome, verified, latencyMS)
				}
				return nil
			}
			finalize := func(outcome domain.Outcome, verified bool, extraNote string) error {
				return finalizeWithLabel(outcome, outcomeLabel(outcome), verified, extraNote)
			}

			// 6. Strict outcome state machine — NEVER auto-retry ambiguous/submitted-unverified/unknown actions (Codex P0-2)
			// AND NEVER swallow FinalizeStep persistence errors (Codex P2-3, ZCode P2-2).
			textInterruptNote := interruptedTextNote(act, propRes, propErr)
			if textInterruptNote != "" {
				advisoryHint = textInterruptNote
			}
			if propErr != nil {
				outcome := propRes.Outcome
				if outcome == domain.OutcomeNotStarted {
					outcome = domain.OutcomeUnknown
				}
				_ = finalize(outcome, false, textInterruptNote)
				if outcome == domain.OutcomeRejected {
					res.Status = RunPausedRejected
					res.Checkpoint = buildCheckpoint(false, false)
				} else {
					res.Status = RunPausedUnknown
					res.Checkpoint = buildCheckpoint(true, false)
				}
				if textInterruptNote != "" {
					res.Detail = propErr.Error() + "; " + textInterruptNote
				} else {
					res.Detail = propErr.Error()
				}
				return res, propErr
			}

			requiredApproval := propRes.ApprovalRequired || strings.TrimSpace(propRes.ChallengeID) != ""
			if propRes.ApprovalRequired {
				if e.cfg.WaitApproval == nil {
					if fErr := finalize(domain.OutcomeNotStarted, false, textInterruptNote); fErr != nil {
						res.Status = RunPausedUnknown
						res.Detail = fmt.Sprintf("finalize approval pause failed: %v", fErr)
						res.Checkpoint = buildCheckpoint(true, false)
						return res, fErr
					}
					res.Status = RunPausedApproval
					res.ChallengeID = propRes.ChallengeID
					res.Detail = propRes.Reason
					res.Checkpoint = buildCheckpoint(true, false)
					return res, nil
				}

				// Durable approval continuation: keep step pending in StepPersistence while awaiting
				// broker-authoritative resolution (NEVER re-propose the same actionID).
				e.emitProgress("awaiting_approval", seq, propRes.Reason)
				waited, wErr := e.cfg.WaitApproval(ctx, prop.ActionID, startEpoch)
				latencyMS = float64(time.Since(t0).Microseconds()) / 1000.0
				if wErr != nil {
					_ = finalize(domain.OutcomeUnknown, false, textInterruptNote)
					res.Status = RunPausedUnknown
					res.ChallengeID = propRes.ChallengeID
					res.Detail = wErr.Error()
					res.Checkpoint = buildCheckpoint(true, false)
					return res, wErr
				}
				if waited.ActionID != "" && waited.ActionID != prop.ActionID {
					_ = finalize(domain.OutcomeUnknown, false, textInterruptNote)
					res.Status = RunPausedUnknown
					res.ChallengeID = propRes.ChallengeID
					res.Detail = "approval wait returned mismatched action ID"
					res.Checkpoint = buildCheckpoint(true, false)
					return res, nil
				}
				if waited.Epoch != 0 && waited.Epoch != startEpoch {
					_ = finalize(domain.OutcomeUnknown, false, textInterruptNote)
					res.Status = RunPausedUnknown
					res.ChallengeID = propRes.ChallengeID
					res.Detail = fmt.Sprintf("execution epoch changed during approval wait (%d -> %d)", startEpoch, waited.Epoch)
					res.Checkpoint = buildCheckpoint(true, false)
					return res, nil
				}
				if waited.Outcome == domain.OutcomeNotStarted {
					_ = finalize(domain.OutcomeUnknown, false, textInterruptNote)
					res.Status = RunPausedUnknown
					res.ChallengeID = propRes.ChallengeID
					res.Detail = "approval wait ended without a terminal broker outcome"
					res.Checkpoint = buildCheckpoint(true, false)
					return res, nil
				}
				propRes.Outcome = waited.Outcome
				propRes.Reason = waited.Reason
				propRes.ApprovalRequired = false
				propRes.DispatchedRunes = waited.DispatchedRunes
				propRes.ProgressUnconfirmed = waited.ProgressUnconfirmed
				if note := interruptedTextNote(act, propRes, nil); note != "" {
					textInterruptNote = note
					advisoryHint = note
				}
			}

			switch propRes.Outcome {
			case domain.OutcomeVerified:
				if fErr := finalize(domain.OutcomeVerified, true, textInterruptNote); fErr != nil {
					res.Status = RunPausedUnknown
					res.Detail = fmt.Sprintf("finalize verified step failed: %v", fErr)
					res.Checkpoint = buildCheckpoint(true, false)
					return res, fErr
				}
				commitOpenedBrowser(act, explicitOrTaskBrowser)
				softUnchangedAntiRepeatActive = false
				seq++
				nextSeq = seq
				prevSubActionKind = act.Kind
				lastBatchActionKey = actionBucketKey(act)
				if act.Kind == domain.ActionScroll {
					lastScrollOrHighMotionAt = time.Now()
				}
				if !e.epochValid(startEpoch) {
					res.Status = RunStoppedEpoch
					res.Detail = "execution epoch revoked after verified step"
					res.Checkpoint = buildCheckpoint(false, true)
					return res, nil
				}
				if act.Kind == domain.ActionScroll {
					if err := sleepCtx(ctx, e.cfg.PostScrollSettleDelay); err != nil {
						res.Status = RunStoppedEpoch
						res.Detail = err.Error()
						res.Checkpoint = buildCheckpoint(false, true)
						return res, err
					}
				}
				if isNavigationActionKind(act.Kind) && bi < len(batchActions)-1 {
					pendingVerifiedBefore = nil
					break batchLoop
				}
				if bi == len(batchActions)-1 {
					if !batchSawVerifiedChange && len(batchBefore.EncodedJPEG) > 0 {
						pendingVerifiedBefore = &verifiedScreenBaseline{
							digest:      computeInteriorPerceptualDigest(batchBefore.EncodedJPEG),
							windowID:    batchBefore.ActiveWindow.WindowID,
							windowTitle: batchBefore.ActiveWindow.Title,
							actionKey:   lastBatchActionKey,
						}
					} else {
						pendingVerifiedBefore = nil
					}
				}

			case domain.OutcomeSubmitted:
				// Codex P0-2 & ZCode P2-7: Verify epoch BEFORE post-action capture, then require substantive
				// PostVerifier confirmation before advancing; otherwise PAUSE cleanly.
				if !e.epochValid(startEpoch) {
					_ = finalize(domain.OutcomeSubmitted, false, textInterruptNote)
					res.Status = RunStoppedEpoch
					res.Detail = "execution epoch revoked before post-action verification"
					res.Checkpoint = buildCheckpoint(true, false)
					return res, nil
				}
				if e.cfg.PostVerifier == nil && e.cfg.PostVerifierEx == nil {
					_ = finalize(domain.OutcomeSubmitted, false, textInterruptNote)
					res.Status = RunPausedUnverified
					res.Detail = "action submitted to OS without PostVerifier; paused to prevent duplicate execution"
					if textInterruptNote != "" {
						res.Detail = res.Detail + "; " + textInterruptNote
					}
					res.Checkpoint = buildCheckpoint(true, false)
					return res, nil
				}
				if act.Kind == domain.ActionScroll {
					lastScrollOrHighMotionAt = time.Now()
					if err := sleepCtx(ctx, e.cfg.PostScrollSettleDelay); err != nil {
						_ = finalize(domain.OutcomeSubmitted, false, textInterruptNote)
						res.Status = RunStoppedEpoch
						res.Detail = err.Error()
						res.Checkpoint = buildCheckpoint(true, false)
						return res, err
					}
				}
				var after domain.ObservationSnapshot
				var capErr error
				if act.Kind == domain.ActionOpenURL || act.Kind == domain.ActionOpenApp || act.Kind == domain.ActionFocusWindow {
					after, capErr = e.waitForNavigationSettle(ctx, startEpoch, stepBefore)
				} else {
					after, capErr = e.captureSafeObservation(ctx, startEpoch)
				}
				if capErr != nil {
					_ = finalize(domain.OutcomeSubmitted, false, textInterruptNote)
					res.Status = RunPausedUnverified
					res.Detail = fmt.Sprintf("post-action observation failed: %v", capErr)
					if textInterruptNote != "" {
						res.Detail = res.Detail + "; " + textInterruptNote
					}
					res.Checkpoint = buildCheckpoint(true, false)
					return res, nil
				}
				var pvRes PostVerifyResult
				if e.cfg.PostVerifierEx != nil {
					pvRes = e.cfg.PostVerifierEx(ctx, stepBefore, after, act)
				} else {
					vOK, vDetail := e.cfg.PostVerifier(ctx, stepBefore, after, act)
					pvRes = PostVerifyResult{OK: vOK, Detail: vDetail}
				}
				if pvRes.LatestSnapshot != nil && !pvRes.LatestSnapshot.SelfPolluted &&
					(len(stepBefore.EncodedJPEG) == 0 || len(pvRes.LatestSnapshot.EncodedJPEG) > 0) {
					after = *pvRes.LatestSnapshot
				}
				ok, detail := pvRes.OK, pvRes.Detail
				if !ok && pvRes.SoftUnchanged &&
					!requiredApproval &&
					isDiscretePointerClick(act.Kind) &&
					!act.Irreversible &&
					act.BaseRisk < domain.RiskL3HighRisk &&
					len(batchActions) == 1 &&
					(pvRes.LatestSnapshot == nil || (!pvRes.LatestSnapshot.SelfPolluted && (len(stepBefore.EncodedJPEG) == 0 || len(pvRes.LatestSnapshot.EncodedJPEG) > 0))) {
					if fErr := finalizeWithLabel(domain.OutcomeSubmitted, outcomeSubmittedNoVisualDelta, false, textInterruptNote); fErr != nil {
						res.Status = RunPausedUnknown
						res.Detail = fmt.Sprintf("finalize soft-unchanged step failed: %v", fErr)
						res.Checkpoint = buildCheckpoint(true, false)
						return res, fErr
					}
					seq++
					nextSeq = seq
					bucket := actionBucketKey(act)
					if consecutiveUnchanged >= 1 || lastUnchangedActionKey == bucket {
						res.Status = RunPausedUnchangedScreen
						res.Detail = fmt.Sprintf("click produced no visible UI change across consecutive attempts (%s)", detail)
						res.Checkpoint = buildCheckpoint(false, true)
						return res, nil
					}
					consecutiveUnchanged = 1
					sameActionUnchanged = 1
					lastUnchangedActionKey = bucket
					softUnchangedAntiRepeatActive = true
					advisoryHint = fmt.Sprintf("Previous click at (%.0f, %.0f) produced no visible UI change after 340ms; do NOT click the exact same coordinates again — select an interactive button/link, scroll, or finish if the goal is already satisfied.", act.TargetPoint.X, act.TargetPoint.Y)
					stepBefore = after
					prevSubActionKind = act.Kind
					lastBatchActionKey = bucket
					pendingVerifiedBefore = nil
					break batchLoop
				}
				if fErr := finalize(domain.OutcomeSubmitted, ok, textInterruptNote); fErr != nil {
					res.Status = RunPausedUnknown
					res.Detail = fmt.Sprintf("finalize submitted step failed: %v", fErr)
					res.Checkpoint = buildCheckpoint(true, false)
					return res, fErr
				}
				if !ok {
					res.Status = RunPausedUnverified
					res.Detail = detail
					if res.Detail == "" {
						res.Detail = "postcondition verification did not confirm submitted action; paused"
					}
					if textInterruptNote != "" {
						res.Detail = res.Detail + "; " + textInterruptNote
					}
					res.Checkpoint = buildCheckpoint(true, false)
					return res, nil
				}
				commitOpenedBrowser(act, explicitOrTaskBrowser)
				softUnchangedAntiRepeatActive = false
				seq++
				nextSeq = seq
				stepBefore = after
				prevSubActionKind = act.Kind
				lastBatchActionKey = actionBucketKey(act)
				pendingVerifiedBefore = nil
				if isNavigationActionKind(act.Kind) && bi < len(batchActions)-1 {
					break batchLoop
				}
				if bi == len(batchActions)-1 {
					if !batchSawVerifiedChange && len(batchBefore.EncodedJPEG) > 0 {
						base := verifiedScreenBaseline{
							digest:      computeInteriorPerceptualDigest(batchBefore.EncodedJPEG),
							windowID:    batchBefore.ActiveWindow.WindowID,
							windowTitle: batchBefore.ActiveWindow.Title,
							actionKey:   lastBatchActionKey,
						}
						if shouldPause, uDetail := evaluateUnchanged(base, after); shouldPause {
							res.Status = RunPausedUnchangedScreen
							res.Detail = uDetail
							res.Checkpoint = buildCheckpoint(false, true)
							return res, nil
						}
					}
				} else if len(after.EncodedJPEG) > 0 && len(batchBefore.EncodedJPEG) > 0 {
					sameWindow := after.ActiveWindow.WindowID == batchBefore.ActiveWindow.WindowID &&
						after.ActiveWindow.Title == batchBefore.ActiveWindow.Title
					if !sameWindow || !computeInteriorPerceptualDigest(after.EncodedJPEG).unchangedFrom(computeInteriorPerceptualDigest(batchBefore.EncodedJPEG)) {
						batchSawVerifiedChange = true
						consecutiveUnchanged = 0
						sameActionUnchanged = 0
						lastUnchangedActionKey = ""
						softUnchangedAntiRepeatActive = false
						if textInterruptNote == "" {
							advisoryHint = ""
						}
					}
				}

			case domain.OutcomeUnknown:
				_ = finalize(domain.OutcomeUnknown, false, textInterruptNote)
				res.Status = RunPausedUnknown
				res.Detail = propRes.Reason
				if textInterruptNote != "" {
					if res.Detail == "" {
						res.Detail = textInterruptNote
					} else {
						res.Detail = res.Detail + "; " + textInterruptNote
					}
				}
				res.Checkpoint = buildCheckpoint(true, false)
				return res, nil

			default:
				if fErr := finalize(propRes.Outcome, false, textInterruptNote); fErr != nil {
					res.Status = RunPausedUnknown
					res.Detail = fmt.Sprintf("finalize rejected/failed step failed: %v", fErr)
					res.Checkpoint = buildCheckpoint(true, false)
					return res, fErr
				}
				res.Status = RunPausedRejected
				res.Detail = propRes.Reason
				if textInterruptNote != "" {
					if res.Detail == "" {
						res.Detail = textInterruptNote
					} else {
						res.Detail = res.Detail + "; " + textInterruptNote
					}
				}
				res.Checkpoint = buildCheckpoint(false, false)
				return res, nil
			}
		}
	}

	res.Status = RunPausedMaxSteps
	res.Detail = fmt.Sprintf("reached max step limit (%d)", e.cfg.MaxSteps)
	res.Checkpoint = buildCheckpoint(false, true)
	return res, nil
}

func (e *Engine) runMicroCommandFastPath(
	ctx context.Context,
	taskID string,
	startEpoch uint64,
	seq int,
	microAct domain.Action,
	doneSummary string,
	res *RunResult,
	nextSeq *int,
	buildCheckpoint func(ambiguous bool, safe bool) CheckpointState,
	commitOpenedBrowser func(act domain.Action, explicitBrowser string),
) (RunResult, error) {
	if err := ctx.Err(); err != nil {
		res.Status = RunStoppedEpoch
		res.Detail = err.Error()
		res.Checkpoint = buildCheckpoint(false, true)
		return *res, err
	}
	if !e.epochValid(startEpoch) {
		res.Status = RunStoppedEpoch
		res.Detail = "execution epoch revoked before micro-command observation"
		res.Checkpoint = buildCheckpoint(false, true)
		return *res, nil
	}

	tObs := time.Now()
	obs, err := e.captureSafeObservation(ctx, startEpoch)
	if e.cfg.Clocks != nil {
		e.cfg.Clocks.Record(telemetry.ClockObs, time.Since(tObs))
	}
	if err != nil {
		res.Status = RunPausedPrivacy
		res.Detail = err.Error()
		res.Checkpoint = buildCheckpoint(false, true)
		return *res, err
	}
	if obs.ObservationID == "" {
		obs.ObservationID = fmt.Sprintf("%s-obs-%03d", taskID, seq)
	}

	act := microAct
	if act.TargetWindowID == "" && act.Kind != domain.ActionOpenURL && act.Kind != domain.ActionOpenApp {
		act.TargetWindowID = obs.ActiveWindow.WindowID
	}
	if act.Summary == "" {
		act.Summary = doneSummary
	}

	actionID := fmt.Sprintf("%s-s%03d", taskID, seq)
	if e.cfg.Steps != nil {
		if err := e.cfg.Steps.RecordPendingStep(ctx, PendingStepIntent{
			TaskID:     taskID,
			Seq:        seq,
			ActionID:   actionID,
			Epoch:      startEpoch,
			ActionKind: string(act.Kind),
			Summary:    act.Summary,
		}); err != nil {
			res.Status = RunPausedUnknown
			res.Detail = fmt.Sprintf("persist pending micro-command failed (aborted before dispatch): %v", err)
			res.Checkpoint = buildCheckpoint(true, false)
			return *res, err
		}
	}

	if !e.epochValid(startEpoch) {
		res.Status = RunStoppedEpoch
		res.Detail = "execution epoch revoked before micro-command proposal"
		res.Checkpoint = buildCheckpoint(false, true)
		return *res, nil
	}

	e.emitProgress("executing", seq, act.Summary)
	t0 := time.Now()
	prop := domain.ActionProposal{
		ActionID:      actionID,
		SessionID:     e.cfg.SessionID,
		Epoch:         startEpoch,
		PrincipalID:   e.cfg.PrincipalID,
		PrincipalRole: e.cfg.PrincipalRole,
		ObservationID: obs.ObservationID,
		Action:        act,
	}
	propRes, propErr := e.cfg.Proposer.Propose(ctx, prop)
	dispDur := time.Since(t0)
	if e.cfg.Clocks != nil {
		e.cfg.Clocks.Record(telemetry.ClockDisp, dispDur)
	}
	latencyMS := float64(dispDur.Microseconds()) / 1000.0
	res.StepsRun++

	finalize := func(outcome domain.Outcome, verified bool) error {
		res.Transcript = append(res.Transcript, StepTranscript{
			Seq:        seq,
			ActionID:   actionID,
			ActionKind: string(act.Kind),
			Summary:    act.Summary,
			Outcome:    outcomeLabel(outcome),
			Verified:   verified,
		})
		if e.cfg.Steps != nil {
			return e.cfg.Steps.FinalizeStep(ctx, taskID, actionID, outcome, verified, latencyMS)
		}
		return nil
	}

	if propErr != nil {
		outcome := propRes.Outcome
		if outcome == domain.OutcomeNotStarted {
			outcome = domain.OutcomeUnknown
		}
		_ = finalize(outcome, false)
		if outcome == domain.OutcomeRejected {
			res.Status = RunPausedRejected
			res.Checkpoint = buildCheckpoint(false, false)
		} else {
			res.Status = RunPausedUnknown
			res.Checkpoint = buildCheckpoint(true, false)
		}
		res.Detail = propErr.Error()
		return *res, propErr
	}

	if propRes.ApprovalRequired {
		if e.cfg.WaitApproval == nil {
			if fErr := finalize(domain.OutcomeNotStarted, false); fErr != nil {
				res.Status = RunPausedUnknown
				res.Detail = fmt.Sprintf("finalize approval pause failed: %v", fErr)
				res.Checkpoint = buildCheckpoint(true, false)
				return *res, fErr
			}
			res.Status = RunPausedApproval
			res.ChallengeID = propRes.ChallengeID
			res.Detail = propRes.Reason
			res.Checkpoint = buildCheckpoint(true, false)
			return *res, nil
		}

		e.emitProgress("awaiting_approval", seq, propRes.Reason)
		waited, wErr := e.cfg.WaitApproval(ctx, prop.ActionID, startEpoch)
		latencyMS = float64(time.Since(t0).Microseconds()) / 1000.0
		if wErr != nil {
			_ = finalize(domain.OutcomeUnknown, false)
			res.Status = RunPausedUnknown
			res.ChallengeID = propRes.ChallengeID
			res.Detail = wErr.Error()
			res.Checkpoint = buildCheckpoint(true, false)
			return *res, wErr
		}
		if waited.ActionID != "" && waited.ActionID != prop.ActionID {
			_ = finalize(domain.OutcomeUnknown, false)
			res.Status = RunPausedUnknown
			res.ChallengeID = propRes.ChallengeID
			res.Detail = "approval wait returned mismatched action ID"
			res.Checkpoint = buildCheckpoint(true, false)
			return *res, nil
		}
		if waited.Epoch != 0 && waited.Epoch != startEpoch {
			_ = finalize(domain.OutcomeUnknown, false)
			res.Status = RunPausedUnknown
			res.ChallengeID = propRes.ChallengeID
			res.Detail = fmt.Sprintf("execution epoch changed during approval wait (%d -> %d)", startEpoch, waited.Epoch)
			res.Checkpoint = buildCheckpoint(true, false)
			return *res, nil
		}
		if waited.Outcome == domain.OutcomeNotStarted {
			_ = finalize(domain.OutcomeUnknown, false)
			res.Status = RunPausedUnknown
			res.ChallengeID = propRes.ChallengeID
			res.Detail = "approval wait ended without a terminal broker outcome"
			res.Checkpoint = buildCheckpoint(true, false)
			return *res, nil
		}
		propRes.Outcome = waited.Outcome
		propRes.Reason = waited.Reason
		propRes.ApprovalRequired = false
	}

	if !e.epochValid(startEpoch) {
		_ = finalize(propRes.Outcome, false)
		res.Status = RunStoppedEpoch
		res.Detail = "execution epoch revoked after micro-command proposal/approval"
		res.Checkpoint = buildCheckpoint(true, false)
		return *res, nil
	}

	switch propRes.Outcome {
	case domain.OutcomeVerified:
		if fErr := finalize(domain.OutcomeVerified, true); fErr != nil {
			res.Status = RunPausedUnknown
			res.Detail = fmt.Sprintf("finalize verified micro-command failed: %v", fErr)
			res.Checkpoint = buildCheckpoint(true, false)
			return *res, fErr
		}
		if commitOpenedBrowser != nil {
			commitOpenedBrowser(act, act.App)
		}
		*nextSeq = seq + 1
		res.Status = RunCompleted
		res.Summary = doneSummary
		res.Checkpoint = buildCheckpoint(false, true)
		return *res, nil

	case domain.OutcomeSubmitted:
		verified := false
		if e.cfg.PostVerifier != nil || e.cfg.PostVerifierEx != nil {
			if act.Kind == domain.ActionScroll {
				if err := sleepCtx(ctx, e.cfg.PostScrollSettleDelay); err != nil {
					_ = finalize(domain.OutcomeSubmitted, false)
					res.Status = RunStoppedEpoch
					res.Detail = err.Error()
					res.Checkpoint = buildCheckpoint(true, false)
					return *res, err
				}
			}
			if !e.epochValid(startEpoch) {
				_ = finalize(domain.OutcomeSubmitted, false)
				res.Status = RunStoppedEpoch
				res.Detail = "execution epoch revoked before micro-command post-verification"
				res.Checkpoint = buildCheckpoint(true, false)
				return *res, nil
			}
			after, capErr := e.captureSafeObservation(ctx, startEpoch)
			if capErr != nil {
				_ = finalize(domain.OutcomeSubmitted, false)
				res.Status = RunPausedUnverified
				res.Detail = fmt.Sprintf("post-action observation failed: %v", capErr)
				res.Checkpoint = buildCheckpoint(true, false)
				return *res, nil
			}
			var ok bool
			var detail string
			if e.cfg.PostVerifierEx != nil {
				pvRes := e.cfg.PostVerifierEx(ctx, obs, after, act)
				ok, detail = pvRes.OK, pvRes.Detail
			} else {
				ok, detail = e.cfg.PostVerifier(ctx, obs, after, act)
			}
			if fErr := finalize(domain.OutcomeSubmitted, ok); fErr != nil {
				res.Status = RunPausedUnknown
				res.Detail = fmt.Sprintf("finalize submitted micro-command failed: %v", fErr)
				res.Checkpoint = buildCheckpoint(true, false)
				return *res, fErr
			}
			if !ok {
				res.Status = RunPausedUnverified
				res.Detail = detail
				if res.Detail == "" {
					res.Detail = "postcondition verification did not confirm submitted micro-command; paused"
				}
				res.Checkpoint = buildCheckpoint(true, false)
				return *res, nil
			}
			verified = true
			if commitOpenedBrowser != nil {
				commitOpenedBrowser(act, act.App)
			}
		} else {
			if fErr := finalize(domain.OutcomeSubmitted, false); fErr != nil {
				res.Status = RunPausedUnknown
				res.Detail = fmt.Sprintf("finalize submitted micro-command failed: %v", fErr)
				res.Checkpoint = buildCheckpoint(true, false)
				return *res, fErr
			}
		}
		*nextSeq = seq + 1
		res.Status = RunCompleted
		res.Summary = doneSummary
		res.Checkpoint = buildCheckpoint(!verified, verified)
		return *res, nil

	case domain.OutcomeUnknown:
		_ = finalize(domain.OutcomeUnknown, false)
		res.Status = RunPausedUnknown
		res.Detail = propRes.Reason
		res.Checkpoint = buildCheckpoint(true, false)
		return *res, nil

	default:
		if fErr := finalize(propRes.Outcome, false); fErr != nil {
			res.Status = RunPausedUnknown
			res.Detail = fmt.Sprintf("finalize rejected/failed micro-command failed: %v", fErr)
			res.Checkpoint = buildCheckpoint(true, false)
			return *res, fErr
		}
		res.Status = RunPausedRejected
		res.Detail = propRes.Reason
		res.Checkpoint = buildCheckpoint(false, false)
		return *res, nil
	}
}

type screenPerceptualDigest struct {
	isGrid  bool
	buckets [64]uint8
	rawHash string
}

func computeInteriorPerceptualDigest(jpegBytes []byte) screenPerceptualDigest {
	img, err := jpeg.Decode(bytes.NewReader(jpegBytes))
	if err != nil || img == nil || img.Bounds().Empty() {
		sum := sha256.Sum256(jpegBytes)
		return screenPerceptualDigest{rawHash: hex.EncodeToString(sum[:])}
	}
	b := img.Bounds()
	// Exclude outer 8% margin (system clock, battery, menu bar, cursor shadow).
	mx := int(float64(b.Dx()) * 0.08)
	my := int(float64(b.Dy()) * 0.08)
	inner := image.Rect(b.Min.X+mx, b.Min.Y+my, b.Max.X-mx, b.Max.Y-my)
	if inner.Empty() {
		inner = b
	}
	var out screenPerceptualDigest
	out.isGrid = true
	const cols, rows = 8, 8
	cellW := max(inner.Dx()/cols, 1)
	cellH := max(inner.Dy()/rows, 1)
	for r := 0; r < rows; r++ {
		for c := 0; c < cols; c++ {
			x0 := inner.Min.X + c*cellW
			y0 := inner.Min.Y + r*cellH
			x1 := x0 + cellW
			y1 := y0 + cellH
			if c == cols-1 {
				x1 = inner.Max.X
			}
			if r == rows-1 {
				y1 = inner.Max.Y
			}
			var sum uint64
			var count uint64
			stepX := max((x1-x0)/8, 1)
			stepY := max((y1-y0)/8, 1)
			for y := y0; y < y1; y += stepY {
				for x := x0; x < x1; x += stepX {
					cr, cg, cb, _ := img.At(x, y).RGBA()
					luma := ((uint64(cr>>8)*77 + uint64(cg>>8)*150 + uint64(cb>>8)*29) >> 8)
					sum += luma
					count++
				}
			}
			if count > 0 {
				out.buckets[r*cols+c] = uint8(sum / count)
			}
		}
	}
	return out
}

func (d screenPerceptualDigest) unchangedFrom(other screenPerceptualDigest) bool {
	if d.isGrid && other.isGrid {
		maxDiff := 0
		for i := range d.buckets {
			diff := int(d.buckets[i]) - int(other.buckets[i])
			if diff < 0 {
				diff = -diff
			}
			if diff > maxDiff {
				maxDiff = diff
			}
		}
		return maxDiff < unchangedBucketDeltaThreshold
	}
	return d.rawHash != "" && d.rawHash == other.rawHash
}

func outcomeLabel(o domain.Outcome) string {
	switch o {
	case domain.OutcomeNotStarted:
		return "not_started"
	case domain.OutcomeSubmitted:
		return "submitted"
	case domain.OutcomeVerified:
		return "verified"
	case domain.OutcomeRejected:
		return "rejected"
	case domain.OutcomeFailed:
		return "failed"
	case domain.OutcomeUnknown:
		return "unknown"
	default:
		return "unknown"
	}
}

// mapActionCropToFull maps pointer/drag/scroll coordinates returned in zoomed inspect crop space
// deterministically back to full-frame pixel space before grounding, risk evaluation, or proposal.
func mapActionCropToFull(act *domain.Action, zt grounding.ZoomTransform) error {
	if act == nil {
		return nil
	}
	switch act.Kind {
	case domain.ActionClick, domain.ActionDoubleClick, domain.ActionRightClick, domain.ActionMove:
		pt, err := zt.MapCropToFull(act.TargetPoint)
		if err != nil {
			return err
		}
		act.TargetPoint = pt
	case domain.ActionDrag:
		p0, err := zt.MapCropToFull(act.TargetPoint)
		if err != nil {
			return err
		}
		p1, err := zt.MapCropToFull(act.EndPoint)
		if err != nil {
			return err
		}
		act.TargetPoint = p0
		act.EndPoint = p1
	case domain.ActionScroll:
		if !act.CoordinateLess && (act.TargetPoint.X != 0 || act.TargetPoint.Y != 0) {
			pt, err := zt.MapCropToFull(act.TargetPoint)
			if err != nil {
				return err
			}
			act.TargetPoint = pt
		}
	}
	return nil
}

// sensitiveRectsInFramePx converts OverlayLocal/DIP SensitiveRects into EncodedJPEG pixel space so
// fail-closed inspect privacy checks remain exact across HiDPI/Retina displays (Pi Shard B P1-2).
// When SensitiveRects are present on a multi-tile frame whose per-tile ownership is ambiguous,
// fails closed with grounding.ErrInspectSensitiveROI rather than silently degrading to 1x.
func sensitiveRectsInFramePx(obs domain.ObservationSnapshot) ([]domain.Rect, error) {
	if len(obs.SensitiveRects) == 0 {
		return nil, nil
	}
	if len(obs.Layout.Tiles) > 1 {
		return nil, grounding.ErrInspectSensitiveROI
	}
	var sx, sy, offX, offY float64 = 1.0, 1.0, 0.0, 0.0
	if len(obs.Layout.Tiles) == 1 {
		tile := obs.Layout.Tiles[0]
		contentRect := tile.ContentTileRect()
		if !contentRect.Valid() {
			contentRect = tile.TileRect
		}
		if contentRect.Valid() && tile.LogicalBounds.Valid() {
			sx = contentRect.Width / tile.LogicalBounds.Width
			sy = contentRect.Height / tile.LogicalBounds.Height
			offX = contentRect.X
			offY = contentRect.Y
		} else if obs.Layout.EncodedSize.Valid() && tile.LogicalBounds.Valid() {
			sx = obs.Layout.EncodedSize.Width / tile.LogicalBounds.Width
			sy = obs.Layout.EncodedSize.Height / tile.LogicalBounds.Height
		}
	}
	out := make([]domain.Rect, 0, len(obs.SensitiveRects)*2)
	for _, r := range obs.SensitiveRects {
		if !r.Valid() {
			continue
		}
		if sx != 1.0 || sy != 1.0 || offX != 0 || offY != 0 {
			out = append(out, domain.Rect{
				X:      offX + r.X*sx,
				Y:      offY + r.Y*sy,
				Width:  r.Width * sx,
				Height: r.Height * sy,
			})
		}
		// Include raw rect as well for callers supplying frame-pixel coordinates directly.
		out = append(out, r)
	}
	return out, nil
}

func actionBucketKey(act domain.Action) string {
	return fmt.Sprintf("%s:%.0f,%.0f:%s:%s",
		act.Kind,
		math.Round(act.TargetPoint.X/24.0),
		math.Round(act.TargetPoint.Y/24.0),
		strings.TrimSpace(act.Text),
		strings.Join(act.Keys, "+"),
	)
}

const maxBatchAXDriftPx = 20.0

func isNavigationActionKind(kind domain.ActionKind) bool {
	return kind == domain.ActionOpenURL || kind == domain.ActionOpenApp || kind == domain.ActionFocusWindow
}

func findFreshMatchingAXElement(fresh []grounding.Element, orig grounding.Element, maxDriftPx float64) (grounding.Element, bool) {
	origC := orig.Center()
	var best grounding.Element
	bestDist := math.Inf(1)
	found := false
	for _, cand := range fresh {
		if !cand.Enabled || cand.Sensitive || !cand.Bounds.Valid() {
			continue
		}
		if cand.Role != orig.Role || cand.Name != orig.Name {
			continue
		}
		if orig.ID != "" && cand.ID != "" && cand.ID != orig.ID {
			continue
		}
		cc := cand.Center()
		dist := math.Hypot(cc.X-origC.X, cc.Y-origC.Y)
		if dist <= maxDriftPx && dist < bestDist {
			best = cand
			bestDist = dist
			found = true
		}
	}
	return best, found
}

func shouldSettleBetweenSubActions(prev, next domain.ActionKind) bool {
	if next == domain.ActionText || next == domain.ActionPress || next == domain.ActionHotkey {
		switch prev {
		case domain.ActionClick, domain.ActionDoubleClick, domain.ActionRightClick,
			domain.ActionHotkey, domain.ActionFocusWindow, domain.ActionOpenApp, domain.ActionOpenURL:
			return true
		}
	}
	return prev == domain.ActionFocusWindow || prev == domain.ActionOpenApp || prev == domain.ActionOpenURL
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func isInteractiveAXRole(role string) bool {
	r := strings.ToLower(strings.TrimSpace(role))
	for _, tok := range []string{
		"button", "link", "hyperlink", "textfield", "textarea", "searchfield",
		"combobox", "tab", "menuitem", "checkbox", "radio", "switch", "slider", "edit",
	} {
		if strings.Contains(r, tok) {
			return true
		}
	}
	return false
}

func rectsIntersect(a, b domain.Rect) bool {
	return a.X < b.X+b.Width && a.X+a.Width > b.X &&
		a.Y < b.Y+b.Height && a.Y+a.Height > b.Y
}

func filterAndCapAXElements(raw []grounding.Element, windowBounds domain.Rect, limit int) []grounding.Element {
	if limit <= 0 || len(raw) == 0 {
		return nil
	}
	type rankedElem struct {
		el    grounding.Element
		score int
	}
	ranked := make([]rankedElem, 0, min(len(raw), limit*2))
	for _, el := range raw {
		if el.Sensitive || !el.Enabled || !el.Bounds.Valid() {
			continue
		}
		if strings.TrimSpace(el.Role) == "" && strings.TrimSpace(el.Name) == "" {
			continue
		}
		if windowBounds.Valid() && !rectsIntersect(el.Bounds, windowBounds) {
			continue
		}
		score := 0
		if el.Focused {
			score += 100
		}
		if isInteractiveAXRole(el.Role) {
			score += 10
		}
		if strings.TrimSpace(el.Name) != "" {
			score += 2
		}
		ranked = append(ranked, rankedElem{el: el, score: score})
	}
	slices.SortStableFunc(ranked, func(a, b rankedElem) int {
		return b.score - a.score
	})
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	out := make([]grounding.Element, len(ranked))
	for i, r := range ranked {
		out[i] = r.el
	}
	return out
}

func isDiscretePointerClick(kind domain.ActionKind) bool {
	return kind == domain.ActionClick || kind == domain.ActionDoubleClick || kind == domain.ActionRightClick
}

func isRealForegroundWindow(w domain.WindowIdentity) bool {
	return w.PID > 0 && strings.TrimSpace(w.WindowID) != "" && w.WindowID != "desktop"
}

func windowBoundsStable(a, b domain.Rect, tol float64) bool {
	if !isFiniteFloat(a.X) || !isFiniteFloat(a.Y) || !isFiniteFloat(a.Width) || !isFiniteFloat(a.Height) ||
		!isFiniteFloat(b.X) || !isFiniteFloat(b.Y) || !isFiniteFloat(b.Width) || !isFiniteFloat(b.Height) {
		return false
	}
	return math.Abs(a.X-b.X) <= tol &&
		math.Abs(a.Y-b.Y) <= tol &&
		math.Abs(a.Width-b.Width) <= tol &&
		math.Abs(a.Height-b.Height) <= tol
}

func isTransientObservationChanged(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, fatal := range []string{
		"sensitive", "secure input", "lockscreen", "self-pollut", "self-exclusion",
		"exclusion", "uipi", "elevated", "screen sharing disabled", "authorized display",
		"epoch", "canceled", "cancelled", "deadline exceeded", "blocked",
	} {
		if strings.Contains(msg, fatal) {
			return false
		}
	}
	return strings.Contains(msg, "target or display topology changed during capture") ||
		strings.Contains(msg, "changed during capture")
}

// waitForNavigationSettle waits for a newly opened URL, application, or focused window
// to appear as a real foreground window (PID > 0, WindowID != "desktop") and stabilize
// its WindowID and Bounds within ±1.0 logical pt across 2 consecutive samples within a
// single 2.4s overall deadline. Transient observation-changed errors continue polling;
// any privacy, sensitive, self-pollution, exclusion, or epoch error fails closed immediately.
// Fast synthetic unit tests (InterStepSettleDelay < 20ms) perform a single immediate capture so
// deterministic slice-backed mock observers remain 1-to-1.
func (e *Engine) waitForNavigationSettle(ctx context.Context, startEpoch uint64, before domain.ObservationSnapshot) (domain.ObservationSnapshot, error) {
	if e.cfg.InterStepSettleDelay < 20*time.Millisecond {
		return e.captureSafeObservation(ctx, startEpoch)
	}
	const (
		pollInterval = 170 * time.Millisecond
		maxWait      = 2800 * time.Millisecond
	)
	return e.waitForNavigationSettleWithLimits(ctx, startEpoch, before, pollInterval, maxWait)
}

func isCaptureTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "screen capture timed out") || strings.Contains(msg, "context deadline exceeded")
}

func (e *Engine) waitForNavigationSettleWithLimits(ctx context.Context, startEpoch uint64, before domain.ObservationSnapshot, pollInterval, maxWait time.Duration) (domain.ObservationSnapshot, error) {
	const boundsTol = 1.0
	deadline := time.Now().Add(maxWait)
	var lastReal domain.ObservationSnapshot
	var haveReal bool
	var prevReal *domain.ObservationSnapshot
	var trailingTransientErr error
	var sawDesktop bool
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		if err := sleepCtx(ctx, min(pollInterval, rem)); err != nil {
			return domain.ObservationSnapshot{}, err
		}
		if !e.epochValid(startEpoch) {
			return domain.ObservationSnapshot{}, errEpochRevokedDuringCapture
		}
		rem = time.Until(deadline)
		if rem <= 0 {
			break
		}
		// Avoid starting an expensive ScreenCaptureKit grab on a sliver of remaining budget
		// once we already captured at least one valid real foreground window snapshot.
		if haveReal && maxWait >= time.Second && rem < 450*time.Millisecond {
			break
		}
		pollCtx, cancel := context.WithTimeout(ctx, rem)
		cand, err := e.captureSafeObservation(pollCtx, startEpoch)
		pollErr := pollCtx.Err()
		cancel()
		if ctx.Err() != nil {
			return domain.ObservationSnapshot{}, ctx.Err()
		}
		if err != nil {
			if isTransientObservationChanged(err) {
				trailingTransientErr = err
				prevReal = nil
				if time.Now().Before(deadline) {
					continue
				}
				break
			}
			if errors.Is(pollErr, context.DeadlineExceeded) && isCaptureTimeoutError(err) {
				break
			}
			return domain.ObservationSnapshot{}, err
		}
		if !isRealForegroundWindow(cand.ActiveWindow) {
			prevReal = nil
			sawDesktop = true
			continue
		}
		lastReal = cand
		haveReal = true
		trailingTransientErr = nil
		changed := !isRealForegroundWindow(before.ActiveWindow) ||
			cand.ActiveWindow.PID != before.ActiveWindow.PID ||
			cand.ActiveWindow.WindowID != before.ActiveWindow.WindowID ||
			cand.ActiveWindow.Title != before.ActiveWindow.Title
		if !changed {
			prevReal = nil
			continue
		}
		if prevReal != nil &&
			prevReal.ActiveWindow.WindowID == cand.ActiveWindow.WindowID &&
			windowBoundsStable(prevReal.ActiveWindow.Bounds, cand.ActiveWindow.Bounds, boundsTol) {
			return cand, nil
		}
		cp := cand
		prevReal = &cp
	}
	if trailingTransientErr != nil {
		return domain.ObservationSnapshot{}, trailingTransientErr
	}
	if !haveReal {
		if isRealForegroundWindow(before.ActiveWindow) && sawDesktop {
			return domain.ObservationSnapshot{}, errors.New("classic: target window disappeared to desktop during navigation settle")
		}
		return before, nil
	}
	return lastReal, nil
}

func interruptedTextNote(act domain.Action, propRes domain.ActionResult, propErr error) string {
	if act.Kind != domain.ActionText {
		return ""
	}
	interrupted := propRes.ProgressUnconfirmed || (propRes.DispatchedRunes > 0 && propRes.Outcome != domain.OutcomeVerified && (propErr != nil || propRes.Outcome != domain.OutcomeSubmitted))
	if !interrupted {
		return ""
	}
	return fmt.Sprintf("text input interrupted after ~%d runes (unconfirmed); inspect target field on screen before typing remaining characters", propRes.DispatchedRunes)
}

func isHighMotionFrameDelta(prev, cur screenPerceptualDigest) bool {
	if !prev.isGrid || !cur.isGrid {
		return prev.rawHash != "" && cur.rawHash != "" && prev.rawHash != cur.rawHash
	}
	total := 0
	maxDiff := 0
	for i := range prev.buckets {
		d := int(prev.buckets[i]) - int(cur.buckets[i])
		if d < 0 {
			d = -d
		}
		total += d
		if d > maxDiff {
			maxDiff = d
		}
	}
	meanDiff := total / len(prev.buckets)
	return meanDiff >= highMotionMeanBucketDelta || maxDiff >= highMotionMaxBucketDelta
}

type frameSignature struct {
	hash       [32]byte
	capturedAt time.Time
	hasImage   bool
}

func computeFrameSignature(snap domain.ObservationSnapshot) frameSignature {
	if len(snap.EncodedJPEG) == 0 {
		return frameSignature{capturedAt: snap.CapturedAt}
	}
	return frameSignature{
		hash:       sha256.Sum256(snap.EncodedJPEG),
		capturedAt: snap.CapturedAt,
		hasImage:   true,
	}
}

func (s frameSignature) isFreshRelativeTo(prev frameSignature) bool {
	if !s.hasImage || !prev.hasImage {
		return true
	}
	if s.hash != prev.hash {
		return true
	}
	if !s.capturedAt.IsZero() && !prev.capturedAt.IsZero() && s.capturedAt.After(prev.capturedAt) {
		return true
	}
	return false
}

// capturePlannerObservation applies a bounded <=120ms anti-stale settle check when within 1.5s
// of an ActionScroll or high-motion frame delta, ensuring we only stop early once two genuinely
// fresh captures (advancing bytes hash or CapturedAt timestamp) stabilize.
func (e *Engine) capturePlannerObservation(ctx context.Context, startEpoch uint64, lastScrollOrHighMotionAt time.Time) (domain.ObservationSnapshot, error) {
	first, err := e.captureSafeObservation(ctx, startEpoch)
	if err != nil {
		return domain.ObservationSnapshot{}, err
	}
	if e.cfg.PostScrollSettleDelay < 20*time.Millisecond {
		return first, nil
	}
	if lastScrollOrHighMotionAt.IsZero() || time.Since(lastScrollOrHighMotionAt) > postScrollMotionGuardWindow {
		return first, nil
	}
	if len(first.EncodedJPEG) == 0 {
		return first, nil
	}

	deadline := time.Now().Add(postScrollMotionGuardTimeout)
	latest := first
	prevSig := computeFrameSignature(first)
	prevFreshDigest := computeInteriorPerceptualDigest(first.EncodedJPEG)
	stableFreshPairs := 0

	for time.Now().Before(deadline) {
		if !e.epochValid(startEpoch) {
			return domain.ObservationSnapshot{}, errEpochRevokedDuringCapture
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			break
		}
		if wait > postScrollMotionGuardInterval {
			wait = postScrollMotionGuardInterval
		}
		if err := sleepCtx(ctx, wait); err != nil {
			return domain.ObservationSnapshot{}, err
		}
		if !e.epochValid(startEpoch) {
			return domain.ObservationSnapshot{}, errEpochRevokedDuringCapture
		}
		cand, cErr := e.captureSafeObservation(ctx, startEpoch)
		if cErr != nil {
			return domain.ObservationSnapshot{}, cErr
		}
		if len(cand.EncodedJPEG) == 0 {
			continue
		}
		sig := computeFrameSignature(cand)
		if !sig.isFreshRelativeTo(prevSig) {
			// Same cached snapshot bytes & timestamp — never count as a second stable fresh frame.
			continue
		}
		curDigest := computeInteriorPerceptualDigest(cand.EncodedJPEG)
		latest = cand
		prevSig = sig
		if curDigest.unchangedFrom(prevFreshDigest) {
			stableFreshPairs++
			if stableFreshPairs >= 1 {
				// prevFreshDigest (fresh capture #N-1) and curDigest (fresh capture #N) stabilized.
				return latest, nil
			}
		} else {
			stableFreshPairs = 0
		}
		prevFreshDigest = curDigest
	}
	return latest, nil
}
