package uiclient

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/dsl"
	"github.com/web-casa/divemakeup/internal/ipc"
)

var cliBridgeTagSeq atomic.Uint64

func newCLIBridgeRequestTag() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "cb-" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("cb-%d-%d", time.Now().UnixNano(), cliBridgeTagSeq.Add(1))
}

const (
	defaultHeartbeatInterval  = 5 * time.Second
	maxReplayAnnotationsStep  = 32
	maxActionVisualBadgeRunes = 24
	maxActionVisualDispRunes  = 128
)

// LocalLLMStatus reports sanitized status of dive-launcher's managed local llama-server engine.
type LocalLLMStatus struct {
	PackageFlavor    string
	RuntimeInstalled bool
	Running          bool
	LoopbackBaseURL  string
	LoadedModelID    string
	ServedAlias      string
	AcceleratorLabel string
	DownloadedModels []string
	DownloadingID    string
	DownloadPercent  int
	DownloadStatus   string
	ErrorText        string
}

// LocalSTTStatus reports runtime and download status of dive-launcher's managed local STT engine.
// Callers must NEVER log BearerToken.
type LocalSTTStatus struct {
	Supported        bool
	RuntimeInstalled bool
	ModelInstalled   bool
	Running          bool
	LoopbackBaseURL  string
	BearerToken      string
	ActiveModelID    string
	LicenseSummary   string
	DownloadingID    string
	DownloadPercent  int
	DownloadStatus   string
	ErrorText        string
}

// CLIBridgeAgentInfo describes one discovered or probed official CLI subscription bridge.
type CLIBridgeAgentInfo struct {
	ID               string
	DisplayName      string
	Tier             int
	Installed        bool
	Version          string
	SupportsVision   bool
	ReadOnlyVerified bool
	AuthHint         string
	AvailableModels  []string
	ErrorText        string
}

// CLIBridgeSnapshot reports build support and discovered CLI bridge agents.
type CLIBridgeSnapshot struct {
	SupportedOnBuild bool
	Agents           []CLIBridgeAgentInfo
	ErrorText        string
}

// CLIBridgeTurnRequest submits a single read-only turn to an official CLI bridge.
type CLIBridgeTurnRequest struct {
	AgentID          string
	ModelID          string
	Prompt           string
	ImagePNG         []byte
	ImageSHA256      string
	AllowTier2OptIn  bool
	PrivacyCertified bool
	Epoch            uint64
	RequestTag       string
}

// CLIBridgeTurnResponse returns a read-only reply from an official CLI bridge.
type CLIBridgeTurnResponse struct {
	SupportedOnBuild bool
	ReplyText        string
	ModelUsed        string
	RequestTag       string
	ErrorText        string
}

// ExecTaskStatus reports sanitized progress for a controlled-execution task managed by dive-launcher.
type ExecTaskStatus struct {
	TaskID           string
	JobID            string
	State            string
	StepCount        int
	MaxSteps         int
	Summary          string
	ClarifyQuestion  string
	Detail           string
	CostNanoUSD      int64
	CostTokens       int64
	CostPricedReqs   int64
	CostUnpricedReqs int64
	UpdatedAtUnixMs  int64
}

// LauncherState is the sanitized mode status returned by dive-launcher's local control socket.
type LauncherState struct {
	Mode              string
	LauncherExePath   string
	BrokerTicketPath  string
	ApprovalPID       int
	BrokerReady       bool
	ApprovalTier      string
	WindowLockEnabled bool
	LockedWindowID    string
	LockedAppLabel    string
	LastErrorCode     string
	Detail            string
	LocalLLM          *LocalLLMStatus
	LocalSTT          *LocalSTTStatus
	ExecTask          *ExecTaskStatus
}

// ActionVisualFeedback is the sanitized, zero-secret action visual state mirrored from
// SafetyBroker status responses so cmd/dive never imports internal/ipc.
type ActionVisualFeedback struct {
	Seq             uint64       `json:"seq"`
	Epoch           uint64       `json:"epoch"`
	Phase           string       `json:"phase"`
	ActionKind      string       `json:"action_kind"`
	DisplayID       string       `json:"display_id,omitempty"`
	FromX           float64      `json:"from_x,omitempty"`
	FromY           float64      `json:"from_y,omitempty"`
	TargetX         float64      `json:"target_x,omitempty"`
	TargetY         float64      `json:"target_y,omitempty"`
	TargetRect      *domain.Rect `json:"target_rect,omitempty"`
	BadgeText       string       `json:"badge_text,omitempty"`
	UpdatedAtUnixMs int64        `json:"updated_at_unix_ms"`
}

// BrokerStatus is the sanitized broker readiness snapshot visible to RoleUI.
type BrokerStatus struct {
	SessionID           string
	Epoch               uint64
	MonitorHealthy      bool
	ApprovalReady       bool
	SupervisorReady     bool
	Draining            bool
	LedgerHasOwned      bool
	ApprovalTier        string
	WindowLockEnabled   bool
	LockedWindowID      string
	LockedAppLabel      string
	LockdownModeEnabled bool
	ActionVisual        *ActionVisualFeedback
}

// TaskItem is a read-only durable task summary for the Native GPU Replay picker.
type TaskItem struct {
	ID            string
	Title         string
	Status        string
	SpokenSummary string
	ResumeNote    string
	UpdatedAtMs   int64
}

