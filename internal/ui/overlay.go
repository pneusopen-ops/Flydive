package ui

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/web-casa/divemakeup/internal/config"
	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/dsl"
)

const (
	maxAnnotations   = 256
	maxPointsPerItem = 256
	maxLabelBytes    = 2048
)

var (
	ErrStaleOverlayEpoch       = errors.New("overlay: stale annotation epoch")
	ErrOverlayCapacityExceeded = errors.New("overlay: maximum annotation capacity reached")
	ErrInvalidAnnotation       = errors.New("overlay: annotation exceeds point or label budget")
)

// OverlayStore is a pure, lock-protected, goroutine-safe data store for epoch-bound read-only
// visual annotations on one display. It intentionally holds NO MyGo ui.Signal so background
// goroutines NEVER mutate UI Signals off the UI main thread.
type OverlayStore struct {
	mu                  sync.RWMutex
	epoch               uint64
	items               map[string]dsl.AnnotationCommand // internal keys: "u:<id>" or "__auto:<n>"
	order               []string
	nextAutoID          int
	selfPollutionMarker bool
	sharingActive       bool
	reduceMotion        bool
	actionMotionMode    config.ActionMotionMode
	spotlightRect       *ui.Rect
	numberedBadges      []NumberedBadge
	ghostCursor         *GhostCursorVisual
	clickRipples        []ClickRippleVisual
	actionFeedback      *ActionFeedbackVisual
	systemFluidCursor   *SystemFluidCursorVisual
	animProgress        float64
	highContrast        bool
	reducedTransparency bool
	announcement        string

	subMu  sync.Mutex
	nextID uint64
	subs   map[uint64]func()
}

// NewOverlayStore creates an OverlayStore bound to initialEpoch.
func NewOverlayStore(initialEpoch uint64, enableMarker bool) *OverlayStore {
	return &OverlayStore{
		epoch:               initialEpoch,
		items:               make(map[string]dsl.AnnotationCommand),
		selfPollutionMarker: enableMarker,
		subs:                make(map[uint64]func()),
	}
}

// Subscribe registers a coalescing notification callback invoked whenever store state changes.
// Callers MUST return quickly and MUST marshal any UI Signal writes onto the UI main thread via ctx.Post.
func (o *OverlayStore) Subscribe(fn func()) func() {
	if fn == nil {
		return func() {}
	}
	o.subMu.Lock()
	o.nextID++
	id := o.nextID
	o.subs[id] = fn
	o.subMu.Unlock()

	return func() {
		o.subMu.Lock()
		delete(o.subs, id)
		o.subMu.Unlock()
	}
}

func (o *OverlayStore) notifySubscribers() {
	o.subMu.Lock()
	fns := make([]func(), 0, len(o.subs))
	for _, fn := range o.subs {
		fns = append(fns, fn)
	}
	o.subMu.Unlock()

	for _, fn := range fns {
		fn()
	}
}

func validateOverlayCommand(cmd dsl.AnnotationCommand) (dsl.AnnotationCommand, error) {
	if len(cmd.Points) > maxPointsPerItem || len(cmd.Text) > maxLabelBytes {
		return dsl.AnnotationCommand{}, ErrInvalidAnnotation
	}
	sanitized, err := dsl.ValidateAnnotation(cmd)
	if err != nil {
		return dsl.AnnotationCommand{}, fmt.Errorf("%w: %w", ErrInvalidAnnotation, err)
	}
	return sanitized, nil
}

// Apply validates cmd through the authoritative dsl.ValidateAnnotation boundary, deep-copies it,
// and updates or inserts a read-only annotation if cmdEpoch matches the active epoch (Codex P2-03).
func (o *OverlayStore) Apply(cmdEpoch uint64, cmd dsl.AnnotationCommand) error {
	return o.ApplyBatch(cmdEpoch, []dsl.AnnotationCommand{cmd})
}

