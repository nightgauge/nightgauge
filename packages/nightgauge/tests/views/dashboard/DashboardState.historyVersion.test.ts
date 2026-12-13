/**
 * DashboardState history version (#4001).
 *
 * Dashboard memoizes analytics on `getHistoryVersion()`, so every change to
 * history — reassignment, in-place array edits and in-place edits of a run —
 * must bump it. A missed site leaves the dashboard showing stale analytics.
 */

import { describe, it, expect, beforeEach } from "vitest";
import { DashboardState } from "../../../src/views/dashboard/DashboardState";
import { createMockMemento } from "../../mocks/memento";

describe("DashboardState.getHistoryVersion (#4001)", () => {
  let state: DashboardState;
  let s: any;

  beforeEach(() => {
    state = new DashboardState(createMockMemento());
    s = state as any;
  });

  it("is unchanged by reads", () => {
    const v = state.getHistoryVersion();
    state.getHistory();
    state.getAggregates("all");
    state.getPerStageMedianCosts();
    expect(state.getHistoryVersion()).toBe(v);
  });

  it("changes when a finished run is added to history", () => {
    const v = state.getHistoryVersion();
    state.startRun(7, "Issue 7", "feat/7");
    state.completeRun();
    expect(state.getHistory()).toHaveLength(1);
    expect(state.getHistoryVersion()).not.toBe(v);
  });

  it("changes when history is cleared", async () => {
    state.startRun(7, "Issue 7", "feat/7");
    state.completeRun();
    const v = state.getHistoryVersion();
    await state.clearHistory();
    expect(state.getHistoryVersion()).not.toBe(v);
  });

  it("changes when a run's tool calls are replaced in place", () => {
    state.startRun(7, "Issue 7", "feat/7");
    state.completeRun();
    const v = state.getHistoryVersion();
    expect(state.updateRunToolCalls(7, [])).toBe(true);
    expect(state.getHistoryVersion()).not.toBe(v);
  });

  it("changes when a history run is hydrated in place from telemetry", async () => {
    state.startRun(7, "Issue 7", "feat/7");
    state.completeRun();
    const run = state.getHistory()[0];
    s.telemetryStore = {
      getRunRecord: async () => ({
        tokens: {
          per_stage: {
            "feature-dev": { input: 10, output: 5, cache_read: 0, cache_creation: 0, cost_usd: 3 },
          },
        },
        stages: { "feature-dev": { status: "complete", duration_ms: 1000 } },
      }),
    };
    const v = state.getHistoryVersion();
    await s.hydrateRunTokenData(run);
    expect(run.stages.find((st) => st.stage === "feature-dev")?.tokenUsage?.costUsd).toBe(3);
    expect(state.getHistoryVersion()).not.toBe(v);
  });

  it("changes on every reassignment of the history array", () => {
    const v = state.getHistoryVersion();
    s.history = [];
    expect(state.getHistoryVersion()).toBe(v + 1);
  });
});
