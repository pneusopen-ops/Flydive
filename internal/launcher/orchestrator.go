package launcher

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/web-casa/divemakeup/internal/buildflags"
	"github.com/web-casa/divemakeup/internal/config"
	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/ipc"
	"github.com/web-casa/divemakeup/internal/telemetry"
)

// Version is stamped at release build time via -ldflags "-X github.com/web-casa/divemakeup/internal/launcher.Version=...".
var Version = "0.7.13"

const (
	defaultControlHeartbeat = 5 * time.Second
	brokerDialTimeout       = 8 * time.Second
	execReadyTimeout        = 10 * time.Second
	gracefulExitTimeout     = 4 * time.Second
	supervisorExitTimeout   = 6 * time.Second
)

// SiblingBinaries stores verified, non-symlink canonical paths to Dive Makeup's 6 sibling binaries.
type SiblingBinaries struct {
	Dir        string
	Dive       string
	Broker     string
	Approval   string
	Supervisor string
	Runtime    string
	MCP        string
}

func sameLauncherDir(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

type boundedStderrCapture struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newBoundedStderrCapture(maxBytes int) *boundedStderrCapture {
	return &boundedStderrCapture{max: maxBytes}
}

func (b *boundedStderrCapture) Write(p []byte) (int, error) {
	b.mu.Lock()
	if rem := b.max - len(b.buf); rem > 0 {
		if len(p) <= rem {
			b.buf = append(b.buf, p...)
		} else {
			b.buf = append(b.buf, p[:rem]...)
		}
	}
	b.mu.Unlock()
	return len(p), nil
}

func (b *boundedStderrCapture) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// classifyBrokerExitCause translates dive-broker stderr diagnostics into a safe, secret-free
// structured reason token so dive UI displays accurate bilingual guidance instead of swallowing
// the failure cause (Audit P0-9).
func classifyBrokerExitCause(stderrText string) string {
	low := strings.ToLower(stderrText)
	switch {
	case strings.Contains(low, "macos_input_monitoring_required"):
		return "macos_input_monitoring_required"
	case strings.Contains(low, "macos_accessibility_required"):
		return "macos_accessibility_required"
	case strings.Contains(low, "os_execution_permission_required") || strings.Contains(low, "permission denied") || strings.Contains(low, "tap permission"):
		return "os_execution_permission_required"
	case strings.Contains(low, "store locked") || strings.Contains(low, "database is locked") || strings.Contains(low, "another instance"):
		return "store_locked"
	case strings.Contains(low, "reparse") || strings.Contains(low, "unsafe db path") || strings.Contains(low, "symlink"):
		return "unsafe_db_path"
	default:
		return ""
	}
}

func binName(base string) string {
	if runtime.GOOS == "windows" {
		return base + ".exe"
	}
	return base
}

func randHex12() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// DiscoverSiblingBinaries resolves and verifies sibling binaries inside binDir, rejecting symlinks
// or paths escaping binDir (Codex P0-2 & P1-06).
func DiscoverSiblingBinaries(binDir string) (SiblingBinaries, error) {
	if strings.TrimSpace(binDir) == "" {
		exe, err := os.Executable()
		if err != nil {
			return SiblingBinaries{}, fmt.Errorf("launcher: resolve executable: %w", err)
		}
		if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil && resolved != "" {
			exe = resolved
		}
		binDir = filepath.Dir(exe)
	}
	resolvedDir, err := filepath.EvalSymlinks(binDir)
	if err != nil {
		return SiblingBinaries{}, fmt.Errorf("launcher: resolve binary directory: %w", err)
	}
	resolvedDir = filepath.Clean(resolvedDir)

	verify := func(base string) (string, error) {
		p := filepath.Join(resolvedDir, binName(base))
		fi, err := os.Lstat(p)
		if err != nil {
			return "", fmt.Errorf("launcher: missing sibling binary %s: %w", binName(base), err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return "", fmt.Errorf("launcher: sibling binary %s must be a regular non-symlink file", binName(base))
		}
		canon, err := filepath.EvalSymlinks(p)
		if err != nil {
			return "", fmt.Errorf("launcher: canonicalize sibling binary %s: %w", binName(base), err)
		}
		canon = filepath.Clean(canon)
		if !sameLauncherDir(filepath.Dir(canon), resolvedDir) {
			return "", fmt.Errorf("launcher: sibling binary %s escapes trusted directory", binName(base))
		}
		return canon, nil
	}

	var out SiblingBinaries
	out.Dir = resolvedDir
	if out.Dive, err = verify("dive"); err != nil {
		return SiblingBinaries{}, err
	}
	if out.Broker, err = verify("dive-broker"); err != nil {
		return SiblingBinaries{}, err
	}
	if out.Approval, err = verify("dive-approval"); err != nil {
		return SiblingBinaries{}, err
	}
	if out.Supervisor, err = verify("dive-supervisor"); err != nil {
		return SiblingBinaries{}, err
	}
	if out.Runtime, err = verify("dive-runtime"); err != nil {
		return SiblingBinaries{}, err
	}
	if out.MCP, err = verify("dive-mcp"); err != nil {
		return SiblingBinaries{}, err
	}
	return out, nil
}

// Config configures the zero-MyGo dive-launcher process orchestrator (ADR-0004).
type Config struct {
	BinDir                   string
	LauncherBinary           string
	ConfigPath               string
	RuntimeDir               string
	StateDir                 string
	IsolateStateInRuntimeDir bool
	SessionID                string
	RequireHealthyTakeover   bool
	PeerInspector            func(conn net.Conn) (ipc.PeerIdentity, error)
	Logger                   *slog.Logger
}

// ExecutionStatus reports the sanitized state of the controlled-execution plane.
type ExecutionStatus struct {
	Mode         string
	BrokerReady  bool
	ApprovalPID  int
	ApprovalTier string
	Epoch        uint64
}

type managedProc struct {
	cmd  *exec.Cmd
	done chan error
}

func startManaged(cmd *exec.Cmd) (*managedProc, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	mp := &managedProc{
		cmd:  cmd,
		done: make(chan error, 1),
	}
	go func() {
		mp.done <- cmd.Wait()
		close(mp.done)
	}()
	return mp, nil
}

func (mp *managedProc) pid() int {
	if mp == nil || mp.cmd == nil || mp.cmd.Process == nil {
		return 0
	}
	return mp.cmd.Process.Pid
}

func (mp *managedProc) waitTimeout(d time.Duration) (bool, error) {
	if mp == nil {
		return true, nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case err, ok := <-mp.done:
		if !ok {
			return true, nil
		}
		return true, err
	case <-timer.C:
		return false, nil
	}
}

func (mp *managedProc) stopBounded(grace time.Duration) {
	if mp == nil || mp.cmd == nil || mp.cmd.Process == nil {
		return
	}
	if exited, _ := mp.waitTimeout(25 * time.Millisecond); exited {
		return
	}
	if err := sendGracefulStop(mp.cmd.Process); err == nil {
		if exited, _ := mp.waitTimeout(grace); exited {
			return
		}
	}
	_ = mp.cmd.Process.Kill()
	_, _ = mp.waitTimeout(2 * time.Second)
}

// Orchestrator coordinates the strictly isolated Dive Makeup multi-process topology (ADR-0004):
//   - Default startup launches ONLY read-only cmd/dive (zero broker/approval/supervisor, zero write permissions).
//   - Explicit user consent launches dive-broker (via inherited stdin bootstrap pipe),
//     dive-supervisor (NOT in Windows Job Object), and persistent cmd/dive-approval.
//   - All Enable/Disable/Close lifecycle transitions are strictly serialized under opMu + generation (Codex P1-07).
type Orchestrator struct {
	cfg           Config
	bins          SiblingBinaries
	launcherBin   string
	runtimeDir    string
	ownRuntimeDir bool
	stateDir      string
	controlSocket string
	brokerSocket  string
	dbPath        string
	logger        *slog.Logger
	guard         *ChildGuard
	controlAuth   *ipc.Authenticator
	controlSrv    *ipc.Server
	localLLM      *LocalLLMManager
	localSTT      *LocalSTTManager
	cliBridgeHostState
	ticketSeq      atomic.Uint64
	uiPrincipalSeq atomic.Uint64

	// opMu strictly serializes EnableExecution / DisableExecution / Close transactions (Codex P1-07).
	opMu sync.Mutex
	// tierMu serializes set_approval_tier hot-switches against the live broker and pendingTier.
	// Lock ordering: opMu -> tierMu -> mu (never hold mu while acquiring tierMu or doing IPC).
	tierMu sync.Mutex

	mu              sync.Mutex
	closed          bool
	closeCompleted  bool
	mode            string // "tutor" | "starting" | "controlled_exec" | "stopping" | "failed"
	approvalTier    string
	pendingTier     string
	autoStarting    bool
	autoStartCancel context.CancelFunc
	autoStartWG     sync.WaitGroup
	transitionGen   uint64
	configPath      string
	activeSession   string
	uiProc          *managedProc
	uiPID           int
	brokerProc      *managedProc
	brokerClient    *ipc.Client
	brokerHBCancel  context.CancelFunc
	approvalProc    *managedProc
	supervisorProc  *managedProc
	mcpProcs        map[*managedProc]struct{}
	activeExecJob   *activeExecJob
	lastExecTask    execTaskSnapshot
	lastErr         string
	lastErrCode     string
}

type activeExecJob struct {
	jobID       string
	ownerID     string
	gen         uint64
	mp          *managedProc
	cancelCh    chan struct{}
	cancelOnce  sync.Once
	cancelFlag  atomic.Bool
	done        chan struct{}
	doneOnce    sync.Once
	steerCh     chan string
	steerStop   chan struct{}
}

func (j *activeExecJob) markCancelled() {
	j.cancelFlag.Store(true)
	j.cancelOnce.Do(func() { close(j.cancelCh) })
}

func (j *activeExecJob) markDone() {
	j.doneOnce.Do(func() {
		close(j.done)
		if j.steerStop != nil {
			close(j.steerStop)
		}
	})
}

type execTaskSnapshot struct {
	taskID           string
	jobID            string
	ownerID          string
	state            string
	stepCount        int
	maxSteps         int
	summary          string
	clarifyQuestion  string
	detail           string
	costNanoUSD      int64
	costTokens       int64
	costPricedReqs   int64
	costUnpricedReqs int64
	updatedAtUnixMs  int64
}

func (s execTaskSnapshot) toPayload() *ipc.ExecTaskStatusPayload {
	return &ipc.ExecTaskStatusPayload{
		TaskID:           s.taskID,
		JobID:            s.jobID,
		State:            s.state,
		StepCount:        s.stepCount,
		MaxSteps:         s.maxSteps,
		Summary:          s.summary,
		ClarifyQuestion:  s.clarifyQuestion,
		Detail:           s.detail,
		CostNanoUSD:      s.costNanoUSD,
		CostTokens:       s.costTokens,
		CostPricedReqs:   s.costPricedReqs,
		CostUnpricedReqs: s.costUnpricedReqs,
		UpdatedAtUnixMs:  s.updatedAtUnixMs,
	}
}

func sanitizeLauncherText(raw string, maxBytes int) string {
	clean := telemetry.RedactString(strings.ToValidUTF8(strings.TrimSpace(raw), ""))
	var b strings.Builder
	for _, r := range clean {
		if r == '\r' || r == '\n' || r == '\t' {
			b.WriteByte(' ')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	norm := strings.Join(strings.Fields(b.String()), " ")
	if maxBytes <= 0 || len(norm) <= maxBytes {
		return norm
	}
	cut := 0
	for idx, r := range norm {
		if idx+len(string(r)) > maxBytes {
			break
		}
		cut = idx + len(string(r))
	}
	return norm[:cut]
}

// New creates an Orchestrator, validates sibling binaries, provisions a short owner-only 0700
// runtime directory (guaranteed <= 96-byte AF_UNIX socket paths on macOS & Windows), and prepares
// the local RoleUI control server.
func New(cfg Config) (*Orchestrator, error) {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	bins, err := DiscoverSiblingBinaries(cfg.BinDir)
	if err != nil {
		return nil, err
	}
	launcherBin := strings.TrimSpace(cfg.LauncherBinary)
	if launcherBin == "" {
		exe, exeErr := os.Executable()
		if exeErr != nil {
			return nil, fmt.Errorf("launcher: resolve own executable: %w", exeErr)
		}
		launcherBin = exe
	}
	if resolved, rErr := filepath.EvalSymlinks(launcherBin); rErr == nil && resolved != "" {
		launcherBin = resolved
	}
	launcherBin = filepath.Clean(launcherBin)

	rtDir := strings.TrimSpace(cfg.RuntimeDir)
	ownRT := false
	if rtDir == "" {
		var mErr error
		rtDir, mErr = createShortRuntimeDir()
		if mErr != nil {
			return nil, mErr
		}
		ownRT = true
	} else {
		if err := os.MkdirAll(rtDir, 0o700); err != nil {
			return nil, fmt.Errorf("launcher: mkdir runtime dir: %w", err)
		}
	}
	_ = os.Chmod(rtDir, 0o700)

	controlSock := filepath.Join(rtDir, "l.sock")
	brokerSock := filepath.Join(rtDir, "b.sock")
	if err := ipc.ValidateSocketPath(controlSock); err != nil {
		if ownRT {
			_ = os.RemoveAll(rtDir)
		}
		return nil, fmt.Errorf("launcher: control socket path invalid: %w", err)
	}
	if err := ipc.ValidateSocketPath(brokerSock); err != nil {
		if ownRT {
			_ = os.RemoveAll(rtDir)
		}
		return nil, fmt.Errorf("launcher: broker socket path invalid: %w", err)
	}

	// Codex P2-06: Never fall back durable StateDir to ephemeral runtimeDir unless explicitly
	// requested for isolated concurrent --mcp-stdio sessions.
	// On Windows, let dive-broker's store.Open create/harden stateDir ACLs rather than pre-creating with default ACLs.
	stateDir := strings.TrimSpace(cfg.StateDir)
	if stateDir == "" && cfg.IsolateStateInRuntimeDir {
		stateDir = filepath.Join(rtDir, "state")
	}
	if stateDir == "" {
		cfgDir, uErr := os.UserConfigDir()
		if uErr != nil || strings.TrimSpace(cfgDir) == "" {
			if ownRT {
				_ = os.RemoveAll(rtDir)
			}
			return nil, fmt.Errorf("launcher: cannot resolve durable user config directory: %w", uErr)
		}
		stateDir = filepath.Join(cfgDir, "DiveMakeup", "state")
	}
	if runtime.GOOS != "windows" {
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			if ownRT {
				_ = os.RemoveAll(rtDir)
			}
			return nil, fmt.Errorf("launcher: mkdir state dir: %w", err)
		}
	}

	guard, err := newChildGuard()
	if err != nil {
		if ownRT {
			_ = os.RemoveAll(rtDir)
		}
		return nil, err
	}

	o := &Orchestrator{
		cfg:           cfg,
		configPath:    strings.TrimSpace(cfg.ConfigPath),
		bins:          bins,
		launcherBin:   launcherBin,
		runtimeDir:    rtDir,
		ownRuntimeDir: ownRT,
		stateDir:      stateDir,
		controlSocket: controlSock,
		brokerSocket:  brokerSock,
		dbPath:        filepath.Join(stateDir, "divemakeup.db"),
		logger:        logger,
		guard:         guard,
		controlAuth:   ipc.NewAuthenticator(30 * time.Second),
		localLLM:      NewLocalLLMManager(bins.Dir, filepath.Join(stateDir, "local-llm"), guard, logger),
		localSTT:      NewLocalSTTManager(filepath.Join(stateDir, "local-stt"), guard, logger),
		mode:          "tutor",
		approvalTier:  string(config.ApprovalPolicyStandard),
		mcpProcs:      make(map[*managedProc]struct{}),
	}
	o.localLLM.SetLauncherBinary(launcherBin)

	srv, err := ipc.NewServer(ipc.ServerConfig{
		SocketPath:    controlSock,
		Authenticator: o.controlAuth,
		PeerInspector: cfg.PeerInspector,
		Handler:       o.handleControlIPC,
		OnDisconnect: func(vp ipc.VerifiedPrincipal) {
			o.controlAuth.RevokePrincipal(vp.PrincipalID)
		},
	})
	if err != nil {
		_ = guard.Close()
		if ownRT {
			_ = os.RemoveAll(rtDir)
		}
		return nil, fmt.Errorf("launcher: start control IPC server: %w", err)
	}
	o.controlSrv = srv
	return o, nil
}

// Binaries returns the verified sibling executable paths.
func (o *Orchestrator) Binaries() SiblingBinaries { return o.bins }

// ControlSocketPath returns dive-launcher's local RoleUI control socket path.
func (o *Orchestrator) ControlSocketPath() string { return o.controlSocket }

func (o *Orchestrator) launcherExePath() string {
	if p := strings.TrimSpace(o.launcherBin); p != "" {
		return p
	}
	if exe, err := os.Executable(); err == nil && strings.TrimSpace(exe) != "" {
		if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil && resolved != "" {
			return filepath.Clean(resolved)
		}
		return filepath.Clean(exe)
	}
	return ""
}

// BrokerSocketPath returns the short socket path used when dive-broker is active.
func (o *Orchestrator) BrokerSocketPath() string { return o.brokerSocket }

// Mode reports the current launcher mode ("tutor", "starting", "controlled_exec", "stopping", or "failed").
func (o *Orchestrator) Mode() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.mode
}

// ProvisionControlUITicket registers a verified RoleUI process instance on the launcher control server
// and writes an exclusive 0600 one-shot ticket file with a 30s server-side TTL.
func (o *Orchestrator) ProvisionControlUITicket(pid int, uiBinary string) (string, error) {
	if pid <= 0 {
		return "", errors.New("launcher: valid UI pid required")
	}
	if strings.TrimSpace(uiBinary) == "" {
		uiBinary = o.bins.Dive
	}
	if resolved, err := filepath.EvalSymlinks(uiBinary); err == nil && resolved != "" {
		uiBinary = filepath.Clean(resolved)
	}
	principalID := fmt.Sprintf("ui-ctrl-%d", o.uiPrincipalSeq.Add(1))
	secret, err := o.controlAuth.RegisterPrincipalWithTTL(principalID, domain.RoleUI, ipc.PeerIdentity{
		PID:        pid,
		BinaryPath: uiBinary,
	}, ipc.DefaultTicketTTL)
	if err != nil {
		return "", err
	}
	defer clear(secret)

	tPath := filepath.Join(o.runtimeDir, fmt.Sprintf("ctrl-%d.ticket", o.ticketSeq.Add(1)))
	if err := ipc.WriteTicketFileExclusive(tPath, ipc.Ticket{
		PrincipalID:     principalID,
		Role:            domain.RoleUI,
		SocketPath:      o.controlSocket,
		SecretHex:       hex.EncodeToString(secret),
		ExpiresAtUnixMs: time.Now().Add(ipc.DefaultTicketTTL).UTC().UnixMilli(),
	}); err != nil {
		o.controlAuth.RevokePrincipal(principalID)
		return "", err
	}
	return tPath, nil
}

func extractConfigPathFromArgs(args []string) string {
	for i := 0; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "-config" || a == "--config" {
			if i+1 < len(args) {
				return strings.TrimSpace(args[i+1])
			}
			return ""
		}
		if strings.HasPrefix(a, "-config=") {
			return strings.TrimSpace(strings.TrimPrefix(a, "-config="))
		}
		if strings.HasPrefix(a, "--config=") {
			return strings.TrimSpace(strings.TrimPrefix(a, "--config="))
		}
	}
	return ""
}

func formatExcludePIDsArg(pids ...int) string {
	out := make([]string, 0, len(pids))
	seen := make(map[int]struct{}, len(pids))
	for _, pid := range pids {
		if pid <= 0 {
			continue
		}
		if _, exists := seen[pid]; exists {
			continue
		}
		seen[pid] = struct{}{}
		out = append(out, strconv.Itoa(pid))
	}
	return strings.Join(out, ",")
}

// StartTutorUI spawns ONLY the read-only cmd/dive desktop binary and delivers its one-shot
// RoleUI control ticket via an atomic non-secret pointer file (zero secrets in argv/env).
func (o *Orchestrator) StartTutorUI(uiArgs []string) (*managedProc, error) {
	if cfgFromArgs := extractConfigPathFromArgs(uiArgs); cfgFromArgs != "" {
		o.mu.Lock()
		if o.configPath == "" {
			o.configPath = cfgFromArgs
		}
		o.mu.Unlock()
	}
	// Re-verify sibling binaries right before spawn (Codex P1-06).
	bins, err := DiscoverSiblingBinaries(o.bins.Dir)
	if err != nil {
		return nil, err
	}
	ptrPath := filepath.Join(o.runtimeDir, fmt.Sprintf("ui-%d.ptr", o.ticketSeq.Add(1)))
	args := make([]string, 0, len(uiArgs)+2)
	args = append(args, "-launcher-ticket-pointer", ptrPath)
	args = append(args, uiArgs...)

	cmd := exec.Command(bins.Dive, args...)
	env := replaceOrAppendEnv(os.Environ(), config.LocalLLMTokenFileEnv, o.localLLM.TokenFilePath())
	if desktopHint := resolveLinuxDesktopFileHint(env); desktopHint != "" {
		env = replaceOrAppendEnv(env, "BAMF_DESKTOP_FILE_HINT", desktopHint)
	}
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	mp, err := startManaged(cmd)
	if err != nil {
		return nil, fmt.Errorf("launcher: start dive UI: %w", err)
	}
	pid := mp.pid()
	if err := o.guard.Attach(pid); err != nil {
		mp.stopBounded(2 * time.Second)
		return nil, fmt.Errorf("launcher: attach dive UI to process guard failed: %w", err)
	}

	ticketPath, err := o.ProvisionControlUITicket(pid, bins.Dive)
	if err != nil {
		mp.stopBounded(2 * time.Second)
		return nil, err
	}
	if err := ipc.WriteTicketPointerExclusive(ptrPath, ticketPath); err != nil {
		_ = os.Remove(ticketPath)
		mp.stopBounded(2 * time.Second)
		return nil, err
	}

	o.mu.Lock()
	o.uiProc = mp
	o.uiPID = pid
	o.mu.Unlock()
	o.logger.Info("launched read-only Tutor UI (dive)", "pid", pid)
	return mp, nil
}

func normalizeExecApprovalTier(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(config.ApprovalPolicyFullAuto):
		return string(config.ApprovalPolicyFullAuto), nil
	case string(config.ApprovalPolicyRelaxedSafe):
		return string(config.ApprovalPolicyRelaxedSafe), nil
	case string(config.ApprovalPolicyStandard):
		return string(config.ApprovalPolicyStandard), nil
	case string(config.ApprovalPolicyStrict):
		return string(config.ApprovalPolicyStrict), nil
	default:
		return "", fmt.Errorf("launcher: unsupported approval tier %q (allowed: full_auto, relaxed_safe, standard, strict)", raw)
	}
}