// ApplyBatch atomically validates, simulates, and commits an entire sequence of annotations on
// this display under one lock with a single subscriber notification (Codex P1-10).
// If ANY command fails validation, epoch check, or capacity bounds, ZERO mutations are applied.
func (o *OverlayStore) ApplyBatch(cmdEpoch uint64, cmds []dsl.AnnotationCommand) error {
	if len(cmds) == 0 {
		return fmt.Errorf("%w: empty batch", ErrInvalidAnnotation)
	}
	sanitized := make([]dsl.AnnotationCommand, len(cmds))
	for i, cmd := range cmds {
		v, err := validateOverlayCommand(cmd)
		if err != nil {
			return err
		}
		sanitized[i] = v
	}

	o.mu.Lock()
	staged, err := o.stageBatchLocked(cmdEpoch, sanitized)
	if err != nil {
		o.mu.Unlock()
		return err
	}
	o.commitStagedLocked(staged)
	o.mu.Unlock()

	o.notifySubscribers()
	return nil
}

type stagedStoreState struct {
	items        map[string]dsl.AnnotationCommand
	order        []string
	nextAutoID   int
	clearVisuals bool
}

// stageBatchLocked simulates applying pre-validated commands onto a cloned store state without
// mutating live store state until commitStagedLocked is invoked. Caller MUST hold o.mu.Lock().
func (o *OverlayStore) stageBatchLocked(cmdEpoch uint64, sanitized []dsl.AnnotationCommand) (stagedStoreState, error) {
	if cmdEpoch != o.epoch {
		return stagedStoreState{}, ErrStaleOverlayEpoch
	}
	items := make(map[string]dsl.AnnotationCommand, len(o.items)+len(sanitized))
	maps.Copy(items, o.items)
	order := slices.Clone(o.order)
	nextAuto := o.nextAutoID
	clearVisuals := false

	for _, cmd := range sanitized {
		cloned := cloneAnnotation(cmd)
		if cloned.Op == dsl.AnnotClear {
			items = make(map[string]dsl.AnnotationCommand)
			order = nil
			clearVisuals = true
			continue
		}
		var internalKey string
		if cloned.ID == "" {
			nextAuto++
			cloned.ID = fmt.Sprintf("auto-%d", nextAuto)
			internalKey = fmt.Sprintf("__auto:%d", nextAuto)
		} else {
			internalKey = "u:" + cloned.ID
		}
		if _, exists := items[internalKey]; !exists {
			if len(items) >= maxAnnotations {
				return stagedStoreState{}, ErrOverlayCapacityExceeded
			}
			order = append(order, internalKey)
		}
		items[internalKey] = cloned
	}

	return stagedStoreState{
		items:        items,
		order:        order,
		nextAutoID:   nextAuto,
		clearVisuals: clearVisuals,
	}, nil
}

func (o *OverlayStore) commitStagedLocked(st stagedStoreState) {
	o.items = st.items
	o.order = st.order
	o.nextAutoID = st.nextAutoID
	if st.clearVisuals {
		o.clearVisualsLocked()
	}
}

func cloneGhostCursor(gc *GhostCursorVisual) *GhostCursorVisual {
	if gc == nil || len(gc.Waypoints) == 0 {
		return nil
	}
	cp := *gc
	cp.Waypoints = slices.Clone(gc.Waypoints)
	if gc.PillOpacity != nil {
		op := *gc.PillOpacity
		cp.PillOpacity = &op
	}
	return &cp
}

func cloneActionFeedback(fb *ActionFeedbackVisual) *ActionFeedbackVisual {
	if fb == nil || !isActiveActionPhase(fb.Phase) {
		return nil
	}
	cp := *fb
	if fb.TargetRect != nil {
		tr := *fb.TargetRect
		cp.TargetRect = &tr
	}
	if fb.GlideOrigin != nil {
		orig := *fb.GlideOrigin
		cp.GlideOrigin = &orig
	}
	cp.Trail = slices.Clone(fb.Trail)
	return &cp
}

func cloneSystemFluidCursor(sfc *SystemFluidCursorVisual) *SystemFluidCursorVisual {
	if sfc == nil || !sfc.Position.Valid() {
		return nil
	}
	cp := *sfc
	cp.Trail = slices.Clone(sfc.Trail)
	return &cp
}

func equalPointPtr(a, b *domain.Point) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func equalSystemFluidCursor(a, b *SystemFluidCursorVisual) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Position == b.Position &&
		a.SpeedPxSec == b.SpeedPxSec &&
		a.Shape == b.Shape &&
		a.ClickPulse == b.ClickPulse &&
		a.Preset == b.Preset &&
		slices.Equal(a.Trail, b.Trail)
}

