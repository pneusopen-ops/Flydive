package ui

import (
	"math"
	"strconv"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/web-casa/divemakeup/internal/config"
	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/dsl"
)

const (
	overlayBorderWidth   float32 = 2
	overlayHaloWidth     float32 = 8
	overlayStrokeWidth   float32 = 3
	overlayRectStroke    float32 = 2.5
	overlayArrowMinLen   float32 = 14
	overlayArrowWingLen  float32 = 11
	overlayMaxLabelW     float32 = 320
	overlayArrowSpread           = 28.0 * math.Pi / 180.0
	overlayMaxArcSteps           = 512
	overlayMinArcSteps           = 16
	overlayBadgeRadius   float32 = 12
	fluidMorphStartSpeed         = 240.0
	fluidMorphFullSpeed          = 1050.0
	fluidMorphSpeedSpan          = fluidMorphFullSpeed - fluidMorphStartSpeed
	fluidCometMaxHeadW   float32 = 10.5
	fluidCometMinTailW   float32 = 1.8
	fluidCometPeakAlpha  float32 = 0.44
	fluidDartMeltCut             = 0.85
)

var (
	overlayBorderColor   = s.RGBA(59, 130, 246, 0.78)
	overlayCardFill      = s.RGBA(17, 24, 39, 0.90)
	overlayCardTextColor = s.Hex("#F9FAFB")
	overlayLabelTextAttr = s.Of(s.FontSize(12))
	overlayPlatterAttr   = s.Of(s.FontSize(13))
	overlayBadgeTextAttr = s.Of(s.FontSize(12), s.FontWeight(700))
)

// NumberedBadge renders a high-contrast 24px circular numbered step marker above overlay strokes.
type NumberedBadge struct {
	Number int
	X      float64
	Y      float64
	Color  string
}

// GhostCursorVisual renders a smoothly interpolated virtual pointer dart and subtle trail along waypoints.
type GhostCursorVisual struct {
	Waypoints   []domain.Point
	Progress    float64
	Color       string
	Label       string
	PillOpacity *float64 // nil means 1.0 (fully opaque); explicit [0,1] modulates pill fade-out
}

// ClickRippleVisual renders expanding 270-degree open guidance ring ripples (static single arc under subtle/ReduceMotion).
type ClickRippleVisual struct {
	X        float64
	Y        float64
	Progress float64
	Color    string
}

// ActionFeedbackVisual renders M1.5 action-execution lifecycle cues without replacing the OS cursor.
type ActionFeedbackVisual struct {
	Phase         string       // "idle", "thinking", "pending_approval", "executing", "completed", "denied", "takeover"
	ActionKind    string       // "click", "double_click", "right_click", "drag", "scroll", "hotkey", "type", "focus_window", "open_url", "open_app"
	From          domain.Point // Optional drag origin
	Target        domain.Point // Target point in overlay DIP coordinates
	TargetRect    *domain.Rect // Optional target bounding box
	Progress      float64      // [0,1] animation progress
	PillAlpha     float64      // [0,1] pill opacity for calm fade-out (0 defaults to 1.0; <0 hides)
	BadgeText     string       // Sanitized micro-label (NEVER plaintext typing/secrets)
	Lang          Language
	GlideOrigin   *domain.Point  // Optional prior cursor anchor for FluidCursor comet glide
	GlideProgress float64        // [0..1] during comet approach; 0 or >= 1 means arrived at Target
	MorphFactor   float64        // [0..1] speed-driven comet fusion factor (0 = crisp dart/ring, 1 = sleek comet)
	SpinAngleDeg  float64        // Continuous rotation angle in degrees for "thinking" 270° scan ring
	CursorFollow        bool           // True when actively following the live mouse cursor (Option 1A companion)
	SuppressAutoGlide   bool           // Prevent manager-generated glide from the live user cursor to an AI target
	Trail         []domain.Point // Recent sampled overlay DIP positions (oldest -> newest) for the cursor motion ribbon
	SpeedPxSec    float64        // Instantaneous logical cursor speed (px/s) driving comet ribbon fusion
}

// SystemFluidCursorVisual renders the optional experimental Windows FluidCursor comet trail
// and shape-morphing pointer follower on the transparent click-through overlay (v0.7.8 Option 2B).
type SystemFluidCursorVisual struct {
	Position   domain.Point
	Trail      []domain.Point // Recent sampled cursor positions (oldest -> newest)
	SpeedPxSec float64        // Instantaneous logical speed (px/s) driving comet morph [240..1050]
	Shape      string         // "arrow" (default), "ibeam", "hand", "crosshair", "resize_ew", "resize_ns"
	ClickPulse float64        // [0,1] active click micro-press & soft halo pulse (0 = none)
	Preset     string         // "skydive" (default ice-blue), "mist", "obsidian"
}

// OverlayPaintOptions configures spotlight scrim, numbered badges, ghost cursor, ripples, action feedback,
// optional experimental system FluidCursor, progressive polyline drawing, and accessibility contrast overrides.
type OverlayPaintOptions struct {
	ReduceMotion        bool
	HighContrast        bool
	ReducedTransparency bool
	ActionMotionMode    config.ActionMotionMode
	Progress            float64 // [0,1]; <=0 or >=1 or ReduceMotion renders full 1.0
	SpotlightRect       *ui.Rect
	Badges              []NumberedBadge
	GhostCursor         *GhostCursorVisual
	ClickRipples        []ClickRippleVisual
	ActionFeedback      *ActionFeedbackVisual
	SystemFluidCursor   *SystemFluidCursorVisual
}

func resolveEffectiveActionMotion(mode config.ActionMotionMode, reduceMotion bool) string {
	switch mode {
	case config.ActionMotionOff:
		return "off"
	case config.ActionMotionSubtle:
		return "subtle"
	case config.ActionMotionFull:
		return "full"
	default: // "" or config.ActionMotionFollowSystem
		if reduceMotion {
			return "subtle"
		}
		return "full"
	}
}

func isActiveActionPhase(phase string) bool {
	switch phase {
	case "thinking", "pending_approval", "executing", "completed", "denied", "takeover":
		return true
	default:
		return false
	}
}

func fluidMorphFactor(speedPxSec float64) float64 {
	if !isFiniteFloat64(speedPxSec) || speedPxSec <= fluidMorphStartSpeed {
		return 0
	}
	return clamp01Finite((speedPxSec-fluidMorphStartSpeed)/fluidMorphSpeedSpan, 0)
}

func clamp01Finite(v, fallback float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fallback
	}
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func effectiveActionPillAlpha(alpha float64) float32 {
	if math.IsNaN(alpha) || math.IsInf(alpha, 0) || alpha == 0 {
		return 1.0
	}
	if alpha < 0 {
		return 0
	}
	if alpha > 1 {
		return 1.0
	}
	return float32(alpha)
}

func (o OverlayPaintOptions) hasVisualEffects() bool {
	effMotion := resolveEffectiveActionMotion(o.ActionMotionMode, o.ReduceMotion)
	hasMotion := effMotion != "off" &&
		((o.GhostCursor != nil && len(o.ghostCursorWaypoints()) > 0) ||
			len(o.ClickRipples) > 0 ||
			(o.ActionFeedback != nil && isActiveActionPhase(o.ActionFeedback.Phase)) ||
			(o.SystemFluidCursor != nil && o.SystemFluidCursor.Position.Valid()))
	return (o.SpotlightRect != nil && !o.SpotlightRect.Empty()) ||
		len(o.Badges) > 0 ||
		hasMotion
}

func (o OverlayPaintOptions) ghostCursorWaypoints() []domain.Point {
	if o.GhostCursor == nil {
		return nil
	}
	return o.GhostCursor.Waypoints
}

type overlayContrastPalette struct {
	tokens     AccessibilityTokens
	strokeW    float32
	rectStroke float32
	whiteHalo  s.Color
	darkRim    s.Color
}

func resolveOverlayPalette(opts OverlayPaintOptions) overlayContrastPalette {
	tok := ResolveAccessibilityTokens(opts.HighContrast, opts.ReducedTransparency)
	strokeW := overlayStrokeWidth
	rectStroke := overlayRectStroke
	whiteAlpha := float32(0.92)
	darkAlpha := float32(0.50)
	if opts.HighContrast {
		strokeW += tok.BorderWidthPx * 0.5
		rectStroke += tok.BorderWidthPx * 0.5
		whiteAlpha = 1.0
		darkAlpha = 0.78
	}
	return overlayContrastPalette{
		tokens:     tok,
		strokeW:    strokeW,
		rectStroke: rectStroke,
		whiteHalo:  s.RGBA(255, 255, 255, whiteAlpha),
		darkRim:    s.RGBA(15, 23, 42, darkAlpha),
	}
}

func effectiveStrokeProgress(progress float64, reduceMotion bool) float64 {
	if reduceMotion || math.IsNaN(progress) || math.IsInf(progress, 0) || progress <= 0 || progress >= 1.0 {
		return 1.0
	}
	return progress
}

func isFiniteRect(r ui.Rect) bool {
	return isFiniteFloat64(float64(r.X)) &&
		isFiniteFloat64(float64(r.Y)) &&
		isFiniteFloat64(float64(r.W)) &&
		isFiniteFloat64(float64(r.H))
}

// ParseAnnotationColor parses a validated annotation hex color with safe fallback to DefaultAnnotationColor.
func ParseAnnotationColor(raw string) s.Color {
	if c, err := s.ParseHex(raw); err == nil {
		return c
	}
	return s.Hex(dsl.DefaultAnnotationColor)
}

// PaintOverlayBorder paints the crisp active-sharing border around the overlay window bounds.
func PaintOverlayBorder(p *ui.Painter, bounds ui.Rect) {
	if p == nil || bounds.Empty() {
		return
	}
	p.Border(bounds, overlayBorderColor, overlayBorderWidth, 0)
}

