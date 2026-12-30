// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/testutil"
)

var switchNow = time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)

func warmCall(model string, ago time.Duration) CallRef {
	return CallRef{Model: model, InputTokens: 20000, CacheReadTokens: 18000, At: switchNow.Add(-ago)}
}

func TestSwitchCost_SameModelIsFree(t *testing.T) {
	testutil.NewSandbox(t)
	db := pricedModels(t, cacheRates)
	h := modelHead("openai/gpt-4o")
	if got := SwitchCost(warmCall("openai/gpt-4o", time.Minute), h, db, switchNow); got != 0 {
		t.Errorf("same model cost %v, want 0", got)
	}
}

func TestSwitchCost_ExpiredCacheIsFree(t *testing.T) {
	testutil.NewSandbox(t)
	db := pricedModels(t, cacheRates)
	h := modelHead("openai/gpt-4o")
	if got := SwitchCost(warmCall("anthropic/claude-sonnet-4.5", 6*time.Minute), h, db, switchNow); got != 0 {
		t.Errorf("a cold cache cost %v, want 0", got)
	}
}

func TestSwitchCost_WarmPrefixPricedAtTheGap(t *testing.T) {
	testutil.NewSandbox(t)
	db := pricedModels(t, cacheRates)
	h := modelHead("openai/gpt-4o")
	got := SwitchCost(warmCall("anthropic/claude-sonnet-4.5", 2*time.Minute), h, db, switchNow)
	// 20000 prefix tokens at gpt-4o's $2.50 input less its $1.25 cache read.
	if want := 20000 * (2.5 - 1.25) / 1e6; math.Abs(got-want) > 1e-9 {
		t.Errorf("switch cost %v, want %v", got, want)
	}
}

func TestSwitchCost_NoEarlierCallIsFree(t *testing.T) {
	testutil.NewSandbox(t)
	db := pricedModels(t, cacheRates)
	if got := SwitchCost(CallRef{}, modelHead("openai/gpt-4o"), db, switchNow); got != 0 {
		t.Errorf("no earlier call cost %v, want 0", got)
	}
}

// The newest call per run is kept in memory, per run, and a cold run is dropped.
func TestSwitchCost_RunsKeepTheirOwnLastCall(t *testing.T) {
	testutil.NewSandbox(t)
	d := &Dispatcher{pricing: pricedModels(t, cacheRates)}
	d.last.record("run-a", warmCall("anthropic/claude-sonnet-4.5", 2*time.Minute))
	d.last.record("run-b", warmCall("openai/gpt-4o", time.Minute))
	h := modelHead("openai/gpt-4o")
	if got := d.switchCost("run-a", h, switchNow); got <= 0 {
		t.Errorf("run-a switching away from sonnet cost %v, want > 0", got)
	}
	if got := d.switchCost("run-b", h, switchNow); got != 0 {
		t.Errorf("run-b staying on gpt-4o cost %v, want 0", got)
	}
	d.last.record("run-c", warmCall("openai/gpt-4o", -10*time.Minute))
	if _, ok := d.last.m["run-a"]; ok {
		t.Error("a run cold for longer than the cache lifetime was kept")
	}
}

// A finished call is what the next one in its run is priced against.
func TestDispatch_RecordsTheRunsLastCall(t *testing.T) {
	s := testutil.NewSandbox(t)
	d := liveDispatcher(echoHead(t, s, "answer", 50))
	if _, err := d.Dispatch(context.Background(), "hello there", Options{RunID: "run-last", TaskID: "task-last"}); err != nil {
		t.Fatal(err)
	}
	got := d.last.get("run-last")
	if got.Model != "answer" || got.InputTokens <= 0 || got.At.IsZero() {
		t.Errorf("last call %+v, want the answering head with its tokens", got)
	}
}
