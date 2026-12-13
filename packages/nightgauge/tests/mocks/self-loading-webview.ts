/**
 * A fake webview whose document loads at once and reports in after each
 * `html` assignment, as a real webview's does.
 *
 * The dashboard holds every render while the last document is unanswered
 * (#3984), so a fake that never reports in would stall every test after the
 * first render. Four dashboard tests and the arrival harness each carried a
 * copy of this behavior (#4000); this is the single definition.
 * `scrollPosition` changes no dashboard state.
 */
import { vi, type Mock } from "vitest";

/** Replays the last registered message handler with a no-op report. */
export function reportIn(webview: { onDidReceiveMessage: { mock: { calls: unknown[][] } } }): void {
  const handler = webview.onDidReceiveMessage.mock.calls.at(-1)?.[0] as
    ((message: unknown) => unknown) | undefined;
  void handler?.({ type: "scrollPosition", scrollY: 0 });
}

export type SelfLoadingWebview<T extends object = object> = {
  _html: string;
  html: string;
  onDidReceiveMessage: Mock;
  postMessage: Mock;
} & T;

/**
 * Builds the fake webview. `extras` are spread into the literal (never spread
 * the result into another object: that copies the accessor's value and drops
 * the setter).
 */
export function createSelfLoadingWebview<T extends object = object>(
  extras?: T
): SelfLoadingWebview<T> {
  return {
    _html: "",
    get html(): string {
      return this._html;
    },
    set html(value: string) {
      this._html = value;
      reportIn(this);
    },
    onDidReceiveMessage: vi.fn(() => ({ dispose: vi.fn() })),
    postMessage: vi.fn(),
    ...extras,
  } as SelfLoadingWebview<T>;
}
