package ipc

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/web-casa/divemakeup/internal/domain"
)

const (
	// maxFrameBytes bounds a single length-prefixed JSON wire frame (1 MiB payload + envelope overhead).
	maxFrameBytes = maxPayloadBytes + 16*1024

	// defaultIODeadline protects accept/read/write paths from slowloris local peers.
	defaultIODeadline = 15 * time.Second

	// MaxSocketPathBytes keeps AF_UNIX paths safely under Darwin (103) and Windows (107) sun_path ceilings (Codex P1).
	MaxSocketPathBytes = 96

	// DefaultTicketTTL bounds one-shot ticket validity on disk.
	DefaultTicketTTL = 30 * time.Second

	// MaxCLIBridgeImageBytes bounds optional privacy-certified PNG attachments sent to read-only CLI bridges.
	MaxCLIBridgeImageBytes = 512 * 1024
)

var (
	ErrFrameTooLarge       = errors.New("ipc: wire frame exceeds maximum allowed size")
	ErrApprovalUnavailable = errors.New("ipc: isolated approval channel is not connected")
	ErrApprovalAlreadyOpen = errors.New("ipc: an isolated approval subscriber is already connected")
	ErrPrincipalSwitched   = errors.New("ipc: connection attempted to switch authenticated principal")
	ErrSymlinkSocketDir    = errors.New("ipc: socket directory or socket path must not be a symlink")
	ErrSocketPathTooLong   = errors.New("ipc: AF_UNIX socket path exceeds cross-platform 96-byte safety limit")
	ErrTicketExpired       = errors.New("ipc: credential ticket has expired")
	ErrCancelUnconfirmed   = errors.New("ipc: broker cancellation was not confirmed; treat outcome as unknown")
)

// ValidateSocketPath verifies that sockPath is non-empty, free of NUL bytes, and <= MaxSocketPathBytes UTF-8 bytes.
func ValidateSocketPath(sockPath string) error {
	if strings.TrimSpace(sockPath) == "" || strings.ContainsRune(sockPath, 0) {
		return errors.New("ipc: invalid socket path")
	}
	if len(sockPath) > MaxSocketPathBytes {
		return fmt.Errorf("%w (%d > %d bytes)", ErrSocketPathTooLong, len(sockPath), MaxSocketPathBytes)
	}
	return nil
}

// WireMessage is the unified length-prefixed framing envelope exchanged over local AF_UNIX IPC.
// Kind is one of "request", "response", or "push".
// Responses carry ResponseSigHex (HMAC-SHA256 over principalID + requestID + ok + error + payload)
// for mutual server authentication (Codex P1).
type WireMessage struct {
	Kind           string   `json:"kind"`
	RequestID      string   `json:"request_id,omitempty"`
	OK             bool     `json:"ok,omitempty"`
	Error          string   `json:"error,omitempty"`
	ResponseSigHex string   `json:"response_sig_hex,omitempty"`
	Envelope       Envelope `json:"envelope"`
	Payload        []byte   `json:"payload,omitempty"`
}

// LeaseRequest requests or releases the sole broker write lease.
type LeaseRequest struct {
	SessionID string `json:"session_id"`
}

// LeaseResponse reports whether the write lease transition succeeded.
type LeaseResponse struct {
	SessionID string `json:"session_id"`
	Acquired  bool   `json:"acquired"`
	Epoch     uint64 `json:"epoch"`
}

// ProposalRequest carries an untrusted proposer's ActionProposal to SafetyBroker.
// SafetyBroker ALWAYS overwrites PrincipalID and PrincipalRole from ipc.VerifiedPrincipal.
type ProposalRequest struct {
	Proposal domain.ActionProposal `json:"proposal"`
}

// ProposalResponse returns the sanitized ActionResult (NEVER contains ChallengeNonce).
type ProposalResponse struct {
	Result domain.ActionResult `json:"result"`
}

// ApprovalChallengePayload is signed by SafetyBroker and pushed ONLY to the authenticated
// isolated RoleApproval connection. Proposers NEVER receive this message or ChallengeNonce.
type ApprovalChallengePayload struct {
	ChallengeID          string               `json:"challenge_id"`
	ChallengeNonce       string               `json:"challenge_nonce"`
	SessionID            string               `json:"session_id"`
	Epoch                uint64               `json:"epoch"`
	PrincipalID          string               `json:"principal_id"`
	PrincipalRole        domain.PrincipalRole `json:"principal_role,omitempty"`
	ActionID             string               `json:"action_id"`
	ActionDigest         string               `json:"action_digest"`
	ActionKind           domain.ActionKind    `json:"action_kind,omitempty"`
	ActionTarget         string               `json:"action_target,omitempty"`
	ProposerNote         string               `json:"proposer_note,omitempty"`
	TargetWindowID       string               `json:"target_window_id"`
	TargetAppID          string               `json:"target_app_id"`
	TargetTitle          string               `json:"target_title"`
	TargetX              float64              `json:"target_x,omitempty"`
	TargetY              float64              `json:"target_y,omitempty"`
	HasTarget            bool                 `json:"has_target,omitempty"`
	PolicyRevision       uint64               `json:"policy_revision"`
	EffectiveRisk        domain.ActionRisk    `json:"effective_risk"`
	NeedsHand            bool                 `json:"needs_hand,omitempty"`
	TypedEcho            string               `json:"typed_echo,omitempty"`
	SensitiveRedacted    bool                 `json:"sensitive_redacted,omitempty"`
	RequireScrollConfirm bool                 `json:"require_scroll_confirm,omitempty"`
	Summary              string               `json:"summary"`
	Lang                 string               `json:"lang,omitempty"`
	CurrentSafetyMode    string               `json:"current_safety_mode,omitempty"`
	ExpiresAtUnix        int64                `json:"expires_at_unix_ms"`
}

