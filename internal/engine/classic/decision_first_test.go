package classic

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/web-casa/divemakeup/internal/decision"
	"github.com/web-casa/divemakeup/internal/decision/grounding"
	"github.com/web-casa/divemakeup/internal/domain"
)

type decisionFirstTestEngine struct {
	choice     string
	confidence float64
	risk       float64
	calls      int
	questions  []decision.Question
	err        error
}

func (e *decisionFirstTestEngine) Name() string { return "test_decision_engine" }
func (e *decisionFirstTestEngine) Capabilities() decision.DecisionCaps {
	return decision.DecisionCaps{MaxQuestions: 64, SupportsJSON: true}
}
func (e *decisionFirstTestEngine) Decide(_ context.Context, _ *domain.ObservationSnapshot, qs []decision.Question) (map[string]decision.Answer, error) {
	e.calls++
	e.questions = append([]decision.Question(nil), qs...)
	if e.err != nil {
		return nil, e.err
	}
	choice := e.choice
	if choice == "" {
		choice = "click_ax_01"
	}
	confidence := e.confidence
	if confidence == 0 {
		confidence = 0.90
	}
	risk := e.risk
	if risk == 0 {
		risk = 0.10
	}
	positive := 0.95
	answers := map[string]decision.Answer{
		"next_action": {
			Name: "next_action", Kind: decision.KindChoice, Choice: &choice,
			Confidence:    &confidence,
			Probabilities: map[string]float64{choice: confidence, "need_more_evidence": 1 - confidence},
		},
	}
	for _, q := range qs {
		if q.Name == "next_action" {
			continue
		}
		probability := positive
		if strings.HasPrefix(q.Name, "action_risk_") {
			probability = risk
		}
		answers[q.Name] = decision.Answer{Name: q.Name, Kind: q.Kind, Probability: &probability, Confidence: &confidence}
	}
	return answers, nil
}

type decisionFirstTestPlanner struct {
	calls int
}

func (p *decisionFirstTestPlanner) Name() string { return "fallback_test" }
func (p *decisionFirstTestPlanner) Plan(context.Context, PlanRequest) (PlanDecision, error) {
	p.calls++
	return PlanDecision{Done: true, Summary: "fallback used"}, nil
}

func TestDecisionFirstPlannerBatchesSelectionAndRisk(t *testing.T) {
	engine := &decisionFirstTestEngine{}
	fallback := &decisionFirstTestPlanner{}
	planner := NewDecisionFirstPlanner(engine, fallback)
	req := PlanRequest{
		Prompt: "Please click the Save button",
		Observation: domain.ObservationSnapshot{
			ActiveWindow: domain.WindowIdentity{WindowID: "window-1", AppID: "editor", Title: "Untitled"},
		},
		AXElements: []grounding.Element{{
			ID: "save", Role: "Button", Name: "Save", Bounds: domain.Rect{X: 10, Y: 20, Width: 80, Height: 30}, Enabled: true,
		}},
	}

	got, err := planner.Plan(context.Background(), req)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if engine.calls != 1 || fallback.calls != 0 {
		t.Fatalf("calls = Decision2:%d fallback:%d, want 1 and 0", engine.calls, fallback.calls)
	}
	if len(engine.questions) != 5 || engine.questions[0].Name != "next_action" || engine.questions[1].Name != "target_grounded_01" || engine.questions[2].Name != "goal_fit_01" || engine.questions[3].Name != "expected_progress_01" || engine.questions[4].Name != "action_risk_01" {
		t.Fatalf("Five Decision 2 worker questions were not batched: %+v", engine.questions)
	}
	if got.Action == nil || got.Action.Kind != domain.ActionClick || got.TargetElementID != 1 {
		t.Fatalf("unexpected selected action: %+v", got)
	}
	if !got.decisionRiskChecked {
		t.Fatal("selected action risk must be marked as checked in the same request")
	}
}

func TestDecisionFirstPlannerFallsBackOnceWhenUncertain(t *testing.T) {
	engine := &decisionFirstTestEngine{confidence: 0.60}
	fallback := &decisionFirstTestPlanner{}
	planner := NewDecisionFirstPlanner(engine, fallback)
	req := PlanRequest{
		Prompt: "click Save",
		AXElements: []grounding.Element{{
			Role: "Button", Name: "Save", Bounds: domain.Rect{X: 1, Y: 1, Width: 50, Height: 20}, Enabled: true,
		}},
	}
	if _, err := planner.Plan(context.Background(), req); err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if engine.calls != 1 || fallback.calls != 1 {
		t.Fatalf("calls = Decision2:%d fallback:%d, want one bounded decision and one fallback", engine.calls, fallback.calls)
	}
}

func TestDecisionFirstPlannerEscalatesHighRiskCandidate(t *testing.T) {
	engine := &decisionFirstTestEngine{risk: 0.85}
	planner := NewDecisionFirstPlanner(engine, &decisionFirstTestPlanner{})
	req := PlanRequest{
		Prompt: "click Save",
		AXElements: []grounding.Element{{
			Role: "Button", Name: "Save", Bounds: domain.Rect{X: 1, Y: 1, Width: 50, Height: 20}, Enabled: true,
		}},
	}
	got, err := planner.Plan(context.Background(), req)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if got.Action == nil || got.Action.BaseRisk != domain.RiskL3HighRisk || !got.decisionRiskChecked {
		t.Fatalf("high-risk result was not escalated: %+v", got)
	}
}

