package ui

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/web-casa/divemakeup/internal/config"
	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/dsl"
	"github.com/web-casa/divemakeup/internal/engine/tutor"
)

const (
	targetMoveClearThresholdDIP = 6.0
	ghostLocalReuseMaxDistDIP   = 600.0
	ghostLocalOffsetDIP         = 28.0
	ghostGlideDuration          = 260 * time.Millisecond
	ghostRippleDuration         = 450 * time.Millisecond
	ghostPillHoldDuration       = 4 * time.Second
	ghostPillFadeDuration       = 350 * time.Millisecond
	execPulseDuration           = 450 * time.Millisecond
	fluidGlideDuration          = 155 * time.Millisecond
	fluidGlideMinDistDIP        = 28.0
	thinkingSpinDegPerSec       = 220.0
	completedFadeDuration       = 350 * time.Millisecond
	deniedHoldDuration          = 800 * time.Millisecond
	deniedFadeDuration          = 250 * time.Millisecond
	overlayAnimTickInterval     = 16 * time.Millisecond
	ghostMaxLabelRunes          = 28
)

var (
	// ErrOverlayDisplayNotBound reports an annotation targeted at an unbound display ID.
	ErrOverlayDisplayNotBound = errors.New("overlay manager: display is not bound")

	// ErrStaleGeometryRevision reports an apply or update carrying an outdated display or target revision.
	ErrStaleGeometryRevision = errors.New("overlay manager: stale display or target geometry revision")
)

// Compile-time checks verifying OverlayManager implements both tutor.OverlaySink and tutor.RevisionSource.
var (
	_ tutor.OverlaySink    = (*OverlayManager)(nil)
	_ tutor.RevisionSource = (*OverlayManager)(nil)
)

type displayBinding struct {
	geom  tutor.OverlayGeometry
	store *OverlayStore
}

// OverlayManager coordinates per-display OverlayStore instances and one authoritative monotonic
// display/target geometry revision. All commits and invalidations run atomically under strict acyclic
// lock order (OverlayManager.mu -> animMu / OverlayStore.mu), while subscriber notifications and
// animation WaitGroup waits ALWAYS run lock-free (Codex P1-10, P1-11, P1-12).
type OverlayManager struct {
	mu               sync.RWMutex
	epoch            uint64
	execEpoch        uint64
	execEventToken   uint64
	displayRevision  uint64
	targetRevision   uint64
	enableMarker     bool
	sharingActive    bool
	authorizedIDs    map[string]struct{}
	reduceMotion     bool
	actionMotionMode config.ActionMotionMode
	revealDetails    bool
	lastAnnouncement string
	bindings         map[string]*displayBinding
	lastTargetByDisp map[string]domain.Point
	lastExecPos      domain.Point
	lastExecDispID   string
	hasLastExecPos   bool
	onBatchApplied   func(displayID string, inset domain.Point, cmds []dsl.AnnotationCommand)

	animMu     sync.Mutex
	animCancel context.CancelFunc
	animGen    uint64
	animWG     sync.WaitGroup
	closed     bool
}

// SetOnBatchApplied registers an optional visual notification hook invoked lock-free after
// ApplyBatch commits annotations on a display (e.g. LiveBar visual anti-occlusion dodge; v0.5.3).
func (m *OverlayManager) SetOnBatchApplied(fn func(displayID string, inset domain.Point, cmds []dsl.AnnotationCommand)) {
	m.mu.Lock()
	m.onBatchApplied = fn
	m.mu.Unlock()
}

func (m *OverlayManager) isDisplaySharingLocked(displayID string) bool {
	if !m.sharingActive {
		return false
	}
	if len(m.authorizedIDs) == 0 {
		return true
	}
	_, ok := m.authorizedIDs[displayID]
	return ok
}

// NewOverlayManager creates an OverlayManager initialized to initialEpoch (minimum 1).
func NewOverlayManager(initialEpoch uint64, enableMarker bool) *OverlayManager {
	if initialEpoch == 0 {
		initialEpoch = 1
	}
	return &OverlayManager{
		epoch:            initialEpoch,
		displayRevision:  1,
		targetRevision:   1,
		enableMarker:     enableMarker,
		bindings:         make(map[string]*displayBinding),
		lastTargetByDisp: make(map[string]domain.Point),
	}
}

// Close cancels any active ghost-cursor or execution-feedback animation goroutine and waits for
// it to exit so zero goroutines or timers leak.
func (m *OverlayManager) Close() {
	m.mu.Lock()
	m.resetLastExecPosLocked()
	m.mu.Unlock()

	m.animMu.Lock()
	m.closed = true
	m.animGen++
	cancel := m.animCancel
	m.animCancel = nil
	m.animMu.Unlock()

	if cancel != nil {
		cancel()
	}
	m.animWG.Wait()
}

func (m *OverlayManager) resetLastExecPosLocked() {
	m.lastExecPos = domain.Point{}
	m.lastExecDispID = ""
	m.hasLastExecPos = false
}

func (m *OverlayManager) cancelAnimLocked() {
	m.animMu.Lock()
	m.animGen++
	cancel := m.animCancel
	m.animCancel = nil
	m.animMu.Unlock()

	if cancel != nil {
		cancel()
	}
}

func (m *OverlayManager) startAnimLocked() (ctx context.Context, cancel context.CancelFunc, gen uint64, ok bool) {
	m.animMu.Lock()
	if m.closed {
		m.animMu.Unlock()
		return nil, nil, 0, false
	}
	prev := m.animCancel
	m.animGen++
	gen = m.animGen
	ctx, cancel = context.WithCancel(context.Background())
	m.animCancel = cancel
	m.animWG.Add(1)
	m.animMu.Unlock()

	if prev != nil {
		prev()
	}
	return ctx, cancel, gen, true
}

func (m *OverlayManager) spawnAnim(cancel context.CancelFunc, fn func()) {
	go func() {
		defer m.animWG.Done()
		defer cancel()
		fn()
	}()
}

func (m *OverlayManager) applyGhostFrame(gen, epoch, targetRev uint64, displayID string, gc *GhostCursorVisual, ripples []ClickRippleVisual) bool {
	m.mu.Lock()
	if m.epoch != epoch || m.targetRevision != targetRev {
		m.mu.Unlock()
		return false
	}
	m.animMu.Lock()
	active := !m.closed && m.animGen == gen
	m.animMu.Unlock()
	if !active {
		m.mu.Unlock()
		return false
	}
	b, ok := m.bindings[displayID]
	if !ok {
		m.mu.Unlock()
		return false
	}
	st := b.store
	st.setGhostCursorAndRipplesQuiet(gc, ripples)
	m.mu.Unlock()
	st.notifySubscribers()
	return true
}