func (o *Orchestrator) configuredUILang() string {
	o.mu.Lock()
	cfgPath := strings.TrimSpace(o.configPath)
	o.mu.Unlock()
	cs, err := config.NewStore(cfgPath)
	if err != nil {
		return ""
	}
	res, err := cs.Load()
	if err != nil {
		return ""
	}
	norm := config.NormalizeLanguageCode(res.Config.UI.Language)
	if norm == "" || norm == "system" || norm == "auto" {
		return ""
	}
	return norm
}

// RunUI starts cmd/dive in read-only Tutor mode, optionally enables controlled execution if
// initialConsent is explicitly true, and waits until either cmd/dive exits or ctx is cancelled.
func (o *Orchestrator) RunUI(ctx context.Context, uiArgs []string, initialConsent bool) error {
	return o.RunUIWithOptions(ctx, uiArgs, initialConsent, "")
}

// RunUIWithOptions starts cmd/dive in read-only Tutor mode, validating and storing initialTier
// even when initialConsent is false. When initialConsent is true on a build that supports
// controlled execution, autoStarting and initialTier are published BEFORE StartTutorUI so the
// UI's first Status() call observes "starting" immediately. Invalid/forbidden tiers fail closed
// and leave the launcher in read-only Tutor mode with the safe "standard" tier.
func (o *Orchestrator) RunUIWithOptions(ctx context.Context, uiArgs []string, initialConsent bool, initialTier string) error {
	tier := string(config.ApprovalPolicyStandard)
	tierOK := true
	if strings.TrimSpace(initialTier) != "" {
		normTier, normErr := normalizeExecApprovalTier(initialTier)
		if normErr != nil {
			o.logger.Warn("invalid initial approval tier; staying in read-only tutor mode", "err", normErr)
			tierOK = false
		} else {
			tier = normTier
		}
	}

	shouldAutoStart := initialConsent && tierOK && !buildflags.DisableControlledExecution
	var (
		autoCtx    context.Context
		autoCancel context.CancelFunc
	)
	o.mu.Lock()
	if !o.closed {
		o.approvalTier = tier
		if shouldAutoStart {
			autoCtx, autoCancel = context.WithCancel(ctx)
			o.autoStarting = true
			o.autoStartCancel = autoCancel
		}
	} else {
		shouldAutoStart = false
	}
	o.mu.Unlock()

	uiProc, err := o.StartTutorUI(uiArgs)
	if err != nil {
		if autoCancel != nil {
			o.mu.Lock()
			o.autoStarting = false
			o.autoStartCancel = nil
			o.mu.Unlock()
			autoCancel()
		}
		return err
	}
	if shouldAutoStart {
		o.mu.Lock()
		if o.closed || o.autoStartCancel == nil {
			o.autoStarting = false
			o.autoStartCancel = nil
			o.mu.Unlock()
			if autoCancel != nil {
				autoCancel()
			}
		} else {
			o.autoStartWG.Add(1)
			o.mu.Unlock()
			go func() {
				defer o.autoStartWG.Done()
				defer func() {
					autoCancel()
					o.mu.Lock()
					o.autoStarting = false
					o.autoStartCancel = nil
					o.mu.Unlock()
				}()
				if _, err := o.EnableExecutionWithTier(autoCtx, true, tier); err != nil {
					o.logger.Warn("initial execution plane startup failed; staying in read-only tutor mode", "err", err)
				}
			}()
		}
	}
	select {
	case <-ctx.Done():
		return o.Close(context.Background())
	case waitErr := <-uiProc.done:
		closeErr := o.Close(context.Background())
		if waitErr != nil {
			return waitErr
		}
		return closeErr
	}
}

