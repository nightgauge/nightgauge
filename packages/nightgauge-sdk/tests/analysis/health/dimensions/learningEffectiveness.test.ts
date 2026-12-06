/**
 * analyzeLearningEffectiveness — re-based on the outcome corpus (#1900).
 *
 * Inputs: `<clone>/pipeline/history/outcomes.jsonl` predicted/actual pairs and
 * `<clone>/pipeline/calibration.json` `updated_at`. An empty half of a pair is
 * an unknown, excluded from the accuracy denominator (#340), and counted as a
 * coverage gap (#304) — never as a miss.
 */

import { describe, it, expect } from "vitest";
import { analyzeLearningEffectiveness } from "../../../../src/analysis/health/dimensions/learningEffectiveness.js";
import { DEFAULT_HEALTH_CONFIG } from "../../../../src/analysis/health/types.js";
import type {
  HealthAnalysisInput,
  LearningOutcomeEntry,
} from "../../../../src/analysis/health/types.js";
import { makeEmptyDataset } from "../fixtures.js";

const BASE = Date.parse("2026-03-01T00:00:00Z");
const day = (n: number) => new Date(BASE + n * 86_400_000).toISOString();

function outcome(overrides: Partial<LearningOutcomeEntry> = {}): LearningOutcomeEntry {
  return {
    completedAt: day(0),
    predictedModel: "sonnet",
    actualModel: "sonnet",
    predictedSize: "medium",
    actualSize: "medium",
    ...overrides,
  };
}

function dataset(
  outcomes: LearningOutcomeEntry[] | undefined,
  calibrationUpdatedAt: string | null = day(0)
): HealthAnalysisInput {
  return {
    ...makeEmptyDataset(),
    learningSignals: outcomes === undefined ? undefined : { outcomes, calibrationUpdatedAt },
  };
}

const run = (d: HealthAnalysisInput) => analyzeLearningEffectiveness(d, DEFAULT_HEALTH_CONFIG);

describe("learning-effectiveness — absent inputs are excluded, never proxied", () => {
  it("no outcome corpus: hasEnoughData false and the reason names outcomes.jsonl", () => {
    const r = run(dataset(undefined));
    expect(r.hasEnoughData).toBe(false);
    expect(r.sampleSize).toBe(0);
    expect(r.insufficientDataReason).toMatch(/outcomes\.jsonl/);
  });

  it("rows with no complete pair are coverage gaps, not samples", () => {
    const rows = Array.from({ length: 12 }, (_, i) =>
      outcome({ completedAt: day(i), predictedModel: "", actualSize: "" })
    );
    const r = run(dataset(rows));
    expect(r.hasEnoughData).toBe(false);
    expect(r.sampleSize).toBe(0);
    expect(r.metrics.outcomeRows).toBe(12);
    expect(r.insufficientDataReason).toMatch(/pair/);
  });

  it("fewer complete pairs than minimumSampleSizes.basic is insufficient", () => {
    const r = run(dataset(Array.from({ length: 4 }, (_, i) => outcome({ completedAt: day(i) }))));
    expect(DEFAULT_HEALTH_CONFIG.minimumSampleSizes.basic).toBe(5);
    expect(r.hasEnoughData).toBe(false);
  });
});

