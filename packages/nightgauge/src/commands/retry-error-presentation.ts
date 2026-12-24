import { isRecoveryRequiredError } from "../orchestrator/recovery/computeRecoveryRequired";
import { BLOCKED_DEPENDENCY_MARKER } from "../utils/failureComment";

/**
 * Failures already presented by the structured Recovery Dialog.
 *
 * Flat retry toasts must suppress these errors because their messages can
 * contain local paths and would duplicate the recovery UI.
 */
export function isRecoveryShapedError(error: unknown): boolean {
  return isRecoveryRequiredError(error);
}

/**
 * What to tell the operator when a retried stage is held for a provider-key
 * funding decision (#4245). The stage did not start, so it is not a failure.
 */
export function heldRetryMessage(stage: string, reason: string): string {
  return `Stage "${stage}" is on hold: ${reason.replace(BLOCKED_DEPENDENCY_MARKER, "").trim()}`;
}

export function getRetryStatusMessage(error: unknown, fallback: string): string {
  if (isRecoveryShapedError(error)) {
    return "Recovery required";
  }
  return error instanceof Error ? error.message : String(error ?? fallback);
}