// EnableExecution starts the controlled-execution plane (dive-broker via inherited stdin pipe
// bootstrap, dive-supervisor outside Windows Job Object, and persistent cmd/dive-approval)
// ONLY when consentAck is explicitly true (ADR-0004 fail-closed, serialized under opMu — Codex P1-07).
func (o *Orchestrator) EnableExecution(ctx context.Context, consentAck bool) (ExecutionStatus, error) {
	if buildflags.DisableControlledExecution {
		return ExecutionStatus{Mode: "tutor"}, errors.New("launcher: controlled execution is disabled on this build")
	}
	if !consentAck {
		return ExecutionStatus{Mode: "tutor"}, errors.New("launcher: explicit user consent required to enable controlled execution")
	}

	o.opMu.Lock()
	defer o.opMu.Unlock()
	o.mu.Lock()
	tier := o.approvalTier
	o.mu.Unlock()
	if strings.TrimSpace(tier) == "" {
		tier = string(config.ApprovalPolicyStandard)
	}
	return o.enableExecutionLocked(ctx, tier)
}

// EnableExecutionWithTier starts the controlled-execution plane with an explicitly validated
// approval tier ("relaxed_safe", "standard", or "strict").
func (o *Orchestrator) EnableExecutionWithTier(ctx context.Context, consentAck bool, tier string) (ExecutionStatus, error) {
	if buildflags.DisableControlledExecution {
		return ExecutionStatus{Mode: "tutor"}, errors.New("launcher: controlled execution is disabled on this build")
	}
	if !consentAck {
		return ExecutionStatus{Mode: "tutor"}, errors.New("launcher: explicit user consent required to enable controlled execution")
	}
	normTier, err := normalizeExecApprovalTier(tier)
	if err != nil {
		return ExecutionStatus{Mode: "tutor"}, err
	}

	o.opMu.Lock()
	defer o.opMu.Unlock()
	return o.enableExecutionLocked(ctx, normTier)
}

func (o *Orchestrator) enableExecutionLocked(ctx context.Context, tier string) (ExecutionStatus, error) {
	if buildflags.DisableControlledExecution {
		return ExecutionStatus{Mode: "tutor"}, errors.New("launcher: controlled execution is disabled on this build")
	}
	normTier, err := normalizeExecApprovalTier(tier)
	if err != nil {
		return ExecutionStatus{Mode: "tutor"}, err
	}
	if err := ctx.Err(); err != nil {
		return ExecutionStatus{Mode: "tutor"}, err
	}
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return ExecutionStatus{Mode: "tutor"}, errors.New("launcher: orchestrator closed")
	}
	if o.mode == "failed" {
		errMsg := o.lastErr
		o.mu.Unlock()
		return ExecutionStatus{Mode: "failed"}, fmt.Errorf("launcher: execution plane locked after unconfirmed cleanup (%s)", errMsg)
	}
	if o.mode == "controlled_exec" && o.brokerClient != nil {
		bc := o.brokerClient
		appPID := o.approvalProc.pid()
		activeTier := o.approvalTier
		if activeTier == "" {
			activeTier = string(config.ApprovalPolicyStandard)
		}
		o.mu.Unlock()
		// Always push/confirm normTier against the live broker because dive-approval may mutate
		// the broker mode externally (e.g. standard -> full_auto -> read_only) without updating o.approvalTier.
		o.tierMu.Lock()
		confirmedTier, swErr := o.setLiveBrokerTier(ctx, bc, normTier)
		o.tierMu.Unlock()
		if swErr != nil {
			return ExecutionStatus{
				Mode:         "controlled_exec",
				BrokerReady:  true,
				ApprovalPID:  appPID,
				ApprovalTier: activeTier,
			}, swErr
		}
		return ExecutionStatus{
			Mode:         "controlled_exec",
			BrokerReady:  true,
			ApprovalPID:  appPID,
			ApprovalTier: confirmedTier,
		}, nil
	}
	o.transitionGen++
	myGen := o.transitionGen
	o.mode = "starting"
	o.autoStarting = false
	o.lastErrCode = ""
	o.mu.Unlock()

	// Codex P1-06: Re-verify all sibling binaries immediately prior to spawning privileged helpers!
	bins, err := DiscoverSiblingBinaries(o.bins.Dir)
	if err != nil {
		o.setModeIfGen(myGen, "tutor", "", "")
		return ExecutionStatus{Mode: "tutor"}, err
	}

	// Codex P1-14: Fresh unpredictable session ID + session-scoped ledger file so old supervisors
	// can NEVER interfere with or delete a newer session's ledger snapshot!
	sessSuffix, err := randHex12()
	if err != nil {
		o.setModeIfGen(myGen, "tutor", "", "")
		return ExecutionStatus{Mode: "tutor"}, fmt.Errorf("launcher: CSPRNG session ID: %w", err)
	}
	sessionID := "dive-" + sessSuffix
	if strings.TrimSpace(o.cfg.SessionID) != "" {
		sessionID = o.cfg.SessionID + "-" + sessSuffix[:8]
	}
	ledgerPath := filepath.Join(o.stateDir, fmt.Sprintf("ledger-%s.json", sessionID))

	// Clean any stale broker socket or tickets before starting fresh broker.
	_ = os.Remove(o.brokerSocket)
	_ = os.RemoveAll(filepath.Join(o.runtimeDir, "t"))

	// 1. Mint 32-byte CSPRNG launcher bootstrap secret (passed strictly via inherited stdin pipe, NEVER on disk!).
	bootSecret := make([]byte, 32)
	if _, err := rand.Read(bootSecret); err != nil {
		o.setModeIfGen(myGen, "tutor", "", "")
		return ExecutionStatus{Mode: "tutor"}, fmt.Errorf("launcher: mint bootstrap secret: %w", err)
	}
	defer clear(bootSecret)

	launcherPrincipalID := fmt.Sprintf("launcher-%d-%s", os.Getpid(), sessSuffix[:8])
	o.mu.Lock()
	brokerCustomCfg := strings.TrimSpace(o.configPath)
	o.mu.Unlock()
	brokerArgs := []string{
		"-smoke=false",
		"-serve",
		"-socket", o.brokerSocket,
		"-db", o.dbPath,
		"-session", sessionID,
		"-ledger-snapshot", ledgerPath,
		"-approval-tier", normTier,
		"-launcher-stdin-bootstrap",
	}
	if brokerCustomCfg != "" {
		brokerArgs = append(brokerArgs, "-config", brokerCustomCfg)
	}
	uiLang := o.configuredUILang()
	brokerCmd := exec.Command(bins.Broker, brokerArgs...)
	brokerEnv := replaceOrAppendEnv(os.Environ(), config.LocalLLMTokenFileEnv, o.localLLM.TokenFilePath())
	if uiLang != "" {
		brokerEnv = replaceOrAppendEnv(brokerEnv, "DIVE_LANG", uiLang)
	}
	brokerCmd.Env = brokerEnv
	configureBackgroundCmd(brokerCmd)
	brokerStderr := newBoundedStderrCapture(4096)
	brokerCmd.Stderr = io.MultiWriter(os.Stderr, brokerStderr)
	stdinPipe, err := brokerCmd.StdinPipe()
	if err != nil {
		o.setModeIfGen(myGen, "tutor", "", "")
		return ExecutionStatus{Mode: "tutor"}, fmt.Errorf("launcher: create broker stdin pipe: %w", err)
	}
	brokerMP, err := startManaged(brokerCmd)
	if err != nil {
		_ = stdinPipe.Close()
		o.setModeIfGen(myGen, "tutor", "", "")
		return ExecutionStatus{Mode: "tutor"}, fmt.Errorf("launcher: start dive-broker: %w", err)
	}

	var localBC *ipc.Client
	var localHBCancel context.CancelFunc
	var localAppMP *managedProc
	var localSupMP *managedProc

	// Scoped local rollback touches ONLY processes created in this failed transaction (Codex P1-07).
	rollbackLocal := func(cause error) (ExecutionStatus, error) {
		if localHBCancel != nil {
			localHBCancel()
		}
		if localBC != nil {
			sdCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = localBC.Call(sdCtx, ipc.MsgBrokerShutdown, ipc.BrokerShutdownRequest{Reason: "startup rollback"}, nil)
			cancel()
			_ = localBC.Close()
		}
		if brokerMP != nil {
			brokerMP.stopBounded(2 * time.Second)
		}
		if localAppMP != nil {
			localAppMP.stopBounded(2 * time.Second)
		}
		if localSupMP != nil {
			if exited, _ := localSupMP.waitTimeout(2 * time.Second); !exited {
				localSupMP.stopBounded(1 * time.Second)
			}
		}
		_ = os.RemoveAll(filepath.Join(o.runtimeDir, "t"))
		_ = os.Remove(o.brokerSocket)
		errCode := classifyBrokerExitCause(brokerStderr.String())
		if errCode != "" && cause != nil && !strings.Contains(strings.ToLower(cause.Error()), errCode) {
			cause = fmt.Errorf("%w (%s)", cause, errCode)
		}
		o.setModeIfGen(myGen, "tutor", "", errCode)
		return ExecutionStatus{Mode: "tutor"}, cause
	}

	o.mu.Lock()
	bootUIPID := o.uiPID
	o.mu.Unlock()
	bootPayload := ipc.LauncherBootstrap{
		PrincipalID:    launcherPrincipalID,
		LauncherPID:    os.Getpid(),
		UIPID:          bootUIPID,
		LauncherBinary: o.launcherBin,
		SecretHex:      hex.EncodeToString(bootSecret),
		IssuedAtUnixMs: time.Now().UTC().UnixMilli(),
	}
	wErr := ipc.WriteBootstrapToWriter(stdinPipe, bootPayload)
	bootPayload.SecretHex = ""
	cErr := stdinPipe.Close()
	if wErr != nil || cErr != nil {
		return rollbackLocal(fmt.Errorf("launcher: write broker bootstrap pipe: %w", errors.Join(wErr, cErr)))
	}

	// 2. Dial dive-broker with bounded retry until socket is bound and mutually authenticated.
	dialCtx, dialCancel := context.WithTimeout(ctx, brokerDialTimeout)
	defer dialCancel()
	brokerClient, err := o.dialBrokerWithRetry(dialCtx, brokerMP, brokerStderr, launcherPrincipalID, bootSecret)
	if err != nil {
		return rollbackLocal(err)
	}
	localBC = brokerClient
	hbCtx, hbCancel := context.WithCancel(context.Background())
	localHBCancel = hbCancel
	brokerClient.StartHeartbeat(hbCtx, defaultControlHeartbeat)

	provisionLocal := func(role domain.PrincipalRole, pid int, binPath string) (ipc.ProvisionPeerResponse, error) {
		pCtx, pCancel := context.WithTimeout(ctx, 5*time.Second)
		defer pCancel()
		var resp ipc.ProvisionPeerResponse
		if err := brokerClient.Call(pCtx, ipc.MsgProvisionPeer, ipc.ProvisionPeerRequest{
			Role:       role,
			PID:        pid,
			BinaryPath: binPath,
		}, &resp); err != nil {
			return ipc.ProvisionPeerResponse{}, err
		}
		return resp, nil
	}

	// 3. Spawn dive-supervisor (crash-recovery watchdog — intentionally NOT attached to Windows Job Object!).
	supCmd := exec.Command(bins.Supervisor,
		"-ledger-snapshot", ledgerPath,
		"-session-id", sessionID,
		"-ticket-stdin",
	)
	configureBackgroundCmd(supCmd)
	supCmd.Stderr = os.Stderr
	supStdin, err := supCmd.StdinPipe()
	if err != nil {
		return rollbackLocal(fmt.Errorf("launcher: supervisor stdin pipe: %w", err))
	}
	supMP, err := startManaged(supCmd)
	if err != nil {
		_ = supStdin.Close()
		return rollbackLocal(fmt.Errorf("launcher: start dive-supervisor: %w", err))
	}
	localSupMP = supMP

	supProv, err := provisionLocal(domain.RoleSupervisor, supMP.pid(), bins.Supervisor)
	if err != nil {
		_ = supStdin.Close()
		return rollbackLocal(fmt.Errorf("launcher: provision supervisor peer: %w", err))
	}
	_, wErr = io.WriteString(supStdin, supProv.TicketPath+"\n")
	cErr = supStdin.Close()
	if wErr != nil || cErr != nil {
		return rollbackLocal(fmt.Errorf("launcher: deliver supervisor ticket path: %w", errors.Join(wErr, cErr)))
	}

	// 4. Spawn persistent isolated cmd/dive-approval (MUST attach to ChildGuard on Windows; Codex P1-17).
	appCmd := exec.Command(bins.Approval, "-ticket-stdin")
	if uiLang != "" {
		appCmd.Env = replaceOrAppendEnv(os.Environ(), "DIVE_LANG", uiLang)
	}
	appCmd.Stderr = os.Stderr
	appStdin, err := appCmd.StdinPipe()
	if err != nil {
		return rollbackLocal(fmt.Errorf("launcher: approval stdin pipe: %w", err))
	}
	appMP, err := startManaged(appCmd)
	if err != nil {
		_ = appStdin.Close()
		return rollbackLocal(fmt.Errorf("launcher: start dive-approval: %w", err))
	}
	localAppMP = appMP
	if err := o.guard.Attach(appMP.pid()); err != nil {
		_ = appStdin.Close()
		return rollbackLocal(fmt.Errorf("launcher: attach dive-approval to process guard failed: %w", err))
	}

	appProv, err := provisionLocal(domain.RoleApproval, appMP.pid(), bins.Approval)
	if err != nil {
		_ = appStdin.Close()
		return rollbackLocal(fmt.Errorf("launcher: provision approval peer: %w", err))
	}
	_, wErr = io.WriteString(appStdin, appProv.TicketPath+"\n")
	cErr = appStdin.Close()
	if wErr != nil || cErr != nil {
		return rollbackLocal(fmt.Errorf("launcher: deliver approval ticket path: %w", errors.Join(wErr, cErr)))
	}

	// 5. Wait until broker confirms RoleApproval, RoleSupervisor, !Draining, and MonitorHealthy (Codex P1-09).
	readyCtx, readyCancel := context.WithTimeout(ctx, execReadyTimeout)
	defer readyCancel()
	status, err := o.waitForExecutionReady(readyCtx, brokerClient, brokerMP, appMP, supMP, brokerStderr)
	if err != nil {
		return rollbackLocal(err)
	}

	// Apply any approval tier changes requested while startup was in flight before exposing controlled_exec.
	appliedTier := normTier
	const maxPendingTierApplies = 16
	var committed bool
	for range maxPendingTierApplies {
		o.mu.Lock()
		pending := o.pendingTier
		if pending == "" {
			o.activeSession = sessionID
			o.brokerProc = brokerMP
			o.brokerClient = brokerClient
			o.brokerHBCancel = hbCancel
			o.approvalProc = appMP
			o.supervisorProc = supMP
			o.approvalTier = appliedTier
			o.pendingTier = ""
			o.lastErr = ""
			o.lastErrCode = ""
			o.mode = "controlled_exec"
			o.mu.Unlock()
			committed = true
			break
		}
		o.pendingTier = ""
		o.mu.Unlock()

		if pending == appliedTier {
			continue
		}
		o.mu.Lock()
		reqUIPID := o.uiPID
		o.mu.Unlock()
		o.tierMu.Lock()
		callCtx, callCancel := context.WithTimeout(ctx, 5*time.Second)
		var resp ipc.SetApprovalTierResponse
		callErr := brokerClient.Call(callCtx, ipc.MsgSetApprovalTier, ipc.SetApprovalTierRequest{Tier: pending, UIPID: reqUIPID}, &resp)
		callCancel()
		o.tierMu.Unlock()
		if callErr != nil {
			return rollbackLocal(fmt.Errorf("launcher: apply pending approval tier %q: %w", pending, callErr))
		}
		confirmedTier, normErr := normalizeExecApprovalTier(resp.Tier)
		if normErr != nil {
			return rollbackLocal(fmt.Errorf("launcher: broker returned invalid pending approval tier confirmation: %w", normErr))
		}
		appliedTier = confirmedTier
	}
	if !committed {
		return rollbackLocal(errors.New("launcher: exceeded pending approval tier updates during startup"))
	}

	// Codex P1-10: Monitor liveness of all mandatory execution children; if any dies unexpectedly,
	// immediately tear down the execution plane for myGen so the UI never believes exec is live.
	go o.watchExecutionChildren(myGen, brokerClient, brokerMP, appMP, supMP)

	o.logger.Info("controlled execution plane ready",
		"session", sessionID,
		"broker_pid", brokerMP.pid(),
		"approval_pid", appMP.pid(),
		"supervisor_pid", supMP.pid(),
		"approval_tier", appliedTier,
		"epoch", status.Epoch,
	)
	return ExecutionStatus{
		Mode:         "controlled_exec",
		BrokerReady:  true,
		ApprovalPID:  appMP.pid(),
		ApprovalTier: appliedTier,
		Epoch:        status.Epoch,
	}, nil
}