// PaintSpotlightScrim draws a click-through 4-rectangle inverse scrim strictly outside spotRect.
// It NEVER uses Element.Mask (which breaks click-through) and NEVER calls Painter.Hole after marks.
func PaintSpotlightScrim(p *ui.Painter, bounds, spotRect ui.Rect, highContrast bool) {
	if p == nil || bounds.Empty() || spotRect.Empty() || !isFiniteRect(bounds) || !isFiniteRect(spotRect) {
		return
	}
	bx0, by0 := bounds.X, bounds.Y
	bx1, by1 := bounds.X+bounds.W, bounds.Y+bounds.H
	sx0 := clampFloat32(spotRect.X, bx0, bx1)
	sy0 := clampFloat32(spotRect.Y, by0, by1)
	sx1 := clampFloat32(spotRect.X+spotRect.W, bx0, bx1)
	sy1 := clampFloat32(spotRect.Y+spotRect.H, by0, by1)
	if sx1 <= sx0 || sy1 <= sy0 {
		return
	}
	spot := ui.Rect{X: sx0, Y: sy0, W: sx1 - sx0, H: sy1 - sy0}

	scrimAlpha := float32(0.42)
	if highContrast {
		scrimAlpha = 0.62
	}
	scrimColor := s.RGBA(8, 13, 26, scrimAlpha)

	// Four strictly non-overlapping rectangles around spotRect: top, bottom, left, right.
	if sy0 > by0 {
		p.Fill(ui.Rect{X: bx0, Y: by0, W: bounds.W, H: sy0 - by0}, scrimColor, 0)
	}
	if by1 > sy1 {
		p.Fill(ui.Rect{X: bx0, Y: sy1, W: bounds.W, H: by1 - sy1}, scrimColor, 0)
	}
	if sx0 > bx0 {
		p.Fill(ui.Rect{X: bx0, Y: sy0, W: sx0 - bx0, H: spot.H}, scrimColor, 0)
	}
	if bx1 > sx1 {
		p.Fill(ui.Rect{X: sx1, Y: sy0, W: bx1 - sx1, H: spot.H}, scrimColor, 0)
	}

	outerHalo := ui.Rect{
		X: clampFloat32(spot.X-2, bx0, bx1),
		Y: clampFloat32(spot.Y-2, by0, by1),
		W: clampFloat32(spot.W+4, 0, bounds.W),
		H: clampFloat32(spot.H+4, 0, bounds.H),
	}
	borderW := float32(2)
	if highContrast {
		borderW = 2.5
	}
	p.Border(outerHalo, s.RGBA(255, 255, 255, 0.94), 2, 4)
	p.Border(spot, s.Hex("#2563EB"), borderW, 4)
}

// PaintAnnotations renders all 7 read-only Tutor annotation primitives directly onto the GPU
// canvas in exact OverlayLocal DIPs, honoring OS ReduceMotion preferences.
func PaintAnnotations(p *ui.Painter, bounds ui.Rect, items []dsl.AnnotationCommand, reduceMotion bool) {
	PaintAnnotationsWithOptions(p, bounds, items, OverlayPaintOptions{ReduceMotion: reduceMotion})
}

// PaintAnnotationsWithOptions paints the click-through spotlight scrim first, then dual-stroke
// high-contrast annotations (with progressive polyline interpolation and smart obstacle-avoiding
// label placement), then click ripples, ghost cursor, and finally numbered step badges on top.
func PaintAnnotationsWithOptions(p *ui.Painter, bounds ui.Rect, items []dsl.AnnotationCommand, opts OverlayPaintOptions) {
	if p == nil || bounds.Empty() {
		return
	}
	if len(items) == 0 && !opts.hasVisualEffects() {
		return
	}
	scale := float64(p.Scale())
	if scale <= 0 || math.IsNaN(scale) || math.IsInf(scale, 0) {
		scale = 2.0
	}
	pal := resolveOverlayPalette(opts)
	effProgress := effectiveStrokeProgress(opts.Progress, opts.ReduceMotion)

	// 1. Click-through 4-rectangle inverse spotlight scrim MUST paint BEFORE any marks or badges.
	if opts.SpotlightRect != nil && !opts.SpotlightRect.Empty() {
		PaintSpotlightScrim(p, bounds, *opts.SpotlightRect, opts.HighContrast)
	}

	// Collect obstacle bounds so label/platter cards dodge target shapes cleanly.
	avoidRegions := collectCardAvoidRegions(bounds, items, opts.SpotlightRect)
	autoBadges := make([]NumberedBadge, 0)

	// 2. Dual-stroke high-contrast annotation primitives.
	for _, item := range items {
		col := ParseAnnotationColor(item.Color)
		switch item.Op {
		case dsl.AnnotCircle:
			paintCircle(p, bounds, item, col, opts.ReduceMotion, pal)
		case dsl.AnnotRect:
			paintRect(p, bounds, item, col, pal)
		case dsl.AnnotLine:
			paintLine(p, bounds, item, col, pal)
		case dsl.AnnotPolyline:
			paintPolyline(p, bounds, item, col, effProgress, opts.ReduceMotion, pal)
		case dsl.AnnotArc:
			paintArc(p, bounds, item, col, scale, pal)
		case dsl.AnnotLabel:
			card := paintCard(p, bounds, item, col, false, pal, avoidRegions)
			if num, ok := extractLeadingBadgeNumber(item.Text); ok && !card.Empty() {
				autoBadges = append(autoBadges, NumberedBadge{
					Number: num,
					X:      float64(card.X - bounds.X + 4),
					Y:      float64(card.Y - bounds.Y + 4),
					Color:  item.Color,
				})
			}
			continue
		case dsl.AnnotPlatter:
			card := paintCard(p, bounds, item, col, true, pal, avoidRegions)
			if num, ok := extractLeadingBadgeNumber(item.Text); ok && !card.Empty() {
				autoBadges = append(autoBadges, NumberedBadge{
					Number: num,
					X:      float64(card.X - bounds.X + 4),
					Y:      float64(card.Y - bounds.Y + 4),
					Color:  item.Color,
				})
			}
			continue
		case dsl.AnnotPointer:
			paintPointer(p, bounds, item, col, opts.ReduceMotion, pal)
		}
		if len(item.Points) >= 1 {
			if num, ok := extractLeadingBadgeNumber(item.Text); ok {
				autoBadges = append(autoBadges, NumberedBadge{
					Number: num,
					X:      item.Points[0].X,
					Y:      item.Points[0].Y,
					Color:  item.Color,
				})
			}
		}
	}

	// 3. Expanding 270-degree open guidance ring ripples (suppressed when action motion is "off").
	effMotion := resolveEffectiveActionMotion(opts.ActionMotionMode, opts.ReduceMotion)
	if effMotion != "off" {
		for _, ripple := range opts.ClickRipples {
			paintClickRipple(p, bounds, ripple, opts, pal)
		}

		// 4. Smoothly interpolated Dive Logo ghost cursor dart + trail along waypoints.
		if opts.GhostCursor != nil {
			paintGhostCursor(p, bounds, opts.GhostCursor, opts, pal)
		}

		// 5. M1.5 action execution feedback (thinking / pending_approval / executing / completed / denied / takeover).
		if opts.ActionFeedback != nil {
			paintActionFeedback(p, bounds, opts.ActionFeedback, opts, pal, effMotion)
		}

		// 5b. Optional experimental Windows System FluidCursor (yields automatically whenever AI feedback or GhostCursor is active).
		if opts.SystemFluidCursor != nil && opts.ActionFeedback == nil && opts.GhostCursor == nil {
			paintSystemFluidCursor(p, bounds, opts.SystemFluidCursor, pal, effMotion)
		}
	}

	// 6. Numbered badges ALWAYS paint last so step digits stay crisp and unobscured.
	for _, badge := range opts.Badges {
		paintBadge(p, bounds, badge, opts.HighContrast)
	}
	for _, auto := range autoBadges {
		if !hasBadgeNear(opts.Badges, auto) {
			paintBadge(p, bounds, auto, opts.HighContrast)
		}
	}
}

func collectCardAvoidRegions(bounds ui.Rect, items []dsl.AnnotationCommand, spotlight *ui.Rect) []AvoidRegion {
	regions := liveBarAvoidRegions(bounds)
	boundsArea := float64(bounds.W) * float64(bounds.H)
	if spotlight != nil && !spotlight.Empty() && isFiniteRect(*spotlight) && boundsArea > 0 {
		spotArea := float64(spotlight.W) * float64(spotlight.H)
		if spotArea < boundsArea*0.55 {
			regions = append(regions, AvoidRegion{
				Rect: domain.Rect{
					X:      float64(spotlight.X),
					Y:      float64(spotlight.Y),
					Width:  float64(spotlight.W),
					Height: float64(spotlight.H),
				},
				Kind: RegionInputField,
			})
		}
	}
	for _, item := range items {
		switch item.Op {
		case dsl.AnnotCircle:
			if len(item.Points) >= 1 && item.Radius > 0 && isFiniteFloat64(item.Radius) {
				r := item.Radius + float64(overlayHaloWidth/2)
				regions = append(regions, AvoidRegion{
					Rect: domain.Rect{
						X:      float64(bounds.X) + item.Points[0].X - r,
						Y:      float64(bounds.Y) + item.Points[0].Y - r,
						Width:  r * 2,
						Height: r * 2,
					},
					Kind: RegionInputField,
				})
			}
		case dsl.AnnotRect:
			if len(item.Points) >= 2 {
				x0 := math.Min(item.Points[0].X, item.Points[1].X)
				y0 := math.Min(item.Points[0].Y, item.Points[1].Y)
				w := math.Abs(item.Points[1].X - item.Points[0].X)
				h := math.Abs(item.Points[1].Y - item.Points[0].Y)
				if w > 0 && h > 0 {
					regions = append(regions, AvoidRegion{
						Rect: domain.Rect{
							X:      float64(bounds.X) + x0,
							Y:      float64(bounds.Y) + y0,
							Width:  w,
							Height: h,
						},
						Kind: RegionInputField,
					})
				}
			}
		}
	}
	return regions
}

func liveBarAvoidRegions(bounds ui.Rect) []AvoidRegion {
	if bounds.W >= 900 && bounds.H >= 500 {
		barLeft := float64(bounds.X+(bounds.W-740)/2) - 8
		return []AvoidRegion{{
			Rect: domain.Rect{
				X:      barLeft,
				Y:      float64(bounds.Y),
				Width:  756,
				Height: 124,
			},
			Kind: RegionModal,
		}}
	}
	return nil
}

func extractLeadingBadgeNumber(text string) (int, bool) {
	trimmed := strings.TrimLeft(text, " \t\r\n")
	if len(trimmed) >= 3 && trimmed[0] == '[' && trimmed[1] >= '1' && trimmed[1] <= '9' && trimmed[2] == ']' {
		return int(trimmed[1] - '0'), true
	}
	return 0, false
}

func hasBadgeNear(existing []NumberedBadge, candidate NumberedBadge) bool {
	for _, b := range existing {
		if b.Number == candidate.Number && math.Hypot(b.X-candidate.X, b.Y-candidate.Y) <= 16 {
			return true
		}
	}
	return false
}