// ApprovalDecisionPayload is signed ONLY by RoleApproval after a fresh armed pointer gesture.
// Optional SetSafetyMode ("full_auto", "relaxed_safe", "standard", "read_only") atomically updates
// the active SafetyBroker approval policy and persisted ExecutionConfig upon physical confirmation.
type ApprovalDecisionPayload struct {
	ChallengeID     string `json:"challenge_id"`
	ChallengeNonce  string `json:"challenge_nonce"`
	Epoch           uint64 `json:"epoch"`
	Approved        bool   `json:"approved"`
	SetSafetyMode   string `json:"set_safety_mode,omitempty"`
	SubmittedAtUnix int64  `json:"submitted_at_unix_ms"`
}

// ApprovalWindowBoundsPayload is signed ONLY by RoleApproval to report the dialog's outer
// window bounds in screen DIPs so the broker's takeover watcher excludes only the real dialog rect.
type ApprovalWindowBoundsPayload struct {
	ChallengeID string      `json:"challenge_id"`
	Epoch       uint64      `json:"epoch"`
	Bounds      domain.Rect `json:"bounds"` // outer window bounds in screen DIPs
}

// CancelActionRequest requests principal-bound cancellation of the caller's in-flight action (Codex P0-3).
type CancelActionRequest struct {
	ActionID string `json:"action_id"`
}

// CancelActionResponse reports whether broker-side cancellation and ledger cleanup were confirmed.
type CancelActionResponse struct {
	Confirmed bool   `json:"confirmed"`
	NewEpoch  uint64 `json:"new_epoch"`
}

// ActionResultRequest polls SafetyBroker for the authoritative state of an action proposed by the caller.
type ActionResultRequest struct {
	ActionID string `json:"action_id"`
}

// ActionResultResponse returns the sanitized, broker-authoritative state and outcome of an action.
// NEVER exposes ChallengeNonce or challenge internals.
// State is one of "pending", "dispatching", "finished", or "unknown".
type ActionResultResponse struct {
	ActionID string         `json:"action_id"`
	State    string         `json:"state"`
	Outcome  domain.Outcome `json:"outcome"`
	Reason   string         `json:"reason,omitempty"`
	Epoch    uint64         `json:"epoch"`
}

// DataClearRequest triggers user-confirmed scoped cleanup (shared_memory, permanent_memory,
// task_notes, session_history, logs) via RoleUI only (ADR-0004 v0.3.2).
type DataClearRequest struct {
	Scope         string `json:"scope"`
	UserConfirmed bool   `json:"user_confirmed"`
}

// DataClearResponse reports how many rows/documents were removed in the requested ClearScope.
type DataClearResponse struct {
	Scope        string `json:"scope"`
	DeletedCount int64  `json:"deleted_count"`
}

// TaskSummary is a sanitized durable task summary returned over authenticated IPC.
type TaskSummary struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	Status        string `json:"status"`
	SpokenSummary string `json:"spoken_summary,omitempty"`
	ResumeNote    string `json:"resume_note,omitempty"`
	UpdatedAtMs   int64  `json:"updated_at_unix_ms"`
}

// TaskListRequest requests tasks visible to the authenticated principal.
type TaskListRequest struct {
	Limit int `json:"limit,omitempty"`
}

// TaskListResponse returns tasks authorized for the authenticated principal.
type TaskListResponse struct {
	Tasks []TaskSummary `json:"tasks"`
}

// TaskCreateRequest creates a durable queued task owned by the authenticated principal.
type TaskCreateRequest struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Prompt string `json:"prompt"`
}

// TaskClaimRequest claims an owned queued/paused task with a fenced claim_gen (Codex P1-3).
type TaskClaimRequest struct {
	TaskID string `json:"task_id"`
}

// TaskClaimResponse returns the fenced claim generation required for step mutations.
type TaskClaimResponse struct {
	TaskID   string `json:"task_id"`
	ClaimGen int64  `json:"claim_gen"`
	Status   string `json:"status"`
}

// TaskStatusUpdateRequest updates an owned task's lifecycle status guarded by claim_gen.
type TaskStatusUpdateRequest struct {
	TaskID        string `json:"task_id"`
	ClaimGen      int64  `json:"claim_gen"`
	Status        string `json:"status"`
	SpokenSummary string `json:"spoken_summary,omitempty"`
	ResumeNote    string `json:"resume_note,omitempty"`
}