func (o *Orchestrator) setModeIfGen(gen uint64, mode, errMsg, errCode string) {
	o.mu.Lock()
	if o.transitionGen == gen {
		if o.pendingTier != "" {
			o.approvalTier = o.pendingTier
			o.pendingTier = ""
		}
		o.mode = mode
		o.lastErr = errMsg
		o.lastErrCode = errCode
	}
	o.mu.Unlock()
}

func (o *Orchestrator) reconcileBrokerTier(bc *ipc.Client) {
	if bc == nil {
		return
	}
	stCtx, stCancel := context.WithTimeout(context.Background(), 2*time.Second)
	var st ipc.BrokerStatusResponse
	stErr := bc.Call(stCtx, ipc.MsgBrokerStatus, nil, &st)
	stCancel()
	if stErr != nil {
		return
	}
	if actualTier, normErr := normalizeExecApprovalTier(st.ApprovalTier); normErr == nil {
		o.mu.Lock()
		if o.brokerClient == bc {
			o.approvalTier = actualTier
		}
		o.mu.Unlock()
	}
}

func (o *Orchestrator) setLiveBrokerTier(ctx context.Context, bc *ipc.Client, tier string) (string, error) {
	o.mu.Lock()
	reqUIPID := o.uiPID
	o.mu.Unlock()
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	var resp ipc.SetApprovalTierResponse
	callErr := bc.Call(callCtx, ipc.MsgSetApprovalTier, ipc.SetApprovalTierRequest{Tier: tier, UIPID: reqUIPID}, &resp)
	cancel()
	if callErr != nil {
		o.reconcileBrokerTier(bc)
		return "", fmt.Errorf("launcher: update broker approval tier: %w", callErr)
	}
	confirmedTier, normErr := normalizeExecApprovalTier(resp.Tier)
	if normErr != nil {
		o.reconcileBrokerTier(bc)
		return "", fmt.Errorf("launcher: broker returned invalid approval tier confirmation: %w", normErr)
	}
	o.mu.Lock()
	if o.brokerClient == bc {
		o.approvalTier = confirmedTier
	}
	o.mu.Unlock()
	return confirmedTier, nil
}

func (o *Orchestrator) watchExecutionChildren(gen uint64, bc *ipc.Client, brokerMP, appMP, supMP *managedProc) {
	var reason string
	select {
	case <-bc.Done():
		reason = "broker IPC connection dropped unexpectedly"
	case <-brokerMP.done:
		reason = "dive-broker process exited unexpectedly"
	case <-appMP.done:
		reason = "dive-approval process exited unexpectedly"
	case <-supMP.done:
		reason = "dive-supervisor watchdog exited unexpectedly"
	}

	o.mu.Lock()
	stillCurrent := o.transitionGen == gen && o.mode == "controlled_exec" && !o.closed
	o.mu.Unlock()
	if !stillCurrent {
		return
	}
	o.logger.Warn("critical controlled-execution child terminated; revoking execution plane fail-closed", "reason", reason)
	_ = o.disableExecutionIfGen(context.Background(), gen, reason)
}

func (o *Orchestrator) dialBrokerWithRetry(ctx context.Context, brokerMP *managedProc, brokerStderr *boundedStderrCapture, principalID string, secret []byte) (*ipc.Client, error) {
	var lastErr error
	for {
		c, err := ipc.Dial(ctx, o.brokerSocket, principalID, secret)
		if err == nil {
			// Verify mutual server authentication immediately via MsgBrokerStatus.
			var st ipc.BrokerStatusResponse
			if sErr := c.Call(ctx, ipc.MsgBrokerStatus, nil, &st); sErr == nil {
				return c, nil
			} else {
				_ = c.Close()
				lastErr = sErr
			}
		} else {
			lastErr = err
		}
		select {
		case exitErr := <-brokerMP.done:
			if brokerStderr != nil {
				if cause := classifyBrokerExitCause(brokerStderr.String()); cause != "" {
					return nil, fmt.Errorf("launcher: dive-broker exited during startup (%s): %v", cause, exitErr)
				}
			}
			return nil, fmt.Errorf("launcher: dive-broker exited during startup: %v (last dial err: %v)", exitErr, lastErr)
		case <-ctx.Done():
			return nil, fmt.Errorf("launcher: timed out connecting to dive-broker: %w (last err: %v)", ctx.Err(), lastErr)
		case <-time.After(40 * time.Millisecond):
		}
	}
}