func (m *OverlayManager) applyExecFrame(gen, execEpoch, execToken uint64, displayID string, fb *ActionFeedbackVisual) bool {
	m.mu.Lock()
	if m.execEpoch != execEpoch || m.execEventToken != execToken {
		m.mu.Unlock()
		return false
	}
	m.animMu.Lock()
	active := !m.closed && m.animGen == gen
	m.animMu.Unlock()
	if !active {
		m.mu.Unlock()
		return false
	}
	b, ok := m.bindings[displayID]
	if !ok {
		m.mu.Unlock()
		return false
	}
	st := b.store
	changed := st.setActionFeedbackQuiet(fb)
	m.mu.Unlock()
	if changed {
		st.notifySubscribers()
	}
	return true
}

// BindDisplay registers or updates one display's overlay surface and returns its OverlayStore.
// Rejects explicitly stale geometry revisions; whenever geometry changes, advances the unified
// displayRevision across ALL bound displays and atomically clears stale annotations before unlocking.
func (m *OverlayManager) BindDisplay(displayID string, logicalSize domain.Size, overlayInset domain.Point, geometryRevision uint64) (*OverlayStore, error) {
	id := strings.TrimSpace(displayID)
	if id == "" {
		return nil, errors.New("overlay manager: displayID is required")
	}
	if !logicalSize.Valid() || !overlayInset.Valid() {
		return nil, errors.New("overlay manager: invalid display logical size or overlay inset")
	}

	m.mu.Lock()
	if geometryRevision != 0 && geometryRevision < m.displayRevision {
		m.mu.Unlock()
		return nil, ErrStaleGeometryRevision
	}

	var toNotify []*OverlayStore
	var retStore *OverlayStore

	if existing, ok := m.bindings[id]; ok {
		changed := existing.geom.LogicalSize != logicalSize || existing.geom.OverlayInset != overlayInset
		if changed {
			if geometryRevision > m.displayRevision {
				m.displayRevision = geometryRevision
			} else {
				m.displayRevision++
			}
		} else if geometryRevision > m.displayRevision {
			m.displayRevision = geometryRevision
		}
		existing.geom.LogicalSize = logicalSize
		existing.geom.OverlayInset = overlayInset
		for _, b := range m.bindings {
			b.geom.GeometryRevision = m.displayRevision
		}
		if changed {
			m.execEventToken++
			m.resetLastExecPosLocked()
			m.cancelAnimLocked()
			clear(m.lastTargetByDisp)
			toNotify = m.clearAllStoresQuietLocked(m.epoch)
		}
		retStore = existing.store
	} else {
		if geometryRevision > m.displayRevision {
			m.displayRevision = geometryRevision
		} else if len(m.bindings) > 0 {
			// Adding a new display changes topology revision consistently across all displays.
			m.displayRevision++
		}
		store := NewOverlayStore(m.epoch, m.enableMarker)
		if m.reduceMotion {
			store.SetReduceMotion(true)
		}
		if m.actionMotionMode != "" {
			store.setActionMotionModeQuiet(m.actionMotionMode)
		}
		if m.isDisplaySharingLocked(id) {
			store.SetSharingActive(true)
		}
		m.bindings[id] = &displayBinding{
			geom: tutor.OverlayGeometry{
				DisplayID:        id,
				LogicalSize:      logicalSize,
				OverlayInset:     overlayInset,
				GeometryRevision: m.displayRevision,
			},
			store: store,
		}
		for _, b := range m.bindings {
			b.geom.GeometryRevision = m.displayRevision
		}
		retStore = store
	}
	m.mu.Unlock()

	for _, st := range toNotify {
		st.notifySubscribers()
	}
	return retStore, nil
}

// UpdateDisplays reconciles the live display list against currently bound overlays.
// Rejects explicitly stale incoming GeometryRevision values. If any display was added, removed,
// resized, or shifted its WorkArea inset, DisplayRevision increments monotonically and all stores
// are cleared atomically BEFORE releasing locks (notifying subscribers outside locks).
func (m *OverlayManager) UpdateDisplays(displays []tutor.OverlayGeometry, newEpoch uint64) uint64 {
	m.mu.Lock()
	incoming := make(map[string]tutor.OverlayGeometry, len(displays))
	maxIncomingRev := uint64(0)
	for _, d := range displays {
		id := strings.TrimSpace(d.DisplayID)
		if id == "" || !d.LogicalSize.Valid() || !d.OverlayInset.Valid() {
			continue
		}
		if d.GeometryRevision != 0 && d.GeometryRevision < m.displayRevision {
			// Reject stale topology update without mutating live revision or stores (Codex P1-12).
			rev := m.displayRevision
			m.mu.Unlock()
			return rev
		}
		if d.GeometryRevision > maxIncomingRev {
			maxIncomingRev = d.GeometryRevision
		}
		d.DisplayID = id
		incoming[id] = d
	}

	epochAdvanced := newEpoch > m.epoch
	if epochAdvanced {
		m.epoch = newEpoch
	}
	curEpoch := m.epoch

	changed := len(incoming) != len(m.bindings)
	if !changed {
		for id, cur := range m.bindings {
			next, ok := incoming[id]
			if !ok || cur.geom.LogicalSize != next.LogicalSize || cur.geom.OverlayInset != next.OverlayInset {
				changed = true
				break
			}
		}
	}

	if changed {
		if maxIncomingRev > m.displayRevision {
			m.displayRevision = maxIncomingRev
		} else {
			m.displayRevision++
		}
	} else if maxIncomingRev > m.displayRevision {
		m.displayRevision = maxIncomingRev
	}
	rev := m.displayRevision

	var toNotify []*OverlayStore
	// Remove vanished displays and clear their stores atomically before unlocking.
	for id, cur := range m.bindings {
		if _, keep := incoming[id]; !keep {
			if cur.store.clearForEpochQuiet(curEpoch) {
				toNotify = append(toNotify, cur.store)
			}
			delete(m.bindings, id)
		}
	}

	// Upsert remaining/new displays with unified authoritative revision.
	for id, next := range incoming {
		next.GeometryRevision = rev
		if existing, ok := m.bindings[id]; ok {
			existing.geom = next
		} else {
			store := NewOverlayStore(curEpoch, m.enableMarker)
			if m.reduceMotion {
				store.SetReduceMotion(true)
			}
			if m.actionMotionMode != "" {
				store.setActionMotionModeQuiet(m.actionMotionMode)
			}
			if m.isDisplaySharingLocked(id) {
				store.SetSharingActive(true)
			}
			m.bindings[id] = &displayBinding{
				geom:  next,
				store: store,
			}
		}
	}

	if changed || epochAdvanced {
		m.execEventToken++
		m.resetLastExecPosLocked()
		m.cancelAnimLocked()
		clear(m.lastTargetByDisp)
		toNotify = append(toNotify, m.clearAllStoresQuietLocked(curEpoch)...)
	}
	m.mu.Unlock()

	for _, st := range toNotify {
		st.notifySubscribers()
	}
	return rev
}