func equalFloat64Ptr(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func equalActionFeedback(a, b *ActionFeedbackVisual) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Phase != b.Phase || a.ActionKind != b.ActionKind || a.From != b.From ||
		a.Target != b.Target || a.Progress != b.Progress || a.PillAlpha != b.PillAlpha ||
		a.BadgeText != b.BadgeText || a.Lang != b.Lang ||
		!equalPointPtr(a.GlideOrigin, b.GlideOrigin) ||
		a.GlideProgress != b.GlideProgress ||
		a.MorphFactor != b.MorphFactor ||
		a.SpinAngleDeg != b.SpinAngleDeg ||
		a.CursorFollow != b.CursorFollow ||
		a.SuppressAutoGlide != b.SuppressAutoGlide ||
		a.SpeedPxSec != b.SpeedPxSec ||
		!slices.Equal(a.Trail, b.Trail) {
		return false
	}
	if a.TargetRect == nil || b.TargetRect == nil {
		return a.TargetRect == b.TargetRect
	}
	return *a.TargetRect == *b.TargetRect
}

func (o *OverlayStore) hasVisualOverlaysLocked() bool {
	effMotion := resolveEffectiveActionMotion(o.actionMotionMode, o.reduceMotion)
	hasMotion := effMotion != "off" &&
		((o.ghostCursor != nil && len(o.ghostCursor.Waypoints) > 0) ||
			len(o.clickRipples) > 0 ||
			(o.actionFeedback != nil && isActiveActionPhase(o.actionFeedback.Phase)) ||
			(o.systemFluidCursor != nil && o.systemFluidCursor.Position.Valid()))
	return (o.spotlightRect != nil && !o.spotlightRect.Empty()) ||
		len(o.numberedBadges) > 0 ||
		hasMotion
}

func (o *OverlayStore) hasAnyVisualStateLocked() bool {
	return (o.spotlightRect != nil && !o.spotlightRect.Empty()) ||
		len(o.numberedBadges) > 0 ||
		(o.ghostCursor != nil && len(o.ghostCursor.Waypoints) > 0) ||
		len(o.clickRipples) > 0 ||
		o.actionFeedback != nil ||
		o.systemFluidCursor != nil
}

func (o *OverlayStore) clearVisualsLocked() {
	o.spotlightRect = nil
	o.numberedBadges = nil
	o.ghostCursor = nil
	o.clickRipples = nil
	o.actionFeedback = nil
	o.systemFluidCursor = nil
	o.animProgress = 0
	o.announcement = ""
}

// clearForEpochQuiet advances epoch (if targetEpoch > o.epoch) and clears items and visual overlays cleanly.
// Strictly a NO-OP if targetEpoch < o.epoch so stale cleanup can NEVER wipe newer-epoch items (Codex P1-12).
// Caller MUST call o.notifySubscribers() outside any manager locks when changed == true.
func (o *OverlayStore) clearForEpochQuiet(targetEpoch uint64) (changed bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if targetEpoch < o.epoch {
		return false
	}
	if targetEpoch > o.epoch {
		o.epoch = targetEpoch
		o.items = make(map[string]dsl.AnnotationCommand)
		o.order = nil
		o.clearVisualsLocked()
		return true
	}
	if len(o.items) == 0 && len(o.order) == 0 && !o.hasAnyVisualStateLocked() && o.announcement == "" {
		return false
	}
	o.items = make(map[string]dsl.AnnotationCommand)
	o.order = nil
	o.clearVisualsLocked()
	return true
}

// OnEpochRevoked clears all prior annotations and visual overlays immediately upon monotonic epoch increment.
func (o *OverlayStore) OnEpochRevoked(newEpoch uint64) {
	changed := false
	o.mu.Lock()
	if newEpoch > o.epoch {
		o.epoch = newEpoch
		o.items = make(map[string]dsl.AnnotationCommand)
		o.order = nil
		o.clearVisualsLocked()
		changed = true
	}
	o.mu.Unlock()
	if changed {
		o.notifySubscribers()
	}
}