// TaskStepItem is a sanitized, validated Replay step returned by SafetyBroker.
type TaskStepItem struct {
	Seq         int
	ActionID    string
	ActionKind  string
	Summary     string
	Outcome     string
	Verified    bool
	LatencyMS   float64
	Annotations []dsl.AnnotationCommand
}

// TaskStepsPage is one bounded page of validated Replay steps.
type TaskStepsPage struct {
	TaskID  string
	Steps   []TaskStepItem
	HasMore bool
}

// VFSFile is a read-only VFS document retrieved via broker ACLs.
type VFSFile struct {
	Path     string
	Scope    string
	Content  string
	Revision int64
}

// StopResult confirms broker-wide epoch revocation triggered by UI emergency stop.
type StopResult struct {
	OldEpoch   uint64
	NewEpoch   uint64
	CleanupErr string
}

// LauncherClient is the narrow, strictly read-only/intent-only IPC client used by cmd/dive
// to communicate with cmd/dive-launcher's local control socket (ADR-0004).
// It intentionally exposes ZERO write, lease, proposal, approval, provisioning, or store mutation calls.
type LauncherClient struct {
	mu       sync.Mutex
	client   *ipc.Client
	hbCancel context.CancelFunc
	closed   bool
}

// DialLauncherTicket consumes a one-shot 0600 RoleUI ticket provisioned by dive-launcher,
// verifies RoleUI, connects over authenticated AF_UNIX IPC, zeroes the in-memory secret,
// and starts a background heartbeat below the 15s idle deadline.
func DialLauncherTicket(ctx context.Context, ticketPath string) (*LauncherClient, error) {
	ticket, secret, err := ipc.ConsumeTicketFile(ticketPath)
	if err != nil {
		return nil, fmt.Errorf("uiclient: consume launcher ticket: %w", err)
	}
	defer clear(secret)
	if ticket.Role != domain.RoleUI {
		return nil, fmt.Errorf("uiclient: launcher ticket role %q is not ui", ticket.Role)
	}
	return newLauncherClient(ctx, ticket.SocketPath, ticket.PrincipalID, secret)
}

// DialLauncherTicketPointer waits for dive-launcher's atomic non-secret pointer file,
// deletes it immediately, and dials via DialLauncherTicket (zero-race GUI startup).
func DialLauncherTicketPointer(ctx context.Context, pointerPath string, waitTimeout time.Duration) (*LauncherClient, error) {
	ticketPath, err := ipc.WaitAndConsumeTicketPointer(ctx, pointerPath, waitTimeout)
	if err != nil {
		return nil, fmt.Errorf("uiclient: wait launcher ticket pointer: %w", err)
	}
	return DialLauncherTicket(ctx, ticketPath)
}

func newLauncherClient(ctx context.Context, socketPath, principalID string, secret []byte) (*LauncherClient, error) {
	c, err := ipc.Dial(ctx, socketPath, principalID, secret)
	if err != nil {
		return nil, fmt.Errorf("uiclient: dial launcher control IPC: %w", err)
	}
	hbCtx, hbCancel := context.WithCancel(context.Background())
	c.StartHeartbeat(hbCtx, defaultHeartbeatInterval)
	return &LauncherClient{
		client:   c,
		hbCancel: hbCancel,
	}, nil
}

// Status queries dive-launcher's current operating mode ("tutor", "starting", or "controlled_exec").
func (lc *LauncherClient) Status(ctx context.Context) (LauncherState, error) {
	return lc.sendIntent(ctx, ipc.UserIntentRequest{Action: "status"})
}

// StatusWithBrokerTicket queries dive-launcher status and requests a read-only RoleUI broker
// ticket when controlled_exec is already active (e.g. after auto-start on launch).
func (lc *LauncherClient) StatusWithBrokerTicket(ctx context.Context) (LauncherState, error) {
	return lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action:           "status",
		WantBrokerTicket: true,
	})
}

// EnableExecution requests dive-launcher to start the controlled-execution plane ONLY when
// the user explicitly acknowledged the in-UI double-confirmation consent banner.
func (lc *LauncherClient) EnableExecution(ctx context.Context, consentAck bool) (LauncherState, error) {
	return lc.EnableExecutionWithTier(ctx, consentAck, "")
}

// EnableExecutionWithTier requests dive-launcher to start the controlled-execution plane with an
// optional initial approval tier ("relaxed_safe", "standard", or "strict").
func (lc *LauncherClient) EnableExecutionWithTier(ctx context.Context, consentAck bool, tier string) (LauncherState, error) {
	if !consentAck {
		return LauncherState{}, errors.New("uiclient: explicit user consent acknowledgement required")
	}
	return lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action:              "enable_execution",
		ConsentAcknowledged: true,
		ApprovalTier:        strings.TrimSpace(tier),
	})
}

// SetApprovalTier requests dive-launcher to update the approval tier via MsgUserIntent.
func (lc *LauncherClient) SetApprovalTier(ctx context.Context, tier string) (LauncherState, error) {
	trimmed := strings.TrimSpace(tier)
	if trimmed == "" {
		return LauncherState{}, errors.New("uiclient: approval tier must not be empty")
	}
	return lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action:       "set_approval_tier",
		ApprovalTier: trimmed,
	})
}