// SetTargetRevision advances the active target window revision monotonically and immediately
// clears already-rendered annotations so stale target highlights vanish atomically (Codex P1-11).
func (m *OverlayManager) SetTargetRevision(rev uint64) {
	m.mu.Lock()
	var toNotify []*OverlayStore
	if rev > m.targetRevision {
		m.execEventToken++
		m.resetLastExecPosLocked()
		m.cancelAnimLocked()
		clear(m.lastTargetByDisp)
		m.targetRevision = rev
		toNotify = m.clearAllStoresQuietLocked(m.epoch)
	}
	m.mu.Unlock()

	for _, st := range toNotify {
		st.notifySubscribers()
	}
}

// CurrentRevisions implements tutor.RevisionSource.
func (m *OverlayManager) CurrentRevisions() (displayRev, targetRev uint64) {
	m.mu.RLock()
	displayRev = m.displayRevision
	targetRev = m.targetRevision
	m.mu.RUnlock()
	return displayRev, targetRev
}

// DisplayOverlayGeometry implements tutor.OverlaySink.
func (m *OverlayManager) DisplayOverlayGeometry(displayID string) (tutor.OverlayGeometry, bool) {
	m.mu.RLock()
	b, ok := m.bindings[displayID]
	var geom tutor.OverlayGeometry
	if ok {
		geom = b.geom
	}
	m.mu.RUnlock()
	return geom, ok
}

// ApplyBatch implements tutor.OverlaySink with full transactional atomicity across displays
// and atomic revision fencing under (epoch, expectedDisplayRev, expectedTargetRev) (Codex P1-10, P1-11).
func (m *OverlayManager) ApplyBatch(epoch, expectedDisplayRev, expectedTargetRev uint64, items []tutor.OverlayBatchItem) error {
	if len(items) == 0 {
		return fmt.Errorf("%w: empty overlay batch", ErrInvalidAnnotation)
	}

	// Group & pre-validate all commands per display BEFORE locking OverlayManager.
	perDisplay := make(map[string][]dsl.AnnotationCommand, 2)
	for _, it := range items {
		sanitized, err := validateOverlayCommand(it.Command)
		if err != nil {
			return err
		}
		perDisplay[it.DisplayID] = append(perDisplay[it.DisplayID], sanitized)
	}
	displayIDs := make([]string, 0, len(perDisplay))
	for id := range perDisplay {
		displayIDs = append(displayIDs, id)
	}
	sort.Strings(displayIDs)

	m.mu.Lock()
	if epoch == 0 || epoch != m.epoch {
		m.mu.Unlock()
		return ErrStaleOverlayEpoch
	}
	if expectedDisplayRev == 0 || expectedDisplayRev != m.displayRevision ||
		expectedTargetRev == 0 || expectedTargetRev != m.targetRevision {
		m.mu.Unlock()
		return ErrStaleGeometryRevision
	}

	// Acquire every target OverlayStore lock in canonical sorted order, stage ALL mutations,
	// and commit ONLY if every display succeeds (strict all-or-nothing batch transaction).
	lockedStores := make([]*OverlayStore, 0, len(displayIDs))
	stagedStates := make([]stagedStoreState, 0, len(displayIDs))
	var stageErr error

	for _, id := range displayIDs {
		b, ok := m.bindings[id]
		if !ok {
			stageErr = fmt.Errorf("%w: %q", ErrOverlayDisplayNotBound, id)
			break
		}
		if b.geom.GeometryRevision != expectedDisplayRev {
			stageErr = ErrStaleGeometryRevision
			break
		}
		b.store.mu.Lock()
		lockedStores = append(lockedStores, b.store)

		st, err := b.store.stageBatchLocked(epoch, perDisplay[id])
		if err != nil {
			stageErr = err
			break
		}
		stagedStates = append(stagedStates, st)
	}

	if stageErr != nil {
		for _, st := range lockedStores {
			st.mu.Unlock()
		}
		m.mu.Unlock()
		return stageErr
	}

	type appliedNotice struct {
		displayID string
		inset     domain.Point
		cmds      []dsl.AnnotationCommand
	}
	notices := make([]appliedNotice, 0, len(displayIDs))
	onApplied := m.onBatchApplied
	if onApplied != nil {
		for _, id := range displayIDs {
			if b, ok := m.bindings[id]; ok {
				notices = append(notices, appliedNotice{
					displayID: id,
					inset:     b.geom.OverlayInset,
					cmds:      append([]dsl.AnnotationCommand(nil), perDisplay[id]...),
				})
			}
		}
	}

	for i, st := range lockedStores {
		st.commitStagedLocked(stagedStates[i])
		st.mu.Unlock()
	}
	announcement := FormatAnnounceThenReveal(
		"Guided annotations",
		fmt.Sprintf("%d annotation update(s) ready", len(items)),
		m.revealDetails,
	)
	m.lastAnnouncement = announcement
	for _, st := range lockedStores {
		st.setAnnouncementQuiet(announcement)
	}

	// M1 Tutor & Desktop Skills Ghost Cursor arrival wiring.
	var (
		launchAnim     func()
		animCancelFunc context.CancelFunc
		sawClear       bool
		ghostDispID    string
		ghostStore     *OverlayStore
		ghostOrigin    domain.Point
		ghostTarget    domain.Point
		ghostLabel     string
		hasGhostTarget bool
	)
	for _, id := range displayIDs {
		cmds := perDisplay[id]
		if batchHasClear(cmds) {
			sawClear = true
		}
		pt, lbl, ok := extractBatchGhostTarget(cmds)
		if !ok {
			continue
		}
		b, bound := m.bindings[id]
		if !bound {
			continue
		}
		hasGhostTarget = true
		ghostDispID = id
		ghostStore = b.store
		ghostTarget = pt
		ghostLabel = lbl
		if prev, hasPrev := m.lastTargetByDisp[id]; hasPrev && math.Hypot(pt.X-prev.X, pt.Y-prev.Y) <= ghostLocalReuseMaxDistDIP {
			ghostOrigin = prev
		} else {
			ghostOrigin = clampGhostOrigin(domain.Point{X: pt.X + ghostLocalOffsetDIP, Y: pt.Y + ghostLocalOffsetDIP}, b.geom)
		}
		m.lastTargetByDisp[id] = pt
		break
	}

	if hasGhostTarget {
		effMotion := resolveEffectiveActionMotion(m.actionMotionMode, m.reduceMotion)
		switch effMotion {
		case "off":
			m.cancelAnimLocked()
			ghostStore.setGhostCursorAndRipplesQuiet(nil, nil)
		case "subtle":
			m.cancelAnimLocked()
			gc := &GhostCursorVisual{
				Waypoints: []domain.Point{ghostOrigin, ghostTarget},
				Progress:  1.0,
				Color:     LogoCursorMidHex,
				Label:     ghostLabel,
			}
			ghostStore.setGhostCursorAndRipplesQuiet(gc, nil)
		default: // "full"
			if ctx, cancel, gen, ok := m.startAnimLocked(); ok {
				gc := &GhostCursorVisual{
					Waypoints: []domain.Point{ghostOrigin, ghostTarget},
					Progress:  0.0,
					Color:     LogoCursorMidHex,
					Label:     ghostLabel,
				}
				ghostStore.setGhostCursorAndRipplesQuiet(gc, nil)
				ep, tRev, dID := epoch, expectedTargetRev, ghostDispID
				animCancelFunc = cancel
				launchAnim = func() {
					m.runGhostArrivalAnim(ctx, gen, ep, tRev, dID, ghostOrigin, ghostTarget, ghostLabel)
				}
			}
		}
	} else if sawClear {
		m.cancelAnimLocked()
	}
	m.mu.Unlock()

	// Spawn animation goroutine BEFORE notifying subscribers so a subscriber synchronously
	// calling Close() never deadlocks waiting on an unstarted animWG.Add(1) entry.
	if launchAnim != nil && animCancelFunc != nil {
		m.spawnAnim(animCancelFunc, launchAnim)
	}
	for _, st := range lockedStores {
		st.notifySubscribers()
	}
	if onApplied != nil {
		for _, n := range notices {
			onApplied(n.displayID, n.inset, n.cmds)
		}
	}
	return nil
}