// StepPendingRequest records an execution step intent BEFORE broker dispatch (Codex P0-2 & P1-3).
type StepPendingRequest struct {
	TaskID          string `json:"task_id"`
	ClaimGen        int64  `json:"claim_gen"`
	Seq             int    `json:"seq"`
	ActionID        string `json:"action_id"`
	Epoch           uint64 `json:"epoch"`
	ActionKind      string `json:"action_kind"`
	Summary         string `json:"summary"`
	AnnotationsJSON string `json:"annotations_json,omitempty"`
}

// StepPendingResponse confirms durable step intent persistence.
type StepPendingResponse struct {
	StepID int64 `json:"step_id"`
}

// StepFinalizeRequest records the post-dispatch outcome and postcondition verification result.
type StepFinalizeRequest struct {
	TaskID          string         `json:"task_id"`
	ClaimGen        int64          `json:"claim_gen"`
	ActionID        string         `json:"action_id"`
	Outcome         domain.Outcome `json:"outcome"`
	Verified        bool           `json:"verified"`
	LatencyMS       float64        `json:"latency_ms"`
	AnnotationsJSON string         `json:"annotations_json,omitempty"`
}

// VFSReadRequest reads one allowlisted sandboxed VFS markdown path via broker ACLs.
type VFSReadRequest struct {
	Path string `json:"path"`
}

// VFSPatchRequest patches one allowlisted owned VFS markdown path via broker ACLs (CAS revision optional).
type VFSPatchRequest struct {
	Path        string `json:"path"`
	OldText     string `json:"old_text"`
	NewText     string `json:"new_text"`
	ExpectedRev int64  `json:"expected_rev,omitempty"`
}

// VFSFileResponse returns a sandboxed VFS document over authenticated IPC.
type VFSFileResponse struct {
	Path     string `json:"path"`
	Scope    string `json:"scope"`
	Content  string `json:"content"`
	Revision int64  `json:"revision"`
}

// EmergencyStopPayload requests immediate broker-wide epoch revocation and ledger release.
type EmergencyStopPayload struct {
	Reason domain.RevocationReason `json:"reason"`
	Detail string                  `json:"detail"`
}

// EmergencyStopResponse confirms broker revocation and cleanup timing.
type EmergencyStopResponse struct {
	OldEpoch   uint64 `json:"old_epoch"`
	NewEpoch   uint64 `json:"new_epoch"`
	CleanupErr string `json:"cleanup_err,omitempty"`
}

// ActionVisualFeedback carries a zero-secret, sanitized action lifecycle snapshot for
// read-only overlay rendering in RoleUI. BadgeText must never contain typed plaintext,
// passwords, approval challenges, or nonces.
type ActionVisualFeedback struct {
	Seq             uint64       `json:"seq"`
	Epoch           uint64       `json:"epoch"`
	Phase           string       `json:"phase"`       // "idle", "pending_approval", "executing", "completed", "denied", "takeover"
	ActionKind      string       `json:"action_kind"` // "click", "double_click", "right_click", "drag", "scroll", "hotkey", "type", "focus_window"
	DisplayID       string       `json:"display_id,omitempty"`
	FromX           float64      `json:"from_x,omitempty"`
	FromY           float64      `json:"from_y,omitempty"`
	TargetX         float64      `json:"target_x,omitempty"`
	TargetY         float64      `json:"target_y,omitempty"`
	TargetRect      *domain.Rect `json:"target_rect,omitempty"`
	BadgeText       string       `json:"badge_text,omitempty"`
	UpdatedAtUnixMs int64        `json:"updated_at_unix_ms"`
}

// BrokerStatusResponse reports sanitized broker liveness without secrets.
type BrokerStatusResponse struct {
	SessionID           string                `json:"session_id"`
	Epoch               uint64                `json:"epoch"`
	MonitorHealthy      bool                  `json:"monitor_healthy"`
	ApprovalReady       bool                  `json:"approval_ready"`
	SupervisorReady     bool                  `json:"supervisor_ready"`
	Draining            bool                  `json:"draining,omitempty"`
	WriteOwnerID        string                `json:"write_owner_id,omitempty"`
	LedgerHasOwned      bool                  `json:"ledger_has_owned"`
	ApprovalTier        string                `json:"approval_tier,omitempty"`
	WindowLockEnabled   bool                  `json:"window_lock_enabled,omitempty"`
	LockedWindowID      string                `json:"locked_window_id,omitempty"`
	LockedAppLabel      string                `json:"locked_app_label,omitempty"`
	LockdownModeEnabled bool                  `json:"lockdown_mode_enabled,omitempty"`
	ActionVisual        *ActionVisualFeedback `json:"action_visual,omitempty"`
}

// SetWindowLockRequest updates SafetyBroker's single-window execution lock (RoleLauncher-only).
type SetWindowLockRequest struct {
	Enabled bool `json:"enabled"`
}

// SetWindowLockResponse confirms SafetyBroker's effective window lock state after an update.
type SetWindowLockResponse struct {
	WindowLockEnabled bool   `json:"window_lock_enabled"`
	LockedWindowID    string `json:"locked_window_id,omitempty"`
	LockedAppLabel    string `json:"locked_app_label,omitempty"`
}

// BrokerObserveRequest requests a read-only observation snapshot from SafetyBroker (RoleMCP/RoleRuntime-only).
type BrokerObserveRequest struct {
	IncludeImage bool `json:"include_image,omitempty"`
	MaxEdge      int  `json:"max_edge,omitempty"`
}