// SetWindowLock requests dive-launcher to toggle SafetyBroker's single-window execution lock via MsgUserIntent.
func (lc *LauncherClient) SetWindowLock(ctx context.Context, enabled bool) (LauncherState, error) {
	return lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action:            "set_window_lock",
		WindowLockEnabled: enabled,
	})
}

// LocalSTTDownload requests dive-launcher to download a managed local STT model via MsgUserIntent.
func (lc *LauncherClient) LocalSTTDownload(ctx context.Context, modelID string) (LauncherState, error) {
	return lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action:     "local_stt_download",
		STTModelID: strings.TrimSpace(modelID),
	})
}

// LocalSTTCancelDownload cancels an in-progress managed local STT model download via MsgUserIntent.
func (lc *LauncherClient) LocalSTTCancelDownload(ctx context.Context) (LauncherState, error) {
	return lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action: "local_stt_cancel_download",
	})
}

// LocalSTTStart requests dive-launcher to start the managed loopback-only local STT server via MsgUserIntent.
func (lc *LauncherClient) LocalSTTStart(ctx context.Context, modelID string) (LauncherState, error) {
	return lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action:     "local_stt_start",
		STTModelID: strings.TrimSpace(modelID),
	})
}

// LocalSTTStop requests dive-launcher to stop the managed loopback-only local STT server via MsgUserIntent.
func (lc *LauncherClient) LocalSTTStop(ctx context.Context) (LauncherState, error) {
	return lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action: "local_stt_stop",
	})
}

// OpenOSExecutionSettings requests dive-launcher to open an allowlisted macOS Privacy pane
// ("accessibility" or "input_monitoring").
func (lc *LauncherClient) OpenOSExecutionSettings(ctx context.Context, target string) error {
	switch target {
	case "accessibility", "input_monitoring":
	default:
		return fmt.Errorf("uiclient: unsupported OS execution settings target %q", target)
	}
	_, err := lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action: "open_os_execution_settings",
		Target: target,
	})
	return err
}

// DisableExecution requests dive-launcher to gracefully shut down controlled execution
// and return to pure read-only Tutor mode.
func (lc *LauncherClient) DisableExecution(ctx context.Context) (LauncherState, error) {
	return lc.sendIntent(ctx, ipc.UserIntentRequest{Action: "disable_execution"})
}

// EmergencyStop notifies dive-launcher to immediately trigger broker emergency revocation.
func (lc *LauncherClient) EmergencyStop(ctx context.Context) (LauncherState, error) {
	return lc.sendIntent(ctx, ipc.UserIntentRequest{Action: "emergency_stop"})
}

// LocalLLMStatus queries dive-launcher's managed local inference engine status and downloaded models.
func (lc *LauncherClient) LocalLLMStatus(ctx context.Context) (LocalLLMStatus, error) {
	st, err := lc.sendIntent(ctx, ipc.UserIntentRequest{Action: "local_llm_status"})
	if err != nil {
		return LocalLLMStatus{}, err
	}
	if st.LocalLLM != nil {
		return *st.LocalLLM, nil
	}
	return LocalLLMStatus{PackageFlavor: "thin"}, nil
}

// LocalLLMDownload requests dive-launcher to download a curated GGUF+mmproj vision model.
func (lc *LauncherClient) LocalLLMDownload(ctx context.Context, modelID string, useMirror bool) (LocalLLMStatus, error) {
	st, err := lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action:    "local_llm_download",
		ModelID:   strings.TrimSpace(modelID),
		UseMirror: useMirror,
	})
	if err != nil {
		return LocalLLMStatus{}, err
	}
	if st.LocalLLM != nil {
		return *st.LocalLLM, nil
	}
	return LocalLLMStatus{PackageFlavor: "thin"}, nil
}

// LocalLLMCancelDownload cancels an in-progress local model download cleanly.
func (lc *LauncherClient) LocalLLMCancelDownload(ctx context.Context) (LocalLLMStatus, error) {
	st, err := lc.sendIntent(ctx, ipc.UserIntentRequest{Action: "local_llm_cancel"})
	if err != nil {
		return LocalLLMStatus{}, err
	}
	if st.LocalLLM != nil {
		return *st.LocalLLM, nil
	}
	return LocalLLMStatus{PackageFlavor: "thin"}, nil
}

// LocalLLMStart requests dive-launcher to launch the managed loopback-only llama-server process.
func (lc *LauncherClient) LocalLLMStart(ctx context.Context, modelID, customGGUF, customMMProj, accelerator string, port, contextSize int) (LocalLLMStatus, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 130*time.Second)
		defer cancel()
	}
	st, err := lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action:           "local_llm_start",
		ModelID:          strings.TrimSpace(modelID),
		CustomGGUFPath:   strings.TrimSpace(customGGUF),
		CustomMMProjPath: strings.TrimSpace(customMMProj),
		Accelerator:      strings.TrimSpace(accelerator),
		Port:             port,
		ContextSize:      contextSize,
	})
	if err != nil {
		return LocalLLMStatus{}, err
	}
	if st.LocalLLM != nil {
		return *st.LocalLLM, nil
	}
	return LocalLLMStatus{PackageFlavor: "thin"}, nil
}