describe("learning-effectiveness — scored from prediction accuracy", () => {
  it("a healthy corpus scores with hasEnoughData true and n >= basic", () => {
    const rows = Array.from({ length: 10 }, (_, i) => outcome({ completedAt: day(i) }));
    const r = run(dataset(rows, day(9)));
    expect(r.hasEnoughData).toBe(true);
    expect(r.sampleSize).toBeGreaterThanOrEqual(DEFAULT_HEALTH_CONFIG.minimumSampleSizes.basic);
    expect(r.metrics.routingAccuracy).toBe(1);
    expect(r.metrics.sizeAccuracy).toBe(1);
    expect(r.score).toBe(100);
    expect(r.insufficientDataReason).toBeUndefined();
  });

  it("an empty half is excluded from the denominator, not booked as a miss (#340)", () => {
    const rows = [
      ...Array.from({ length: 6 }, (_, i) => outcome({ completedAt: day(i) })),
      ...Array.from({ length: 6 }, (_, i) => outcome({ completedAt: day(i), actualModel: "" })),
    ];
    const r = run(dataset(rows, day(6)));
    expect(r.metrics.routingPairs).toBe(6);
    expect(r.metrics.routingAccuracy).toBe(1);
  });

  it("a failed run's measured size is not a size pair (#3687)", () => {
    const rows = [
      ...Array.from({ length: 6 }, (_, i) =>
        outcome({ completedAt: day(i), terminalKind: "success" })
      ),
      ...Array.from({ length: 6 }, (_, i) =>
        outcome({ completedAt: day(i), terminalKind: "review_cap_reached", actualSize: "small" })
      ),
    ];
    const r = run(dataset(rows, day(6)));
    expect(r.metrics.sizePairs).toBe(6);
    expect(r.metrics.sizeAccuracy).toBe(1);
  });

  it("five-bucket size accuracy is reported beside, not in, the score (#3715)", () => {
    const miss5 = { predictedSize5: "S", actualSize5: "L" };
    const rows = [
      // Enough five-bucket pairs, mostly misses, that scoring them would move the score.
      ...Array.from({ length: 5 }, (_, i) => outcome({ completedAt: day(i), ...miss5 })),
      outcome({ completedAt: day(5), predictedSize5: "M", actualSize5: "M" }),
      // Pre-#3687 row: no five-bucket fields, no terminalKind.
      outcome({ completedAt: day(6) }),
      // Failed run: its five-bucket pair is not a size outcome.
      outcome({
        completedAt: day(7),
        terminalKind: "review_cap_reached",
        actualSize: "small",
        predictedSize5: "M",
        actualSize5: "M",
      }),
      // Only a five-bucket pair: must not count as a paired row.
      outcome({
        completedAt: day(8),
        predictedModel: "",
        actualModel: "",
        predictedSize: "",
        actualSize: "",
        ...miss5,
      }),
    ];
    const r = run(dataset(rows, day(8)));
    expect(r.metrics.size5Pairs).toBe(7);
    expect(r.metrics.size5Accuracy).toBeCloseTo(1 / 7);

    const stripped = rows.map(({ predictedSize5: _p, actualSize5: _a, ...rest }) => rest);
    const s = run(dataset(stripped, day(8)));
    expect(r.score).toBe(s.score);
    expect(r.sampleSize).toBe(s.sampleSize);
    expect(r.findings).toEqual(s.findings);
    expect(r.metrics.sizePairs).toBe(s.metrics.sizePairs);
    expect(r.metrics.sizeAccuracy).toBe(s.metrics.sizeAccuracy);
  });

  it("no five-bucket fields: size5Accuracy is absent, not zero (#3715)", () => {
    const r = run(dataset(Array.from({ length: 6 }, (_, i) => outcome({ completedAt: day(i) }))));
    expect(r.hasEnoughData).toBe(true);
    expect(r.metrics.size5Pairs).toBe(0);
    expect(r.metrics).not.toHaveProperty("size5Accuracy");
  });

  it("misses lower the score", () => {
    const rows = Array.from({ length: 10 }, (_, i) =>
      outcome({ completedAt: day(i), actualSize: i < 5 ? "large" : "medium" })
    );
    const r = run(dataset(rows, day(9)));
    expect(r.metrics.sizeAccuracy).toBe(0.5);
    expect(r.score).toBe(75);
  });

  it("a component below the minimum is left out of the score rather than guessed", () => {
    const rows = Array.from({ length: 8 }, (_, i) =>
      outcome({ completedAt: day(i), predictedModel: i < 2 ? "opus" : "", actualSize: "large" })
    );
    const r = run(dataset(rows, day(7)));
    expect(r.hasEnoughData).toBe(true);
    expect(r.metrics.routingPairs).toBe(2);
    expect(r.metrics.sizeAccuracy).toBe(0);
    expect(r.score).toBe(0);
  });

  it("missing predictions are reported as a coverage finding (#304)", () => {
    const rows = [
      ...Array.from({ length: 5 }, (_, i) => outcome({ completedAt: day(i) })),
      ...Array.from({ length: 10 }, (_, i) =>
        outcome({ completedAt: day(i), predictedModel: "", predictedSize: "" })
      ),
    ];
    const r = run(dataset(rows, day(9)));
    expect(r.metrics.predictionCoverage).toBeCloseTo(5 / 15);
    expect(r.findings.some((f) => /coverage/i.test(f.title))).toBe(true);
  });

  it("calibration older than the newest outcome by more than 14 days costs 10 points", () => {
    const rows = Array.from({ length: 10 }, (_, i) => outcome({ completedAt: day(20 + i) }));
    const fresh = run(dataset(rows, day(29)));
    const stale = run(dataset(rows, day(0)));
    const absent = run(dataset(rows, null));
    expect(fresh.score).toBe(100);
    expect(stale.score).toBe(90);
    expect(absent.score).toBe(90);
    expect(stale.findings.some((f) => /calibration/i.test(f.title))).toBe(true);
    expect(stale.metrics.calibrationLagDays).toBe(29);
  });

  it("accuracy falling against the baseline emits a worsening finding (cross-reference rule 3)", () => {
    const good = Array.from({ length: 10 }, (_, i) => outcome({ completedAt: day(i) }));
    const bad = Array.from({ length: 10 }, (_, i) =>
      outcome({ completedAt: day(i), actualModel: "opus", actualSize: "large" })
    );
    const r = analyzeLearningEffectiveness(
      dataset(bad, day(9)),
      DEFAULT_HEALTH_CONFIG,
      dataset(good, day(9))
    );
    expect(r.periodComparison?.direction).toBe("degrading");
    expect(r.findings.some((f) => f.title.toLowerCase().includes("worsening"))).toBe(true);
  });
});