func strokeDualContrastPath(p *ui.Painter, path *ui.Path, col s.Color, pal overlayContrastPalette) {
	p.StrokePath(path, pal.strokeW+6, pal.darkRim)
	p.StrokePath(path, pal.strokeW+3.5, pal.whiteHalo)
	p.StrokePath(path, pal.strokeW, col.Alpha(0.96))
}

func strokeDualContrastPolyline(p *ui.Painter, pts [][2]float32, col s.Color, pal overlayContrastPalette) {
	p.StrokePolyline(pts, pal.strokeW+6, pal.darkRim)
	p.StrokePolyline(pts, pal.strokeW+3.5, pal.whiteHalo)
	p.StrokePolyline(pts, pal.strokeW, col.Alpha(0.96))
}

func paintLogoCursorDart(p *ui.Painter, tipX, tipY, sizeDIP float32, fillCol s.Color, pal overlayContrastPalette, alpha float32) {
	paintLogoCursorDartRotated(p, tipX, tipY, sizeDIP, 0, fillCol, pal, alpha)
}

func paintLogoCursorDartRotated(p *ui.Painter, tipX, tipY, sizeDIP float32, rotRad float64, fillCol s.Color, pal overlayContrastPalette, alpha float32) {
	if p == nil || alpha <= 0.01 {
		return
	}
	var dart *ui.Path
	if math.Abs(rotRad) <= 1e-4 {
		dart = BuildLogoCursorDartPath(tipX, tipY, sizeDIP)
	} else if isFiniteFloat64(rotRad) {
		pts := BuildLogoCursorDartPoints(0, 0, sizeDIP)
		if len(pts) >= 3 {
			cosA, sinA := math.Cos(rotRad), math.Sin(rotRad)
			path := (&ui.Path{}).Cap(ui.RoundCap).Join(ui.RoundJoin)
			for i, pt := range pts {
				rx := float32(float64(pt[0])*cosA-float64(pt[1])*sinA) + tipX
				ry := float32(float64(pt[0])*sinA+float64(pt[1])*cosA) + tipY
				if i == 0 {
					path.MoveTo(rx, ry)
				} else {
					path.LineTo(rx, ry)
				}
			}
			dart = path.Close()
		}
	}
	if dart == nil {
		return
	}
	darkCol := s.RGBA(pal.darkRim.R, pal.darkRim.G, pal.darkRim.B, (float32(pal.darkRim.A)/255.0)*alpha)
	haloCol := s.RGBA(pal.whiteHalo.R, pal.whiteHalo.G, pal.whiteHalo.B, (float32(pal.whiteHalo.A)/255.0)*alpha)
	p.StrokePath(dart, 5.4, darkCol)
	p.StrokePath(dart, 3.6, haloCol)
	p.FillPath(dart, fillCol.Alpha(0.96*alpha))
	p.StrokePath(dart, 1.3, haloCol)
}

func paintPointer(p *ui.Painter, bounds ui.Rect, item dsl.AnnotationCommand, col s.Color, reduceMotion bool, pal overlayContrastPalette) {
	if len(item.Points) < 1 {
		return
	}
	tx := bounds.X + float32(item.Points[0].X)
	ty := bounds.Y + float32(item.Points[0].Y)

	// Canonical 270-degree open guidance ring centered at (tx, ty) leaving bottom-right quadrant open for the dart.
	if ring := BuildLogoGuidanceArcPath(tx, ty, 11, 48); ring != nil {
		if !reduceMotion {
			p.StrokePath(ring, 7, col.Alpha(0.24))
		}
		p.StrokePath(ring, 5.5, pal.darkRim)
		p.StrokePath(ring, 3.8, pal.whiteHalo)
		p.StrokePath(ring, 2.2, col.Alpha(0.94))
	}

	// Dive Logo rounded cursor dart anchored cleanly at (tx, ty).
	paintLogoCursorDart(p, tx, ty, 22, col, pal, 1.0)
}

func paintCircle(p *ui.Painter, bounds ui.Rect, item dsl.AnnotationCommand, col s.Color, reduceMotion bool, pal overlayContrastPalette) {
	if len(item.Points) < 1 || item.Radius <= 0 || math.IsNaN(item.Radius) || math.IsInf(item.Radius, 0) {
		return
	}
	cx := bounds.X + float32(item.Points[0].X)
	cy := bounds.Y + float32(item.Points[0].Y)
	r := float32(item.Radius)

	ring := (&ui.Path{}).Circle(cx, cy, r)
	// Dual-stroke contrast rim (dark drop + white halo + foreground) for light & dark apps.
	strokeDualContrastPath(p, ring, col, pal)

	if !reduceMotion && r > 14 {
		inner := (&ui.Path{}).Circle(cx, cy, r-8)
		p.StrokePath(inner, 1.5, col.Alpha(0.55))
	}
}

func paintRect(p *ui.Painter, bounds ui.Rect, item dsl.AnnotationCommand, col s.Color, pal overlayContrastPalette) {
	if len(item.Points) < 2 {
		return
	}
	x0 := bounds.X + float32(math.Min(item.Points[0].X, item.Points[1].X))
	y0 := bounds.Y + float32(math.Min(item.Points[0].Y, item.Points[1].Y))
	x1 := bounds.X + float32(math.Max(item.Points[0].X, item.Points[1].X))
	y1 := bounds.Y + float32(math.Max(item.Points[0].Y, item.Points[1].Y))
	rect := ui.Rect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
	if rect.Empty() {
		return
	}
	p.Fill(rect, col.Alpha(0.14), 6)
	darkRect := ui.Rect{X: rect.X - 3.5, Y: rect.Y - 3.5, W: rect.W + 7, H: rect.H + 7}
	haloRect := ui.Rect{X: rect.X - 2, Y: rect.Y - 2, W: rect.W + 4, H: rect.H + 4}
	p.Border(darkRect, pal.darkRim, 1.8, 9)
	p.Border(haloRect, pal.whiteHalo, 2, 8)
	p.Border(rect, col.Alpha(0.96), pal.rectStroke, 6)
}

func paintLine(p *ui.Painter, bounds ui.Rect, item dsl.AnnotationCommand, col s.Color, pal overlayContrastPalette) {
	if len(item.Points) < 2 {
		return
	}
	x0 := bounds.X + float32(item.Points[0].X)
	y0 := bounds.Y + float32(item.Points[0].Y)
	x1 := bounds.X + float32(item.Points[1].X)
	y1 := bounds.Y + float32(item.Points[1].Y)

	// Use StrokePolyline instead of Painter.Line because MyGo's Painter.Line only draws
	// horizontal/vertical axis-aligned quads and detaches diagonal shafts from arrowheads (Codex P1-15).
	shaft := [][2]float32{{x0, y0}, {x1, y1}}
	strokeDualContrastPolyline(p, shaft, col, pal)

	if lx, ly, rx, ry, ok := arrowHeadWings(x0, y0, x1, y1); ok {
		head := (&ui.Path{}).MoveTo(lx, ly).LineTo(x1, y1).LineTo(rx, ry)
		strokeDualContrastPath(p, head, col, pal)
	}
}

func arrowHeadWings(x0, y0, x1, y1 float32) (lx, ly, rx, ry float32, ok bool) {
	dx := float64(x1 - x0)
	dy := float64(y1 - y0)
	segLen := float32(math.Hypot(dx, dy))
	if segLen < overlayArrowMinLen {
		return 0, 0, 0, 0, false
	}
	ang := math.Atan2(dy, dx)
	wing := float64(overlayArrowWingLen)
	lx = x1 - float32(wing*math.Cos(ang-overlayArrowSpread))
	ly = y1 - float32(wing*math.Sin(ang-overlayArrowSpread))
	rx = x1 - float32(wing*math.Cos(ang+overlayArrowSpread))
	ry = y1 - float32(wing*math.Sin(ang+overlayArrowSpread))
	return lx, ly, rx, ry, true
}

func paintPolyline(p *ui.Painter, bounds ui.Rect, item dsl.AnnotationCommand, col s.Color, progress float64, reduceMotion bool, pal overlayContrastPalette) {
	if len(item.Points) < 2 {
		return
	}
	interp := InterpolatePolylineProgress(item.Points, progress, reduceMotion)
	if len(interp) < 2 {
		return
	}
	pts := make([][2]float32, len(interp))
	for i, pt := range interp {
		pts[i] = [2]float32{bounds.X + float32(pt.X), bounds.Y + float32(pt.Y)}
	}
	strokeDualContrastPolyline(p, pts, col, pal)
}

func paintArc(p *ui.Painter, bounds ui.Rect, item dsl.AnnotationCommand, col s.Color, scale float64, pal overlayContrastPalette) {
	if len(item.Points) < 1 || item.Radius <= 0 || math.IsNaN(item.Radius) || math.IsInf(item.Radius, 0) {
		return
	}
	if math.IsNaN(item.StartAngle) || math.IsInf(item.StartAngle, 0) || math.IsNaN(item.EndAngle) || math.IsInf(item.EndAngle, 0) {
		return
	}
	sweep := clampArcSweep(item.EndAngle - item.StartAngle)
	if math.Abs(sweep) < dsl.MinArcSweepDegrees {
		return
	}

	// Derive segment count from radius and display scale so chord sagitta stays <= 0.5 physical px (Codex P2-06).
	steps := arcSegmentCount(item.Radius, sweep, scale)
	cx := float64(bounds.X) + item.Points[0].X
	cy := float64(bounds.Y) + item.Points[0].Y
	pts := make([][2]float32, steps+1)
	for i := 0; i <= steps; i++ {
		deg := item.StartAngle + sweep*(float64(i)/float64(steps))
		rad := deg * math.Pi / 180.0
		pts[i] = [2]float32{
			float32(cx + item.Radius*math.Cos(rad)),
			float32(cy + item.Radius*math.Sin(rad)),
		}
	}
	strokeDualContrastPolyline(p, pts, col, pal)
}