// Apply is a convenience helper applying a single validated annotation using the manager's
// current display and target revisions.
func (m *OverlayManager) Apply(displayID string, epoch uint64, cmd dsl.AnnotationCommand) error {
	dispRev, targetRev := m.CurrentRevisions()
	return m.ApplyBatch(epoch, dispRev, targetRev, []tutor.OverlayBatchItem{
		{DisplayID: displayID, Command: cmd},
	})
}

// ClearAll implements tutor.OverlaySink. Strictly a NO-OP when newEpoch < current epoch so an
// older cleanup call can NEVER wipe newer-epoch annotations (Codex P1-12).
func (m *OverlayManager) ClearAll(newEpoch uint64) {
	m.mu.Lock()
	if newEpoch < m.epoch {
		m.mu.Unlock()
		return
	}
	if newEpoch > m.epoch {
		m.epoch = newEpoch
		clear(m.lastTargetByDisp)
	}
	m.execEventToken++
	m.resetLastExecPosLocked()
	m.cancelAnimLocked()
	toNotify := m.clearAllStoresQuietLocked(m.epoch)
	m.mu.Unlock()

	for _, st := range toNotify {
		st.notifySubscribers()
	}
}

// SetNumberedBadges renders interactive numbered callout badges on displayID (or the first
// bound display when displayID is empty) and clears badges from all other displays.
func (m *OverlayManager) SetNumberedBadges(displayID string, badges []NumberedBadge) {
	if m == nil {
		return
	}
	targetID := strings.TrimSpace(displayID)
	m.mu.Lock()
	if targetID == "" {
		for id := range m.bindings {
			targetID = id
			break
		}
	}
	stores := make([]*OverlayStore, 0, len(m.bindings))
	targetStore := (*OverlayStore)(nil)
	for id, b := range m.bindings {
		if id == targetID {
			targetStore = b.store
		} else {
			stores = append(stores, b.store)
		}
	}
	m.mu.Unlock()

	for _, st := range stores {
		st.SetNumberedBadges(nil)
	}
	if targetStore != nil {
		targetStore.SetNumberedBadges(badges)
	}
}

// ClearNumberedBadges removes all active numbered callout badges across every bound display.
func (m *OverlayManager) ClearNumberedBadges() {
	if m == nil {
		return
	}
	m.mu.RLock()
	stores := make([]*OverlayStore, 0, len(m.bindings))
	for _, b := range m.bindings {
		stores = append(stores, b.store)
	}
	m.mu.RUnlock()

	for _, st := range stores {
		st.SetNumberedBadges(nil)
	}
}

func (m *OverlayManager) clearAllStoresQuietLocked(targetEpoch uint64) []*OverlayStore {
	var notified []*OverlayStore
	m.lastAnnouncement = ""
	for _, b := range m.bindings {
		if b.store.clearForEpochQuiet(targetEpoch) {
			notified = append(notified, b.store)
		}
	}
	return notified
}

// SetRevealDetails controls whether FormatOverlayAnnouncement reveals detail text immediately
// or emits the privacy-safe announce-before-reveal prompt.
func (m *OverlayManager) SetRevealDetails(reveal bool) {
	m.mu.Lock()
	m.revealDetails = reveal
	m.mu.Unlock()
}

// FormatOverlayAnnouncement formats a privacy-safe overlay status announcement via
// FormatAnnounceThenReveal and caches it on overlay manager and bound stores.
func (m *OverlayManager) FormatOverlayAnnouncement(summary string, hasAnnotations bool) string {
	category := "Overlay update"
	if hasAnnotations {
		category = "Guided annotations"
	}
	m.mu.Lock()
	revealed := m.revealDetails
	msg := FormatAnnounceThenReveal(category, summary, revealed)
	m.lastAnnouncement = msg
	stores := make([]*OverlayStore, 0, len(m.bindings))
	for _, b := range m.bindings {
		stores = append(stores, b.store)
	}
	m.mu.Unlock()

	for _, st := range stores {
		st.SetAnnouncement(msg)
	}
	return msg
}

// LastAnnouncement returns the most recently formatted overlay announcement.
func (m *OverlayManager) LastAnnouncement() string {
	m.mu.RLock()
	msg := m.lastAnnouncement
	m.mu.RUnlock()
	return msg
}

// NotifyTargetWindowMoved clears all active annotations, spotlight, badges, ghost cursor, and
// click ripples immediately when the tracked target window shifts origin or size by > 6 DIPs
// (also advancing targetRevision so in-flight pre-move batches fail revision fencing).
func (m *OverlayManager) NotifyTargetWindowMoved(prev, next domain.Rect) bool {
	if !prev.Valid() && !next.Valid() {
		return false
	}
	if prev.Valid() && next.Valid() {
		dx := math.Abs(next.X - prev.X)
		dy := math.Abs(next.Y - prev.Y)
		dw := math.Abs(next.Width - prev.Width)
		dh := math.Abs(next.Height - prev.Height)
		if dx <= targetMoveClearThresholdDIP &&
			dy <= targetMoveClearThresholdDIP &&
			dw <= targetMoveClearThresholdDIP &&
			dh <= targetMoveClearThresholdDIP {
			return false
		}
	}
	m.mu.Lock()
	m.execEventToken++
	m.resetLastExecPosLocked()
	m.cancelAnimLocked()
	clear(m.lastTargetByDisp)
	m.targetRevision++
	toNotify := m.clearAllStoresQuietLocked(m.epoch)
	m.mu.Unlock()

	for _, st := range toNotify {
		st.notifySubscribers()
	}
	return true
}

// NotifySessionStopped clears all active overlay marks and visual effects when a session stops
// and advances targetRevision so in-flight stale batches from the stopped session fail fencing.
func (m *OverlayManager) NotifySessionStopped() {
	m.mu.Lock()
	m.execEventToken++
	m.resetLastExecPosLocked()
	m.cancelAnimLocked()
	clear(m.lastTargetByDisp)
	m.targetRevision++
	toNotify := m.clearAllStoresQuietLocked(m.epoch)
	m.mu.Unlock()

	for _, st := range toNotify {
		st.notifySubscribers()
	}
}

