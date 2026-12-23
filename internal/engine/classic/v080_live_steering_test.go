package classic_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/web-casa/divemakeup/internal/domain"
	"github.com/web-casa/divemakeup/internal/engine/classic"
)

func TestLiveSteerDiscardsPlannerResponseForPreviousGoal(t *testing.T) {
	planStarted := make(chan struct{})
	releasePlan := make(chan struct{})
	var planCalls atomic.Int32
	planner := &fakePlanner{fn: func(req classic.PlanRequest) (classic.PlanDecision, error) {
		if planCalls.Add(1) == 1 {
			close(planStarted)
			<-releasePlan
			return classic.PlanDecision{
				Action: &domain.Action{Kind: domain.ActionMove, TargetPoint: domain.Point{X: 50, Y: 50}, Summary: "stale action"},
			}, nil
		}
		if req.Prompt != "finish the updated test goal" {
			t.Errorf("second plan prompt = %q, want updated goal", req.Prompt)
		}
		return classic.PlanDecision{Done: true, Summary: "updated goal complete"}, nil
	}}
	proposer := &fakeProposer{fn: func(p domain.ActionProposal) (domain.ActionResult, error) {
		return domain.ActionResult{ActionID: p.ActionID, Epoch: p.Epoch, Outcome: domain.OutcomeVerified}, nil
	}}
	eng, err := classic.NewEngine(classic.Config{
		SessionID:        "sess-steer",
		PrincipalID:      "rt-steer",
		ShareMode:        domain.ShareFollowActive,
		MaxSteps:         2,
		Observer: &fakeObserver{snap: func(call int) domain.ObservationSnapshot {
			return cleanObs("obs-steer")
		}},
		Proposer:         proposer,
		Planner:          planner,
		ExclusionHealthy: func() bool { return true },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	resultCh := make(chan struct {
		result classic.RunResult
		err    error
	}, 1)
	go func() {
		result, runErr := eng.Run(context.Background(), "task-steer", "perform an initial complex task", 1)
		resultCh <- struct {
			result classic.RunResult
			err    error
		}{result, runErr}
	}()

	select {
	case <-planStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("planner did not start")
	}
	eng.Steer("finish the updated test goal")
	close(releasePlan)

	select {
	case got := <-resultCh:
		if got.err != nil || got.result.Status != classic.RunCompleted {
			t.Fatalf("Run result = %+v, err=%v", got.result, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not restart planning after goal change")
	}
	if got := planCalls.Load(); got != 2 {
		t.Fatalf("planner calls = %d, want old response discarded and updated goal planned", got)
	}
	if got := proposer.calls.Load(); got != 0 {
		t.Fatalf("stale action reached the proposer %d times", got)
	}
	if got := eng.ActivePrompt(); got != "finish the updated test goal" {
		t.Fatalf("active prompt = %q", got)
	}
}


func TestLiveSteerBeforeRunPreservesUpdatedGoal(t *testing.T) {
	var seenPrompt string
	planner := &fakePlanner{fn: func(req classic.PlanRequest) (classic.PlanDecision, error) {
		seenPrompt = req.Prompt
		return classic.PlanDecision{Done: true, Summary: "updated goal complete"}, nil
	}}
	eng, err := classic.NewEngine(classic.Config{
		SessionID:   "sess-steer-before",
		PrincipalID: "rt-steer-before",
		ShareMode:   domain.ShareFollowActive,
		MaxSteps:    1,
		Observer: &fakeObserver{snap: func(call int) domain.ObservationSnapshot {
			return cleanObs("obs-steer-before")
		}},
		Proposer: &fakeProposer{fn: func(p domain.ActionProposal) (domain.ActionResult, error) {
			return domain.ActionResult{ActionID: p.ActionID, Epoch: p.Epoch, Outcome: domain.OutcomeVerified}, nil
		}},
		Planner:          planner,
		ExclusionHealthy: func() bool { return true },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	eng.Steer("open settings before proceeding")
	result, runErr := eng.Run(context.Background(), "task-steer-before", "open browser", 1)
	if runErr != nil || result.Status != classic.RunCompleted {
		t.Fatalf("Run result = %+v, err=%v", result, runErr)
	}
	if seenPrompt != "open settings before proceeding" {
		t.Fatalf("planner prompt = %q, want the early live update", seenPrompt)
	}
}