// SetSelfPollutionMarker toggles the M0 high-contrast verification marker used to
// programmatically detect whether own Overlay pixels leaked into raw screen capture.
func (o *OverlayStore) SetSelfPollutionMarker(enabled bool) {
	o.mu.Lock()
	changed := o.selfPollutionMarker != enabled
	o.selfPollutionMarker = enabled
	o.mu.Unlock()
	if changed {
		o.notifySubscribers()
	}
}

// SetSharingActive marks whether active live desktop screen sharing is running on this display.
// When false and no annotations or self-pollution marker exist, the full-screen overlay stays hidden.
func (o *OverlayStore) SetSharingActive(active bool) {
	o.mu.Lock()
	changed := o.sharingActive != active
	o.sharingActive = active
	o.mu.Unlock()
	if changed {
		o.notifySubscribers()
	}
}

// SharingActive reports whether live desktop sharing is active for this overlay surface.
func (o *OverlayStore) SharingActive() bool {
	o.mu.RLock()
	active := o.sharingActive
	o.mu.RUnlock()
	return active
}

// SetReduceMotion updates the app-level ReduceMotion preference honored alongside OS ReduceMotion (Audit P1-3).
func (o *OverlayStore) SetReduceMotion(reduce bool) {
	o.mu.Lock()
	changed := o.reduceMotion != reduce
	o.reduceMotion = reduce
	o.mu.Unlock()
	if changed {
		o.notifySubscribers()
	}
}

// ReduceMotion reports whether app-level ReduceMotion is enabled on this overlay surface.
func (o *OverlayStore) ReduceMotion() bool {
	o.mu.RLock()
	v := o.reduceMotion
	o.mu.RUnlock()
	return v
}

// SetSpotlightRect updates the click-through inverse spotlight cutout (deep-cloned).
func (o *OverlayStore) SetSpotlightRect(r *ui.Rect) {
	o.mu.Lock()
	if r == nil || r.Empty() || !isFiniteRect(*r) {
		o.spotlightRect = nil
	} else {
		cp := *r
		o.spotlightRect = &cp
	}
	o.mu.Unlock()
	o.notifySubscribers()
}

// SetNumberedBadges updates explicit numbered step badges rendered above overlay strokes (deep-cloned).
func (o *OverlayStore) SetNumberedBadges(badges []NumberedBadge) {
	o.mu.Lock()
	o.numberedBadges = slices.Clone(badges)
	o.mu.Unlock()
	o.notifySubscribers()
}

// SetGhostCursor updates the interpolated ghost cursor visual (deep-cloned).
func (o *OverlayStore) SetGhostCursor(gc *GhostCursorVisual) {
	o.mu.Lock()
	o.ghostCursor = cloneGhostCursor(gc)
	o.mu.Unlock()
	o.notifySubscribers()
}

// SetActionMotionMode updates the action motion mode preference on this overlay surface.
func (o *OverlayStore) SetActionMotionMode(mode config.ActionMotionMode) {
	o.mu.Lock()
	changed := o.actionMotionMode != mode
	o.actionMotionMode = mode
	o.mu.Unlock()
	if changed {
		o.notifySubscribers()
	}
}

func (o *OverlayStore) setActionMotionModeQuiet(mode config.ActionMotionMode) bool {
	o.mu.Lock()
	changed := o.actionMotionMode != mode
	o.actionMotionMode = mode
	o.mu.Unlock()
	return changed
}

// ActionMotionMode returns the configured action motion mode on this overlay surface.
func (o *OverlayStore) ActionMotionMode() config.ActionMotionMode {
	o.mu.RLock()
	mode := o.actionMotionMode
	o.mu.RUnlock()
	return mode
}

// SetActionFeedback updates the M1.5 action execution feedback visual (deep-cloned).
func (o *OverlayStore) SetActionFeedback(fb *ActionFeedbackVisual) {
	o.mu.Lock()
	o.actionFeedback = cloneActionFeedback(fb)
	o.mu.Unlock()
	o.notifySubscribers()
}

func (o *OverlayStore) setActionFeedbackQuiet(fb *ActionFeedbackVisual) bool {
	o.mu.Lock()
	next := cloneActionFeedback(fb)
	changed := !equalActionFeedback(o.actionFeedback, next)
	o.actionFeedback = next
	o.mu.Unlock()
	return changed
}