describe("learning-effectiveness — pre-#3687 rows and three-bucket output (#3715)", () => {
  const threeBucket = (metrics: Record<string, number>) => {
    const { size5Pairs: _p, size5Accuracy: _a, ...rest } = metrics;
    return rest;
  };
  const SIZE_ACC = ["size", "Accuracy"].join("");

  const fiveBucketRows = Array.from({ length: 6 }, (_, i) =>
    outcome({
      completedAt: day(i),
      terminalKind: "success",
      predictedSize5: "M",
      actualSize5: i < 4 ? "M" : "L",
    })
  );
  // Pre-#3687 rows: no terminalKind, no five-bucket fields; some three-bucket misses.
  const legacyRows = Array.from({ length: 6 }, (_, i) =>
    outcome({ completedAt: day(6 + i), actualSize: i < 2 ? "large" : "medium" })
  );
  const mixed = [...fiveBucketRows, ...legacyRows];

  it("AC 2: pre-#3687 rows contribute no five-bucket pair", () => {
    const r = run(dataset(mixed, day(11)));
    expect(r.metrics.size5Pairs).toBe(6);
    expect(r.metrics.size5Accuracy).toBeCloseTo(4 / 6);
    const alone = run(dataset(fiveBucketRows, day(11)));
    expect(alone.metrics.size5Pairs).toBe(r.metrics.size5Pairs);
    expect(alone.metrics.size5Accuracy).toBe(r.metrics.size5Accuracy);
  });

  it("AC 2: pre-#3687 rows do not change the three-bucket output", () => {
    const r = run(dataset(mixed, day(11)));
    const stripped = mixed.map(({ predictedSize5: _p, actualSize5: _a, ...rest }) => rest);
    const s = run(dataset(stripped, day(11)));
    expect(s.metrics.size5Pairs).toBe(0);
    expect(threeBucket(r.metrics)).toEqual(threeBucket(s.metrics));
    expect(r.metrics[SIZE_ACC]).toBeCloseTo(10 / 12);
    expect(r.score).toBe(s.score);
    expect(r.sampleSize).toBe(s.sampleSize);
    expect(r.hasEnoughData).toBe(s.hasEnoughData);
    expect(r.findings).toEqual(s.findings);
  });

  it("AC 3: existing fixtures keep their pre-#3715 output", () => {
    const fixtures: Array<{
      rows: LearningOutcomeEntry[];
      at: string;
      expected: Record<string, number>;
      score: number;
    }> = [
      {
        rows: Array.from({ length: 10 }, (_, i) => outcome({ completedAt: day(i) })),
        at: day(9),
        expected: { routingAccuracy: 1, [SIZE_ACC]: 1, routingPairs: 10, sizePairs: 10 },
        score: 100,
      },
      {
        rows: Array.from({ length: 10 }, (_, i) =>
          outcome({ completedAt: day(i), actualSize: i < 5 ? "large" : "medium" })
        ),
        at: day(9),
        expected: { [SIZE_ACC]: 0.5, sizePairs: 10 },
        score: 75,
      },
      {
        rows: Array.from({ length: 8 }, (_, i) =>
          outcome({ completedAt: day(i), predictedModel: i < 2 ? "opus" : "", actualSize: "large" })
        ),
        at: day(7),
        expected: { routingPairs: 2, [SIZE_ACC]: 0 },
        score: 0,
      },
      {
        rows: [
          ...Array.from({ length: 6 }, (_, i) =>
            outcome({ completedAt: day(i), terminalKind: "success" })
          ),
          ...Array.from({ length: 6 }, (_, i) =>
            outcome({
              completedAt: day(i),
              terminalKind: "review_cap_reached",
              actualSize: "small",
            })
          ),
        ],
        at: day(6),
        expected: { sizePairs: 6, [SIZE_ACC]: 1 },
        score: 100,
      },
    ];
    for (const f of fixtures) {
      const r = run(dataset(f.rows, f.at));
      expect(r.metrics.size5Pairs).toBe(0);
      expect(r.metrics).not.toHaveProperty("size5Accuracy");
      expect(threeBucket(r.metrics)).toEqual(expect.objectContaining(f.expected));
      expect(r.score).toBe(f.score);
    }
  });
});