// NotifyNewTurnStarted clears the previous turn's annotations and visual effects atomically
// and advances targetRevision so in-flight stale batches from the previous turn fail fencing.
func (m *OverlayManager) NotifyNewTurnStarted() {
	m.mu.Lock()
	m.execEventToken++
	m.resetLastExecPosLocked()
	m.cancelAnimLocked()
	m.targetRevision++
	toNotify := m.clearAllStoresQuietLocked(m.epoch)
	m.mu.Unlock()

	for _, st := range toNotify {
		st.notifySubscribers()
	}
}

// SetSharingActive toggles the active live screen sharing state across all bound display
// overlays (and any displays bound subsequently), driving on-demand overlay Show/Hide.
func (m *OverlayManager) SetSharingActive(active bool) {
	m.SetSharingActiveDisplays(active, nil)
}

// SetSharingActiveDisplays toggles active live screen sharing borders strictly on authorizedIDs
// when active==true and len(authorizedIDs)>0 so unauthorized secondary monitors never light up
// a misleading sharing border (Audit P1-8). When active==false, all displays are cleared.
func (m *OverlayManager) SetSharingActiveDisplays(active bool, authorizedIDs []string) {
	var authSet map[string]struct{}
	if active && len(authorizedIDs) > 0 {
		authSet = make(map[string]struct{}, len(authorizedIDs))
		for _, id := range authorizedIDs {
			authSet[id] = struct{}{}
		}
	}
	type pair struct {
		store  *OverlayStore
		active bool
	}
	m.mu.Lock()
	m.sharingActive = active
	m.authorizedIDs = authSet
	pairs := make([]pair, 0, len(m.bindings))
	for id, b := range m.bindings {
		pairs = append(pairs, pair{store: b.store, active: m.isDisplaySharingLocked(id)})
	}
	m.mu.Unlock()
	for _, p := range pairs {
		p.store.SetSharingActive(p.active)
	}
}

// SetReduceMotion propagates the user's Settings ReduceMotion preference to all bound and future overlays (Audit P1-3).
func (m *OverlayManager) SetReduceMotion(reduce bool) {
	m.mu.Lock()
	m.reduceMotion = reduce
	if resolveEffectiveActionMotion(m.actionMotionMode, reduce) != "full" {
		m.cancelAnimLocked()
	}
	stores := make([]*OverlayStore, 0, len(m.bindings))
	for _, b := range m.bindings {
		stores = append(stores, b.store)
	}
	m.mu.Unlock()
	for _, st := range stores {
		st.SetReduceMotion(reduce)
	}
}

// SetActionMotionMode propagates the user's action motion preference to all bound and future overlays.
func (m *OverlayManager) SetActionMotionMode(mode config.ActionMotionMode) {
	m.mu.Lock()
	m.actionMotionMode = mode
	if mode == config.ActionMotionOff {
		m.execEventToken++
		m.resetLastExecPosLocked()
		m.cancelAnimLocked()
		stores := make([]*OverlayStore, 0, len(m.bindings))
		for _, b := range m.bindings {
			b.store.setActionMotionModeQuiet(mode)
			b.store.setGhostCursorAndRipplesQuiet(nil, nil)
			b.store.setActionFeedbackQuiet(nil)
			b.store.setSystemFluidCursorQuiet(nil)
			stores = append(stores, b.store)
		}
		m.mu.Unlock()
		for _, st := range stores {
			st.notifySubscribers()
		}
		return
	}
	if resolveEffectiveActionMotion(mode, m.reduceMotion) != "full" {
		m.cancelAnimLocked()
	}
	stores := make([]*OverlayStore, 0, len(m.bindings))
	for _, b := range m.bindings {
		if b.store.setActionMotionModeQuiet(mode) {
			stores = append(stores, b.store)
		}
	}
	m.mu.Unlock()

	for _, st := range stores {
		st.notifySubscribers()
	}
}

// BoundDisplayIDs returns the sorted list of currently bound display IDs.
func (m *OverlayManager) BoundDisplayIDs() []string {
	m.mu.RLock()
	ids := make([]string, 0, len(m.bindings))
	for id := range m.bindings {
		ids = append(ids, id)
	}
	m.mu.RUnlock()
	sort.Strings(ids)
	return ids
}