func (o *Orchestrator) waitForExecutionReady(ctx context.Context, bc *ipc.Client, brokerMP, appMP, supMP *managedProc, brokerStderr *boundedStderrCapture) (ipc.BrokerStatusResponse, error) {
	for {
		callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		var st ipc.BrokerStatusResponse
		err := bc.Call(callCtx, ipc.MsgBrokerStatus, nil, &st)
		cancel()
		if err == nil && !st.Draining && st.ApprovalReady && st.SupervisorReady && (!o.cfg.RequireHealthyTakeover || st.MonitorHealthy) {
			return st, nil
		}
		select {
		case exitErr := <-brokerMP.done:
			if brokerStderr != nil {
				if cause := classifyBrokerExitCause(brokerStderr.String()); cause != "" {
					return ipc.BrokerStatusResponse{}, fmt.Errorf("launcher: dive-broker exited before ready (%s): %v", cause, exitErr)
				}
			}
			return ipc.BrokerStatusResponse{}, fmt.Errorf("launcher: dive-broker exited before ready: %v", exitErr)
		case exitErr := <-appMP.done:
			return ipc.BrokerStatusResponse{}, fmt.Errorf("launcher: dive-approval exited before ready: %v", exitErr)
		case exitErr := <-supMP.done:
			return ipc.BrokerStatusResponse{}, fmt.Errorf("launcher: dive-supervisor exited before ready: %v", exitErr)
		case <-ctx.Done():
			return ipc.BrokerStatusResponse{}, fmt.Errorf("launcher: timed out waiting for execution readiness: %w (approval=%v supervisor=%v monitor=%v draining=%v)",
				ctx.Err(), st.ApprovalReady, st.SupervisorReady, st.MonitorHealthy, st.Draining)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (o *Orchestrator) provisionBrokerPeer(ctx context.Context, role domain.PrincipalRole, pid int, binPath string) (ipc.ProvisionPeerResponse, error) {
	o.mu.Lock()
	bc := o.brokerClient
	o.mu.Unlock()
	if bc == nil {
		return ipc.ProvisionPeerResponse{}, errors.New("launcher: broker is not active")
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var resp ipc.ProvisionPeerResponse
	if err := bc.Call(callCtx, ipc.MsgProvisionPeer, ipc.ProvisionPeerRequest{
		Role:       role,
		PID:        pid,
		BinaryPath: binPath,
	}, &resp); err != nil {
		return ipc.ProvisionPeerResponse{}, err
	}
	return resp, nil
}

// DisableExecution performs serialized, ordered cross-platform shutdown of the controlled-execution plane:
// proposers/MCP -> authenticated MsgBrokerShutdown (checking Cleaned=true!) -> wait broker clean exit
// (with supervisor alive!) -> reap dive-approval -> wait dive-supervisor recovery -> clean tickets (Codex P1-07 & P1-13).
func (o *Orchestrator) DisableExecution(ctx context.Context, reason string) error {
	o.opMu.Lock()
	defer o.opMu.Unlock()
	return o.disableExecutionLocked(ctx, 0, reason)
}

func (o *Orchestrator) disableExecutionIfGen(ctx context.Context, expectedGen uint64, reason string) error {
	o.opMu.Lock()
	defer o.opMu.Unlock()
	return o.disableExecutionLocked(ctx, expectedGen, reason)
}

func (o *Orchestrator) disableExecutionLocked(ctx context.Context, expectedGen uint64, reason string) error {
	o.mu.Lock()
	if expectedGen != 0 && o.transitionGen != expectedGen {
		o.mu.Unlock()
		return nil
	}
	o.transitionGen++
	myGen := o.transitionGen
	autoCancel := o.autoStartCancel
	o.autoStartCancel = nil
	o.autoStarting = false
	bc := o.brokerClient
	hbCancel := o.brokerHBCancel
	brokerMP := o.brokerProc
	appMP := o.approvalProc
	supMP := o.supervisorProc
	activeJob := o.activeExecJob
	var jobMP *managedProc
	if activeJob != nil {
		activeJob.markCancelled()
		jobMP = activeJob.mp
		if o.lastExecTask.jobID == activeJob.jobID {
			o.lastExecTask.state = "cancelled"
			o.lastExecTask.summary = "Task cancelled"
			o.lastExecTask.detail = sanitizeLauncherText(reason, 240)
			o.lastExecTask.updatedAtUnixMs = time.Now().UTC().UnixMilli()
		}
	}
	mcps := make([]*managedProc, 0, len(o.mcpProcs))
	for mp := range o.mcpProcs {
		mcps = append(mcps, mp)
	}
	o.brokerClient = nil
	o.brokerHBCancel = nil
	o.brokerProc = nil
	o.approvalProc = nil
	o.supervisorProc = nil
	o.mcpProcs = make(map[*managedProc]struct{})
	if bc != nil || brokerMP != nil || appMP != nil || supMP != nil {
		o.mode = "stopping"
	} else if o.mode != "failed" {
		o.mode = "tutor"
	}
	o.mu.Unlock()

	if autoCancel != nil {
		autoCancel()
	}
	if hbCancel != nil {
		hbCancel()
	}

	// 1. Stop any active runtime exec task and MCP sessions before draining broker.
	if jobMP != nil {
		jobMP.stopBounded(2 * time.Second)
	}
	if activeJob != nil {
		timer := time.NewTimer(2500 * time.Millisecond)
		select {
		case <-activeJob.done:
		case <-timer.C:
		}
		timer.Stop()
	}
	for _, mp := range mcps {
		mp.stopBounded(2 * time.Second)
	}

	// 2. Ask broker to latch draining, release InputLedger, and confirm Cleaned=true via authenticated IPC.
	var errs []error
	brokerCleaned := (bc == nil && brokerMP == nil)
	if bc != nil {
		sdCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		var resp ipc.BrokerShutdownResponse
		if err := bc.Call(sdCtx, ipc.MsgBrokerShutdown, ipc.BrokerShutdownRequest{Reason: reason}, &resp); err != nil {
			errs = append(errs, fmt.Errorf("broker shutdown IPC failed: %w", err))
		} else if !resp.Cleaned || resp.CleanupErr != "" {
			errs = append(errs, fmt.Errorf("broker ledger cleanup unconfirmed (cleaned=%v err=%q)", resp.Cleaned, resp.CleanupErr))
		} else {
			brokerCleaned = true
		}
		cancel()
		_ = bc.Close()
	}

	// 3. Wait for broker to exit cleanly while dive-supervisor stays alive as crash safety net.
	if brokerMP != nil {
		exited, waitErr := brokerMP.waitTimeout(gracefulExitTimeout)
		if !exited {
			errs = append(errs, errors.New("dive-broker did not exit gracefully; forced stop"))
			brokerCleaned = false
			brokerMP.stopBounded(2 * time.Second)
		} else if waitErr != nil {
			errs = append(errs, fmt.Errorf("dive-broker exited with error: %w", waitErr))
			brokerCleaned = false
		}
	}

	// 4. Reap isolated approval UI (exits automatically on broker disconnect; bounded fallback).
	if appMP != nil {
		if exited, _ := appMP.waitTimeout(2 * time.Second); !exited {
			appMP.stopBounded(1 * time.Second)
		}
	}

	// 5. Wait generously for crash-recovery watchdog to complete ledger inspection/release cleanly (Codex P1-13).
	if supMP != nil {
		exited, supErr := supMP.waitTimeout(supervisorExitTimeout)
		if !exited {
			errs = append(errs, errors.New("dive-supervisor did not confirm clean exit"))
			supMP.stopBounded(1 * time.Second)
		} else if supErr != nil {
			errs = append(errs, fmt.Errorf("dive-supervisor recovery failed: %w", supErr))
		} else if !brokerCleaned {
			// Supervisor exited 0 cleanly AFTER broker exited -> crash recovery succeeded cleanly!
			brokerCleaned = true
			errs = nil
		}
	}

	_ = os.RemoveAll(filepath.Join(o.runtimeDir, "t"))
	_ = os.Remove(o.brokerSocket)

	joined := errors.Join(errs...)
	if joined != nil || !brokerCleaned {
		// Fail closed: lock execution plane in "failed" state until user restarts cleanly (Codex P1-13).
		msg := "cleanup unconfirmed"
		if joined != nil {
			msg = joined.Error()
		}
		o.setModeIfGen(myGen, "failed", msg, "")
		if joined == nil {
			joined = errors.New("launcher: controlled execution cleanup unconfirmed")
		}
		return joined
	}

	o.setModeIfGen(myGen, "tutor", "", "")
	return nil
}

// RunMCPStdio dynamically provisions a fresh RoleMCP session against a live SafetyBroker
// ONLY when consentAck is explicitly true (Codex P0-01 — zero silent auto-consent!),
// defaulting to the safe "standard" approval tier.
func (o *Orchestrator) RunMCPStdio(ctx context.Context, consentAck bool) error {
	return o.RunMCPStdioWithTier(ctx, consentAck, string(config.ApprovalPolicyStandard))
}

// RunMCPStdioWithTier dynamically provisions a fresh RoleMCP session against a live SafetyBroker
// ONLY when consentAck is explicitly true and tier is a valid allowed approval tier.
func (o *Orchestrator) RunMCPStdioWithTier(ctx context.Context, consentAck bool, tier string) error {
	if !consentAck {
		return errors.New("launcher: --mcp-stdio requires explicit --accept-execution-consent (fail-closed)")
	}
	normTier, err := normalizeExecApprovalTier(tier)
	if err != nil {
		return err
	}
	bins, err := DiscoverSiblingBinaries(o.bins.Dir)
	if err != nil {
		return err
	}
	if _, err := o.EnableExecutionWithTier(ctx, true, normTier); err != nil {
		return fmt.Errorf("launcher: start execution plane for MCP stdio: %w", err)
	}
	defer func() { _ = o.DisableExecution(context.Background(), "mcp stdio session ended") }()

	ptrPath := filepath.Join(o.runtimeDir, fmt.Sprintf("mcp-%d.ptr", o.ticketSeq.Add(1)))
	cmd := exec.Command(bins.MCP, "-ticket-pointer", ptrPath)
	cmd.Env = replaceOrAppendEnv(os.Environ(), config.LocalLLMTokenFileEnv, o.localLLM.TokenFilePath())
	configureBackgroundCmd(cmd)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	mp, err := startManaged(cmd)
	if err != nil {
		return fmt.Errorf("launcher: start dive-mcp: %w", err)
	}
	if err := o.guard.Attach(mp.pid()); err != nil {
		mp.stopBounded(2 * time.Second)
		return fmt.Errorf("launcher: attach dive-mcp to process guard failed: %w", err)
	}

	o.mu.Lock()
	o.mcpProcs[mp] = struct{}{}
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		delete(o.mcpProcs, mp)
		o.mu.Unlock()
	}()

	prov, err := o.provisionBrokerPeer(ctx, domain.RoleMCP, mp.pid(), bins.MCP)
	if err != nil {
		mp.stopBounded(2 * time.Second)
		return fmt.Errorf("launcher: provision RoleMCP peer: %w", err)
	}
	if err := ipc.WriteTicketPointerExclusive(ptrPath, prov.TicketPath); err != nil {
		_ = os.Remove(prov.TicketPath)
		mp.stopBounded(2 * time.Second)
		return fmt.Errorf("launcher: write MCP ticket pointer: %w", err)
	}

	select {
	case <-ctx.Done():
		mp.stopBounded(2 * time.Second)
		return nil
	case waitErr := <-mp.done:
		return waitErr
	}
}

// handleControlIPC serves dive-launcher's local AF_UNIX control socket strictly for verified RoleUI.
func (o *Orchestrator) handleControlIPC(ctx context.Context, vp ipc.VerifiedPrincipal, msgType string, payload []byte) (any, error) {
	if vp.Role != domain.RoleUI {
		return nil, ipc.ErrForbiddenRole
	}
	switch msgType {
	case ipc.MsgBrokerStatus:
		o.mu.Lock()
		mode := o.mode
		sess := o.activeSession
		o.mu.Unlock()
		return ipc.BrokerStatusResponse{
			SessionID:     sess,
			ApprovalReady: mode == "controlled_exec",
		}, nil

	case ipc.MsgUserIntent:
		var req ipc.UserIntentRequest
		if len(payload) > 0 {
			if err := json.Unmarshal(payload, &req); err != nil {
				return nil, fmt.Errorf("launcher: decode user intent: %w", err)
			}
		}
		switch req.Action {
		case "status":
			o.mu.Lock()
			mode := o.mode
			if mode == "tutor" && o.autoStarting {
				mode = "starting"
			}
			appPID := o.approvalProc.pid()
			ready := o.brokerClient != nil && mode == "controlled_exec"
			tier := o.approvalTier
			if (mode == "starting" || o.autoStarting) && o.pendingTier != "" {
				tier = o.pendingTier
			}
			if tier == "" {
				tier = string(config.ApprovalPolicyStandard)
			}
			lastErrCode := o.lastErrCode
			detail := o.lastErr
			o.mu.Unlock()
			var brokerTicketPath string
			var (
				winLockEnabled bool
				lockedWinID    string
				lockedAppLabel string
			)
			if mode == "controlled_exec" && ready {
				winLockEnabled, lockedWinID, lockedAppLabel = o.brokerWindowLockStatus(ctx)
			}
			if req.WantBrokerTicket && mode == "controlled_exec" && ready {
				uiProv, err := o.provisionBrokerPeer(ctx, domain.RoleUI, vp.Peer.PID, vp.Peer.BinaryPath)
				if err != nil {
					return nil, fmt.Errorf("launcher: provision RoleUI broker read ticket: %w", err)
				}
				brokerTicketPath = uiProv.TicketPath
			}
			var sttStatus *ipc.LocalSTTStatusPayload
			if o.localSTT != nil {
				st := o.localSTT.StatusPayload()
				sttStatus = &st
			}
			return ipc.UserIntentResponse{
				Mode:              mode,
				LauncherExePath:   o.launcherExePath(),
				BrokerTicketPath:  brokerTicketPath,
				ApprovalPID:       appPID,
				BrokerReady:       ready,
				ApprovalTier:      tier,
				WindowLockEnabled: winLockEnabled,
				LockedWindowID:    lockedWinID,
				LockedAppLabel:    lockedAppLabel,
				LastErrorCode:     lastErrCode,
				Detail:            detail,
				LocalSTT:          sttStatus,
			}, nil

		case "enable_execution":
			if !req.ConsentAcknowledged {
				return nil, errors.New("launcher: explicit user consent required")
			}
			var (
				st  ExecutionStatus
				err error
			)
			if strings.TrimSpace(req.ApprovalTier) != "" {
				st, err = o.EnableExecutionWithTier(ctx, true, req.ApprovalTier)
			} else {
				st, err = o.EnableExecution(ctx, true)
			}
			if err != nil {
				return nil, err
			}
			// Provision a strictly read-only RoleUI broker ticket for the caller's exact verified OS peer!
			uiProv, err := o.provisionBrokerPeer(ctx, domain.RoleUI, vp.Peer.PID, vp.Peer.BinaryPath)
			if err != nil {
				// Codex P1-24: Roll back execution plane if RoleUI read ticket provisioning fails!
				_ = o.DisableExecution(context.Background(), "RoleUI broker ticket provisioning failed")
				return nil, fmt.Errorf("launcher: provision RoleUI broker read ticket: %w", err)
			}
			return ipc.UserIntentResponse{
				Mode:             st.Mode,
				BrokerTicketPath: uiProv.TicketPath,
				ApprovalPID:      st.ApprovalPID,
				BrokerReady:      st.BrokerReady,
				ApprovalTier:     st.ApprovalTier,
			}, nil

		case "set_approval_tier":
			if buildflags.DisableControlledExecution {
				return nil, errors.New("launcher: controlled execution is disabled on this build")
			}
			tier, err := normalizeExecApprovalTier(req.ApprovalTier)
			if err != nil {
				return nil, err
			}
			o.tierMu.Lock()
			defer o.tierMu.Unlock()

			o.mu.Lock()
			mode := o.mode
			autoStarting := o.autoStarting
			appPID := o.approvalProc.pid()
			bc := o.brokerClient
			ready := bc != nil && mode == "controlled_exec"
			if ready {
				o.mu.Unlock()
				confirmedTier, swErr := o.setLiveBrokerTier(ctx, bc, tier)
				if swErr != nil {
					return nil, swErr
				}
				return ipc.UserIntentResponse{
					Mode:         mode,
					ApprovalPID:  appPID,
					BrokerReady:  true,
					ApprovalTier: confirmedTier,
				}, nil
			}
			if mode == "starting" || autoStarting {
				o.pendingTier = tier
				o.mu.Unlock()
				return ipc.UserIntentResponse{
					Mode:         "starting",
					ApprovalPID:  appPID,
					BrokerReady:  false,
					ApprovalTier: tier,
				}, nil
			}
			if mode == "stopping" {
				o.mu.Unlock()
				return nil, errors.New("launcher: cannot change approval tier while execution plane is stopping")
			}
			o.approvalTier = tier
			o.mu.Unlock()
			return ipc.UserIntentResponse{
				Mode:         mode,
				ApprovalPID:  appPID,
				BrokerReady:  false,
				ApprovalTier: tier,
			}, nil

		case "set_window_lock":
			if buildflags.DisableControlledExecution {
				return nil, errors.New("launcher: controlled execution is disabled on this build")
			}
			o.mu.Lock()
			mode := o.mode
			appPID := o.approvalProc.pid()
			bc := o.brokerClient
			tier := o.approvalTier
			ready := bc != nil && mode == "controlled_exec"
			o.mu.Unlock()
			if !ready {
				return nil, errors.New("launcher: controlled execution broker is not active")
			}
			if tier == "" {
				tier = string(config.ApprovalPolicyStandard)
			}
			callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			var lockResp ipc.SetWindowLockResponse
			callErr := bc.Call(callCtx, ipc.MsgSetWindowLock, ipc.SetWindowLockRequest{Enabled: req.WindowLockEnabled}, &lockResp)
			cancel()
			if callErr != nil {
				return nil, fmt.Errorf("launcher: update broker window lock: %w", callErr)
			}
			return ipc.UserIntentResponse{
				Mode:              mode,
				ApprovalPID:       appPID,
				BrokerReady:       true,
				ApprovalTier:      tier,
				WindowLockEnabled: lockResp.WindowLockEnabled,
				LockedWindowID:    lockResp.LockedWindowID,
				LockedAppLabel:    lockResp.LockedAppLabel,
			}, nil

		case "open_os_execution_settings":
			if buildflags.DisableControlledExecution {
				return nil, errors.New("launcher: controlled execution is disabled on this build")
			}
			var uri string
			switch req.Target {
			case "accessibility":
				uri = "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility"
			case "input_monitoring":
				uri = "x-apple.systempreferences:com.apple.preference.security?Privacy_ListenEvent"
			default:
				return nil, fmt.Errorf("launcher: unsupported OS execution settings target %q", req.Target)
			}
			if runtime.GOOS != "darwin" {
				return ipc.UserIntentResponse{
					Mode:   o.currentMode(),
					Detail: "open_os_execution_settings is only available on macOS",
				}, nil
			}
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := exec.CommandContext(rctx, "/usr/bin/open", uri).Run(); err != nil {
				return nil, fmt.Errorf("launcher: open OS execution settings failed: %w", err)
			}
			return ipc.UserIntentResponse{
				Mode:   o.currentMode(),
				Detail: "opened OS execution settings",
			}, nil

		case "disable_execution":
			if err := o.DisableExecution(ctx, "user switched to read-only tutor mode"); err != nil {
				// Codex P1-24: Propagate disable/cleanup failure as an IPC error instead of masking as Tutor success!
				return nil, err
			}
			return ipc.UserIntentResponse{
				Mode:        "tutor",
				BrokerReady: false,
			}, nil

		case "emergency_stop":
			o.mu.Lock()
			bc := o.brokerClient
			mode := o.mode
			appPID := o.approvalProc.pid()
			activeJob := o.activeExecJob
			o.mu.Unlock()
			// Codex P0: Send MsgEmergencyStop to dive-broker FIRST immediately without holding task/exec wait locks;
			// concurrently signal/kill any active dive-runtime task so revocation is never delayed by reaping.
			if activeJob != nil {
				go o.cancelExecJobProcess(activeJob, "emergency stop")
			}
			if bc == nil {
				return ipc.UserIntentResponse{
					Mode:        mode,
					ApprovalPID: appPID,
					BrokerReady: false,
					Detail:      "no active broker",
				}, nil
			}
			stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			var stopResp ipc.EmergencyStopResponse
			err := bc.Call(stopCtx, ipc.MsgEmergencyStop, ipc.EmergencyStopPayload{
				Reason: domain.RevokeEscTerminate,
				Detail: "UI emergency stop relayed by dive-launcher",
			}, &stopResp)
			cancel()
			if err != nil {
				return nil, fmt.Errorf("launcher: emergency stop unconfirmed: %w", err)
			}
			if stopResp.CleanupErr != "" {
				return nil, fmt.Errorf("launcher: emergency stop ledger cleanup failed: %s", stopResp.CleanupErr)
			}
			return ipc.UserIntentResponse{
				Mode:        mode,
				ApprovalPID: appPID,
				BrokerReady: true,
				Detail:      fmt.Sprintf("revoked epoch %d -> %d", stopResp.OldEpoch, stopResp.NewEpoch),
			}, nil

		case "run_exec_task":
			return o.handleRunExecTask(vp, req)

		case "steer_exec_task":
			return o.handleSteerExecTask(vp, req)

		case "exec_task_status":
			return o.handleExecTaskStatus(vp, req)

		case "cancel_exec_task":
			return o.handleCancelExecTask(vp, req)

		case "local_llm_status":
			st := o.localLLM.Status()
			return ipc.UserIntentResponse{Mode: o.currentMode(), LocalLLM: &st}, nil

		case "local_llm_download":
			st, err := o.localLLM.StartDownload(req.ModelID, req.UseMirror)
			if err != nil {
				return nil, err
			}
			return ipc.UserIntentResponse{Mode: o.currentMode(), LocalLLM: &st}, nil

		case "local_llm_cancel":
			st := o.localLLM.CancelDownload()
			return ipc.UserIntentResponse{Mode: o.currentMode(), LocalLLM: &st}, nil

		case "local_llm_start":
			st, err := o.localLLM.Start(ctx, req.ModelID, req.CustomGGUFPath, req.CustomMMProjPath, config.LocalAccelerator(req.Accelerator), req.Port, req.ContextSize)
			if err != nil {
				return nil, err
			}
			return ipc.UserIntentResponse{Mode: o.currentMode(), LocalLLM: &st}, nil

		case "local_llm_stop":
			if err := o.localLLM.Stop(ctx); err != nil {
				return nil, err
			}
			st := o.localLLM.Status()
			return ipc.UserIntentResponse{Mode: o.currentMode(), LocalLLM: &st}, nil

		case "local_stt_download":
			if o.localSTT == nil {
				return nil, errors.New("launcher: local STT manager unavailable")
			}
			st, err := o.localSTT.StartDownload(req.STTModelID)
			if err != nil {
				return nil, err
			}
			return ipc.UserIntentResponse{Mode: o.currentMode(), LocalSTT: &st}, nil

		case "local_stt_cancel_download":
			if o.localSTT == nil {
				return nil, errors.New("launcher: local STT manager unavailable")
			}
			st := o.localSTT.CancelDownload()
			return ipc.UserIntentResponse{Mode: o.currentMode(), LocalSTT: &st}, nil

		case "local_stt_start":
			if o.localSTT == nil {
				return nil, errors.New("launcher: local STT manager unavailable")
			}
			st, err := o.localSTT.Start(ctx, req.STTModelID)
			if err != nil {
				return nil, err
			}
			return ipc.UserIntentResponse{Mode: o.currentMode(), LocalSTT: &st}, nil

		case "local_stt_stop":
			if o.localSTT == nil {
				return nil, errors.New("launcher: local STT manager unavailable")
			}
			if err := o.localSTT.Stop(ctx); err != nil {
				return nil, err
			}
			st := o.localSTT.StatusPayload()
			return ipc.UserIntentResponse{Mode: o.currentMode(), LocalSTT: &st}, nil

		case "reveal_app_in_finder":
			return o.handleRevealAppInFinder(ctx)

		default:
			return nil, fmt.Errorf("launcher: unknown user intent action %q", req.Action)
		}

	case ipc.MsgCLIBridge:
		return o.handleCLIBridge(ctx, payload)

	default:
		return nil, ipc.ErrForbiddenRole
	}
}

// Close shuts down the controlled-execution plane, UI child, control server, Win32 Job Object,
// and private runtime directory cleanly (serialized under opMu — Codex P1-07).
func (o *Orchestrator) Close(ctx context.Context) error {
	o.mu.Lock()
	o.closed = true
	o.autoStarting = false
	autoCancel := o.autoStartCancel
	o.autoStartCancel = nil
	o.mu.Unlock()
	if autoCancel != nil {
		autoCancel()
	}
	// Wait for any async auto-start goroutine BEFORE acquiring opMu so EnableExecutionWithTier cannot deadlock.
	o.autoStartWG.Wait()

	o.opMu.Lock()
	defer o.opMu.Unlock()

	o.mu.Lock()
	if o.closeCompleted {
		o.mu.Unlock()
		return nil
	}
	o.closeCompleted = true
	uiMP := o.uiProc
	o.uiProc = nil
	o.mu.Unlock()

	errExec := o.disableExecutionLocked(ctx, 0, "launcher shutdown")
	o.closeCLIBridge()
	var errLocal error
	if o.localLLM != nil {
		errLocal = o.localLLM.Close(ctx)
	}
	var errSTT error
	if o.localSTT != nil {
		errSTT = o.localSTT.Close(ctx)
	}
	if uiMP != nil {
		uiMP.stopBounded(2 * time.Second)
	}
	var errSrv error
	if o.controlSrv != nil {
		errSrv = o.controlSrv.Close()
	}
	var errGuard error
	if o.guard != nil {
		errGuard = o.guard.Close()
	}
	if o.ownRuntimeDir {
		_ = os.RemoveAll(o.runtimeDir)
	}
	return errors.Join(errExec, errLocal, errSTT, errSrv, errGuard)
}

func (o *Orchestrator) brokerWindowLockStatus(ctx context.Context) (bool, string, string) {
	o.mu.Lock()
	bc := o.brokerClient
	o.mu.Unlock()
	if bc == nil {
		return false, "", ""
	}
	stCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()
	var st ipc.BrokerStatusResponse
	if err := bc.Call(stCtx, ipc.MsgBrokerStatus, nil, &st); err != nil {
		return false, "", ""
	}
	return st.WindowLockEnabled, st.LockedWindowID, st.LockedAppLabel
}

func (o *Orchestrator) currentMode() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.mode
}

const (
	maxExecTaskPromptBytes        = 64 * 1024
	maxRuntimeStdinBootstrapBytes = 128 * 1024
	maxRuntimeStdinControlBytes   = 512 * 1024
	maxExecTaskStepsLimit         = 25
	defaultExecTaskSteps          = 8
	maxRuntimeStdoutBytes         = 256 * 1024
)

func (o *Orchestrator) cancelExecJobProcess(job *activeExecJob, reason string) {
	o.mu.Lock()
	job.markCancelled()
	mp := job.mp
	if o.lastExecTask.jobID == job.jobID &&
		(o.lastExecTask.state == "running" || o.lastExecTask.state == "awaiting_approval") {
		o.lastExecTask.state = "cancelled"
		o.lastExecTask.summary = "Cancelling task"
		o.lastExecTask.detail = sanitizeLauncherText(reason, 240)
		o.lastExecTask.updatedAtUnixMs = time.Now().UTC().UnixMilli()
	}
	o.mu.Unlock()
	if mp != nil {
		mp.stopBounded(2 * time.Second)
	}
}

func (o *Orchestrator) handleRunExecTask(vp ipc.VerifiedPrincipal, req ipc.UserIntentRequest) (ipc.UserIntentResponse, error) {
	if buildflags.DisableControlledExecution {
		return ipc.UserIntentResponse{}, errors.New("launcher: controlled execution is disabled on this build")
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return ipc.UserIntentResponse{}, errors.New("launcher: execution task prompt is required")
	}
	if len(prompt) > maxExecTaskPromptBytes {
		return ipc.UserIntentResponse{}, fmt.Errorf("launcher: execution task prompt exceeds %d bytes", maxExecTaskPromptBytes)
	}
	shareMode := strings.ToLower(strings.TrimSpace(req.ShareMode))
	if shareMode == "" {
		shareMode = "follow_active"
	}
	switch shareMode {
	case "follow_active", "pinned_display", "explicit_displays":
	default:
		return ipc.UserIntentResponse{}, fmt.Errorf("launcher: invalid share_mode %q", shareMode)
	}
	var displayIDs []string
	for _, id := range req.DisplayIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			displayIDs = append(displayIDs, trimmed)
		}
	}
	if shareMode != "follow_active" && len(displayIDs) == 0 {
		return ipc.UserIntentResponse{}, errors.New("launcher: display_ids required for pinned_display/explicit_displays")
	}
	maxSteps := req.MaxSteps
	if maxSteps <= 0 {
		maxSteps = defaultExecTaskSteps
	}
	if maxSteps > maxExecTaskStepsLimit {
		maxSteps = maxExecTaskStepsLimit
	}

	suffix, err := randHex12()
	if err != nil {
		return ipc.UserIntentResponse{}, fmt.Errorf("launcher: generate task ID: %w", err)
	}
	jobID := "job-" + suffix[:12]
	taskID := "task-" + suffix[12:]
	nowMs := time.Now().UTC().UnixMilli()

	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return ipc.UserIntentResponse{}, errors.New("launcher: orchestrator closed")
	}
	if o.mode != "controlled_exec" || o.brokerClient == nil {
		o.mu.Unlock()
		return ipc.UserIntentResponse{}, errors.New("launcher: controlled_exec mode must be active before running execution tasks")
	}
	if o.activeExecJob != nil {
		o.mu.Unlock()
		return ipc.UserIntentResponse{}, errors.New("launcher: another execution task is already running")
	}
	job := &activeExecJob{
		jobID:     jobID,
		ownerID:   vp.PrincipalID,
		gen:       o.transitionGen,
		cancelCh:  make(chan struct{}),
		done:      make(chan struct{}),
		steerCh:   make(chan string, 1),
		steerStop: make(chan struct{}),
	}
	uiPID := o.uiPID
	appPID := o.approvalProc.pid()
	o.activeExecJob = job
	o.lastExecTask = execTaskSnapshot{
		taskID:          taskID,
		jobID:           jobID,
		ownerID:         vp.PrincipalID,
		state:           "running",
		stepCount:       0,
		maxSteps:        maxSteps,
		summary:         "Starting task",
		updatedAtUnixMs: nowMs,
	}
	snap := o.lastExecTask.toPayload()
	o.mu.Unlock()

	go o.runExecTaskAsync(job, taskID, prompt, shareMode, displayIDs, maxSteps, uiPID, appPID)

	return ipc.UserIntentResponse{
		Mode:        "controlled_exec",
		ApprovalPID: appPID,
		BrokerReady: true,
		ExecTask:    snap,
	}, nil
}