func TestDecisionFirstPlannerNeverDowngradesHighRiskIntent(t *testing.T) {
	engine := &decisionFirstTestEngine{risk: 0.10}
	planner := NewDecisionFirstPlanner(engine, &decisionFirstTestPlanner{})
	req := PlanRequest{
		Prompt: "click Delete permanently",
		AXElements: []grounding.Element{{
			Role: "Button", Name: "Delete permanently", Bounds: domain.Rect{X: 1, Y: 1, Width: 50, Height: 20}, Enabled: true,
		}},
	}
	got, err := planner.Plan(context.Background(), req)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if got.Action == nil || got.Action.BaseRisk != domain.RiskL3HighRisk {
		t.Fatalf("deterministic high-risk intent was downgraded: %+v", got.Action)
	}
}

func TestDecisionFirstPlannerFallsBackOnAmbiguousRisk(t *testing.T) {
	engine := &decisionFirstTestEngine{risk: 0.50}
	fallback := &decisionFirstTestPlanner{}
	planner := NewDecisionFirstPlanner(engine, fallback)
	req := PlanRequest{
		Prompt: "click Save",
		AXElements: []grounding.Element{{
			Role: "Button", Name: "Save", Bounds: domain.Rect{X: 1, Y: 1, Width: 50, Height: 20}, Enabled: true,
		}},
	}
	if _, err := planner.Plan(context.Background(), req); err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if engine.calls != 1 || fallback.calls != 1 {
		t.Fatalf("calls = Decision2:%d fallback:%d, want one each", engine.calls, fallback.calls)
	}
}

func TestDecisionFirstPlannerFallsBackOnDecisionError(t *testing.T) {
	engine := &decisionFirstTestEngine{err: errors.New("temporary decision failure")}
	fallback := &decisionFirstTestPlanner{}
	planner := NewDecisionFirstPlanner(engine, fallback)
	req := PlanRequest{Prompt: "click Save", AXElements: []grounding.Element{{
		Role: "Button", Name: "Save", Bounds: domain.Rect{X: 1, Y: 1, Width: 50, Height: 20}, Enabled: true,
	}}}
	if _, err := planner.Plan(context.Background(), req); err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if engine.calls != 1 || fallback.calls != 1 {
		t.Fatalf("calls = Decision2:%d fallback:%d, want one each", engine.calls, fallback.calls)
	}
}

func TestDecisionFirstCandidatesExcludeDisabledAndSensitiveControls(t *testing.T) {
	req := PlanRequest{
		Prompt: "click Save",
		AXElements: []grounding.Element{
			{Role: "Button", Name: "Save disabled", Bounds: domain.Rect{X: 1, Y: 1, Width: 40, Height: 20}, Enabled: false},
			{Role: "Button", Name: "Save password", Bounds: domain.Rect{X: 1, Y: 1, Width: 40, Height: 20}, Enabled: true, Sensitive: true},
			{Role: "Button", Name: "Save", Bounds: domain.Rect{X: 1, Y: 1, Width: 40, Height: 20}, Enabled: true},
		},
	}
	got := decisionFirstCandidates(req)
	if len(got) != 1 || got[0].elementIDs[0] != 3 {
		t.Fatalf("candidate set did not preserve only the safe enabled target: %+v", got)
	}
}

func TestDecisionFirstURLRequiresPositiveOpenIntent(t *testing.T) {
	for _, prompt := range []string{
		"Do not open https://example.com",
		"Avoid opening https://example.com",
		"Please inspect https://example.com",
		"Do not navigate to https://example.com",
		"Don't want you to open https://example.com",
	} {
		got := decisionFirstCandidates(PlanRequest{Prompt: prompt})
		for _, c := range got {
			if c.id == "open_requested_url" {
				t.Fatalf("negated or non-open goal produced URL action for %q", prompt)
			}
		}
	}
	got := decisionFirstCandidates(PlanRequest{Prompt: "Open https://example.com"})
	if len(got) != 1 || got[0].id != "open_requested_url" {
		t.Fatalf("explicit URL open was not recognized: %+v", got)
	}
}

func TestDecisionFirstCandidatesExcludeNegatedActions(t *testing.T) {
	for _, prompt := range []string{
		"don't click Save",
		"do not select Save",
		"never press Save",
		"avoid clicking Save",
	} {
		req := PlanRequest{
			Prompt: prompt,
			AXElements: []grounding.Element{{
				Role: "Button", Name: "Save", Bounds: domain.Rect{X: 1, Y: 1, Width: 50, Height: 20}, Enabled: true,
			}},
		}
		for _, candidate := range decisionFirstCandidates(req) {
			if strings.HasPrefix(candidate.id, "click_ax_") {
				t.Fatalf("negated request %q produced a click candidate: %+v", prompt, candidate)
			}
		}
	}
}

func TestDecisionFirstRequestedTextRejectsNegatedIntent(t *testing.T) {
	for _, prompt := range []string{
		"don't type \"private phrase\"",
		"do not enter 'private phrase'",
		"never search for \"private phrase\"",
		"avoid writing \"private phrase\"",
	} {
		if got := decisionFirstRequestedText(prompt); got != "" {
			t.Fatalf("negated text request %q yielded %q", prompt, got)
		}
	}
}

func TestDecisionFirstRedactsQuotedTextFromDecisionDescription(t *testing.T) {
	prompt := `type "private search phrase"`
	if got := decisionFirstRequestedText(prompt); got != "private search phrase" {
		t.Fatalf("requested text = %q", got)
	}
	safe := decisionFirstSafeGoal(prompt)
	if strings.Contains(safe, "private search phrase") || !strings.Contains(safe, "[user-provided text]") {
		t.Fatalf("decision goal was not redacted: %q", safe)
	}
}