// ApplyExecutionVisual updates the M1.5 action execution visual feedback strictly in the broker
// epoch domain (brokerEpoch >= m.execEpoch), never mutating UI m.epoch or clearing M1 Tutor
// annotations. Returns the monotonic execution event token (0 when rejected as stale) so TTL
// callbacks can clear strictly their own event via ClearExecutionVisualIfToken.
func (m *OverlayManager) ApplyExecutionVisual(brokerEpoch uint64, displayID string, fb *ActionFeedbackVisual) uint64 {
	m.mu.Lock()
	if brokerEpoch == 0 || brokerEpoch < m.execEpoch {
		m.mu.Unlock()
		return 0
	}
	if brokerEpoch > m.execEpoch {
		m.execEpoch = brokerEpoch
	}
	m.execEventToken++
	tok := m.execEventToken
	// Always cancel any prior execution animation and clear old actionFeedback across ALL bound
	// displays first — even if fb is nil/idle or displayID is unbound.
	m.cancelAnimLocked()
	var toNotify []*OverlayStore

	if fb == nil || !isActiveActionPhase(fb.Phase) {
		m.resetLastExecPosLocked()
		for _, b := range m.bindings {
			if b.store.setActionFeedbackQuiet(nil) {
				toNotify = append(toNotify, b.store)
			}
		}
		m.mu.Unlock()
		for _, st := range uniqueStores(toNotify) {
			st.notifySubscribers()
		}
		return tok
	}

	targetID := strings.TrimSpace(displayID)
	if targetID == "" {
		ids := make([]string, 0, len(m.bindings))
		for id := range m.bindings {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		if len(ids) > 0 {
			targetID = ids[0]
		}
	}
	if _, ok := m.bindings[targetID]; !ok {
		m.resetLastExecPosLocked()
		for _, b := range m.bindings {
			if b.store.setActionFeedbackQuiet(nil) {
				toNotify = append(toNotify, b.store)
			}
		}
		m.mu.Unlock()
		for _, st := range uniqueStores(toNotify) {
			st.notifySubscribers()
		}
		return tok
	}

	effMotion := resolveEffectiveActionMotion(m.actionMotionMode, m.reduceMotion)
	cloned := cloneActionFeedback(fb)
	switch cloned.Phase {
	case "takeover", "idle":
		m.resetLastExecPosLocked()
	case "thinking", "pending_approval", "executing":
		if cloned.Target.Valid() {
			if cloned.Phase == "executing" && effMotion == "full" &&
				!cloned.SuppressAutoGlide && cloned.ActionKind != "drag" &&
				cloned.GlideOrigin == nil &&
				m.hasLastExecPos && m.lastExecDispID == targetID {
				dist := math.Hypot(cloned.Target.X-m.lastExecPos.X, cloned.Target.Y-m.lastExecPos.Y)
				if dist >= fluidGlideMinDistDIP {
					originCopy := m.lastExecPos
					cloned.GlideOrigin = &originCopy
					cloned.GlideProgress = 0
				}
			}
			m.lastExecPos = cloned.Target
			m.lastExecDispID = targetID
			m.hasLastExecPos = true
		}
	}

	for id, b := range m.bindings {
		// Clear blue ghost cursor / ripples whenever an active M1.5 phase takes over so no dart overlaps executing or takeover.
		b.store.setGhostCursorAndRipplesQuiet(nil, nil)
		if id == targetID {
			b.store.setActionFeedbackQuiet(cloned)
		} else {
			b.store.setActionFeedbackQuiet(nil)
		}
		toNotify = append(toNotify, b.store)
	}

	var (
		launchAnim     func()
		animCancelFunc context.CancelFunc
	)
	if effMotion == "full" && (cloned.Phase == "thinking" || cloned.Phase == "executing" || cloned.Phase == "completed" || cloned.Phase == "denied") {
		if ctx, cancel, gen, started := m.startAnimLocked(); started {
			execEp, execTok, dID := m.execEpoch, tok, targetID
			baseFB := cloneActionFeedback(cloned)
			animCancelFunc = cancel
			launchAnim = func() {
				m.runActionFeedbackAnim(ctx, gen, execEp, execTok, dID, baseFB)
			}
		}
	}
	m.mu.Unlock()

	// Spawn animation goroutine BEFORE notifying subscribers so a subscriber synchronously
	// calling Close() never deadlocks waiting on an unstarted animWG.Add(1) entry.
	if launchAnim != nil && animCancelFunc != nil {
		m.spawnAnim(animCancelFunc, launchAnim)
	}
	for _, st := range uniqueStores(toNotify) {
		st.notifySubscribers()
	}
	return tok
}

// ClearExecutionVisual unconditionally clears M1.5 actionFeedback across all bound stores,
// cancels any running execution animation, and advances execEventToken for 0ms Stop/Esc clearing.
func (m *OverlayManager) ClearExecutionVisual() {
	m.mu.Lock()
	m.execEventToken++
	m.resetLastExecPosLocked()
	m.cancelAnimLocked()
	var toNotify []*OverlayStore
	for _, b := range m.bindings {
		if b.store.setActionFeedbackQuiet(nil) {
			toNotify = append(toNotify, b.store)
		}
	}
	m.mu.Unlock()

	for _, st := range toNotify {
		st.notifySubscribers()
	}
}

// EffectiveActionMotion returns the resolved overlay action motion mode ("off", "subtle", or "full").
func (m *OverlayManager) EffectiveActionMotion() string {
	if m == nil {
		return "off"
	}
	m.mu.RLock()
	mode := resolveEffectiveActionMotion(m.actionMotionMode, m.reduceMotion)
	m.mu.RUnlock()
	return mode
}

// CurrentExecEventToken returns the latest monotonic execution event token.
func (m *OverlayManager) CurrentExecEventToken() uint64 {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	tok := m.execEventToken
	m.mu.RUnlock()
	return tok
}

// CurrentExecutionVisual returns a deep-copied snapshot of the currently active ActionFeedbackVisual
// across bound displays along with its display ID and monotonic execution event token.
func (m *OverlayManager) CurrentExecutionVisual() (displayID string, fb *ActionFeedbackVisual, token uint64) {
	if m == nil {
		return "", nil, 0
	}
	m.mu.RLock()
	token = m.execEventToken
	ids := make([]string, 0, len(m.bindings))
	for id := range m.bindings {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		b := m.bindings[id]
		if cur := b.store.VisualOptions().ActionFeedback; cur != nil && isActiveActionPhase(cur.Phase) {
			displayID = id
			fb = cur
			break
		}
	}
	m.mu.RUnlock()
	return displayID, fb, token
}

// UpdateCursorFollowFrame updates an active Option 1A mouse-following ActionFeedback frame
// in-place (position, Catmull-Rom trail, speed, spin angle, cross-display handoff) and continuously
// seeds lastExecPos so the next concrete pointer action glides from the live cursor origin —
// without churning execEventToken or spawning/canceling animation goroutines at 60Hz.
// Returns 0 when rejected as stale (brokerEpoch < execEpoch, mismatched expectedToken, off motion,
// or unbound display).
func (m *OverlayManager) UpdateCursorFollowFrame(brokerEpoch, expectedToken uint64, displayID string, fb *ActionFeedbackVisual) uint64 {
	if m == nil || fb == nil || !isActiveActionPhase(fb.Phase) {
		return 0
	}
	m.mu.Lock()
	if brokerEpoch == 0 || brokerEpoch < m.execEpoch {
		m.mu.Unlock()
		return 0
	}
	if expectedToken != 0 && expectedToken != m.execEventToken {
		m.mu.Unlock()
		return 0
	}
	if resolveEffectiveActionMotion(m.actionMotionMode, m.reduceMotion) == "off" {
		m.mu.Unlock()
		return 0
	}
	targetID := strings.TrimSpace(displayID)
	if targetID == "" {
		ids := make([]string, 0, len(m.bindings))
		for id := range m.bindings {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		if len(ids) > 0 {
			targetID = ids[0]
		}
	}
	if _, ok := m.bindings[targetID]; !ok {
		m.mu.Unlock()
		return 0
	}
	if brokerEpoch > m.execEpoch {
		m.execEpoch = brokerEpoch
	}
	m.cancelAnimLocked()
	prev := m.bindings[targetID].store.VisualOptions().ActionFeedback
	if expectedToken == 0 || prev == nil || !prev.CursorFollow {
		m.execEventToken++
	}
	tok := m.execEventToken

	cloned := cloneActionFeedback(fb)
	cloned.CursorFollow = true
	if cloned.Target.Valid() {
		m.lastExecPos = cloned.Target
		m.lastExecDispID = targetID
		m.hasLastExecPos = true
	}

	var toNotify []*OverlayStore
	for id, b := range m.bindings {
		b.store.setGhostCursorAndRipplesQuiet(nil, nil)
		if id == targetID {
			if b.store.setActionFeedbackQuiet(cloned) {
				toNotify = append(toNotify, b.store)
			}
		} else {
			if b.store.setActionFeedbackQuiet(nil) {
				toNotify = append(toNotify, b.store)
			}
		}
	}
	m.mu.Unlock()

	for _, st := range uniqueStores(toNotify) {
		st.notifySubscribers()
	}
	return tok
}

// ClearExecutionVisualIfToken atomically clears M1.5 actionFeedback across all bound stores
// strictly when token is non-zero and still matches the latest execEventToken.
func (m *OverlayManager) ClearExecutionVisualIfToken(token uint64) bool {
	if token == 0 {
		return false
	}
	m.mu.Lock()
	if m.execEventToken != token {
		m.mu.Unlock()
		return false
	}
	m.execEventToken++
	m.resetLastExecPosLocked()
	m.cancelAnimLocked()
	var toNotify []*OverlayStore
	for _, b := range m.bindings {
		if b.store.setActionFeedbackQuiet(nil) {
			toNotify = append(toNotify, b.store)
		}
	}
	m.mu.Unlock()

	for _, st := range toNotify {
		st.notifySubscribers()
	}
	return true
}

// SetSystemFluidCursor updates the optional experimental Windows FluidCursor overlay visual ONLY
// on displayID (clearing all other displays) without touching Annotations or ActionFeedback.
func (m *OverlayManager) SetSystemFluidCursor(displayID string, vis *SystemFluidCursorVisual) {
	m.mu.Lock()
	var toNotify []*OverlayStore
	if vis == nil || !vis.Position.Valid() {
		for _, b := range m.bindings {
			if b.store.setSystemFluidCursorQuiet(nil) {
				toNotify = append(toNotify, b.store)
			}
		}
		m.mu.Unlock()
		for _, st := range uniqueStores(toNotify) {
			st.notifySubscribers()
		}
		return
	}

	targetID := strings.TrimSpace(displayID)
	if targetID == "" {
		ids := make([]string, 0, len(m.bindings))
		for id := range m.bindings {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		if len(ids) > 0 {
			targetID = ids[0]
		}
	}
	for id, b := range m.bindings {
		if id == targetID {
			if b.store.setSystemFluidCursorQuiet(vis) {
				toNotify = append(toNotify, b.store)
			}
		} else {
			if b.store.setSystemFluidCursorQuiet(nil) {
				toNotify = append(toNotify, b.store)
			}
		}
	}
	m.mu.Unlock()

	for _, st := range uniqueStores(toNotify) {
		st.notifySubscribers()
	}
}

func uniqueStores(in []*OverlayStore) []*OverlayStore {
	if len(in) <= 1 {
		return in
	}
	seen := make(map[*OverlayStore]struct{}, len(in))
	out := make([]*OverlayStore, 0, len(in))
	for _, st := range in {
		if _, dup := seen[st]; dup {
			continue
		}
		seen[st] = struct{}{}
		out = append(out, st)
	}
	return out
}

func batchHasClear(cmds []dsl.AnnotationCommand) bool {
	for _, cmd := range cmds {
		if cmd.Op == dsl.AnnotClear {
			return true
		}
	}
	return false
}

func truncateGhostLabel(raw string) string {
	cleaned := strings.Join(strings.Fields(raw), " ")
	if cleaned == "" {
		return ""
	}
	if utf8.RuneCountInString(cleaned) <= ghostMaxLabelRunes {
		return cleaned
	}
	runes := []rune(cleaned)
	return string(runes[:ghostMaxLabelRunes-1]) + "…"
}

func extractBatchGhostTarget(cmds []dsl.AnnotationCommand) (domain.Point, string, bool) {
	start := 0
	for i, cmd := range cmds {
		if cmd.Op == dsl.AnnotClear {
			start = i + 1
		}
	}
	var (
		hasPointer bool
		pointerPt  domain.Point
		hasCircle  bool
		circlePt   domain.Point
		hasRect    bool
		rectPt     domain.Point
		label      string
	)
	for _, cmd := range cmds[start:] {
		switch cmd.Op {
		case dsl.AnnotPointer:
			if !hasPointer && len(cmd.Points) >= 1 && cmd.Points[0].Valid() {
				hasPointer = true
				pointerPt = cmd.Points[0]
				if label == "" && cmd.Text != "" {
					label = truncateGhostLabel(cmd.Text)
				}
			}
		case dsl.AnnotCircle:
			if !hasCircle && len(cmd.Points) >= 1 && cmd.Points[0].Valid() {
				hasCircle = true
				circlePt = cmd.Points[0]
				if label == "" && cmd.Text != "" {
					label = truncateGhostLabel(cmd.Text)
				}
			}
		case dsl.AnnotRect:
			if !hasRect && len(cmd.Points) >= 2 && cmd.Points[0].Valid() && cmd.Points[1].Valid() {
				hasRect = true
				rectPt = domain.Point{
					X: (cmd.Points[0].X + cmd.Points[1].X) / 2.0,
					Y: (cmd.Points[0].Y + cmd.Points[1].Y) / 2.0,
				}
				if label == "" && cmd.Text != "" {
					label = truncateGhostLabel(cmd.Text)
				}
			}
		case dsl.AnnotLabel, dsl.AnnotPlatter:
			if label == "" && cmd.Text != "" {
				label = truncateGhostLabel(cmd.Text)
			}
		}
	}
	switch {
	case hasPointer:
		return pointerPt, label, true
	case hasCircle:
		return circlePt, label, true
	case hasRect:
		return rectPt, label, true
	default:
		return domain.Point{}, "", false
	}
}

func clampGhostOrigin(origin domain.Point, geom tutor.OverlayGeometry) domain.Point {
	w := geom.LogicalSize.Width - geom.OverlayInset.X
	h := geom.LogicalSize.Height - geom.OverlayInset.Y
	x, y := origin.X, origin.Y
	if w > 1 {
		if x < 0 {
			x = 0
		} else if x > w-1 {
			x = w - 1
		}
	}
	if h > 1 {
		if y < 0 {
			y = 0
		} else if y > h-1 {
			y = h - 1
		}
	}
	return domain.Point{X: x, Y: y}
}

func (m *OverlayManager) runGhostArrivalAnim(ctx context.Context, gen, epoch, targetRev uint64, displayID string, origin, target domain.Point, label string) {
	ticker := time.NewTicker(overlayAnimTickInterval)
	defer ticker.Stop()

	start := time.Now()
	totalGlideAndRipple := ghostGlideDuration + ghostRippleDuration
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			elapsed := now.Sub(start)
			if elapsed < ghostGlideDuration {
				t := float64(elapsed) / float64(ghostGlideDuration)
				if t < 0 {
					t = 0
				} else if t > 1 {
					t = 1
				}
				eased := 1.0 - math.Pow(1.0-t, 3.0)
				gc := &GhostCursorVisual{
					Waypoints: []domain.Point{origin, target},
					Progress:  eased,
					Color:     LogoCursorMidHex,
					Label:     label,
				}
				if !m.applyGhostFrame(gen, epoch, targetRev, displayID, gc, nil) {
					return
				}
				continue
			}
			if elapsed < totalGlideAndRipple {
				rp := float64(elapsed-ghostGlideDuration) / float64(ghostRippleDuration)
				if rp < 0 {
					rp = 0
				} else if rp > 1 {
					rp = 1
				}
				gc := &GhostCursorVisual{
					Waypoints: []domain.Point{origin, target},
					Progress:  1.0,
					Color:     LogoCursorMidHex,
					Label:     label,
				}
				ripples := []ClickRippleVisual{{
					X:        target.X,
					Y:        target.Y,
					Progress: rp,
					Color:    LogoRingMidHex,
				}}
				if !m.applyGhostFrame(gen, epoch, targetRev, displayID, gc, ripples) {
					return
				}
				continue
			}
			// Clear ripple cleanly; exit immediately if there is no pill to fade out.
			gc := &GhostCursorVisual{
				Waypoints: []domain.Point{origin, target},
				Progress:  1.0,
				Color:     LogoCursorMidHex,
				Label:     label,
			}
			if !m.applyGhostFrame(gen, epoch, targetRev, displayID, gc, nil) {
				return
			}
			if label == "" {
				return
			}
			ticker.Stop()
			m.runPillHoldAndFade(ctx, gen, epoch, targetRev, displayID, origin, target, label)
			return
		}
	}
}

func (m *OverlayManager) runPillHoldAndFade(ctx context.Context, gen, epoch, targetRev uint64, displayID string, origin, target domain.Point, label string) {
	holdTimer := time.NewTimer(ghostPillHoldDuration)
	defer holdTimer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-holdTimer.C:
	}

	ticker := time.NewTicker(overlayAnimTickInterval)
	defer ticker.Stop()
	fadeStart := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			t := float64(now.Sub(fadeStart)) / float64(ghostPillFadeDuration)
			if t >= 1.0 {
				zero := 0.0
				gc := &GhostCursorVisual{
					Waypoints:   []domain.Point{origin, target},
					Progress:    1.0,
					Color:       LogoCursorMidHex,
					Label:       "",
					PillOpacity: &zero,
				}
				m.applyGhostFrame(gen, epoch, targetRev, displayID, gc, nil)
				return
			}
			op := 1.0 - t
			gc := &GhostCursorVisual{
				Waypoints:   []domain.Point{origin, target},
				Progress:    1.0,
				Color:       LogoCursorMidHex,
				Label:       label,
				PillOpacity: &op,
			}
			if !m.applyGhostFrame(gen, epoch, targetRev, displayID, gc, nil) {
				return
			}
		}
	}
}