// SetSystemFluidCursor updates the optional experimental Windows FluidCursor overlay visual (deep-cloned).
func (o *OverlayStore) SetSystemFluidCursor(sfc *SystemFluidCursorVisual) {
	o.mu.Lock()
	next := cloneSystemFluidCursor(sfc)
	changed := !equalSystemFluidCursor(o.systemFluidCursor, next)
	o.systemFluidCursor = next
	o.mu.Unlock()
	if changed {
		o.notifySubscribers()
	}
}

func (o *OverlayStore) setSystemFluidCursorQuiet(sfc *SystemFluidCursorVisual) bool {
	o.mu.Lock()
	next := cloneSystemFluidCursor(sfc)
	changed := !equalSystemFluidCursor(o.systemFluidCursor, next)
	o.systemFluidCursor = next
	o.mu.Unlock()
	return changed
}

func (o *OverlayStore) setGhostCursorAndRipplesQuiet(gc *GhostCursorVisual, ripples []ClickRippleVisual) {
	o.mu.Lock()
	o.ghostCursor = cloneGhostCursor(gc)
	o.clickRipples = slices.Clone(ripples)
	o.mu.Unlock()
}

// SetClickRipples updates concentric click ripple visuals (deep-cloned).
func (o *OverlayStore) SetClickRipples(ripples []ClickRippleVisual) {
	o.mu.Lock()
	o.clickRipples = slices.Clone(ripples)
	o.mu.Unlock()
	o.notifySubscribers()
}

// SetAnimProgress updates progressive polyline draw progress in [0,1].
func (o *OverlayStore) SetAnimProgress(progress float64) {
	o.mu.Lock()
	changed := o.animProgress != progress
	o.animProgress = progress
	o.mu.Unlock()
	if changed {
		o.notifySubscribers()
	}
}

// SetHighContrast updates high-contrast overlay styling.
func (o *OverlayStore) SetHighContrast(enabled bool) {
	o.mu.Lock()
	changed := o.highContrast != enabled
	o.highContrast = enabled
	o.mu.Unlock()
	if changed {
		o.notifySubscribers()
	}
}

// SetReducedTransparency updates solid-fill card opacity override.
func (o *OverlayStore) SetReducedTransparency(enabled bool) {
	o.mu.Lock()
	changed := o.reducedTransparency != enabled
	o.reducedTransparency = enabled
	o.mu.Unlock()
	if changed {
		o.notifySubscribers()
	}
}

// SetAnnouncement updates the privacy-safe overlay status announcement string.
func (o *OverlayStore) SetAnnouncement(msg string) {
	o.mu.Lock()
	changed := o.announcement != msg
	o.announcement = msg
	o.mu.Unlock()
	if changed {
		o.notifySubscribers()
	}
}

func (o *OverlayStore) setAnnouncementQuiet(msg string) {
	o.mu.Lock()
	o.announcement = msg
	o.mu.Unlock()
}

// Announcement returns the current formatted overlay announcement string.
func (o *OverlayStore) Announcement() string {
	o.mu.RLock()
	msg := o.announcement
	o.mu.RUnlock()
	return msg
}

// VisualOptions returns a deep-copied snapshot of all overlay visual effect options.
func (o *OverlayStore) VisualOptions() OverlayPaintOptions {
	o.mu.RLock()
	defer o.mu.RUnlock()
	var spot *ui.Rect
	if o.spotlightRect != nil {
		cp := *o.spotlightRect
		spot = &cp
	}
	return OverlayPaintOptions{
		ReduceMotion:        o.reduceMotion,
		HighContrast:        o.highContrast,
		ReducedTransparency: o.reducedTransparency,
		ActionMotionMode:    o.actionMotionMode,
		Progress:            o.animProgress,
		SpotlightRect:       spot,
		Badges:              slices.Clone(o.numberedBadges),
		GhostCursor:         cloneGhostCursor(o.ghostCursor),
		ClickRipples:        slices.Clone(o.clickRipples),
		ActionFeedback:      cloneActionFeedback(o.actionFeedback),
		SystemFluidCursor:   cloneSystemFluidCursor(o.systemFluidCursor),
	}
}