func (o *Orchestrator) handleSteerExecTask(vp ipc.VerifiedPrincipal, req ipc.UserIntentRequest) (ipc.UserIntentResponse, error) {
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return ipc.UserIntentResponse{}, errors.New("launcher: live execution goal is required")
	}
	if len(prompt) > maxExecTaskPromptBytes {
		return ipc.UserIntentResponse{}, fmt.Errorf("launcher: live execution goal exceeds %d bytes", maxExecTaskPromptBytes)
	}

	o.mu.Lock()
	mode := o.mode
	appPID := o.approvalProc.pid()
	ready := o.brokerClient != nil && mode == "controlled_exec"
	active := o.activeExecJob
	if active == nil {
		o.mu.Unlock()
		return ipc.UserIntentResponse{}, errors.New("launcher: no active execution task accepts a live goal update")
	}
	if active.ownerID != vp.PrincipalID {
		o.mu.Unlock()
		return ipc.UserIntentResponse{}, ipc.ErrForbiddenRole
	}
	if reqJobID := strings.TrimSpace(req.JobID); reqJobID != "" && reqJobID != active.jobID {
		o.mu.Unlock()
		return ipc.UserIntentResponse{}, errors.New("launcher: execution task job ID mismatch")
	}
	if mode != "controlled_exec" || o.lastExecTask.jobID != active.jobID ||
		o.lastExecTask.state != "running" || active.cancelFlag.Load() {
		o.mu.Unlock()
		return ipc.UserIntentResponse{}, errors.New("launcher: active task is not accepting a live goal update")
	}

	select {
	case active.steerCh <- prompt:
	default:
		select {
		case <-active.steerCh:
		default:
		}
		select {
		case active.steerCh <- prompt:
		default:
			o.mu.Unlock()
			return ipc.UserIntentResponse{}, errors.New("launcher: could not queue the latest live goal update")
		}
	}
	o.lastExecTask.detail = "Live goal update queued"
	o.lastExecTask.updatedAtUnixMs = time.Now().UTC().UnixMilli()
	snap := o.lastExecTask.toPayload()
	o.mu.Unlock()

	return ipc.UserIntentResponse{
		Mode:        mode,
		ApprovalPID: appPID,
		BrokerReady: ready,
		ExecTask:    snap,
		Detail:      "Live goal update queued",
	}, nil
}