func paintBadge(p *ui.Painter, bounds ui.Rect, badge NumberedBadge, highContrast bool) {
	if p == nil || badge.Number <= 0 || !isFiniteFloat64(badge.X) || !isFiniteFloat64(badge.Y) {
		return
	}
	cx := bounds.X + float32(badge.X)
	cy := bounds.Y + float32(badge.Y)
	if bounds.W > overlayBadgeRadius*2 && bounds.H > overlayBadgeRadius*2 {
		cx = clampFloat32(cx, bounds.X+overlayBadgeRadius+2, bounds.X+bounds.W-overlayBadgeRadius-2)
		cy = clampFloat32(cy, bounds.Y+overlayBadgeRadius+2, bounds.Y+bounds.H-overlayBadgeRadius-2)
	}

	fillCol := s.Hex("#2563EB")
	if strings.TrimSpace(badge.Color) != "" {
		fillCol = ParseAnnotationColor(badge.Color)
	}
	rimAlpha := float32(0.50)
	if highContrast {
		rimAlpha = 0.85
	}
	circle := (&ui.Path{}).Circle(cx, cy, overlayBadgeRadius)
	shadowRim := (&ui.Path{}).Circle(cx, cy, overlayBadgeRadius+1.5)
	p.StrokePath(shadowRim, 3, s.RGBA(15, 23, 42, rimAlpha))
	p.FillPath(circle, fillCol)
	digitCol, ringCol := badgeContrastColors(fillCol, highContrast)
	p.StrokePath(circle, 2, ringCol)

	label := strconv.Itoa(badge.Number)
	layout := p.ShapeText(label, overlayBadgeTextAttr, overlayBadgeRadius*2)
	if layout != nil {
		tx := cx - layout.Width/2
		ty := cy - layout.Height/2
		p.Text(layout, tx, ty, digitCol)
	}
}