// ShouldShow reports whether this overlay currently has anything visible to render
// (active screen sharing border, vector annotations, visual cues, or self-pollution marker).
func (o *OverlayStore) ShouldShow() bool {
	if o == nil {
		return false
	}
	o.mu.RLock()
	show := o.sharingActive || o.selfPollutionMarker || len(o.items) > 0 || o.hasVisualOverlaysLocked()
	o.mu.RUnlock()
	return show
}

// Snapshot returns a deep-copied, deterministic list of active annotations.
func (o *OverlayStore) Snapshot() (uint64, []dsl.AnnotationCommand, bool) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	out := make([]dsl.AnnotationCommand, 0, len(o.items))
	if len(o.order) == len(o.items) {
		for _, k := range o.order {
			if cmd, ok := o.items[k]; ok {
				out = append(out, cloneAnnotation(cmd))
			}
		}
	} else {
		keys := make([]string, 0, len(o.items))
		for k := range o.items {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out = append(out, cloneAnnotation(o.items[k]))
		}
	}
	return o.epoch, out, o.selfPollutionMarker
}

func cloneAnnotation(a dsl.AnnotationCommand) dsl.AnnotationCommand {
	a.Points = slices.Clone(a.Points)
	return a
}

// OverlayWindowOptions configures a permanently click-through, non-focusing transparent
// per-display overlay window sized and positioned to match the target display bounds.
func OverlayWindowOptions(displayID string, bounds mygo.Rectangle, store *OverlayStore) mygo.WindowOptions {
	w := bounds.Width
	h := bounds.Height
	if w <= 0 {
		w = 1280
	}
	if h <= 0 {
		h = 720
	}
	pos := &mygo.Point{X: bounds.X, Y: bounds.Y}
	return mygo.WindowOptions{
		Title:             "Dive Makeup Overlay " + displayID,
		Width:             w,
		Height:            h,
		Position:          pos,
		Hidden:            store == nil || !store.ShouldShow(),
		Frameless:         true,
		Transparent:       true,
		DisableShadow:     true,
		AlwaysOnTop:       true,
		SkipTaskbar:       true,
		DisableResize:     true,
		DisableFocus:      true,
		IgnoreMouseEvents: true,
		Panel:             true,
		Content:           ui.View(func() { RenderOverlay(store) }),
	}
}

// applyTransparentRoot clears MyGo's default opaque theme background on both light/dark
// themes and the implicit root element so Transparent windows emit true Alpha==0 pixels
// everywhere nothing is drawn (preventing an opaque white surface covering the desktop).
func applyTransparentRoot(ctx *ui.Context, darkControls bool) {
	if ctx == nil {
		return
	}
	if darkControls {
		dark := *ui.DarkTheme()
		dark.Background = s.Transparent
		ctx.SetThemes(&dark, &dark)
	} else {
		light := *ui.LightTheme()
		dark := *ui.DarkTheme()
		light.Background = s.Transparent
		dark.Background = s.Transparent
		ctx.SetThemes(&light, &dark)
	}
	ctx.Root().Style(s.Background(s.Transparent))
}

var (
	overlayRoot = s.Of(
		s.Width(s.Fill),
		s.Height(s.Fill),
		s.Padding(0),
		s.Background(s.Transparent),
	)
	markerBadge = s.Of(
		s.Position(s.Absolute),
		s.Top(12),
		s.Left(12),
		s.Padding(s.Pad(4, 10)),
		s.Radius(6),
		s.Background(s.Hex("#FF00FF")),
		s.TextColor(s.Hex("#000000")),
		s.FontSize(11),
	)
)

// OverlayState holds UI-thread-only reactive signals for overlay visual effects and announcements.
// All mutations MUST execute on the owning window's UI thread via ui.Context.Post.
type OverlayState struct {
	SpotlightRect       *ui.Signal[*ui.Rect]
	NumberedBadges      *ui.Signal[[]NumberedBadge]
	GhostCursor         *ui.Signal[*GhostCursorVisual]
	ClickRipples        *ui.Signal[[]ClickRippleVisual]
	ActionMotionMode    *ui.Signal[config.ActionMotionMode]
	ActionFeedback      *ui.Signal[*ActionFeedbackVisual]
	SystemFluidCursor   *ui.Signal[*SystemFluidCursorVisual]
	AnimProgress        *ui.Signal[float64]
	HighContrast        *ui.Signal[bool]
	ReducedTransparency *ui.Signal[bool]
	Announcement        *ui.Signal[string]
}