func (o *Orchestrator) handleExecTaskStatus(vp ipc.VerifiedPrincipal, req ipc.UserIntentRequest) (ipc.UserIntentResponse, error) {
	reqJobID := strings.TrimSpace(req.JobID)
	o.mu.Lock()
	mode := o.mode
	appPID := o.approvalProc.pid()
	ready := o.brokerClient != nil && mode == "controlled_exec"
	last := o.lastExecTask
	o.mu.Unlock()

	if last.jobID == "" {
		if reqJobID != "" {
			return ipc.UserIntentResponse{}, errors.New("launcher: execution task job not found")
		}
		return ipc.UserIntentResponse{
			Mode:        mode,
			ApprovalPID: appPID,
			BrokerReady: ready,
			ExecTask:    &ipc.ExecTaskStatusPayload{State: "idle"},
		}, nil
	}
	if last.ownerID != vp.PrincipalID {
		return ipc.UserIntentResponse{}, ipc.ErrForbiddenRole
	}
	if reqJobID != "" && last.jobID != reqJobID {
		return ipc.UserIntentResponse{}, errors.New("launcher: execution task job not found")
	}
	return ipc.UserIntentResponse{
		Mode:        mode,
		ApprovalPID: appPID,
		BrokerReady: ready,
		ExecTask:    last.toPayload(),
	}, nil
}

func (o *Orchestrator) handleCancelExecTask(vp ipc.VerifiedPrincipal, req ipc.UserIntentRequest) (ipc.UserIntentResponse, error) {
	reqJobID := strings.TrimSpace(req.JobID)
	o.mu.Lock()
	mode := o.mode
	appPID := o.approvalProc.pid()
	ready := o.brokerClient != nil && mode == "controlled_exec"
	active := o.activeExecJob
	last := o.lastExecTask
	if active == nil {
		o.mu.Unlock()
		if last.jobID == "" {
			if reqJobID != "" {
				return ipc.UserIntentResponse{}, errors.New("launcher: execution task job not found")
			}
			return ipc.UserIntentResponse{
				Mode:        mode,
				ApprovalPID: appPID,
				BrokerReady: ready,
				ExecTask:    &ipc.ExecTaskStatusPayload{State: "idle"},
			}, nil
		}
		if last.ownerID != vp.PrincipalID {
			return ipc.UserIntentResponse{}, ipc.ErrForbiddenRole
		}
		if reqJobID != "" && last.jobID != reqJobID {
			return ipc.UserIntentResponse{}, errors.New("launcher: execution task job not found")
		}
		return ipc.UserIntentResponse{
			Mode:        mode,
			ApprovalPID: appPID,
			BrokerReady: ready,
			ExecTask:    last.toPayload(),
		}, nil
	}
	if active.ownerID != vp.PrincipalID {
		o.mu.Unlock()
		return ipc.UserIntentResponse{}, ipc.ErrForbiddenRole
	}
	if reqJobID != "" && reqJobID != active.jobID {
		o.mu.Unlock()
		return ipc.UserIntentResponse{}, errors.New("launcher: execution task job ID mismatch")
	}
	active.markCancelled()
	mp := active.mp
	if o.lastExecTask.jobID == active.jobID {
		o.lastExecTask.state = "cancelled"
		o.lastExecTask.summary = "Cancelling task"
		o.lastExecTask.updatedAtUnixMs = time.Now().UTC().UnixMilli()
	}
	o.mu.Unlock()

	// Cancel ONLY the launcher-spawned dive-runtime process; never revoke unrelated MCP leases.
	if mp != nil {
		mp.stopBounded(2 * time.Second)
	}
	timer := time.NewTimer(2500 * time.Millisecond)
	select {
	case <-active.done:
	case <-timer.C:
	}
	timer.Stop()

	o.mu.Lock()
	resSnap := o.lastExecTask
	mode = o.mode
	appPID = o.approvalProc.pid()
	ready = o.brokerClient != nil && mode == "controlled_exec"
	o.mu.Unlock()
	return ipc.UserIntentResponse{
		Mode:        mode,
		ApprovalPID: appPID,
		BrokerReady: ready,
		ExecTask:    resSnap.toPayload(),
	}, nil
}

func (o *Orchestrator) forwardExecTaskSteering(job *activeExecJob, stdin io.Writer) {
	for {
		select {
		case <-job.steerStop:
			return
		case prompt := <-job.steerCh:
			payload := struct {
				Action string `json:"action"`
				Prompt string `json:"prompt"`
			}{Action: "steer", Prompt: prompt}
			raw, err := json.Marshal(payload)
			if err != nil {
				o.logger.Warn("launcher: encode live goal update failed", "job_id", job.jobID, "err", err)
				continue
			}
			raw = append(raw, '\n')
			if len(raw) > maxRuntimeStdinControlBytes {
				clear(raw)
				o.logger.Warn("launcher: live goal update exceeded runtime control limit", "job_id", job.jobID)
				continue
			}
			written, err := stdin.Write(raw)
			clear(raw)
			if err != nil || written != len(raw) {
				o.logger.Warn("launcher: forward live goal update failed", "job_id", job.jobID, "err", errors.Join(err, io.ErrShortWrite))
				return
			}
			o.logger.Info("launcher: forwarded live goal update", "job_id", job.jobID, "prompt_bytes", len(prompt))
		}
	}
}