func (m *OverlayManager) runActionFeedbackAnim(ctx context.Context, gen, execEpoch, execToken uint64, displayID string, base *ActionFeedbackVisual) {
	if base == nil {
		return
	}
	baseAlpha := float64(effectiveActionPillAlpha(base.PillAlpha))
	switch base.Phase {
	case "thinking":
		ticker := time.NewTicker(overlayAnimTickInterval)
		defer ticker.Stop()
		start := time.Now()
		baseSpin := base.SpinAngleDeg
		if !isFiniteFloat64(baseSpin) {
			baseSpin = 0
		}
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				elapsedSec := now.Sub(start).Seconds()
				frame := cloneActionFeedback(base)
				frame.SpinAngleDeg = math.Mod(baseSpin+elapsedSec*thinkingSpinDegPerSec, 360.0)
				frame.Progress = math.Mod(elapsedSec*1.25, 1.0)
				if !m.applyExecFrame(gen, execEpoch, execToken, displayID, frame) {
					return
				}
			}
		}

	case "executing":
		ticker := time.NewTicker(overlayAnimTickInterval)
		defer ticker.Stop()
		start := time.Now()
		glideDist := 0.0
		hasGlide := base.GlideOrigin != nil && base.GlideOrigin.Valid() && base.Target.Valid() && base.ActionKind != "drag"
		if hasGlide {
			glideDist = math.Hypot(base.Target.X-base.GlideOrigin.X, base.Target.Y-base.GlideOrigin.Y)
			if glideDist < fluidGlideMinDistDIP {
				hasGlide = false
			}
		}
		glideSec := fluidGlideDuration.Seconds()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				elapsed := now.Sub(start)
				if hasGlide && elapsed < fluidGlideDuration {
					u := float64(elapsed) / float64(fluidGlideDuration)
					if u < 0 {
						u = 0
					} else if u > 1 {
						u = 1
					}
					inv := 1.0 - u
					eased := 1.0 - inv*inv*inv
					speedPxSec := (glideDist / glideSec) * 3.0 * inv * inv
					frame := cloneActionFeedback(base)
					frame.GlideProgress = eased
					frame.MorphFactor = fluidMorphFactor(speedPxSec)
					frame.Progress = 0
					if !m.applyExecFrame(gen, execEpoch, execToken, displayID, frame) {
						return
					}
					continue
				}
				pulseElapsed := elapsed
				if hasGlide {
					pulseElapsed = elapsed - fluidGlideDuration
				}
				t := float64(pulseElapsed) / float64(execPulseDuration)
				if t >= 1.0 {
					frame := cloneActionFeedback(base)
					if hasGlide {
						frame.GlideProgress = 1.0
						frame.MorphFactor = 0
					}
					frame.Progress = 1.0
					m.applyExecFrame(gen, execEpoch, execToken, displayID, frame)
					return
				}
				frame := cloneActionFeedback(base)
				if hasGlide {
					frame.GlideProgress = 1.0
					frame.MorphFactor = 0
				}
				frame.Progress = t
				if !m.applyExecFrame(gen, execEpoch, execToken, displayID, frame) {
					return
				}
			}
		}

	case "completed":
		ticker := time.NewTicker(overlayAnimTickInterval)
		defer ticker.Stop()
		start := time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				t := float64(now.Sub(start)) / float64(completedFadeDuration)
				if t >= 1.0 {
					m.applyExecFrame(gen, execEpoch, execToken, displayID, nil)
					return
				}
				frame := cloneActionFeedback(base)
				frame.Progress = t
				frame.PillAlpha = math.Max(0.02, baseAlpha*(1.0-t))
				if !m.applyExecFrame(gen, execEpoch, execToken, displayID, frame) {
					return
				}
			}
		}

	case "denied":
		holdTimer := time.NewTimer(deniedHoldDuration)
		defer holdTimer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-holdTimer.C:
		}
		ticker := time.NewTicker(overlayAnimTickInterval)
		defer ticker.Stop()
		start := time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				t := float64(now.Sub(start)) / float64(deniedFadeDuration)
				if t >= 1.0 {
					m.applyExecFrame(gen, execEpoch, execToken, displayID, nil)
					return
				}
				frame := cloneActionFeedback(base)
				frame.PillAlpha = math.Max(0.02, baseAlpha*(1.0-t))
				if !m.applyExecFrame(gen, execEpoch, execToken, displayID, frame) {
					return
				}
			}
		}
	}
}

// StoreFor returns the bound OverlayStore for displayID if present.
func (m *OverlayManager) StoreFor(displayID string) (*OverlayStore, bool) {
	m.mu.RLock()
	b, ok := m.bindings[displayID]
	var st *OverlayStore
	if ok {
		st = b.store
	}
	m.mu.RUnlock()
	return st, ok
}

// SnapshotDisplay returns the current epoch and deep-cloned annotations for displayID.
func (m *OverlayManager) SnapshotDisplay(displayID string) (uint64, []dsl.AnnotationCommand, bool) {
	st, ok := m.StoreFor(displayID)
	if !ok {
		return 0, nil, false
	}
	ep, items, _ := st.Snapshot()
	return ep, items, true
}