func overlayRelLum(c s.Color) float64 {
	lin := func(v uint8) float64 {
		x := float64(v) / 255.0
		if x <= 0.04045 {
			return x / 12.92
		}
		return math.Pow((x+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(c.R) + 0.7152*lin(c.G) + 0.0722*lin(c.B)
}

func overlayContrastRatio(a, b s.Color) float64 {
	la, lb := overlayRelLum(a), overlayRelLum(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

func badgeContrastColors(fill s.Color, highContrast bool) (digit s.Color, ring s.Color) {
	white := s.Hex("#FFFFFF")
	dark := s.Hex("#0E1A33")
	darkRing := s.RGBA(15, 23, 42, 0.85)
	if highContrast {
		dark = s.Hex("#000000")
		darkRing = s.Hex("#111827")
	}
	whiteCR := overlayContrastRatio(white, fill)
	darkCR := overlayContrastRatio(dark, fill)
	if darkCR > whiteCR {
		return dark, darkRing
	}
	// Mid-luminance fills (e.g. #8B5CF6: white=4.24, #0E1A33=4.08) fall back to pure black (4.96)
	// so every badge meets WCAG AA >= 4.5:1.
	if whiteCR < 4.5 {
		black := s.Hex("#000000")
		if overlayContrastRatio(black, fill) > whiteCR {
			return black, s.Hex("#111827")
		}
	}
	return white, s.RGBA(255, 255, 255, 0.96)
}

func paintClickRipple(p *ui.Painter, bounds ui.Rect, cr ClickRippleVisual, opts OverlayPaintOptions, pal overlayContrastPalette) {
	if p == nil || !isFiniteFloat64(cr.X) || !isFiniteFloat64(cr.Y) {
		return
	}
	effMotion := resolveEffectiveActionMotion(opts.ActionMotionMode, opts.ReduceMotion)
	if effMotion == "off" {
		return
	}
	cx := bounds.X + float32(cr.X)
	cy := bounds.Y + float32(cr.Y)
	col := s.Hex(LogoRingMidHex)
	innerCol := s.Hex(LogoRingStartHex)
	if strings.TrimSpace(cr.Color) != "" {
		col = ParseAnnotationColor(cr.Color)
		innerCol = col
	}
	if effMotion == "subtle" {
		arc := BuildLogoGuidanceArcPath(cx, cy, 16, 48)
		if arc == nil {
			return
		}
		p.StrokePath(arc, 5.5, pal.darkRim)
		p.StrokePath(arc, 3.8, pal.whiteHalo)
		p.StrokePath(arc, 2.4, col.Alpha(0.94))
		return
	}
	prog := clamp01Finite(cr.Progress, 0.4)
	alpha := float32(1.0 - 0.65*prog)
	outerR := float32(10.0 + 26.0*prog)
	innerR := float32(5.0 + 14.0*prog)
	outer := BuildLogoGuidanceArcPath(cx, cy, outerR, 56)
	inner := BuildLogoGuidanceArcPath(cx, cy, innerR, 44)
	if outer != nil {
		p.StrokePath(outer, 5.2, s.RGBA(pal.darkRim.R, pal.darkRim.G, pal.darkRim.B, (float32(pal.darkRim.A)/255.0)*alpha*0.75))
		p.StrokePath(outer, 3.8, s.RGBA(255, 255, 255, alpha*0.85))
		p.StrokePath(outer, 2.4, col.Alpha(alpha))
	}
	if inner != nil {
		p.StrokePath(inner, 1.9, innerCol.Alpha(alpha*0.72))
	}
}

func paintGhostCursor(p *ui.Painter, bounds ui.Rect, gc *GhostCursorVisual, opts OverlayPaintOptions, pal overlayContrastPalette) {
	if p == nil || gc == nil || len(gc.Waypoints) == 0 {
		return
	}
	effMotion := resolveEffectiveActionMotion(opts.ActionMotionMode, opts.ReduceMotion)
	if effMotion == "off" {
		return
	}
	reduce := effMotion != "full"
	prog := 1.0
	if !reduce {
		prog = clamp01Finite(gc.Progress, 1.0)
	}
	trail := InterpolatePolylineProgress(gc.Waypoints, prog, reduce)
	if len(trail) == 0 {
		return
	}
	col := s.Hex(LogoCursorMidHex)
	if strings.TrimSpace(gc.Color) != "" {
		col = ParseAnnotationColor(gc.Color)
	}
	if effMotion == "full" && len(trail) >= 2 {
		pts := make([][2]float32, len(trail))
		for i, pt := range trail {
			pts[i] = [2]float32{bounds.X + float32(pt.X), bounds.Y + float32(pt.Y)}
		}
		p.StrokePolyline(pts, 5.5, s.RGBA(255, 255, 255, 0.72))
		p.StrokePolyline(pts, 2.5, col.Alpha(0.55))
	}

	tip := trail[len(trail)-1]
	tx := bounds.X + float32(tip.X)
	ty := bounds.Y + float32(tip.Y)
	paintLogoCursorDart(p, tx, ty, 22, col, pal, 1.0)

	pillAlpha := float32(1.0)
	if gc.PillOpacity != nil {
		pillAlpha = float32(clamp01Finite(*gc.PillOpacity, 1.0))
	}
	if pillAlpha > 0.01 && strings.TrimSpace(gc.Label) != "" {
		paintActionBadgePill(p, bounds, tx+20, ty+18, gc.Label, col, pal, pillAlpha, false, col)
	}
}

func paintTargetRectOutline(p *ui.Painter, bounds ui.Rect, tr *domain.Rect, col s.Color, pal overlayContrastPalette, alpha float32) {
	if p == nil || tr == nil || !tr.Valid() || alpha <= 0.01 {
		return
	}
	rect := ui.Rect{
		X: bounds.X + float32(tr.X),
		Y: bounds.Y + float32(tr.Y),
		W: float32(tr.Width),
		H: float32(tr.Height),
	}
	if rect.Empty() || !isFiniteRect(rect) {
		return
	}
	p.Fill(rect, col.Alpha(0.10*alpha), 6)
	darkRect := ui.Rect{X: rect.X - 3.5, Y: rect.Y - 3.5, W: rect.W + 7, H: rect.H + 7}
	haloRect := ui.Rect{X: rect.X - 2, Y: rect.Y - 2, W: rect.W + 4, H: rect.H + 4}
	darkAlpha := (float32(pal.darkRim.A) / 255.0) * alpha
	haloAlpha := (float32(pal.whiteHalo.A) / 255.0) * alpha
	p.Border(darkRect, s.RGBA(pal.darkRim.R, pal.darkRim.G, pal.darkRim.B, darkAlpha), 1.8, 9)
	p.Border(haloRect, s.RGBA(pal.whiteHalo.R, pal.whiteHalo.G, pal.whiteHalo.B, haloAlpha), 2, 8)
	p.Border(rect, col.Alpha(0.96*alpha), pal.rectStroke, 6)
}

func paintActionBadgePill(p *ui.Painter, bounds ui.Rect, rawX, rawY float32, text string, borderCol s.Color, pal overlayContrastPalette, alpha float32, withLogoGlyph bool, glyphCol s.Color) {
	paintActionBadgePillAligned(p, bounds, rawX, rawY, text, borderCol, pal, alpha, withLogoGlyph, glyphCol, false)
}

func paintActionBadgePillCentered(p *ui.Painter, bounds ui.Rect, centerX, topY float32, text string, borderCol s.Color, pal overlayContrastPalette, alpha float32, withLogoGlyph bool, glyphCol s.Color) {
	paintActionBadgePillAligned(p, bounds, centerX, topY, text, borderCol, pal, alpha, withLogoGlyph, glyphCol, true)
}

func paintActionBadgePillAligned(p *ui.Painter, bounds ui.Rect, rawX, rawY float32, text string, borderCol s.Color, pal overlayContrastPalette, alpha float32, withLogoGlyph bool, glyphCol s.Color, centered bool) {
	label := strings.TrimSpace(text)
	if p == nil || label == "" || alpha <= 0.01 {
		return
	}
	layout := p.ShapeText(label, overlayLabelTextAttr, 220)
	if layout == nil {
		return
	}
	padX := float32(8)
	padY := float32(4)
	glyphW := float32(0)
	if withLogoGlyph {
		glyphW = 14
	}
	cardW := layout.Width + padX*2 + glyphW
	cardH := layout.Height + padY*2
	lx, ly := rawX, rawY
	if centered {
		lx = rawX - cardW/2
	}
	if bounds.W > cardW+8 {
		lx = clampFloat32(lx, bounds.X+4, bounds.X+bounds.W-cardW-4)
	} else if bounds.W > 0 {
		lx = bounds.X + 2
	}
	if bounds.H > cardH+8 {
		ly = clampFloat32(ly, bounds.Y+4, bounds.Y+bounds.H-cardH-4)
	} else if bounds.H > 0 {
		ly = bounds.Y + 2
	}
	pill := ui.Rect{X: lx, Y: ly, W: cardW, H: cardH}
	p.Fill(pill, s.RGBA(17, 24, 39, pal.tokens.Opacity*alpha), 6)
	p.Border(pill, borderCol.Alpha(0.92*alpha), pal.tokens.BorderWidthPx, 6)
	if withLogoGlyph {
		if glyph := BuildLogoCursorDartPath(lx+padX, ly+(cardH-10)/2+0.5, 11); glyph != nil {
			p.FillPath(glyph, glyphCol.Alpha(0.96*alpha))
		}
	}
	p.Text(layout, lx+padX+glyphW, ly+padY, overlayCardTextColor.Alpha(alpha))
}

func actionFeedbackDefaultLabel(phase string, lang Language) string {
	c := copyFor(lang)
	switch phase {
	case "pending_approval":
		return c.ActionBadgePending
	case "executing":
		return c.ActionBadgeClick
	case "denied":
		return c.ActionBadgeNotApproved
	case "takeover":
		return c.ActionBadgeTookOver
	default:
		return ""
	}
}

func evalQuadraticBezier(p0, ctrl, p1 domain.Point, t float64) domain.Point {
	mt := 1.0 - t
	return domain.Point{
		X: mt*mt*p0.X + 2.0*mt*t*ctrl.X + t*t*p1.X,
		Y: mt*mt*p0.Y + 2.0*mt*t*ctrl.Y + t*t*p1.Y,
	}
}

func evalQuadraticBezierTangent(p0, ctrl, p1 domain.Point, t float64) (dx, dy float64) {
	mt := 1.0 - t
	dx = 2.0*mt*(ctrl.X-p0.X) + 2.0*t*(p1.X-ctrl.X)
	dy = 2.0*mt*(ctrl.Y-p0.Y) + 2.0*t*(p1.Y-ctrl.Y)
	return dx, dy
}

func paintTaperedCometRibbon(p *ui.Painter, bounds ui.Rect, pts []domain.Point, morph float64, headScale float32, headCol, tailCol s.Color) {
	if p == nil || len(pts) < 2 || !isFiniteRect(bounds) {
		return
	}
	m := clamp01Finite(morph, 0)
	headW := fluidCometMaxHeadW * float32(0.6+0.4*m) * headScale
	peakAlpha := fluidCometPeakAlpha * float32(0.35+0.65*m)
	n := len(pts) - 1
	for i := 0; i < n; i++ {
		p0, p1 := pts[i], pts[i+1]
		if !p0.Valid() || !p1.Valid() {
			continue
		}
		frac := float32(i+1) / float32(n)
		w := fluidCometMinTailW + (headW-fluidCometMinTailW)*frac*frac
		a := peakAlpha * (0.10 + 0.90*frac)
		col := tailCol
		if frac > 0.55 {
			col = headCol
		}
		seg := (&ui.Path{}).Cap(ui.RoundCap).Join(ui.RoundJoin).
			MoveTo(bounds.X+float32(p0.X), bounds.Y+float32(p0.Y)).
			LineTo(bounds.X+float32(p1.X), bounds.Y+float32(p1.Y))
		p.StrokePath(seg, w, col.Alpha(a))
	}
	head := pts[len(pts)-1]
	if head.Valid() {
		hx := bounds.X + float32(head.X)
		hy := bounds.Y + float32(head.Y)
		p.FillPath((&ui.Path{}).Circle(hx, hy, headW*0.5), headCol.Alpha(peakAlpha*float32(0.65+0.35*m)))
	}
}

func paintSemanticTypeIBeam(p *ui.Painter, cx, cy float32, col s.Color, pal overlayContrastPalette, alpha float32) {
	beam := (&ui.Path{}).Cap(ui.RoundCap).Join(ui.RoundJoin).
		MoveTo(cx-3.0, cy-6.5).LineTo(cx+3.0, cy-6.5).
		MoveTo(cx, cy-6.5).LineTo(cx, cy+6.5).
		MoveTo(cx-3.0, cy+6.5).LineTo(cx+3.0, cy+6.5)
	darkAlpha := (float32(pal.darkRim.A) / 255.0) * alpha
	haloAlpha := (float32(pal.whiteHalo.A) / 255.0) * alpha
	p.StrokePath(beam, 4.8, s.RGBA(pal.darkRim.R, pal.darkRim.G, pal.darkRim.B, darkAlpha))
	p.StrokePath(beam, 3.6, s.RGBA(pal.whiteHalo.R, pal.whiteHalo.G, pal.whiteHalo.B, haloAlpha))
	p.StrokePath(beam, 2.2, col.Alpha(0.96*alpha))
}

func paintSemanticScrollChevrons(p *ui.Painter, cx, cy, offset float32, col s.Color, pal overlayContrastPalette) {
	up := (&ui.Path{}).Cap(ui.RoundCap).Join(ui.RoundJoin).
		MoveTo(cx-3.8, cy-2.6-offset).LineTo(cx, cy-6.4-offset).LineTo(cx+3.8, cy-2.6-offset)
	down := (&ui.Path{}).Cap(ui.RoundCap).Join(ui.RoundJoin).
		MoveTo(cx-3.8, cy+2.6+offset).LineTo(cx, cy+6.4+offset).LineTo(cx+3.8, cy+2.6+offset)
	for _, chev := range []*ui.Path{up, down} {
		p.StrokePath(chev, 4.4, pal.darkRim)
		p.StrokePath(chev, 3.2, pal.whiteHalo)
		p.StrokePath(chev, 1.9, col.Alpha(0.95))
	}
}

func paintActionFeedback(p *ui.Painter, bounds ui.Rect, fb *ActionFeedbackVisual, opts OverlayPaintOptions, pal overlayContrastPalette, effMotion string) {
	if p == nil || effMotion == "off" || fb == nil || !isActiveActionPhase(fb.Phase) || !fb.Target.Valid() || !isFiniteRect(bounds) {
		return
	}
	tx := bounds.X + float32(fb.Target.X)
	ty := bounds.Y + float32(fb.Target.Y)
	pillAlpha := effectiveActionPillAlpha(fb.PillAlpha)
	prog := clamp01Finite(fb.Progress, 0.5)
	if effMotion == "subtle" {
		prog = clamp01Finite(fb.Progress, 1.0)
	}
	badge := strings.TrimSpace(fb.BadgeText)
	if badge == "" {
		badge = actionFeedbackDefaultLabel(fb.Phase, fb.Lang)
	}

	switch fb.Phase {
	case "thinking":
		ringCol := s.Hex(LogoRingMidHex)
		ringStart := s.Hex(LogoRingStartHex)
		cursorCol := s.Hex(LogoCursorMidHex)
		radius := float32(14.0)
		spinDeg := float32(0)
		if effMotion == "full" {
			radius = float32(13.5 + 1.5*math.Sin(prog*2.0*math.Pi))
			if isFiniteFloat64(fb.SpinAngleDeg) {
				spinDeg = float32(math.Mod(fb.SpinAngleDeg, 360.0))
			}
		}
		cx, cy := tx, ty
		if fb.CursorFollow {
			cx = tx + 10
			cy = ty + 10
			velRotRad := paintCompanionTrail(p, bounds, fb, 10, 10, cursorCol, ringCol, effMotion)
			if arc := BuildLogoGuidanceArcPathRotated(cx, cy, radius, spinDeg, 48); arc != nil {
				if effMotion == "full" {
					p.StrokePath(arc, 6.8, ringStart.Alpha(0.24))
				}
				p.StrokePath(arc, 5.5, pal.darkRim)
				p.StrokePath(arc, 3.8, pal.whiteHalo)
				p.StrokePath(arc, 2.5, ringCol.Alpha(0.95))
				if effMotion == "full" {
					p.StrokePath(arc, 1.3, ringStart.Alpha(0.75))
				}
			}
			paintLogoCursorDartRotated(p, cx, cy, 19, velRotRad, cursorCol, pal, 0.96)
			paintActionBadgePill(p, bounds, cx+16, cy+16, badge, ringCol, pal, pillAlpha, false, cursorCol)
			return
		}
		if arc := BuildLogoGuidanceArcPathRotated(tx, ty, radius, spinDeg, 48); arc != nil {
			if effMotion == "full" {
				p.StrokePath(arc, 6.8, ringStart.Alpha(0.24))
			}
			p.StrokePath(arc, 5.5, pal.darkRim)
			p.StrokePath(arc, 3.8, pal.whiteHalo)
			p.StrokePath(arc, 2.5, ringCol.Alpha(0.95))
			if effMotion == "full" {
				p.StrokePath(arc, 1.3, ringStart.Alpha(0.75))
			}
		}
		paintActionBadgePillCentered(p, bounds, tx, ty+22, badge, ringCol, pal, pillAlpha, true, cursorCol)

	case "pending_approval":
		amber := s.Hex(ActionPendingAmberHex)
		if fb.CursorFollow {
			cx, cy := tx+10, ty+10
			if ring := BuildLogoGuidanceArcPath(cx, cy, 13, 48); ring != nil {
				p.StrokePath(ring, 5.2, pal.darkRim)
				p.StrokePath(ring, 3.6, pal.whiteHalo)
				p.StrokePath(ring, 2.2, amber.Alpha(0.95))
			}
			paintLogoCursorDart(p, cx, cy, 19, amber, pal, 0.96)
			paintActionBadgePill(p, bounds, cx+16, cy+16, badge, amber, pal, pillAlpha, false, amber)
			return
		}
		paintTargetRectOutline(p, bounds, fb.TargetRect, amber, pal, 1.0)
		// Amber Dive Logo rounded cursor dart at target; strictly NO click ripple.
		paintLogoCursorDart(p, tx, ty, 22, amber, pal, 1.0)
		paintActionBadgePill(p, bounds, tx+20, ty+18, badge, amber, pal, pillAlpha, false, amber)

	case "executing":
		ringCol := s.Hex(LogoRingMidHex)
		ringStart := s.Hex(LogoRingStartHex)
		cursorCol := s.Hex(LogoCursorMidHex)
		if fb.CursorFollow {
			cx, cy := tx+10, ty+10
			velRotRad := paintCompanionTrail(p, bounds, fb, 10, 10, cursorCol, ringCol, effMotion)
			if halo := BuildLogoGuidanceArcPath(cx, cy, 13.5, 48); halo != nil {
				p.StrokePath(halo, 5.5, pal.darkRim)
				p.StrokePath(halo, 3.8, pal.whiteHalo)
				p.StrokePath(halo, 2.4, ringCol.Alpha(0.95))
				if effMotion == "full" {
					p.StrokePath(halo, 1.4, ringStart.Alpha(0.65))
				}
			}
			switch fb.ActionKind {
			case "type":
				caretAlpha := float32(1.0)
				if effMotion == "full" {
					caretAlpha = float32(0.68 + 0.32*math.Abs(math.Cos(prog*math.Pi)))
				}
				paintSemanticTypeIBeam(p, cx, cy, ringCol, pal, caretAlpha)
			case "scroll":
				chevOff := float32(0)
				if effMotion == "full" {
					chevOff = float32(1.4 * math.Sin(prog*2.0*math.Pi))
				}
				paintSemanticScrollChevrons(p, cx, cy, chevOff, ringCol, pal)
			case "open_url", "open_app":
				launchR := float32(19.0)
				launchAlpha := float32(0.75)
				if effMotion == "full" {
					launchR = float32(14.0 + 10.0*prog)
					launchAlpha = float32(0.85 * (1.0 - 0.55*prog))
				}
				if launchArc := BuildLogoGuidanceArcPath(cx, cy, launchR, 48); launchArc != nil {
					p.StrokePath(launchArc, 3.6, s.RGBA(255, 255, 255, launchAlpha*0.75))
					p.StrokePath(launchArc, 2.1, ringStart.Alpha(launchAlpha))
				}
			}
			paintLogoCursorDartRotated(p, cx, cy, 19, velRotRad, cursorCol, pal, 0.96)
			paintActionBadgePill(p, bounds, cx+16, cy+16, badge, ringCol, pal, pillAlpha, false, cursorCol)
			return
		}
		glideProg := clamp01Finite(fb.GlideProgress, 0)
		inFlightGlide := effMotion == "full" &&
			fb.GlideOrigin != nil && fb.GlideOrigin.Valid() &&
			glideProg > 0 && glideProg < 1.0 &&
			fb.ActionKind != "drag"
		if inFlightGlide {
			origin := *fb.GlideOrigin
			target := fb.Target
			dx, dy := target.X-origin.X, target.Y-origin.Y
			dist := math.Hypot(dx, dy)
			ctrl := domain.Point{X: (origin.X + target.X) * 0.5, Y: (origin.Y + target.Y) * 0.5}
			if dist > 1e-3 {
				bow := math.Min(26.0, dist*0.10)
				ctrl.X += (-dy / dist) * bow
				ctrl.Y += (dx / dist) * bow
			}
			const samples = 10
			tailStart := math.Max(0, glideProg-0.55)
			ribbonPts := make([]domain.Point, samples)
			for i := 0; i < samples; i++ {
				u := tailStart + (glideProg-tailStart)*(float64(i)/float64(samples-1))
				ribbonPts[i] = evalQuadraticBezier(origin, ctrl, target, u)
			}
			morph := clamp01Finite(fb.MorphFactor, 0)
			// Subtle destination ring anticipation so the eye tracks arrival cleanly.
			if destArc := BuildLogoGuidanceArcPath(tx, ty, 14, 48); destArc != nil {
				p.StrokePath(destArc, 2.0, ringCol.Alpha(float32(0.25+0.45*glideProg)))
			}
			paintTaperedCometRibbon(p, bounds, ribbonPts, morph, 1.0, ringStart, ringCol)
			if morph < fluidDartMeltCut {
				head := ribbonPts[len(ribbonPts)-1]
				tdx, tdy := evalQuadraticBezierTangent(origin, ctrl, target, glideProg)
				rotRad := 0.0
				if math.Hypot(tdx, tdy) > 1e-4 {
					// Canonical Dive dart points toward -135° (-3π/4); align apex along tangent.
					rotRad = math.Atan2(tdy, tdx) + 3.0*math.Pi/4.0
				}
				dartAlpha := float32(1.0 - morph/fluidDartMeltCut)
				paintLogoCursorDartRotated(p, bounds.X+float32(head.X), bounds.Y+float32(head.Y), 21, rotRad, s.Hex(LogoCursorMidHex), pal, dartAlpha)
			}
			paintActionBadgePill(p, bounds, tx+20, ty+18, badge, ringCol, pal, pillAlpha, true, s.Hex(LogoCursorMidHex))
			return
		}

		// Optional drag trajectory line before guidance ring.
		if fb.ActionKind == "drag" && fb.From.Valid() {
			dragPts := []domain.Point{fb.From, fb.Target}
			if effMotion == "full" {
				dragPts = InterpolatePolylineProgress(dragPts, prog, false)
			}
			if len(dragPts) >= 2 {
				pts := make([][2]float32, len(dragPts))
				for i, pt := range dragPts {
					pts[i] = [2]float32{bounds.X + float32(pt.X), bounds.Y + float32(pt.Y)}
				}
				strokeDualContrastPolyline(p, pts, ringCol, pal)
			}
		}
		// Strictly NO overlapping cursor dart at target: draw 270-degree open guidance ring halo only.
		if halo := BuildLogoGuidanceArcPath(tx, ty, 14, 48); halo != nil {
			p.StrokePath(halo, 5.5, pal.darkRim)
			p.StrokePath(halo, 3.8, pal.whiteHalo)
			p.StrokePath(halo, 2.4, ringCol.Alpha(0.95))
			if effMotion == "full" {
				p.StrokePath(halo, 1.4, ringStart.Alpha(0.65))
			}
		}
		switch fb.ActionKind {
		case "click", "double_click", "right_click":
			if effMotion == "full" {
				paintClickRipple(p, bounds, ClickRippleVisual{
					X:        fb.Target.X,
					Y:        fb.Target.Y,
					Progress: prog,
					Color:    LogoRingMidHex,
				}, opts, pal)
			}
		case "type":
			caretAlpha := float32(1.0)
			if effMotion == "full" {
				caretAlpha = float32(0.68 + 0.32*math.Abs(math.Cos(prog*math.Pi)))
			}
			paintSemanticTypeIBeam(p, tx, ty, ringCol, pal, caretAlpha)
		case "scroll":
			chevOff := float32(0)
			if effMotion == "full" {
				chevOff = float32(1.4 * math.Sin(prog*2.0*math.Pi))
			}
			paintSemanticScrollChevrons(p, tx, ty, chevOff, ringCol, pal)
		case "open_url", "open_app":
			launchR := float32(19.0)
			launchAlpha := float32(0.75)
			if effMotion == "full" {
				launchR = float32(14.0 + 10.0*prog)
				launchAlpha = float32(0.85 * (1.0 - 0.55*prog))
			}
			if launchArc := BuildLogoGuidanceArcPath(tx, ty, launchR, 48); launchArc != nil {
				p.StrokePath(launchArc, 3.6, s.RGBA(255, 255, 255, launchAlpha*0.75))
				p.StrokePath(launchArc, 2.1, ringStart.Alpha(launchAlpha))
			}
		}
		paintActionBadgePill(p, bounds, tx+20, ty+18, badge, ringCol, pal, pillAlpha, true, s.Hex(LogoCursorMidHex))

	case "completed":
		cx, cy := tx, ty
		pillX, pillY := tx+20, ty+18
		if fb.CursorFollow {
			cx = tx + 10
			cy = ty + 10
			pillX = cx + 16
			pillY = cy + 16
		}
		fade := float32(1.0 - prog)
		if effMotion == "subtle" && prog >= 1.0 {
			fade = 0
		}
		if fade > 0.02 {
			r := float32(12.0 + 12.0*prog)
			if effMotion == "subtle" {
				r = 14
			}
			if arc := BuildLogoGuidanceArcPath(cx, cy, r, 48); arc != nil {
				p.StrokePath(arc, 4.0, s.RGBA(255, 255, 255, fade*0.75))
				p.StrokePath(arc, 2.2, s.Hex(LogoRingMidHex).Alpha(fade))
			}
		}
		if strings.TrimSpace(fb.BadgeText) != "" && pillAlpha > 0.02 {
			paintActionBadgePill(p, bounds, pillX, pillY, fb.BadgeText, s.Hex(LogoRingMidHex), pal, pillAlpha, false, s.Hex(LogoCursorMidHex))
		}

	case "denied":
		red := s.Hex(ActionDeniedRedHex)
		if fb.TargetRect != nil && fb.TargetRect.Valid() {
			paintTargetRectOutline(p, bounds, fb.TargetRect, red, pal, pillAlpha)
		} else if ring := BuildLogoGuidanceArcPath(tx, ty, 14, 48); ring != nil {
			p.StrokePath(ring, 5.2, s.RGBA(pal.darkRim.R, pal.darkRim.G, pal.darkRim.B, (float32(pal.darkRim.A)/255.0)*pillAlpha))
			p.StrokePath(ring, 3.6, s.RGBA(pal.whiteHalo.R, pal.whiteHalo.G, pal.whiteHalo.B, (float32(pal.whiteHalo.A)/255.0)*pillAlpha))
			p.StrokePath(ring, 2.2, red.Alpha(0.95*pillAlpha))
		}
		// Strictly NO click ripple on denied.
		paintActionBadgePill(p, bounds, tx+20, ty+18, badge, red, pal, pillAlpha, false, red)

	case "takeover":
		// Strictly NO blue halo, NO trail, NO overlapping cursor dart — calm amber pill only.
		calmAmber := s.Hex(ActionTakeoverAmberHex)
		paintActionBadgePillCentered(p, bounds, tx, ty, badge, calmAmber, pal, pillAlpha, true, calmAmber)
	}
}

func paintCompanionTrail(p *ui.Painter, bounds ui.Rect, fb *ActionFeedbackVisual, offX, offY float64, headCol, tailCol s.Color, effMotion string) (velRotRad float64) {
	if p == nil || effMotion != "full" || fb == nil || len(fb.Trail) < 2 {
		return 0
	}
	raw := make([]domain.Point, 0, len(fb.Trail)+1)
	for _, pt := range fb.Trail {
		if !pt.Valid() {
			continue
		}
		shifted := domain.Point{X: pt.X + offX, Y: pt.Y + offY}
		if len(raw) > 0 && math.Hypot(shifted.X-raw[len(raw)-1].X, shifted.Y-raw[len(raw)-1].Y) < 0.5 {
			continue
		}
		raw = append(raw, shifted)
	}
	head := domain.Point{X: fb.Target.X + offX, Y: fb.Target.Y + offY}
	if head.Valid() && (len(raw) == 0 || math.Hypot(head.X-raw[len(raw)-1].X, head.Y-raw[len(raw)-1].Y) >= 0.5) {
		raw = append(raw, head)
	}
	if len(raw) < 2 {
		return 0
	}
	prev := raw[len(raw)-2]
	curr := raw[len(raw)-1]
	dx, dy := curr.X-prev.X, curr.Y-prev.Y
	if math.Hypot(dx, dy) > 1e-3 {
		velRotRad = math.Atan2(dy, dx) + 3.0*math.Pi/4.0
	}
	morph := fluidMorphFactor(fb.SpeedPxSec)
	if isFiniteFloat64(fb.SpeedPxSec) && fb.SpeedPxSec > 40.0 && morph < 0.35 {
		morph = 0.35
	}
	smoothed := smoothCatmullRomTrail(raw, 4)
	paintTaperedCometRibbon(p, bounds, smoothed, morph, 0.92, headCol, tailCol)
	return velRotRad
}

func resolveFluidCursorPreset(preset string) (fill, trail, rim, dark s.Color) {
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case "mist":
		return s.Hex("#F8FAFC"), s.Hex("#E2E8F0"), s.RGBA(15, 23, 42, 0.72), s.RGBA(15, 23, 42, 0.42)
	case "obsidian":
		return s.Hex("#1E293B"), s.Hex("#475569"), s.RGBA(255, 255, 255, 0.96), s.RGBA(2, 6, 23, 0.55)
	default: // "skydive"
		return s.Hex("#38BDF8"), s.Hex("#0EA5E9"), s.RGBA(255, 255, 255, 0.95), s.RGBA(15, 23, 42, 0.50)
	}
}

func smoothCatmullRomTrail(raw []domain.Point, subSteps int) []domain.Point {
	if len(raw) < 3 || subSteps < 2 {
		return raw
	}
	out := make([]domain.Point, 0, (len(raw)-1)*subSteps+1)
	for i := 0; i < len(raw)-1; i++ {
		p0 := raw[max(0, i-1)]
		p1 := raw[i]
		p2 := raw[i+1]
		p3 := raw[min(len(raw)-1, i+2)]
		for sIdx := 0; sIdx < subSteps; sIdx++ {
			t := float64(sIdx) / float64(subSteps)
			t2 := t * t
			t3 := t2 * t
			x := 0.5 * ((2 * p1.X) +
				(-p0.X+p2.X)*t +
				(2*p0.X-5*p1.X+4*p2.X-p3.X)*t2 +
				(-p0.X+3*p1.X-3*p2.X+p3.X)*t3)
			y := 0.5 * ((2 * p1.Y) +
				(-p0.Y+p2.Y)*t +
				(2*p0.Y-5*p1.Y+4*p2.Y-p3.Y)*t2 +
				(-p0.Y+3*p1.Y-3*p2.Y+p3.Y)*t3)
			out = append(out, domain.Point{X: x, Y: y})
		}
	}
	out = append(out, raw[len(raw)-1])
	return out
}

func paintSystemFluidCursorShape(p *ui.Painter, shape string, px, py, scale float32, velRotRad float64, fill, rim, dark s.Color, pal overlayContrastPalette, alpha float32) {
	if p == nil || alpha <= 0.01 {
		return
	}
	darkCol := s.RGBA(dark.R, dark.G, dark.B, (float32(dark.A)/255.0)*alpha)
	rimCol := s.RGBA(rim.R, rim.G, rim.B, (float32(rim.A)/255.0)*alpha)
	strokeShape := func(path *ui.Path, coreW float32) {
		p.StrokePath(path, coreW+3.0, darkCol)
		p.StrokePath(path, coreW+1.8, rimCol)
		p.StrokePath(path, coreW, fill.Alpha(0.96*alpha))
	}

	switch strings.ToLower(strings.TrimSpace(shape)) {
	case "ibeam":
		halfH := 9.0 * scale
		serif := 3.5 * scale
		beam := (&ui.Path{}).Cap(ui.RoundCap).Join(ui.RoundJoin).
			MoveTo(px-serif, py-halfH).LineTo(px+serif, py-halfH).
			MoveTo(px, py-halfH).LineTo(px, py+halfH).
			MoveTo(px-serif, py+halfH).LineTo(px+serif, py+halfH)
		strokeShape(beam, 2.2)

	case "hand":
		// Compact rounded pointing-hand silhouette anchored at index fingertip (px, py).
		palm := (&ui.Path{}).Circle(px+6.5*scale, py+8.5*scale, 5.2*scale)
		finger := (&ui.Path{}).Cap(ui.RoundCap).Join(ui.RoundJoin).
			MoveTo(px, py).LineTo(px+4.8*scale, py+6.2*scale)
		p.StrokePath(finger, 6.2*scale, darkCol)
		p.StrokePath(palm, 3.2, darkCol)
		p.StrokePath(finger, 4.6*scale, rimCol)
		p.StrokePath(palm, 2.0, rimCol)
		p.FillPath(palm, fill.Alpha(0.96*alpha))
		p.StrokePath(finger, 3.2*scale, fill.Alpha(0.96*alpha))

	case "crosshair":
		inG := 3.0 * scale
		outG := 9.5 * scale
		cross := (&ui.Path{}).Cap(ui.RoundCap).Join(ui.RoundJoin).
			MoveTo(px-outG, py).LineTo(px-inG, py).
			MoveTo(px+inG, py).LineTo(px+outG, py).
			MoveTo(px, py-outG).LineTo(px, py-inG).
			MoveTo(px, py+inG).LineTo(px, py+outG)
		strokeShape(cross, 2.0)
		p.FillPath((&ui.Path{}).Circle(px, py, 1.5*scale), fill.Alpha(0.96*alpha))

	case "resize_ew":
		span := 9.5 * scale
		wing := 3.6 * scale
		path := (&ui.Path{}).Cap(ui.RoundCap).Join(ui.RoundJoin).
			MoveTo(px-span, py).LineTo(px+span, py).
			MoveTo(px-span+wing, py-wing).LineTo(px-span, py).LineTo(px-span+wing, py+wing).
			MoveTo(px+span-wing, py-wing).LineTo(px+span, py).LineTo(px+span-wing, py+wing)
		strokeShape(path, 2.0)

	case "resize_ns":
		span := 9.5 * scale
		wing := 3.6 * scale
		path := (&ui.Path{}).Cap(ui.RoundCap).Join(ui.RoundJoin).
			MoveTo(px, py-span).LineTo(px, py+span).
			MoveTo(px-wing, py-span+wing).LineTo(px, py-span).LineTo(px+wing, py-span+wing).
			MoveTo(px-wing, py+span-wing).LineTo(px, py+span).LineTo(px+wing, py+span-wing)
		strokeShape(path, 2.0)

	default: // "arrow"
		customPal := pal
		customPal.darkRim = dark
		customPal.whiteHalo = rim
		paintLogoCursorDartRotated(p, px, py, 22*scale, velRotRad, fill, customPal, alpha)
	}
}

func paintSystemFluidCursor(p *ui.Painter, bounds ui.Rect, sfc *SystemFluidCursorVisual, pal overlayContrastPalette, effMotion string) {
	if p == nil || effMotion == "off" || sfc == nil || !sfc.Position.Valid() || !isFiniteRect(bounds) {
		return
	}
	fill, trailCol, rim, dark := resolveFluidCursorPreset(sfc.Preset)
	px := bounds.X + float32(sfc.Position.X)
	py := bounds.Y + float32(sfc.Position.Y)

	clickP := clamp01Finite(sfc.ClickPulse, 0)
	pressScale := float32(1.0)
	if clickP > 0 && clickP < 1.0 {
		pressScale = float32(1.0 - 0.14*math.Sin(math.Pi*clickP))
		haloR := float32(9.0 + 18.0*clickP)
		haloAlpha := float32(0.55 * (1.0 - clickP))
		halo := (&ui.Path{}).Circle(px, py, haloR)
		p.StrokePath(halo, 3.4, s.RGBA(rim.R, rim.G, rim.B, haloAlpha*0.65))
		p.StrokePath(halo, 2.0, trailCol.Alpha(haloAlpha))
	}

	morph := fluidMorphFactor(sfc.SpeedPxSec)
	velRotRad := 0.0
	if effMotion == "full" && morph > 0 {
		raw := make([]domain.Point, 0, len(sfc.Trail)+1)
		for _, pt := range sfc.Trail {
			if !pt.Valid() {
				continue
			}
			if len(raw) > 0 && math.Hypot(pt.X-raw[len(raw)-1].X, pt.Y-raw[len(raw)-1].Y) < 0.5 {
				continue
			}
			raw = append(raw, pt)
		}
		if len(raw) == 0 || math.Hypot(sfc.Position.X-raw[len(raw)-1].X, sfc.Position.Y-raw[len(raw)-1].Y) >= 0.5 {
			raw = append(raw, sfc.Position)
		}
		if len(raw) >= 2 {
			prev := raw[len(raw)-2]
			curr := raw[len(raw)-1]
			dx, dy := curr.X-prev.X, curr.Y-prev.Y
			if math.Hypot(dx, dy) > 1e-3 {
				velRotRad = math.Atan2(dy, dx) + 3.0*math.Pi/4.0
			}
			smoothed := smoothCatmullRomTrail(raw, 4)
			paintTaperedCometRibbon(p, bounds, smoothed, morph, pressScale, fill, trailCol)
		}
	}

	shapeAlpha := float32(1.0)
	if effMotion == "full" && morph > 0 {
		if morph >= fluidDartMeltCut {
			shapeAlpha = 0
		} else {
			shapeAlpha = float32(1.0 - morph/fluidDartMeltCut)
		}
	}
	if shapeAlpha > 0.01 {
		paintSystemFluidCursorShape(p, sfc.Shape, px, py, pressScale, velRotRad, fill, rim, dark, pal, shapeAlpha)
	}
}

func clampArcSweep(sweep float64) float64 {
	if sweep > 360 {
		return 360
	}
	if sweep < -360 {
		return -360
	}
	return sweep
}

func arcSegmentCount(radiusDIP, sweepDeg, displayScale float64) int {
	if displayScale <= 0 {
		displayScale = 2.0
	}
	maxSagittaDIP := 0.5 / displayScale
	sweepRad := math.Abs(sweepDeg) * math.Pi / 180.0
	var steps int
	if radiusDIP <= maxSagittaDIP {
		steps = overlayMinArcSteps
	} else {
		cosHalf := 1.0 - maxSagittaDIP/radiusDIP
		if cosHalf < -1.0 {
			cosHalf = -1.0
		}
		maxStepRad := 2.0 * math.Acos(cosHalf)
		if maxStepRad <= 1e-6 {
			steps = overlayMaxArcSteps
		} else {
			steps = int(math.Ceil(sweepRad / maxStepRad))
		}
	}
	if steps < overlayMinArcSteps {
		steps = overlayMinArcSteps
	}
	if steps > overlayMaxArcSteps {
		steps = overlayMaxArcSteps
	}
	return steps
}

func cardGeometry(bounds ui.Rect, anchor domain.Point, textW, textH float32, platter bool) (card ui.Rect, padX, padY, radius, accentW float32) {
	return cardGeometryAvoiding(bounds, anchor, textW, textH, platter, liveBarAvoidRegions(bounds))
}

func cardGeometryAvoiding(bounds ui.Rect, anchor domain.Point, textW, textH float32, platter bool, avoidRegions []AvoidRegion) (card ui.Rect, padX, padY, radius, accentW float32) {
	padX, padY, radius = 10, 6, 8
	accentW = 0
	if platter {
		padX, padY, radius = 14, 9, 10
		accentW = 4
	}
	if textW <= 0 {
		textW = 80
	}
	if textH <= 0 {
		textH = 18
	}
	if textH > 180 {
		textH = 180
	}

	cardW := textW + padX*2 + accentW
	cardH := textH + padY*2
	x := bounds.X + float32(anchor.X)
	y := bounds.Y + float32(anchor.Y) - cardH - 6
	if bounds.W > 8 && bounds.H > 8 {
		if y < bounds.Y+4 {
			y = bounds.Y + float32(anchor.Y) + 6
		}
		workArea := domain.Rect{
			X:      float64(bounds.X + 4),
			Y:      float64(bounds.Y + 4),
			Width:  float64(bounds.W - 8),
			Height: float64(bounds.H - 8),
		}
		placed := ComputeSmartCardPlacement(
			domain.Size{Width: float64(cardW), Height: float64(cardH)},
			domain.Point{X: float64(x), Y: float64(y)},
			avoidRegions,
			workArea,
		)
		x = float32(placed.X)
		y = float32(placed.Y)
	}
	return ui.Rect{X: x, Y: y, W: cardW, H: cardH}, padX, padY, radius, accentW
}

func paintCard(p *ui.Painter, bounds ui.Rect, item dsl.AnnotationCommand, col s.Color, platter bool, pal overlayContrastPalette, avoidRegions []AvoidRegion) ui.Rect {
	if len(item.Points) < 1 || item.Text == "" {
		return ui.Rect{}
	}
	textAttr := overlayLabelTextAttr
	if platter {
		textAttr = overlayPlatterAttr
	}
	maxW := overlayMaxLabelW
	if bounds.W > 32 && maxW > bounds.W-32 {
		maxW = bounds.W - 32
	}
	layout := p.ShapeText(item.Text, textAttr, maxW)
	var textW, textH float32
	if layout != nil {
		textW = layout.Width
		textH = layout.Height
	}
	card, padX, padY, radius, accentW := cardGeometryAvoiding(bounds, item.Points[0], textW, textH, platter, avoidRegions)

	fillCol := s.RGBA(17, 24, 39, pal.tokens.Opacity)
	borderCol := col.Alpha(0.92)
	textCol := overlayCardTextColor
	borderW := float32(1.5)
	if pal.tokens.BorderWidthPx > borderW {
		borderW = pal.tokens.BorderWidthPx
	}
	if pal.tokens.SurfaceHex == "#FFFFFF" {
		if surf, err := s.ParseHex(pal.tokens.SurfaceHex); err == nil {
			fillCol = surf.Alpha(pal.tokens.Opacity)
		}
		if bdr, err := s.ParseHex(pal.tokens.BorderHex); err == nil {
			borderCol = bdr
		}
		if txt, err := s.ParseHex(pal.tokens.TextPrimary); err == nil {
			textCol = txt
		}
	}
	p.Fill(card, fillCol, radius)
	p.Border(card, borderCol, borderW, radius)
	if accentW > 0 {
		p.Fill(ui.Rect{X: card.X + 2, Y: card.Y + 4, W: accentW, H: card.H - 8}, col.Alpha(0.95), 2)
	}
	if layout != nil {
		p.Text(layout, card.X+padX+accentW, card.Y+padY, textCol)
	}
	return card
}

// AnnotationAccessibleBounds computes a non-empty OverlayLocal bounding box for assistive
// technology nodes matching each annotation's rendered placement and stroke extents (Codex P2-07).
func AnnotationAccessibleBounds(a dsl.AnnotationCommand) (x, y, w, h float32) {
	return AnnotationAccessibleBoundsIn(ui.Rect{}, a, nil)
}

// AnnotationAccessibleBoundsIn computes the clipped OverlayLocal bounding box for assistive
// technology using the exact same card-clamping, arrowhead, and arc geometry as PaintAnnotations.
func AnnotationAccessibleBoundsIn(bounds ui.Rect, a dsl.AnnotationCommand, ctx *ui.Context) (x, y, w, h float32) {
	return AnnotationAccessibleBoundsInWithAvoid(bounds, a, ctx, nil)
}

// AnnotationAccessibleBoundsInWithAvoid computes the clipped OverlayLocal bounding box using the
// exact same obstacle-avoiding smart card placement as PaintAnnotationsWithOptions.
func AnnotationAccessibleBoundsInWithAvoid(bounds ui.Rect, a dsl.AnnotationCommand, ctx *ui.Context, avoidRegions []AvoidRegion) (x, y, w, h float32) {
	var r ui.Rect
	hasRect := false

	switch a.Op {
	case dsl.AnnotPointer:
		if len(a.Points) >= 1 {
			pad := float32(12)
			r = ui.Rect{
				X: float32(a.Points[0].X) - pad,
				Y: float32(a.Points[0].Y) - pad,
				W: 28 + pad*2,
				H: 32 + pad*2,
			}
			hasRect = true
		}

	case dsl.AnnotCircle:
		if len(a.Points) >= 1 && a.Radius > 0 {
			pad := float32(a.Radius) + overlayHaloWidth/2
			r = ui.Rect{
				X: float32(a.Points[0].X) - pad,
				Y: float32(a.Points[0].Y) - pad,
				W: pad * 2,
				H: pad * 2,
			}
			hasRect = true
		}

	case dsl.AnnotArc:
		if len(a.Points) >= 1 && a.Radius > 0 {
			sweep := clampArcSweep(a.EndAngle - a.StartAngle)
			steps := 36
			cx, cy := a.Points[0].X, a.Points[0].Y
			minX, maxX := math.Inf(1), math.Inf(-1)
			minY, maxY := math.Inf(1), math.Inf(-1)
			for i := 0; i <= steps; i++ {
				deg := a.StartAngle + sweep*(float64(i)/float64(steps))
				rad := deg * math.Pi / 180.0
				px := cx + a.Radius*math.Cos(rad)
				py := cy + a.Radius*math.Sin(rad)
				if px < minX {
					minX = px
				}
				if px > maxX {
					maxX = px
				}
				if py < minY {
					minY = py
				}
				if py > maxY {
					maxY = py
				}
			}
			pad := float64(overlayHaloWidth / 2)
			r = ui.Rect{
				X: float32(minX - pad),
				Y: float32(minY - pad),
				W: maxFloat32(float32(maxX-minX+2*pad), 2),
				H: maxFloat32(float32(maxY-minY+2*pad), 2),
			}
			hasRect = true
		}

	case dsl.AnnotRect:
		if len(a.Points) >= 2 {
			x0 := float32(math.Min(a.Points[0].X, a.Points[1].X))
			y0 := float32(math.Min(a.Points[0].Y, a.Points[1].Y))
			w0 := float32(math.Abs(a.Points[1].X - a.Points[0].X))
			h0 := float32(math.Abs(a.Points[1].Y - a.Points[0].Y))
			r = ui.Rect{X: x0, Y: y0, W: maxFloat32(w0, 2), H: maxFloat32(h0, 2)}
			hasRect = true
		}

	case dsl.AnnotLine:
		if len(a.Points) >= 2 {
			x0, y0 := float32(a.Points[0].X), float32(a.Points[0].Y)
			x1, y1 := float32(a.Points[1].X), float32(a.Points[1].Y)
			minX, maxX := minFloat32(x0, x1), maxFloat32(x0, x1)
			minY, maxY := minFloat32(y0, y1), maxFloat32(y0, y1)
			if lx, ly, rx, ry, ok := arrowHeadWings(x0, y0, x1, y1); ok {
				minX = minFloat32(minX, minFloat32(lx, rx))
				maxX = maxFloat32(maxX, maxFloat32(lx, rx))
				minY = minFloat32(minY, minFloat32(ly, ry))
				maxY = maxFloat32(maxY, maxFloat32(ly, ry))
			}
			pad := overlayStrokeWidth / 2
			r = ui.Rect{
				X: minX - pad,
				Y: minY - pad,
				W: maxFloat32(maxX-minX+2*pad, 2),
				H: maxFloat32(maxY-minY+2*pad, 2),
			}
			hasRect = true
		}

	case dsl.AnnotPolyline:
		if len(a.Points) >= 2 {
			minX, maxX := a.Points[0].X, a.Points[0].X
			minY, maxY := a.Points[0].Y, a.Points[0].Y
			for _, pt := range a.Points[1:] {
				if pt.X < minX {
					minX = pt.X
				}
				if pt.X > maxX {
					maxX = pt.X
				}
				if pt.Y < minY {
					minY = pt.Y
				}
				if pt.Y > maxY {
					maxY = pt.Y
				}
			}
			pad := float64(overlayStrokeWidth / 2)
			r = ui.Rect{
				X: float32(minX - pad),
				Y: float32(minY - pad),
				W: maxFloat32(float32(maxX-minX+2*pad), 2),
				H: maxFloat32(float32(maxY-minY+2*pad), 2),
			}
			hasRect = true
		}

	case dsl.AnnotLabel, dsl.AnnotPlatter:
		if len(a.Points) >= 1 {
			platter := a.Op == dsl.AnnotPlatter
			var textW, textH float32
			if ctx != nil && a.Text != "" {
				attr := overlayLabelTextAttr
				if platter {
					attr = overlayPlatterAttr
				}
				maxW := overlayMaxLabelW
				if bounds.W > 32 && maxW > bounds.W-32 {
					maxW = bounds.W - 32
				}
				if layout := ctx.ShapeText(a.Text, attr, maxW); layout != nil {
					textW = layout.Width
					textH = layout.Height
				}
			}
			r, _, _, _, _ = cardGeometryAvoiding(bounds, a.Points[0], textW, textH, platter, avoidRegions)
			hasRect = true
		}
	}

	if !hasRect {
		return 0, 0, 1, 1
	}
	if bounds.W > 0 && bounds.H > 0 {
		clipped := r.Intersect(bounds)
		if !clipped.Empty() {
			r = clipped
		} else {
			r = ui.Rect{
				X: clampFloat32(r.X, bounds.X, bounds.X+bounds.W-1),
				Y: clampFloat32(r.Y, bounds.Y, bounds.Y+bounds.H-1),
				W: 1,
				H: 1,
			}
		}
	}
	return r.X, r.Y, maxFloat32(r.W, 1), maxFloat32(r.H, 1)
}

func minFloat32(a, b float32) float32 {
	if a < b {
		return a
	}
	return b
}

func maxFloat32(a, b float32) float32 {
	if a > b {
		return a
	}
	return b
}

func clampFloat32(v, lo, hi float32) float32 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