// BrokerObserveResponse returns sanitized window metadata and an optional privacy-filtered JPEG snapshot.
type BrokerObserveResponse struct {
	ObservationID     string `json:"observation_id"`
	SessionID         string `json:"session_id"`
	Epoch             uint64 `json:"epoch"`
	DisplayRevision   uint64 `json:"display_revision"`
	TargetRevision    uint64 `json:"target_revision"`
	ActiveWindowID    string `json:"active_window_id,omitempty"`
	ActiveWindowApp   string `json:"active_window_app,omitempty"`
	ActiveWindowTitle string `json:"active_window_title,omitempty"`
	Redacted          bool   `json:"redacted,omitempty"`
	RedactionReason   string `json:"redaction_reason,omitempty"`
	JPEGBase64        string `json:"jpeg_base64,omitempty"`
}

// SetApprovalTierRequest updates SafetyBroker's active approval tier (RoleLauncher-only).
// Forbidden bypass tiers such as "never" are rejected fail-closed.
type SetApprovalTierRequest struct {
	Tier  string `json:"tier"`
	UIPID int    `json:"ui_pid,omitempty"`
}

// SetApprovalTierResponse confirms SafetyBroker's effective approval tier after an update.
type SetApprovalTierResponse struct {
	Tier string `json:"tier"`
}

// ProvisionPeerRequest is sent ONLY by the sole authenticated RoleLauncher to register a verified
// sibling binary instance with exact role-to-executable checks (Codex P0-2).
type ProvisionPeerRequest struct {
	Role       domain.PrincipalRole `json:"role"`
	PID        int                  `json:"pid"`
	BinaryPath string               `json:"binary_path"`
}

// ProvisionPeerResponse returns the broker-assigned PrincipalID and exclusive broker-owned ticket path
// (NEVER returns raw session secrets over IPC).
type ProvisionPeerResponse struct {
	PrincipalID     string `json:"principal_id"`
	TicketPath      string `json:"ticket_path"`
	ExpiresAtUnixMs int64  `json:"expires_at_unix_ms"`
}

// BrokerShutdownRequest is sent ONLY by RoleLauncher to latch broker draining, release InputLedger,
// and gracefully exit across both macOS and Windows without relying on SIGTERM (Codex P1).
type BrokerShutdownRequest struct {
	Reason string `json:"reason"`
}

// BrokerShutdownResponse confirms latched broker drain and ledger cleanup status.
type BrokerShutdownResponse struct {
	FinalEpoch uint64 `json:"final_epoch"`
	Cleaned    bool   `json:"cleaned"`
	CleanupErr string `json:"cleanup_err,omitempty"`
}