// NewOverlayState initializes UI-thread reactive signals for overlay motion and high-contrast visuals.
func NewOverlayState() *OverlayState {
	return newOverlayStateFromStore(nil)
}

func newOverlayStateFromStore(store *OverlayStore) *OverlayState {
	var opts OverlayPaintOptions
	var ann string
	if store != nil {
		opts = store.VisualOptions()
		ann = store.Announcement()
	} else {
		opts.Progress = 1.0
	}
	return &OverlayState{
		SpotlightRect: ui.NewSignalFunc[*ui.Rect](opts.SpotlightRect, func(a, b *ui.Rect) bool {
			if a == nil || b == nil {
				return a == b
			}
			return *a == *b
		}),
		NumberedBadges: ui.NewSignalFunc[[]NumberedBadge](opts.Badges, slices.Equal),
		GhostCursor: ui.NewSignalFunc[*GhostCursorVisual](opts.GhostCursor, func(a, b *GhostCursorVisual) bool {
			if a == nil || b == nil {
				return a == b
			}
			return a.Progress == b.Progress &&
				a.Color == b.Color &&
				a.Label == b.Label &&
				equalFloat64Ptr(a.PillOpacity, b.PillOpacity) &&
				slices.Equal(a.Waypoints, b.Waypoints)
		}),
		ClickRipples:        ui.NewSignalFunc[[]ClickRippleVisual](opts.ClickRipples, slices.Equal),
		ActionMotionMode:    ui.NewSignal(opts.ActionMotionMode),
		ActionFeedback:      ui.NewSignalFunc[*ActionFeedbackVisual](opts.ActionFeedback, equalActionFeedback),
		SystemFluidCursor:   ui.NewSignalFunc[*SystemFluidCursorVisual](opts.SystemFluidCursor, equalSystemFluidCursor),
		AnimProgress:        ui.NewSignal(opts.Progress),
		HighContrast:        ui.NewSignal(opts.HighContrast),
		ReducedTransparency: ui.NewSignal(opts.ReducedTransparency),
		Announcement:        ui.NewSignal(ann),
	}
}

// SyncFromStore copies a deep-cloned visual snapshot from store onto this UI-thread state.
func (st *OverlayState) SyncFromStore(store *OverlayStore) {
	if st == nil || store == nil {
		return
	}
	opts := store.VisualOptions()
	st.SpotlightRect.Set(opts.SpotlightRect)
	st.NumberedBadges.Set(opts.Badges)
	st.GhostCursor.Set(opts.GhostCursor)
	st.ClickRipples.Set(opts.ClickRipples)
	st.ActionMotionMode.Set(opts.ActionMotionMode)
	st.ActionFeedback.Set(opts.ActionFeedback)
	st.SystemFluidCursor.Set(opts.SystemFluidCursor)
	st.AnimProgress.Set(opts.Progress)
	st.HighContrast.Set(opts.HighContrast)
	st.ReducedTransparency.Set(opts.ReducedTransparency)
	st.Announcement.Set(store.Announcement())
}

// PaintOptions reads all reactive signals into an OverlayPaintOptions value.
func (st *OverlayState) PaintOptions(reduceMotion bool) OverlayPaintOptions {
	if st == nil {
		return OverlayPaintOptions{ReduceMotion: reduceMotion}
	}
	return OverlayPaintOptions{
		ReduceMotion:        reduceMotion,
		HighContrast:        st.HighContrast.Get(),
		ReducedTransparency: st.ReducedTransparency.Get(),
		ActionMotionMode:    st.ActionMotionMode.Get(),
		Progress:            st.AnimProgress.Get(),
		SpotlightRect:       st.SpotlightRect.Get(),
		Badges:              st.NumberedBadges.Get(),
		GhostCursor:         st.GhostCursor.Get(),
		ClickRipples:        st.ClickRipples.Get(),
		ActionFeedback:      st.ActionFeedback.Get(),
		SystemFluidCursor:   st.SystemFluidCursor.Get(),
	}
}