// LocalLLMStop requests dive-launcher to gracefully stop the managed llama-server child process.
func (lc *LauncherClient) LocalLLMStop(ctx context.Context) (LocalLLMStatus, error) {
	st, err := lc.sendIntent(ctx, ipc.UserIntentRequest{Action: "local_llm_stop"})
	if err != nil {
		return LocalLLMStatus{}, err
	}
	if st.LocalLLM != nil {
		return *st.LocalLLM, nil
	}
	return LocalLLMStatus{PackageFlavor: "thin"}, nil
}

// RevealAppInFinder asks dive-launcher to reveal its own app bundle (or executable) in macOS Finder.
// No caller-supplied path is ever sent over IPC.
func (lc *LauncherClient) RevealAppInFinder(ctx context.Context) error {
	_, err := lc.sendIntent(ctx, ipc.UserIntentRequest{Action: "reveal_app_in_finder"})
	return err
}

// RunExecTask submits a user-confirmed controlled-execution task intent strictly via MsgUserIntent.
// dive-launcher rejects it unless controlled_exec mode is already active after double confirmation.
func (lc *LauncherClient) RunExecTask(ctx context.Context, prompt, shareMode string, displayIDs []string, maxSteps int) (ExecTaskStatus, error) {
	trimmedPrompt := strings.TrimSpace(prompt)
	if trimmedPrompt == "" {
		return ExecTaskStatus{}, errors.New("uiclient: execution task prompt must not be empty")
	}
	st, err := lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action:     "run_exec_task",
		Prompt:     trimmedPrompt,
		ShareMode:  strings.TrimSpace(shareMode),
		DisplayIDs: append([]string(nil), displayIDs...),
		MaxSteps:   maxSteps,
	})
	if err != nil {
		return ExecTaskStatus{}, err
	}
	if st.ExecTask != nil {
		return *st.ExecTask, nil
	}
	return ExecTaskStatus{State: "running"}, nil
}

// SteerExecTask updates the goal of the caller's active controlled-execution task without starting a second runtime.
func (lc *LauncherClient) SteerExecTask(ctx context.Context, jobID, prompt string) (ExecTaskStatus, error) {
	trimmedPrompt := strings.TrimSpace(prompt)
	if trimmedPrompt == "" {
		return ExecTaskStatus{}, errors.New("uiclient: live execution goal must not be empty")
	}
	st, err := lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action: "steer_exec_task",
		JobID:  strings.TrimSpace(jobID),
		Prompt: trimmedPrompt,
	})
	if err != nil {
		return ExecTaskStatus{}, err
	}
	if st.ExecTask != nil {
		return *st.ExecTask, nil
	}
	return ExecTaskStatus{JobID: strings.TrimSpace(jobID), State: "running"}, nil
}

// ExecTaskStatus polls dive-launcher for sanitized progress of a controlled-execution task job.
func (lc *LauncherClient) ExecTaskStatus(ctx context.Context, jobID string) (ExecTaskStatus, error) {
	st, err := lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action: "exec_task_status",
		JobID:  strings.TrimSpace(jobID),
	})
	if err != nil {
		return ExecTaskStatus{}, err
	}
	if st.ExecTask != nil {
		return *st.ExecTask, nil
	}
	return ExecTaskStatus{State: "idle"}, nil
}

// CancelExecTask asks dive-launcher to cancel only its own spawned runtime task job.
func (lc *LauncherClient) CancelExecTask(ctx context.Context, jobID string) (ExecTaskStatus, error) {
	st, err := lc.sendIntent(ctx, ipc.UserIntentRequest{
		Action: "cancel_exec_task",
		JobID:  strings.TrimSpace(jobID),
	})
	if err != nil {
		return ExecTaskStatus{}, err
	}
	if st.ExecTask != nil {
		return *st.ExecTask, nil
	}
	return ExecTaskStatus{State: "cancelled"}, nil
}

func (lc *LauncherClient) activeClient() (*ipc.Client, error) {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	if lc.closed || lc.client == nil {
		return nil, errors.New("uiclient: launcher client closed")
	}
	return lc.client, nil
}

func convertCLIBridgeAgent(a ipc.CLIBridgeAgentStatus) CLIBridgeAgentInfo {
	return CLIBridgeAgentInfo{
		ID:               a.ID,
		DisplayName:      a.DisplayName,
		Tier:             a.Tier,
		Installed:        a.Installed,
		Version:          a.Version,
		SupportsVision:   a.SupportsVision,
		ReadOnlyVerified: a.ReadOnlyVerified,
		AuthHint:         a.AuthHint,
		AvailableModels:  append([]string(nil), a.AvailableModels...),
		ErrorText:        a.ErrorText,
	}
}

// CLIBridgeDiscover queries dive-launcher for installed official CLI subscription bridges.
func (lc *LauncherClient) CLIBridgeDiscover(ctx context.Context, allowTier2 bool) (CLIBridgeSnapshot, error) {
	c, err := lc.activeClient()
	if err != nil {
		return CLIBridgeSnapshot{}, err
	}
	var resp ipc.CLIBridgeResponse
	if err := c.Call(ctx, ipc.MsgCLIBridge, ipc.CLIBridgeRequest{
		Action:          "discover",
		AllowTier2OptIn: allowTier2,
	}, &resp); err != nil {
		return CLIBridgeSnapshot{}, err
	}
	agents := make([]CLIBridgeAgentInfo, 0, len(resp.Agents))
	for _, a := range resp.Agents {
		agents = append(agents, convertCLIBridgeAgent(a))
	}
	return CLIBridgeSnapshot{
		SupportedOnBuild: resp.SupportedOnBuild,
		Agents:           agents,
		ErrorText:        resp.ErrorText,
	}, nil
}