func (o *Orchestrator) runExecTaskAsync(
	job *activeExecJob,
	taskID, prompt, shareMode string,
	displayIDs []string,
	maxSteps, uiPID, appPID int,
) {
	var unconsumedTicket string
	defer func() {
		if unconsumedTicket != "" {
			_ = os.Remove(unconsumedTicket)
		}
		o.mu.Lock()
		if o.activeExecJob == job {
			o.activeExecJob = nil
		}
		o.mu.Unlock()
		job.markDone()
	}()

	finishJob := func(state, summary, detail string) {
		o.mu.Lock()
		if o.lastExecTask.jobID == job.jobID {
			o.lastExecTask.state = state
			if summary != "" {
				o.lastExecTask.summary = sanitizeLauncherText(summary, 240)
			}
			o.lastExecTask.detail = sanitizeLauncherText(detail, 512)
			o.lastExecTask.updatedAtUnixMs = time.Now().UTC().UnixMilli()
		}
		o.mu.Unlock()
	}

	isStaleOrCancelled := func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		return job.cancelFlag.Load() || o.closed || o.mode != "controlled_exec" || o.transitionGen != job.gen
	}

	if isStaleOrCancelled() {
		finishJob("cancelled", "Task cancelled", "")
		return
	}

	bins, err := DiscoverSiblingBinaries(o.bins.Dir)
	if err != nil {
		finishJob("failed", "Sibling binary verification failed", err.Error())
		return
	}

	o.mu.Lock()
	customConfigPath := strings.TrimSpace(o.configPath)
	o.mu.Unlock()

	args := []string{
		"-stdin-bootstrap",
		"-classic-task-id", taskID,
		"-classic-share-mode", shareMode,
		"-classic-max-steps", strconv.Itoa(maxSteps),
	}
	if customConfigPath != "" {
		args = append(args, "-config", customConfigPath)
	}
	if len(displayIDs) > 0 {
		args = append(args, "-classic-display-ids", strings.Join(displayIDs, ","))
	}
	if exclCSV := formatExcludePIDsArg(os.Getpid(), uiPID, appPID); exclCSV != "" {
		args = append(args, "-classic-exclude-pids", exclCSV)
	}

	// Reset broker session web taint on every fresh human-initiated task (UI / voice bar),
	// preserving windowLock and never exposing taint reset to RoleMCP.
	if isStaleOrCancelled() {
		finishJob("cancelled", "Task cancelled", "")
		return
	}
	o.mu.Lock()
	bc := o.brokerClient
	o.mu.Unlock()
	if bc != nil {
		resetCtx, resetCancel := context.WithTimeout(context.Background(), 2*time.Second)
		if rErr := bc.Call(resetCtx, ipc.MsgResetSessionTaint, map[string]any{}, nil); rErr != nil {
			o.logger.Warn("launcher: reset broker session taint before human task failed", "task_id", taskID, "err", rErr)
		}
		resetCancel()
	}
	if isStaleOrCancelled() {
		finishJob("cancelled", "Task cancelled", "")
		return
	}

	cmd := exec.Command(bins.Runtime, args...)
	cmd.Env = replaceOrAppendEnv(os.Environ(), config.LocalLLMTokenFileEnv, o.localLLM.TokenFilePath())
	configureBackgroundCmd(cmd)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		finishJob("failed", "Failed to create runtime stdin pipe", err.Error())
		return
	}
	defer func() { _ = stdinPipe.Close() }()
	stdoutPR, stdoutPW, err := os.Pipe()
	if err != nil {
		_ = stdinPipe.Close()
		finishJob("failed", "Failed to create runtime stdout pipe", err.Error())
		return
	}
	stderrPR, stderrPW, err := os.Pipe()
	if err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPR.Close()
		_ = stdoutPW.Close()
		finishJob("failed", "Failed to create runtime stderr pipe", err.Error())
		return
	}
	cmd.Stdout = stdoutPW
	cmd.Stderr = stderrPW

	if isStaleOrCancelled() {
		_ = stdinPipe.Close()
		_ = stdoutPR.Close()
		_ = stdoutPW.Close()
		_ = stderrPR.Close()
		_ = stderrPW.Close()
		finishJob("cancelled", "Task cancelled", "")
		return
	}

	mp, err := startManaged(cmd)
	_ = stdoutPW.Close()
	_ = stderrPW.Close()
	if err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPR.Close()
		_ = stderrPR.Close()
		finishJob("failed", "Failed to start dive-runtime", err.Error())
		return
	}
	defer func() {
		_ = stdoutPR.Close()
		_ = stderrPR.Close()
	}()

	o.mu.Lock()
	job.mp = mp
	stale := job.cancelFlag.Load() || o.closed || o.mode != "controlled_exec" || o.transitionGen != job.gen
	o.mu.Unlock()
	if stale {
		_ = stdinPipe.Close()
		mp.stopBounded(2 * time.Second)
		finishJob("cancelled", "Task cancelled", "")
		return
	}

	if err := o.guard.Attach(mp.pid()); err != nil {
		_ = stdinPipe.Close()
		mp.stopBounded(2 * time.Second)
		finishJob("failed", "Failed to attach dive-runtime to process guard", err.Error())
		return
	}

	provCtx, provCancel := context.WithTimeout(context.Background(), 5*time.Second)
	prov, err := o.provisionBrokerPeer(provCtx, domain.RoleRuntime, mp.pid(), bins.Runtime)
	provCancel()
	if err != nil {
		_ = stdinPipe.Close()
		mp.stopBounded(2 * time.Second)
		finishJob("failed", "Failed to provision runtime ticket", err.Error())
		return
	}
	unconsumedTicket = prov.TicketPath

	// Recheck generation/cancellation strictly BEFORE writing stdin bootstrap JSON.
	if isStaleOrCancelled() {
		_ = stdinPipe.Close()
		mp.stopBounded(2 * time.Second)
		finishJob("cancelled", "Task cancelled", "")
		return
	}

	bootPayload := struct {
		TicketPath string `json:"ticket_path"`
		Prompt     string `json:"prompt"`
	}{
		TicketPath: prov.TicketPath,
		Prompt:     prompt,
	}
	rawBoot, err := json.Marshal(bootPayload)
	bootPayload.Prompt = ""
	if err != nil {
		_ = stdinPipe.Close()
		mp.stopBounded(2 * time.Second)
		finishJob("failed", "Failed to encode runtime bootstrap", err.Error())
		return
	}
	rawBoot = append(rawBoot, '\n')
	if len(rawBoot) > maxRuntimeStdinBootstrapBytes {
		clear(rawBoot)
		mp.stopBounded(2 * time.Second)
		finishJob("failed", "Runtime bootstrap payload exceeds size limit", "")
		return
	}
	written, wErr := stdinPipe.Write(rawBoot)
	clear(rawBoot)
	if wErr != nil || written != len(rawBoot) {
		mp.stopBounded(2 * time.Second)
		finishJob("failed", "Failed to send runtime bootstrap", errors.Join(wErr, io.ErrShortWrite).Error())
		return
	}
	go o.forwardExecTaskSteering(job, stdinPipe)

	// Drain stderr (DIVE_PROGRESS: JSON lines) and bounded stdout (RunResult JSON) concurrently.
	// Using os.Pipe() with parent write ends closed prevents cmd.Wait() from truncating output.
	var drainWG sync.WaitGroup
	var drainMu sync.Mutex
	var stdoutBytes []byte
	var stdoutTruncated bool
	var stderrTail string

	drainWG.Add(2)
	go func() {
		defer drainWG.Done()
		b, _ := io.ReadAll(io.LimitReader(stdoutPR, maxRuntimeStdoutBytes))
		truncated := false
		if len(b) == maxRuntimeStdoutBytes {
			n, _ := io.Copy(io.Discard, stdoutPR)
			truncated = n > 0
		}
		drainMu.Lock()
		stdoutBytes = b
		stdoutTruncated = truncated
		drainMu.Unlock()
	}()
	go func() {
		defer drainWG.Done()
		scanner := bufio.NewScanner(stderrPR)
		scanner.Buffer(make([]byte, 0, 8*1024), 64*1024)
		var lastLines []string
		const prefix = "DIVE_PROGRESS:"
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, prefix) {
				var p struct {
					Stage            string `json:"stage"`
					Step             int    `json:"step"`
					Detail           string `json:"detail"`
					CostNanoUSD      int64  `json:"cost_nano_usd"`
					CostTokens       int64  `json:"cost_tokens"`
					CostPricedReqs   int64  `json:"cost_priced_reqs"`
					CostUnpricedReqs int64  `json:"cost_unpriced_reqs"`
				}
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, prefix)), &p); err == nil {
					nextState := ""
					switch p.Stage {
					case "awaiting_approval":
						nextState = "awaiting_approval"
					case "planning", "executing":
						nextState = "running"
					}
					hasCost := p.CostNanoUSD > 0 || p.CostTokens > 0 || p.CostPricedReqs > 0 || p.CostUnpricedReqs > 0
					if nextState != "" || hasCost {
						o.mu.Lock()
						if !job.cancelFlag.Load() && o.lastExecTask.jobID == job.jobID &&
							(o.lastExecTask.state == "running" || o.lastExecTask.state == "awaiting_approval") {
							if nextState != "" {
								o.lastExecTask.state = nextState
							}
							if p.Step > o.lastExecTask.stepCount {
								o.lastExecTask.stepCount = p.Step
							}
							if d := sanitizeLauncherText(p.Detail, 240); d != "" {
								o.lastExecTask.detail = d
							}
							if p.CostNanoUSD > o.lastExecTask.costNanoUSD {
								o.lastExecTask.costNanoUSD = p.CostNanoUSD
							}
							if p.CostTokens > o.lastExecTask.costTokens {
								o.lastExecTask.costTokens = p.CostTokens
							}
							if p.CostPricedReqs > o.lastExecTask.costPricedReqs {
								o.lastExecTask.costPricedReqs = p.CostPricedReqs
							}
							if p.CostUnpricedReqs > o.lastExecTask.costUnpricedReqs {
								o.lastExecTask.costUnpricedReqs = p.CostUnpricedReqs
							}
							o.lastExecTask.updatedAtUnixMs = time.Now().UTC().UnixMilli()
						}
						o.mu.Unlock()
					}
				}
				continue
			}
			sanitized := sanitizeLauncherText(line, 240)
			if sanitized != "" {
				lastLines = append(lastLines, sanitized)
				if len(lastLines) > 4 {
					lastLines = lastLines[len(lastLines)-4:]
				}
			}
		}
		tail := strings.Join(lastLines, " | ")
		drainMu.Lock()
		stderrTail = tail
		drainMu.Unlock()
	}()

	waitErr := <-mp.done
	drainDone := make(chan struct{})
	go func() {
		drainWG.Wait()
		close(drainDone)
	}()
	// Bound post-exit pipe draining so an orphaned grandchild inheriting stdout/stderr
	// can never wedge activeExecJob cleanup.
	drainTimer := time.NewTimer(1 * time.Second)
	select {
	case <-drainDone:
	case <-drainTimer.C:
	}
	drainTimer.Stop()

	drainMu.Lock()
	finalStdout := stdoutBytes
	finalStdoutTruncated := stdoutTruncated
	finalStderrTail := stderrTail
	drainMu.Unlock()

	if job.cancelFlag.Load() {
		finishJob("cancelled", "Task cancelled", "")
		return
	}

	if finalStdoutTruncated {
		detail := "runtime stdout exceeded 256 KiB limit"
		if finalStderrTail != "" {
			detail = detail + " | " + finalStderrTail
		}
		finishJob("failed", "Runtime output truncated", detail)
		return
	}

	var rtResult struct {
		TaskID           string `json:"TaskID"`
		Status           string `json:"Status"`
		StepsRun         int    `json:"StepsRun"`
		Summary          string `json:"Summary"`
		ClarifyQuestion  string `json:"ClarifyQuestion"`
		Detail           string `json:"Detail"`
		CostNanoUSD      int64  `json:"cost_nano_usd"`
		CostTokens       int64  `json:"cost_tokens"`
		CostPricedReqs   int64  `json:"cost_priced_reqs"`
		CostUnpricedReqs int64  `json:"cost_unpriced_reqs"`
	}
	if len(finalStdout) > 0 && json.Unmarshal(finalStdout, &rtResult) == nil && rtResult.Status != "" {
		o.mu.Lock()
		if o.lastExecTask.jobID == job.jobID {
			if rtResult.StepsRun > o.lastExecTask.stepCount {
				o.lastExecTask.stepCount = rtResult.StepsRun
			}
			if rtResult.ClarifyQuestion != "" {
				o.lastExecTask.clarifyQuestion = sanitizeLauncherText(rtResult.ClarifyQuestion, 240)
			}
			if rtResult.CostNanoUSD > o.lastExecTask.costNanoUSD {
				o.lastExecTask.costNanoUSD = rtResult.CostNanoUSD
			}
			if rtResult.CostTokens > o.lastExecTask.costTokens {
				o.lastExecTask.costTokens = rtResult.CostTokens
			}
			if rtResult.CostPricedReqs > o.lastExecTask.costPricedReqs {
				o.lastExecTask.costPricedReqs = rtResult.CostPricedReqs
			}
			if rtResult.CostUnpricedReqs > o.lastExecTask.costUnpricedReqs {
				o.lastExecTask.costUnpricedReqs = rtResult.CostUnpricedReqs
			}
		}
		o.mu.Unlock()

		state := "paused"
		switch rtResult.Status {
		case "completed":
			state = "completed"
		case "failed":
			state = "failed"
		}
		summary := rtResult.Summary
		detail := rtResult.Detail
		if rtResult.ClarifyQuestion != "" {
			if summary == "" {
				summary = rtResult.ClarifyQuestion
			}
			if detail == "" || detail == "planner requested user clarification before acting" {
				detail = rtResult.ClarifyQuestion
			}
		}
		if summary == "" {
			summary = "Task " + state
		}
		if detail == "" && finalStderrTail != "" && state == "failed" {
			detail = finalStderrTail
		}
		finishJob(state, summary, detail)
		return
	}

	if waitErr != nil {
		detail := finalStderrTail
		if detail == "" {
			detail = waitErr.Error()
		}
		finishJob("failed", "Runtime task exited with error", detail)
		return
	}
	finishJob("paused", "Task ended", finalStderrTail)
}

func resolveAppRevealPath(exePath string) string {
	clean := filepath.Clean(strings.TrimSpace(exePath))
	if clean == "" || clean == "." {
		return ""
	}
	cur := clean
	for {
		if strings.HasSuffix(strings.ToLower(filepath.Base(cur)), ".app") {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		cur = parent
	}
}

func (o *Orchestrator) handleRevealAppInFinder(ctx context.Context) (ipc.UserIntentResponse, error) {
	if runtime.GOOS != "darwin" {
		return ipc.UserIntentResponse{
			Mode:   o.currentMode(),
			Detail: "reveal_app_in_finder is only available on macOS",
		}, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return ipc.UserIntentResponse{}, fmt.Errorf("launcher: resolve executable for reveal: %w", err)
	}
	if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil && resolved != "" {
		exe = resolved
	}
	target := resolveAppRevealPath(exe)
	if target == "" {
		return ipc.UserIntentResponse{}, errors.New("launcher: empty executable reveal path")
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := exec.CommandContext(rctx, "/usr/bin/open", "-R", target).Run(); err != nil {
		return ipc.UserIntentResponse{}, fmt.Errorf("launcher: reveal app in Finder failed: %w", err)
	}
	return ipc.UserIntentResponse{
		Mode:   o.currentMode(),
		Detail: "revealed in Finder",
	}, nil
}

// MCPConfigJSON returns a ready-to-paste Claude Desktop / Cursor MCP client config snippet
// WITHOUT silently attaching --accept-execution-consent (Codex P0-01: user must explicitly opt in
// after reviewing controlled execution permissions!).
func MCPConfigJSON(launcherExe string) (string, error) {
	return MCPConfigForHost(launcherExe, "default")
}

// MCPConfigForHost returns a zero-secret, ready-to-copy MCP configuration snippet for the requested
// host ("default"/"claude"/"cursor", "antigravity"/"agy", "codex", "opencode", or "all").
// None of the emitted snippets silently inject --accept-execution-consent.
func MCPConfigForHost(launcherExe, host string) (string, error) {
	if strings.TrimSpace(launcherExe) == "" {
		exe, err := os.Executable()
		if err != nil {
			launcherExe = "dive-launcher"
		} else {
			launcherExe = exe
		}
	}
	const consentNote = "Add \"--accept-execution-consent\" to args ONLY after reviewing controlled execution & OS approval requirements."
	mcpServersCfg := func() map[string]any {
		return map[string]any{
			"mcpServers": map[string]any{
				"divemakeup": map[string]any{
					"command": launcherExe,
					"args":    []string{"--mcp-stdio"},
				},
			},
		}
	}
	opencodeCfg := func() map[string]any {
		return map[string]any{
			"mcp": map[string]any{
				"divemakeup": map[string]any{
					"type":    "local",
					"command": []string{launcherExe, "--mcp-stdio"},
				},
			},
		}
	}
	codexTOML := func() string {
		return fmt.Sprintf(
			"# %s\n[mcp_servers.divemakeup]\ncommand = %s\nargs = [\"--mcp-stdio\"]\n",
			consentNote,
			strconv.Quote(launcherExe),
		)
	}

	switch strings.ToLower(strings.TrimSpace(host)) {
	case "", "default", "claude", "claude_desktop", "claude-desktop", "cursor", "antigravity", "agy":
		raw, err := json.MarshalIndent(mcpServersCfg(), "", "  ")
		if err != nil {
			return "", err
		}
		return string(raw) + "\n", nil
	case "codex":
		return codexTOML(), nil
	case "opencode":
		raw, err := json.MarshalIndent(opencodeCfg(), "", "  ")
		if err != nil {
			return "", err
		}
		return string(raw) + "\n", nil
	case "all":
		bundle := map[string]any{
			"antigravity":    mcpServersCfg(),
			"claude_desktop": mcpServersCfg(),
			"cursor":         mcpServersCfg(),
			"codex_toml":     codexTOML(),
			"opencode":       opencodeCfg(),
		}
		raw, err := json.MarshalIndent(bundle, "", "  ")
		if err != nil {
			return "", err
		}
		return string(raw) + "\n", nil
	default:
		return "", fmt.Errorf("launcher: unsupported --mcp-host %q (allowed: default, antigravity, agy, claude, cursor, codex, opencode, all)", host)
	}
}
