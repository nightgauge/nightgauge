import { describe, expect, it } from "vitest";
import {
  assignmentsBeforeFirstLoad,
  documentLoadedAfterLastHtml,
  missingLoadReport,
} from "./documentLoad";

describe("documentLoad (#3975)", () => {
  const start = Date.UTC(2026, 11, 7, 3, 20, 0);

  it("counts a message at or after the last html assignment as a load", () => {
    const p = { htmlSetAt: [start + 10, start + 20], receivedAt: [start + 20], htmlCaptured: true };
    expect(documentLoadedAfterLastHtml(p)).toBe(true);
    expect(missingLoadReport(p, start)).toBeUndefined();
  });

  it("does not count a message that predates the last html assignment", () => {
    const p = { htmlSetAt: [start + 10, start + 30], receivedAt: [start + 20], htmlCaptured: true };
    expect(documentLoadedAfterLastHtml(p)).toBe(false);
  });

  it("does not count messages when no html assignment was recorded", () => {
    expect(
      documentLoadedAfterLastHtml({ htmlSetAt: [], receivedAt: [start], htmlCaptured: true })
    ).toBe(false);
  });

  it("names the missing report, the last assignment and the count", () => {
    const p = { htmlSetAt: [start + 5, start + 1234], receivedAt: [], htmlCaptured: true };
    expect(missingLoadReport(p, start)).toBe(
      "missing document load report: no webview message after the last html assignment " +
        "(2026-12-07T03:20:01.234Z, +1234ms after the case start; 2 html assignments)"
    );
  });

  it("says when nothing was captured or assigned", () => {
    expect(missingLoadReport({ htmlSetAt: [], receivedAt: [], htmlCaptured: false }, start)).toBe(
      "missing document load report: html assignments were not captured"
    );
    expect(missingLoadReport({ htmlSetAt: [], receivedAt: [], htmlCaptured: true }, start)).toBe(
      "missing document load report: no html assignment was recorded"
    );
  });
});

describe("assignmentsBeforeFirstLoad (#3984)", () => {
  const start = Date.UTC(2026, 11, 8, 10, 0, 0);

  it("is undefined until a document reports in after the first assignment", () => {
    expect(
      assignmentsBeforeFirstLoad({ htmlSetAt: [], receivedAt: [start], htmlCaptured: true })
    ).toBeUndefined();
    expect(
      assignmentsBeforeFirstLoad({
        htmlSetAt: [start + 10],
        receivedAt: [start],
        htmlCaptured: true,
      })
    ).toBeUndefined();
  });

  it("counts one when the first document loaded before any reassignment", () => {
    const p = {
      htmlSetAt: [start + 10, start + 500],
      receivedAt: [start + 200],
      htmlCaptured: true,
    };
    expect(assignmentsBeforeFirstLoad(p)).toBe(1);
  });

  it("counts an assignment in the load report's millisecond as made before the load", () => {
    // The host stamps both at millisecond resolution. The dashboard replays a
    // held render a debounce after the load, never in the same millisecond, so
    // a tie means a render did not wait for the load.
    const p = {
      htmlSetAt: [start + 10, start + 200],
      receivedAt: [start + 200],
      htmlCaptured: true,
    };
    expect(assignmentsBeforeFirstLoad(p)).toBe(2);
  });

  it("counts every assignment that replaced a document before one loaded", () => {
    const p = {
      htmlSetAt: [start + 10, start + 160, start + 310],
      receivedAt: [start + 400],
      htmlCaptured: true,
    };
    expect(assignmentsBeforeFirstLoad(p)).toBe(3);
  });
});