// CLIBridgeProbe actively probes read-only support, version, vision, and model availability for one CLI bridge.
func (lc *LauncherClient) CLIBridgeProbe(ctx context.Context, agentID string, allowTier2 bool) (CLIBridgeAgentInfo, error) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return CLIBridgeAgentInfo{}, errors.New("uiclient: cli bridge agentID required")
	}
	c, err := lc.activeClient()
	if err != nil {
		return CLIBridgeAgentInfo{}, err
	}
	var resp ipc.CLIBridgeResponse
	if err := c.Call(ctx, ipc.MsgCLIBridge, ipc.CLIBridgeRequest{
		Action:          "probe",
		AgentID:         agentID,
		AllowTier2OptIn: allowTier2,
	}, &resp); err != nil {
		return CLIBridgeAgentInfo{}, err
	}
	if len(resp.Agents) > 0 {
		return convertCLIBridgeAgent(resp.Agents[0]), nil
	}
	if resp.ErrorText != "" {
		return CLIBridgeAgentInfo{ID: agentID, ErrorText: resp.ErrorText}, fmt.Errorf("uiclient: cli bridge probe: %s", resp.ErrorText)
	}
	return CLIBridgeAgentInfo{ID: agentID}, errors.New("uiclient: cli bridge probe returned no agent status")
}

// CLIBridgeTurn executes a single read-only CLI bridge turn.
// Fails closed before sending IPC if Prompt is empty, ImagePNG exceeds 512 KiB, or
// ImagePNG is attached without PrivacyCertified == true.
func (lc *LauncherClient) CLIBridgeTurn(ctx context.Context, req CLIBridgeTurnRequest) (CLIBridgeTurnResponse, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return CLIBridgeTurnResponse{}, errors.New("uiclient: cli bridge prompt must not be empty")
	}
	if len(req.ImagePNG) > ipc.MaxCLIBridgeImageBytes {
		return CLIBridgeTurnResponse{}, fmt.Errorf("uiclient: cli bridge image exceeds %d bytes", ipc.MaxCLIBridgeImageBytes)
	}
	if len(req.ImagePNG) > 0 && !req.PrivacyCertified {
		return CLIBridgeTurnResponse{}, errors.New("uiclient: cli bridge image attachment requires privacy exclusion certification")
	}
	if err := ctx.Err(); err != nil {
		return CLIBridgeTurnResponse{}, err
	}
	c, err := lc.activeClient()
	if err != nil {
		return CLIBridgeTurnResponse{}, err
	}
	requestTag := strings.TrimSpace(req.RequestTag)
	if requestTag == "" {
		requestTag = newCLIBridgeRequestTag()
	}
	var resp ipc.CLIBridgeResponse
	if err := c.Call(ctx, ipc.MsgCLIBridge, ipc.CLIBridgeRequest{
		Action:           "turn",
		AgentID:          strings.TrimSpace(req.AgentID),
		ModelID:          strings.TrimSpace(req.ModelID),
		Prompt:           req.Prompt,
		ImagePNG:         req.ImagePNG,
		ImageSHA256:      strings.TrimSpace(req.ImageSHA256),
		AllowTier2OptIn:  req.AllowTier2OptIn,
		PrivacyCertified: req.PrivacyCertified,
		Epoch:            req.Epoch,
		RequestTag:       requestTag,
	}, &resp); err != nil {
		if ctx.Err() != nil {
			cancelCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = lc.CLIBridgeCancel(cancelCtx, requestTag)
			cancel()
			return CLIBridgeTurnResponse{}, ctx.Err()
		}
		return CLIBridgeTurnResponse{}, err
	}
	return CLIBridgeTurnResponse{
		SupportedOnBuild: resp.SupportedOnBuild,
		ReplyText:        resp.ReplyText,
		ModelUsed:        resp.ModelUsed,
		RequestTag:       resp.RequestTag,
		ErrorText:        resp.ErrorText,
	}, nil
}

// CLIBridgeCancel cancels an in-flight CLI bridge turn identified by requestTag.
func (lc *LauncherClient) CLIBridgeCancel(ctx context.Context, requestTag string) error {
	requestTag = strings.TrimSpace(requestTag)
	if requestTag == "" {
		return errors.New("uiclient: cli bridge requestTag required")
	}
	c, err := lc.activeClient()
	if err != nil {
		return err
	}
	var resp ipc.CLIBridgeResponse
	return c.Call(ctx, ipc.MsgCLIBridge, ipc.CLIBridgeRequest{
		Action:     "cancel",
		RequestTag: requestTag,
	}, &resp)
}