// RenderOverlay renders the active sharing border, optional M0 self-pollution marker,
// spotlight scrim, numbered badges, ghost cursor, ripples, and GPU vector read-only annotations
// directly in exact OverlayLocal DIP coordinates.
// Store mutations from any goroutine are coalesced and marshaled strictly onto the UI thread
// via ui.Current().Post(...), repainting the GPU canvas and refreshing assistive-tech nodes.
func RenderOverlay(store *OverlayStore) {
	ctx := ui.Current()
	applyTransparentRoot(ctx, false)
	version := ui.NewSignal(0)
	state := newOverlayStateFromStore(store)
	var pending atomic.Bool
	var closed atomic.Bool

	canvas := ui.Box().Style(overlayRoot).Draw(func(p *ui.Painter, r ui.Rect) {
		_, items, marker := store.Snapshot()
		opts := state.PaintOptions(p.ReduceMotion() || store.ReduceMotion())
		if store.SharingActive() || marker || len(items) > 0 || opts.hasVisualEffects() {
			PaintOverlayBorder(p, r)
		}
		PaintAnnotationsWithOptions(p, r, items, opts)
	})

	unsub := store.Subscribe(func() {
		if closed.Load() {
			return
		}
		if pending.CompareAndSwap(false, true) {
			ctx.Post(func() {
				pending.Store(false)
				if closed.Load() {
					return
				}
				state.SyncFromStore(store)
				version.Update(func(v int) int { return v + 1 })
				canvas.Repaint()
			})
		}
	})
	ui.OnCleanup(func() {
		closed.Store(true)
		unsub()
	})

	canvas.Children(func() {
		ui.Dynamic(func() {
			_ = version.Get()
			sz := ctx.Size().Get()
			winBounds := ui.Rect{X: 0, Y: 0, W: sz.Width, H: sz.Height}
			_, items, marker := store.Snapshot()
			if marker {
				ui.Text("M0-SELF-POLLUTION-MARKER").Style(markerBadge)
			}
			if ann := state.Announcement.Get(); ann != "" {
				ui.Box().Style(s.Of(
					s.Position(s.Absolute),
					s.Left(0),
					s.Top(0),
					s.Width(1),
					s.Height(1),
					s.Background(s.Transparent),
				)).Label(ann)
			}
			avoidRegions := collectCardAvoidRegions(winBounds, items, state.SpotlightRect.Get())
			for _, item := range items {
				desc := formatAnnotation(item)
				x, y, w, h := AnnotationAccessibleBoundsInWithAvoid(winBounds, item, ctx, avoidRegions)
				ui.Box().Style(s.Of(
					s.Position(s.Absolute),
					s.Left(x),
					s.Top(y),
					s.Width(w),
					s.Height(h),
					s.Background(s.Transparent),
				)).Label(desc)
			}
		})
	})
}

func formatAnnotation(a dsl.AnnotationCommand) string {
	switch a.Op {
	case dsl.AnnotLabel, dsl.AnnotPlatter:
		return fmt.Sprintf("[%s] %s", a.ID, a.Text)
	case dsl.AnnotPointer:
		if len(a.Points) > 0 {
			return fmt.Sprintf("[%s] pointer(%.0f,%.0f)", a.ID, a.Points[0].X, a.Points[0].Y)
		}
	case dsl.AnnotCircle:
		if len(a.Points) > 0 {
			return fmt.Sprintf("[%s] circle(%.0f,%.0f r=%.0f)", a.ID, a.Points[0].X, a.Points[0].Y, a.Radius)
		}
	case dsl.AnnotRect:
		if len(a.Points) >= 2 {
			return fmt.Sprintf("[%s] rect(%.0f,%.0f-%.0f,%.0f)", a.ID, a.Points[0].X, a.Points[0].Y, a.Points[1].X, a.Points[1].Y)
		}
	case dsl.AnnotArc:
		if len(a.Points) > 0 {
			return fmt.Sprintf("[%s] arc(%.0f,%.0f r=%.0f %.0f..%.0f)", a.ID, a.Points[0].X, a.Points[0].Y, a.Radius, a.StartAngle, a.EndAngle)
		}
	}
	return fmt.Sprintf("[%s] %s", a.ID, a.Op)
}