// TaskStepsRequest fetches paginated read-only historical steps for native GPU Replay (Codex P2).
type TaskStepsRequest struct {
	TaskID string `json:"task_id"`
	Offset int    `json:"offset,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// TaskStepSummary is a sanitized, validated Replay step returned over authenticated IPC.
type TaskStepSummary struct {
	Seq             int            `json:"seq"`
	ActionID        string         `json:"action_id"`
	ActionKind      string         `json:"action_kind"`
	Summary         string         `json:"summary"`
	Outcome         domain.Outcome `json:"outcome"`
	Verified        bool           `json:"verified"`
	LatencyMS       float64        `json:"latency_ms"`
	AnnotationsJSON string         `json:"annotations_json,omitempty"`
}

// TaskStepsResponse returns one bounded page of validated task steps.
type TaskStepsResponse struct {
	TaskID  string            `json:"task_id"`
	Steps   []TaskStepSummary `json:"steps"`
	HasMore bool              `json:"has_more"`
}

// LocalLLMStatusPayload carries sanitized runtime & download status for Dive Makeup's
// managed loopback-only llama-server instance owned by cmd/dive-launcher.
type LocalLLMStatusPayload struct {
	PackageFlavor    string   `json:"package_flavor"` // "thin" | "bundled"
	RuntimeInstalled bool     `json:"runtime_installed"`
	Running          bool     `json:"running"`
	LoopbackBaseURL  string   `json:"loopback_base_url,omitempty"`
	LoadedModelID    string   `json:"loaded_model_id,omitempty"`
	ServedAlias      string   `json:"served_alias,omitempty"`
	AcceleratorLabel string   `json:"accelerator_label,omitempty"`
	DownloadedModels []string `json:"downloaded_models,omitempty"`
	DownloadingID    string   `json:"downloading_id,omitempty"`
	DownloadPercent  int      `json:"download_percent,omitempty"`
	DownloadStatus   string   `json:"download_status,omitempty"`
	ErrorText        string   `json:"error_text,omitempty"`
}

// LocalSTTStatusPayload carries runtime and download status for Dive Makeup's
// managed loopback-only local STT engine owned by cmd/dive-launcher.
// Callers must NEVER log BearerToken.
type LocalSTTStatusPayload struct {
	Supported        bool   `json:"supported"`
	RuntimeInstalled bool   `json:"runtime_installed"`
	ModelInstalled   bool   `json:"model_installed"`
	Running          bool   `json:"running"`
	LoopbackBaseURL  string `json:"loopback_base_url,omitempty"`
	BearerToken      string `json:"bearer_token,omitempty"`
	ActiveModelID    string `json:"active_model_id,omitempty"`
	LicenseSummary   string `json:"license_summary,omitempty"`
	DownloadingID    string `json:"downloading_id,omitempty"`
	DownloadPercent  int    `json:"download_percent,omitempty"`
	DownloadStatus   string `json:"download_status,omitempty"`
	ErrorText        string `json:"error_text,omitempty"`
}

// ExecTaskStatusPayload reports sanitized progress for a controlled-execution task
// launched by cmd/dive-launcher on behalf of RoleUI.
// State is one of "idle", "running", "awaiting_approval", "completed", "paused", "cancelled", or "failed".
type ExecTaskStatusPayload struct {
	TaskID           string `json:"task_id,omitempty"`
	JobID            string `json:"job_id,omitempty"`
	State            string `json:"state"`
	StepCount        int    `json:"step_count,omitempty"`
	MaxSteps         int    `json:"max_steps,omitempty"`
	Summary          string `json:"summary,omitempty"`
	ClarifyQuestion  string `json:"clarify_question,omitempty"`
	Detail           string `json:"detail,omitempty"`
	CostNanoUSD      int64  `json:"cost_nano_usd,omitempty"`
	CostTokens       int64  `json:"cost_tokens,omitempty"`
	CostPricedReqs   int64  `json:"cost_priced_reqs,omitempty"`
	CostUnpricedReqs int64  `json:"cost_unpriced_reqs,omitempty"`
	UpdatedAtUnixMs  int64  `json:"updated_at_unix_ms,omitempty"`
}

// UserIntentRequest is accepted ONLY by cmd/dive-launcher's local control server from RoleUI.
type UserIntentRequest struct {
	Action              string   `json:"action"` // "status" | "enable_execution" | "disable_execution" | "emergency_stop" | "set_approval_tier" | "set_window_lock" | "open_os_execution_settings" | "local_llm_status" | "local_llm_download" | "local_llm_cancel" | "local_llm_start" | "local_llm_stop" | "local_stt_download" | "local_stt_cancel_download" | "local_stt_start" | "local_stt_stop" | "reveal_app_in_finder" | "run_exec_task" | "steer_exec_task" | "exec_task_status" | "cancel_exec_task"
	ConsentAcknowledged bool     `json:"consent_acknowledged,omitempty"`
	ApprovalTier        string   `json:"approval_tier,omitempty"`
	WindowLockEnabled   bool     `json:"window_lock_enabled,omitempty"`
	STTModelID          string   `json:"stt_model_id,omitempty"`
	Target              string   `json:"target,omitempty"`
	WantBrokerTicket    bool     `json:"want_broker_ticket,omitempty"`
	ModelID             string   `json:"model_id,omitempty"`
	CustomGGUFPath      string   `json:"custom_gguf_path,omitempty"`
	CustomMMProjPath    string   `json:"custom_mmproj_path,omitempty"`
	Accelerator         string   `json:"accelerator,omitempty"`
	Port                int      `json:"port,omitempty"`
	ContextSize         int      `json:"context_size,omitempty"`
	UseMirror           bool     `json:"use_mirror,omitempty"`
	Prompt              string   `json:"prompt,omitempty"`
	ShareMode           string   `json:"share_mode,omitempty"`
	DisplayIDs          []string `json:"display_ids,omitempty"`
	MaxSteps            int      `json:"max_steps,omitempty"`
	JobID               string   `json:"job_id,omitempty"`
}

// UserIntentResponse reports launcher mode, optional freshly provisioned RoleUI broker ticket,
// optional managed local LLM/STT engine status, window lock state, and optional controlled-execution task status.
type UserIntentResponse struct {
	Mode              string                 `json:"mode"` // "tutor" | "controlled_exec"
	LauncherExePath   string                 `json:"launcher_exe_path,omitempty"`
	BrokerTicketPath  string                 `json:"broker_ticket_path,omitempty"`
	ApprovalPID       int                    `json:"approval_pid,omitempty"`
	BrokerReady       bool                   `json:"broker_ready"`
	ApprovalTier      string                 `json:"approval_tier,omitempty"`
	WindowLockEnabled bool                   `json:"window_lock_enabled,omitempty"`
	LockedWindowID    string                 `json:"locked_window_id,omitempty"`
	LockedAppLabel    string                 `json:"locked_app_label,omitempty"`
	LastErrorCode     string                 `json:"last_error_code,omitempty"`
	Detail            string                 `json:"detail,omitempty"`
	LocalLLM          *LocalLLMStatusPayload `json:"local_llm,omitempty"`
	LocalSTT          *LocalSTTStatusPayload `json:"local_stt,omitempty"`
	ExecTask          *ExecTaskStatusPayload `json:"exec_task,omitempty"`
}

// CLIBridgeRequest carries one bounded read-only CLI subscription bridge command (v0.7.0).
// Accepted strictly from RoleUI and never exposes host secrets or write capabilities.
type CLIBridgeRequest struct {
	Action           string `json:"action"` // "discover" | "probe" | "turn" | "cancel"
	AgentID          string `json:"agent_id,omitempty"`
	ModelID          string `json:"model_id,omitempty"`
	Prompt           string `json:"prompt,omitempty"`
	ImagePNG         []byte `json:"image_png,omitempty"` // Bounded <= MaxCLIBridgeImageBytes (512 KiB)
	ImageSHA256      string `json:"image_sha256,omitempty"`
	AllowTier2OptIn  bool   `json:"allow_tier2_opt_in,omitempty"`
	PrivacyCertified bool   `json:"privacy_certified,omitempty"`
	Epoch            uint64 `json:"epoch,omitempty"`
	RequestTag       string `json:"request_tag,omitempty"`
}

// CLIBridgeAgentStatus reports discovery/probe status for one official CLI bridge agent.
type CLIBridgeAgentStatus struct {
	ID               string   `json:"id"`
	DisplayName      string   `json:"display_name"`
	Tier             int      `json:"tier"` // 1 or 2
	Installed        bool     `json:"installed"`
	Version          string   `json:"version,omitempty"`
	SupportsVision   bool     `json:"supports_vision"`
	ReadOnlyVerified bool     `json:"read_only_verified"`
	AuthHint         string   `json:"auth_hint,omitempty"`
	AvailableModels  []string `json:"available_models,omitempty"`
	ErrorText        string   `json:"error_text,omitempty"`
}

// CLIBridgeResponse returns sanitized CLI bridge discovery, probe, turn, or cancel results.
type CLIBridgeResponse struct {
	SupportedOnBuild bool                   `json:"supported_on_build"`
	Agents           []CLIBridgeAgentStatus `json:"agents,omitempty"`
	ReplyText        string                 `json:"reply_text,omitempty"`
	ModelUsed        string                 `json:"model_used,omitempty"`
	RequestTag       string                 `json:"request_tag,omitempty"`
	ErrorText        string                 `json:"error_text,omitempty"`
}

// LauncherBootstrap is passed strictly over an inherited anonymous pipe (stdin) from dive-launcher
// to dive-broker at startup so zero bootstrap secrets ever touch disk (Codex P0-1).
type LauncherBootstrap struct {
	PrincipalID    string `json:"principal_id"`
	LauncherPID    int    `json:"launcher_pid"`
	UIPID          int    `json:"ui_pid,omitempty"`
	LauncherBinary string `json:"launcher_binary"`
	SecretHex      string `json:"secret_hex"`
	IssuedAtUnixMs int64  `json:"issued_at_unix_ms"`
}

// WriteBootstrapToWriter writes a single JSON LauncherBootstrap payload to w (typically a pipe) and zeroes buffers.
func WriteBootstrapToWriter(w io.Writer, b LauncherBootstrap) error {
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	buf := make([]byte, len(raw)+1)
	copy(buf, raw)
	buf[len(raw)] = '\n'
	clear(raw)
	defer clear(buf)
	_, err = w.Write(buf)
	return err
}

// ReadBootstrapFromReader decodes a bounded LauncherBootstrap payload from an inherited pipe,
// validates its exact 32-byte secret and mandatory freshness timestamp, and zeroes temporary buffers (Codex P2-04).
func ReadBootstrapFromReader(r io.Reader) (LauncherBootstrap, []byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, 16*1024+1))
	if err != nil {
		return LauncherBootstrap{}, nil, fmt.Errorf("ipc: read launcher bootstrap: %w", err)
	}
	defer clear(raw)
	if len(raw) == 0 || len(raw) > 16*1024 {
		return LauncherBootstrap{}, nil, errors.New("ipc: invalid launcher bootstrap payload size")
	}
	var b LauncherBootstrap
	if err := decodeStrictJSON(raw, &b); err != nil {
		return LauncherBootstrap{}, nil, fmt.Errorf("ipc: decode launcher bootstrap: %w", err)
	}
	if b.IssuedAtUnixMs <= 0 {
		b.SecretHex = ""
		return LauncherBootstrap{}, nil, errors.New("ipc: launcher bootstrap missing IssuedAtUnixMs")
	}
	issued := time.UnixMilli(b.IssuedAtUnixMs).UTC()
	if time.Now().UTC().Sub(issued).Abs() > 60*time.Second {
		b.SecretHex = ""
		return LauncherBootstrap{}, nil, ErrTicketExpired
	}
	secret, err := hex.DecodeString(strings.TrimSpace(b.SecretHex))
	b.SecretHex = ""
	if err != nil || len(secret) != 32 {
		clear(secret)
		return LauncherBootstrap{}, nil, errors.New("ipc: invalid 32-byte secret in launcher bootstrap")
	}
	if b.PrincipalID == "" || b.LauncherPID <= 0 || strings.TrimSpace(b.LauncherBinary) == "" {
		clear(secret)
		return LauncherBootstrap{}, nil, errors.New("ipc: incomplete launcher bootstrap identity")
	}
	return b, secret, nil
}

// SupervisorPingResponse confirms broker liveness and ledger snapshot metadata.
type SupervisorPingResponse struct {
	SessionID      string `json:"session_id"`
	Epoch          uint64 `json:"epoch"`
	PID            int    `json:"pid"`
	MonitorHealthy bool   `json:"monitor_healthy"`
	LedgerHasOwned bool   `json:"ledger_has_owned"`
}

// Ticket describes an ephemeral one-shot 0600 credential ticket written by dive-broker or dive-launcher
// for a child/companion process so session secrets are NEVER passed via CLI argv or environment variables.
type Ticket struct {
	PrincipalID     string               `json:"principal_id"`
	Role            domain.PrincipalRole `json:"role"`
	SocketPath      string               `json:"socket_path"`
	SecretHex       string               `json:"secret_hex"`
	ExpiresAtUnixMs int64                `json:"expires_at_unix_ms,omitempty"`
}

// WriteTicketFile atomically writes an owner-only 0600 ticket file (refusing symlinks and pre-existing files).
func WriteTicketFile(path string, t Ticket) error {
	return WriteTicketFileExclusive(path, t)
}

// WriteTicketFileExclusive writes a new owner-only 0600 ticket file using kernel-atomic
// non-replacing publication (POSIX link(2) / Win32 MoveFileExW without replace; Codex P1-01).
func WriteTicketFileExclusive(path string, t Ticket) error {
	if strings.TrimSpace(path) == "" || !strings.HasSuffix(path, ".ticket") {
		return errors.New("ipc: ticket path must end with .ticket")
	}
	if err := ValidateSocketPath(t.SocketPath); err != nil {
		return err
	}
	if t.ExpiresAtUnixMs <= 0 {
		t.ExpiresAtUnixMs = time.Now().Add(DefaultTicketTTL).UTC().UnixMilli()
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("ipc: create ticket dir: %w", err)
	}
	if fi, err := os.Lstat(dir); err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return ErrSymlinkSocketDir
	}
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	defer clear(raw)

	tmp, err := os.CreateTemp(dir, ".ticket-*.tmp")
	if err != nil {
		return fmt.Errorf("ipc: create temp ticket: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := publishFileExclusive(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// WaitAndConsumeTicketFile waits up to timeout for an atomically renamed ticket file to appear,
// then consumes and deletes it immediately (zero-race child startup).
func WaitAndConsumeTicketFile(ctx context.Context, path string, timeout time.Duration) (Ticket, []byte, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		t, sec, err := ConsumeTicketFile(path)
		if err == nil {
			return t, sec, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return Ticket{}, nil, err
		}
		if !time.Now().Before(deadline) {
			return Ticket{}, nil, fmt.Errorf("ipc: timed out waiting for ticket %s", filepath.Base(path))
		}
		select {
		case <-ctx.Done():
			return Ticket{}, nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// ReadTicketPathFromReader reads a single bounded line containing a broker-provisioned ticket path
// from an inherited stdin pipe (zero-race child startup; Codex P0-2).
func ReadTicketPathFromReader(r io.Reader) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(r, 4096+1))
	if err != nil {
		return "", fmt.Errorf("ipc: read ticket path from stdin: %w", err)
	}
	if len(raw) == 0 || len(raw) > 4096 {
		return "", errors.New("ipc: invalid stdin ticket path size")
	}
	s := strings.TrimSpace(string(raw))
	if s == "" || strings.ContainsAny(s, "\r\n\x00") {
		return "", errors.New("ipc: malformed ticket path from stdin")
	}
	return s, nil
}

// WriteTicketPointerExclusive atomically writes a non-secret broker ticket path string into a
// launcher-owned 0700 directory without overwriting existing files (Codex P1-01).
func WriteTicketPointerExclusive(pointerPath, ticketPath string) error {
	pointerPath = strings.TrimSpace(pointerPath)
	ticketPath = strings.TrimSpace(ticketPath)
	if pointerPath == "" || !strings.HasSuffix(pointerPath, ".ptr") ||
		ticketPath == "" || !strings.HasSuffix(ticketPath, ".ticket") ||
		strings.ContainsAny(ticketPath, "\r\n\x00") {
		return errors.New("ipc: valid .ptr pointerPath and .ticket ticketPath required")
	}
	dir := filepath.Dir(pointerPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if fi, err := os.Lstat(dir); err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return ErrSymlinkSocketDir
	}
	tmp, err := os.CreateTemp(dir, ".ptr-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write([]byte(ticketPath + "\n")); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := publishFileExclusive(tmpName, pointerPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// WaitAndConsumeTicketPointer waits up to timeout for a validated owner-only .ptr pointer file,
// verifies file identity (os.SameFile) and sibling runtime directory containment, deletes the .ptr
// ONLY AFTER validation succeeds, and returns the validated .ticket path (Codex P0-04 & P1-02).
func WaitAndConsumeTicketPointer(ctx context.Context, pointerPath string, timeout time.Duration) (string, error) {
	pointerPath = strings.TrimSpace(pointerPath)
	if pointerPath == "" || !strings.HasSuffix(pointerPath, ".ptr") {
		return "", errors.New("ipc: valid .ptr pointerPath required")
	}
	ptrDir := filepath.Clean(filepath.Dir(pointerPath))
	if dirInfo, err := os.Lstat(ptrDir); err == nil {
		if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
			return "", ErrSymlinkSocketDir
		}
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		fi, err := os.Lstat(pointerPath)
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
				return "", ErrSymlinkSocketDir
			}
			if err := verifyOwnerOnlyFileMode(fi); err != nil {
				return "", err
			}
			f, openErr := os.Open(pointerPath)
			if openErr != nil {
				return "", openErr
			}
			fInfo, stErr := f.Stat()
			if stErr != nil || !os.SameFile(fi, fInfo) {
				_ = f.Close()
				return "", ErrSymlinkSocketDir
			}
			p, readErr := ReadTicketPathFromReader(f)
			_ = f.Close()
			if readErr != nil {
				return "", readErr
			}
			// Containment check: pointer target MUST be a .ticket file inside the same runtime directory tree (Codex P0-04).
			cleanTarget := filepath.Clean(p)
			rel, relErr := filepath.Rel(ptrDir, cleanTarget)
			if relErr != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) || !strings.HasSuffix(cleanTarget, ".ticket") {
				return "", errors.New("ipc: ticket pointer target escapes launcher runtime directory")
			}
			// Remove pointer ONLY after validating identity and containment.
			if curInfo, lErr := os.Lstat(pointerPath); lErr == nil && os.SameFile(fi, curInfo) {
				_ = os.Remove(pointerPath)
			}
			return cleanTarget, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if !time.Now().Before(deadline) {
			return "", fmt.Errorf("ipc: timed out waiting for ticket pointer %s", filepath.Base(pointerPath))
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(15 * time.Millisecond):
		}
	}
}

// ConsumeTicketFile reads a validated owner-only 0600 .ticket file, verifies non-symlink/SameFile/mode/TTL,
// decodes the exact 32-byte secret, zeroes raw buffers, and deletes the ticket file ONLY AFTER confirming
// it is a genuine Dive Makeup ticket (preventing arbitrary file deletion primitives; Codex P0-04 & P1-02).
func ConsumeTicketFile(path string) (Ticket, []byte, error) {
	path = strings.TrimSpace(path)
	if path == "" || !strings.HasSuffix(path, ".ticket") {
		return Ticket{}, nil, errors.New("ipc: valid .ticket path required")
	}
	dir := filepath.Dir(path)
	if dirInfo, err := os.Lstat(dir); err != nil || dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return Ticket{}, nil, ErrSymlinkSocketDir
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return Ticket{}, nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return Ticket{}, nil, ErrSymlinkSocketDir
	}
	if err := verifyOwnerOnlyFileMode(fi); err != nil {
		return Ticket{}, nil, err
	}
	if fi.Size() <= 0 || fi.Size() > 16*1024 {
		// Do NOT delete unvalidated/oversized files (Codex P0-04).
		return Ticket{}, nil, errors.New("ipc: ticket file exceeds size limit")
	}
	f, err := os.Open(path)
	if err != nil {
		return Ticket{}, nil, err
	}
	fInfo, stErr := f.Stat()
	if stErr != nil || !os.SameFile(fi, fInfo) {
		_ = f.Close()
		return Ticket{}, nil, ErrSymlinkSocketDir
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, 16*1024+1))
	_ = f.Close()
	if readErr != nil {
		clear(raw)
		return Ticket{}, nil, readErr
	}
	defer clear(raw)
	if len(raw) == 0 || len(raw) > 16*1024 {
		return Ticket{}, nil, errors.New("ipc: ticket file exceeds size limit")
	}

	var t Ticket
	if err := decodeStrictJSON(raw, &t); err != nil {
		return Ticket{}, nil, fmt.Errorf("ipc: decode ticket: %w", err)
	}
	if t.PrincipalID == "" || !validPrincipalRole(t.Role) || ValidateSocketPath(t.SocketPath) != nil {
		t.SecretHex = ""
		return Ticket{}, nil, errors.New("ipc: invalid ticket fields")
	}
	secret, err := hex.DecodeString(strings.TrimSpace(t.SecretHex))
	t.SecretHex = ""
	if err != nil || len(secret) != 32 {
		clear(secret)
		return Ticket{}, nil, errors.New("ipc: invalid 32-byte secret in ticket")
	}
	// Confirmed genuine Dive Makeup ticket matching the opened inode -> consume and delete now.
	if curInfo, lErr := os.Lstat(path); lErr == nil && os.SameFile(fi, curInfo) {
		_ = os.Remove(path)
	}
	if t.ExpiresAtUnixMs <= 0 || time.Now().UTC().UnixMilli() > t.ExpiresAtUnixMs {
		clear(secret)
		return Ticket{}, nil, ErrTicketExpired
	}
	return t, secret, nil
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("ipc: unexpected trailing JSON data")
	}
	return nil
}

func writeFrame(w io.Writer, msg WireMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(data) == 0 || len(data) > maxFrameBytes {
		return ErrFrameTooLarge
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(data)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func readFrame(r io.Reader) (WireMessage, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return WireMessage{}, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || int(n) > maxFrameBytes {
		return WireMessage{}, ErrFrameTooLarge
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return WireMessage{}, err
	}
	var msg WireMessage
	if err := decodeStrictJSON(buf, &msg); err != nil {
		return WireMessage{}, fmt.Errorf("ipc: malformed wire frame: %w", err)
	}
	return msg, nil
}