func (lc *LauncherClient) sendIntent(ctx context.Context, req ipc.UserIntentRequest) (LauncherState, error) {
	lc.mu.Lock()
	c := lc.client
	closed := lc.closed
	lc.mu.Unlock()
	if closed || c == nil {
		return LauncherState{}, errors.New("uiclient: launcher client closed")
	}
	var resp ipc.UserIntentResponse
	if err := c.Call(ctx, ipc.MsgUserIntent, req, &resp); err != nil {
		return LauncherState{}, err
	}
	out := LauncherState{
		Mode:              resp.Mode,
		LauncherExePath:   resp.LauncherExePath,
		BrokerTicketPath:  resp.BrokerTicketPath,
		ApprovalPID:       resp.ApprovalPID,
		BrokerReady:       resp.BrokerReady,
		ApprovalTier:      resp.ApprovalTier,
		WindowLockEnabled: resp.WindowLockEnabled,
		LockedWindowID:    resp.LockedWindowID,
		LockedAppLabel:    sanitizeVisualText(resp.LockedAppLabel, 128),
		LastErrorCode:     resp.LastErrorCode,
		Detail:            resp.Detail,
	}
	if resp.LocalLLM != nil {
		out.LocalLLM = &LocalLLMStatus{
			PackageFlavor:    resp.LocalLLM.PackageFlavor,
			RuntimeInstalled: resp.LocalLLM.RuntimeInstalled,
			Running:          resp.LocalLLM.Running,
			LoopbackBaseURL:  resp.LocalLLM.LoopbackBaseURL,
			LoadedModelID:    resp.LocalLLM.LoadedModelID,
			ServedAlias:      resp.LocalLLM.ServedAlias,
			AcceleratorLabel: resp.LocalLLM.AcceleratorLabel,
			DownloadedModels: append([]string(nil), resp.LocalLLM.DownloadedModels...),
			DownloadingID:    resp.LocalLLM.DownloadingID,
			DownloadPercent:  resp.LocalLLM.DownloadPercent,
			DownloadStatus:   resp.LocalLLM.DownloadStatus,
			ErrorText:        resp.LocalLLM.ErrorText,
		}
	}
	if resp.LocalSTT != nil {
		out.LocalSTT = &LocalSTTStatus{
			Supported:        resp.LocalSTT.Supported,
			RuntimeInstalled: resp.LocalSTT.RuntimeInstalled,
			ModelInstalled:   resp.LocalSTT.ModelInstalled,
			Running:          resp.LocalSTT.Running,
			LoopbackBaseURL:  resp.LocalSTT.LoopbackBaseURL,
			BearerToken:      resp.LocalSTT.BearerToken,
			ActiveModelID:    resp.LocalSTT.ActiveModelID,
			LicenseSummary:   resp.LocalSTT.LicenseSummary,
			DownloadingID:    resp.LocalSTT.DownloadingID,
			DownloadPercent:  resp.LocalSTT.DownloadPercent,
			DownloadStatus:   resp.LocalSTT.DownloadStatus,
			ErrorText:        resp.LocalSTT.ErrorText,
		}
	}
	if resp.ExecTask != nil {
		out.ExecTask = &ExecTaskStatus{
			TaskID:           resp.ExecTask.TaskID,
			JobID:            resp.ExecTask.JobID,
			State:            resp.ExecTask.State,
			StepCount:        resp.ExecTask.StepCount,
			MaxSteps:         resp.ExecTask.MaxSteps,
			Summary:          sanitizeVisualText(resp.ExecTask.Summary, 256),
			ClarifyQuestion:  sanitizeVisualText(resp.ExecTask.ClarifyQuestion, 256),
			Detail:           sanitizeVisualText(resp.ExecTask.Detail, 512),
			CostNanoUSD:      resp.ExecTask.CostNanoUSD,
			CostTokens:       resp.ExecTask.CostTokens,
			CostPricedReqs:   resp.ExecTask.CostPricedReqs,
			CostUnpricedReqs: resp.ExecTask.CostUnpricedReqs,
			UpdatedAtUnixMs:  resp.ExecTask.UpdatedAtUnixMs,
		}
	}
	return out, nil
}

// Done closes when the launcher IPC connection terminates.
func (lc *LauncherClient) Done() <-chan struct{} {
	lc.mu.Lock()
	c := lc.client
	lc.mu.Unlock()
	if c == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return c.Done()
}

// Close stops heartbeats and closes the launcher IPC connection cleanly.
func (lc *LauncherClient) Close() error {
	lc.mu.Lock()
	if lc.closed {
		lc.mu.Unlock()
		return nil
	}
	lc.closed = true
	cancel := lc.hbCancel
	c := lc.client
	lc.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if c != nil {
		return c.Close()
	}
	return nil
}

// BrokerReadClient is the strictly read-only + emergency-stop RoleUI client to SafetyBroker (ADR-0004).
// By static AST gate, this package NEVER references lease, proposal, approval, provisioning,
// or task/VFS write message constants.
type BrokerReadClient struct {
	mu       sync.Mutex
	client   *ipc.Client
	hbCancel context.CancelFunc
	closed   bool
}

// DialBrokerTicket consumes a broker-provisioned one-shot 0600 RoleUI ticket, verifies RoleUI,
// connects over mutually authenticated AF_UNIX IPC, zeroes the secret, and starts heartbeats.
func DialBrokerTicket(ctx context.Context, ticketPath string) (*BrokerReadClient, error) {
	ticket, secret, err := ipc.ConsumeTicketFile(ticketPath)
	if err != nil {
		return nil, fmt.Errorf("uiclient: consume broker ticket: %w", err)
	}
	defer clear(secret)
	if ticket.Role != domain.RoleUI {
		return nil, fmt.Errorf("uiclient: broker ticket role %q is not ui", ticket.Role)
	}
	return newBrokerReadClient(ctx, ticket.SocketPath, ticket.PrincipalID, secret)
}

func newBrokerReadClient(ctx context.Context, socketPath, principalID string, secret []byte) (*BrokerReadClient, error) {
	c, err := ipc.Dial(ctx, socketPath, principalID, secret)
	if err != nil {
		return nil, fmt.Errorf("uiclient: dial broker IPC: %w", err)
	}
	hbCtx, hbCancel := context.WithCancel(context.Background())
	c.StartHeartbeat(hbCtx, defaultHeartbeatInterval)
	return &BrokerReadClient{
		client:   c,
		hbCancel: hbCancel,
	}, nil
}

func (bc *BrokerReadClient) activeClient() (*ipc.Client, error) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if bc.closed || bc.client == nil {
		return nil, errors.New("uiclient: broker read client closed")
	}
	return bc.client, nil
}

// Status returns sanitized broker readiness and epoch status.
func (bc *BrokerReadClient) Status(ctx context.Context) (BrokerStatus, error) {
	c, err := bc.activeClient()
	if err != nil {
		return BrokerStatus{}, err
	}
	var resp ipc.BrokerStatusResponse
	if err := c.Call(ctx, ipc.MsgBrokerStatus, nil, &resp); err != nil {
		return BrokerStatus{}, err
	}
	return BrokerStatus{
		SessionID:           resp.SessionID,
		Epoch:               resp.Epoch,
		MonitorHealthy:      resp.MonitorHealthy,
		ApprovalReady:       resp.ApprovalReady,
		SupervisorReady:     resp.SupervisorReady,
		Draining:            resp.Draining,
		LedgerHasOwned:      resp.LedgerHasOwned,
		ApprovalTier:        resp.ApprovalTier,
		WindowLockEnabled:   resp.WindowLockEnabled,
		LockedWindowID:      resp.LockedWindowID,
		LockedAppLabel:      sanitizeVisualText(resp.LockedAppLabel, 128),
		LockdownModeEnabled: resp.LockdownModeEnabled,
		ActionVisual:        sanitizeActionVisualFeedback(resp.ActionVisual),
	}, nil
}

func isValidActionVisualPhase(phase string) bool {
	switch phase {
	case "idle", "pending_approval", "executing", "completed", "denied", "takeover":
		return true
	default:
		return false
	}
}

func isValidActionVisualKind(kind string) bool {
	switch kind {
	case "", "click", "double_click", "right_click", "drag", "scroll", "hotkey", "type", "focus_window":
		return true
	default:
		return false
	}
}

func isFiniteFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func sanitizeVisualText(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsControl(r) ||
			unicode.Is(unicode.Cf, r) ||
			unicode.Is(unicode.Zl, r) ||
			unicode.Is(unicode.Zp, r) ||
			domain.IsInvisibleTextRune(r) {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return ""
	}
	var out strings.Builder
	count := 0
	for _, r := range cleaned {
		if count >= maxRunes {
			break
		}
		out.WriteRune(r)
		count++
	}
	return out.String()
}

func sanitizeActionVisualFeedback(src *ipc.ActionVisualFeedback) *ActionVisualFeedback {
	if src == nil {
		return nil
	}
	if !isValidActionVisualPhase(src.Phase) || !isValidActionVisualKind(src.ActionKind) {
		return nil
	}
	if !isFiniteFloat(src.FromX) || !isFiniteFloat(src.FromY) ||
		!isFiniteFloat(src.TargetX) || !isFiniteFloat(src.TargetY) {
		return nil
	}
	out := &ActionVisualFeedback{
		Seq:             src.Seq,
		Epoch:           src.Epoch,
		Phase:           src.Phase,
		ActionKind:      src.ActionKind,
		DisplayID:       sanitizeVisualText(src.DisplayID, maxActionVisualDispRunes),
		FromX:           src.FromX,
		FromY:           src.FromY,
		TargetX:         src.TargetX,
		TargetY:         src.TargetY,
		BadgeText:       sanitizeVisualText(src.BadgeText, maxActionVisualBadgeRunes),
		UpdatedAtUnixMs: src.UpdatedAtUnixMs,
	}
	if src.TargetRect != nil {
		r := *src.TargetRect
		if r.Valid() {
			out.TargetRect = &r
		}
	}
	return out
}

// ListTasks returns read-only durable task summaries for the Replay picker.
func (bc *BrokerReadClient) ListTasks(ctx context.Context, limit int) ([]TaskItem, error) {
	c, err := bc.activeClient()
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	var resp ipc.TaskListResponse
	if err := c.Call(ctx, ipc.MsgTaskList, ipc.TaskListRequest{Limit: limit}, &resp); err != nil {
		return nil, err
	}
	out := make([]TaskItem, 0, len(resp.Tasks))
	for _, t := range resp.Tasks {
		out = append(out, TaskItem{
			ID:            t.ID,
			Title:         t.Title,
			Status:        t.Status,
			SpokenSummary: t.SpokenSummary,
			ResumeNote:    t.ResumeNote,
			UpdatedAtMs:   t.UpdatedAtMs,
		})
	}
	return out, nil
}

// ListTaskSteps fetches one bounded, sanitized page of historical Replay steps for taskID.
func (bc *BrokerReadClient) ListTaskSteps(ctx context.Context, taskID string, offset, limit int) (TaskStepsPage, error) {
	c, err := bc.activeClient()
	if err != nil {
		return TaskStepsPage{}, err
	}
	if strings.TrimSpace(taskID) == "" {
		return TaskStepsPage{}, errors.New("uiclient: taskID required")
	}
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	var resp ipc.TaskStepsResponse
	if err := c.Call(ctx, ipc.MsgTaskSteps, ipc.TaskStepsRequest{
		TaskID: taskID,
		Offset: offset,
		Limit:  limit,
	}, &resp); err != nil {
		return TaskStepsPage{}, err
	}
	steps := make([]TaskStepItem, 0, len(resp.Steps))
	for _, st := range resp.Steps {
		steps = append(steps, TaskStepItem{
			Seq:         st.Seq,
			ActionID:    st.ActionID,
			ActionKind:  st.ActionKind,
			Summary:     st.Summary,
			Outcome:     st.Outcome.String(),
			Verified:    st.Verified,
			LatencyMS:   st.LatencyMS,
			Annotations: DecodeValidatedAnnotations(st.AnnotationsJSON),
		})
	}
	return TaskStepsPage{
		TaskID:  resp.TaskID,
		Steps:   steps,
		HasMore: resp.HasMore,
	}, nil
}

// ReadVFS reads one allowlisted read-only VFS document (e.g. notes.md or memory.md).
func (bc *BrokerReadClient) ReadVFS(ctx context.Context, path string) (VFSFile, error) {
	c, err := bc.activeClient()
	if err != nil {
		return VFSFile{}, err
	}
	var resp ipc.VFSFileResponse
	if err := c.Call(ctx, ipc.MsgVFSRead, ipc.VFSReadRequest{Path: path}, &resp); err != nil {
		return VFSFile{}, err
	}
	return VFSFile{
		Path:     resp.Path,
		Scope:    resp.Scope,
		Content:  resp.Content,
		Revision: resp.Revision,
	}, nil
}

// EmergencyStop triggers immediate broker-wide epoch revocation and held-input cleanup.
func (bc *BrokerReadClient) EmergencyStop(ctx context.Context, reason domain.RevocationReason, detail string) (StopResult, error) {
	c, err := bc.activeClient()
	if err != nil {
		return StopResult{}, err
	}
	var resp ipc.EmergencyStopResponse
	if err := c.Call(ctx, ipc.MsgEmergencyStop, ipc.EmergencyStopPayload{
		Reason: reason,
		Detail: detail,
	}, &resp); err != nil {
		return StopResult{}, err
	}
	return StopResult{
		OldEpoch:   resp.OldEpoch,
		NewEpoch:   resp.NewEpoch,
		CleanupErr: resp.CleanupErr,
	}, nil
}

// Done closes when the broker IPC connection terminates.
func (bc *BrokerReadClient) Done() <-chan struct{} {
	bc.mu.Lock()
	c := bc.client
	bc.mu.Unlock()
	if c == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return c.Done()
}

// ClearDataScope requests SafetyBroker to clear one strictly allowlisted user data scope
// (shared_memory, permanent_memory, task_notes, session_history, logs) ONLY when userConfirmed is true (ADR-0004 v0.3.2).
func (bc *BrokerReadClient) ClearDataScope(ctx context.Context, scope string, userConfirmed bool) (int64, error) {
	if !userConfirmed {
		return 0, errors.New("uiclient: explicit user confirmation required to clear data")
	}
	scope = strings.TrimSpace(scope)
	switch scope {
	case "shared_memory", "permanent_memory", "task_notes", "session_history", "logs":
	default:
		return 0, fmt.Errorf("uiclient: invalid data clear scope %q", scope)
	}
	bc.mu.Lock()
	c := bc.client
	closed := bc.closed
	bc.mu.Unlock()
	if closed || c == nil {
		return 0, errors.New("uiclient: broker read client closed")
	}
	var resp ipc.DataClearResponse
	if err := c.Call(ctx, ipc.MsgDataClear, ipc.DataClearRequest{
		Scope:         scope,
		UserConfirmed: true,
	}, &resp); err != nil {
		return 0, err
	}
	return resp.DeletedCount, nil
}

// Close stops heartbeats and closes the broker read IPC connection cleanly.
func (bc *BrokerReadClient) Close() error {
	bc.mu.Lock()
	if bc.closed {
		bc.mu.Unlock()
		return nil
	}
	bc.closed = true
	cancel := bc.hbCancel
	c := bc.client
	bc.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if c != nil {
		return c.Close()
	}
	return nil
}

// DecodeValidatedAnnotations safely decodes and validates Replay step annotations using
// dsl.ValidateAnnotation, discarding any malformed or oversized entries fail-closed.
func DecodeValidatedAnnotations(raw string) []dsl.AnnotationCommand {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return nil
	}
	var parsed []dsl.AnnotationCommand
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil || len(parsed) == 0 {
		return nil
	}
	out := make([]dsl.AnnotationCommand, 0, min(len(parsed), maxReplayAnnotationsStep))
	for _, cmd := range parsed {
		if len(out) >= maxReplayAnnotationsStep {
			break
		}
		valid, err := dsl.ValidateAnnotation(cmd)
		if err != nil {
			continue
		}
		out = append(out, valid)
	}
	return out
}
