/**
 * Activate License command — lets a user turn on a license key they received by
 * email (after purchase, or a free-trial key) without editing config files.
 *
 * Flow:
 *  1. Prompt for the key.
 *  2. Verify it against the platform via Go IPC. `platform.validateLicense`
 *     honors a passed key that differs from the session key (it routes to
 *     LicenseService.ValidateKey, which validates the arbitrary key WITHOUT
 *     touching the session cache), so we learn whether the entered key is good
 *     before persisting anything. The call carries this machine's fingerprint,
 *     hostname and platform so the platform binds the seat to the same machine
 *     identity the pipeline preflight will later present (#1334).
 *  3. On success, persist the key to SecretStorage under
 *     SECRET_KEYS.platformLicenseKey, for the extension's own readers, and,
 *     through `nightgauge auth license set`, to the OS-keychain entry the CLI
 *     and the daemon read (#2027). The daemon treats it as a stored
 *     credential: it uses it only when `platform.enabled` is true (#2398).
 *     Verifying the key here works either way — it is the user's own action,
 *     and the daemon builds a platform client for it on demand.
 *  4. The running Go server still holds the previous key, so the new license
 *     applies after a window reload, which we offer inline.
 *
 * @see Issue #1138 - Commercialization: in-extension license activation
 * @see Issue #1334 - license validate must carry the machine binding
 */

import * as os from "node:os";
import * as vscode from "vscode";
import { IpcClient } from "../services/IpcClient";
import { MachineFingerprint } from "../platform/MachineFingerprint";
import { SecretStorageService, SECRET_KEYS } from "../services/SecretStorageService";
import { persistLicenseKey } from "../services/licenseKeychainBridge";
import type { LicensePreflight } from "../platform/LicensePreflight";
import { messageForBlockedStatus } from "../platform/LicensePreflight";
import type { TrialStateStore } from "../platform/TrialState";
import type { Logger } from "../utils/logger";

/**
 * Client-side status Go's ValidateKey reports when the platform could not be
 * reached or answered unusably (Go `platform.LicenseStatusUnreachable`). Not a
 * platform status, so it is not part of `LicenseStatus` (#4130).
 */
const UNREACHABLE_STATUS = "unreachable";

export function registerActivateLicenseCommand(
  licensePreflight: LicensePreflight | null,
  logger: Logger,
  trialStore: TrialStateStore | null = null
): vscode.Disposable {
  return vscode.commands.registerCommand("nightgauge.activateLicense", async () => {
    const entered = await vscode.window.showInputBox({
      title: "Activate Nightgauge License",
      prompt: "Paste the license key from your purchase confirmation or free-trial email.",
      placeHolder: "ib_live_...",
      ignoreFocusOut: true,
      validateInput: (value) => (value.trim().length === 0 ? "Enter a license key" : undefined),
    });
    // `undefined` = user cancelled (Esc); empty = nothing to do.
    if (entered === undefined) {
      return;
    }
    const key = entered.trim();
    if (key.length === 0) {
      return;
    }

    const ipcClient = IpcClient.getInstance();
    if (!ipcClient) {
      vscode.window.showErrorMessage("Nightgauge: backend not available — try again in a moment.");
      return;
    }

    let valid = false;
    let tier = "";
    let status = "";
    try {
      await vscode.window.withProgress(
        {
          location: vscode.ProgressLocation.Notification,
          title: "Nightgauge: Verifying license…",
          cancellable: false,
        },
        async () => {
          // (#1334) Bind the seat to THIS machine. The daemon hashes the
          // fingerprint into the contract machineId; omitting these three made
          // it fall back to a host-derived identity that cannot reproduce
          // vscode.env.machineId, so activating and then running the pipeline
          // would take two seats for one installation. Same three arguments,
          // same order, as LicensePreflight.validate().
          const info = await ipcClient.platformValidateLicense(
            key,
            MachineFingerprint.initialize().getMachineId(),
            os.hostname(),
            process.platform
          );
          valid = info.valid === true;
          tier = String(info.tier ?? "");
          status = String(info.status ?? "");
        }
      );
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      logger.error(
        "[activateLicense] verification failed",
        err instanceof Error ? err : new Error(message)
      );
      vscode.window.showErrorMessage(
        `Nightgauge: Couldn't verify the license — ${message}. Check your connection and try again.`
      );
      return;
    }

    // A valid paid/trial license reports a non-community tier. `community` (or
    // an empty tier) means the platform did not accept the key as a paid one.
    if (!valid || tier === "" || tier === "community") {
      // Go reports `unreachable` when it could not reach the platform or got
      // an unusable answer (offline, transport error, 5xx): the key was
      // neither accepted nor refused, so do not call it invalid (#4130).
      if (status === UNREACHABLE_STATUS) {
        vscode.window.showErrorMessage(
          "Nightgauge: Couldn't reach the Nightgauge platform to verify the license. Check your connection and try again."
        );
        return;
      }
      // A rejected key on a machine-limit status is not "invalid" — the key
      // itself is fine, this machine just didn't fit under the seat cap.
      // Name that specifically (reusing LicensePreflight's copy) instead of
      // telling the operator to double-check a key that was never the
      // problem (#1454).
      if (status === "machine_limit") {
        const { reason } = messageForBlockedStatus("machine_limit");
        vscode.window.showErrorMessage(`Nightgauge: ${reason}`);
        return;
      }
      // The platform answered but did not accept the key as a paid license:
      // a refusal, a 4xx with no parseable code, or a community/empty tier
      // (#4114, #4130).
      vscode.window.showErrorMessage(
        "Nightgauge: That license key was not accepted (invalid, expired, or revoked). Double-check the key and try again."
      );
      return;
    }

    const secrets = SecretStorageService.getInstance();
    if (!secrets) {
      vscode.window.showErrorMessage(
        "Nightgauge: secure storage is unavailable — could not save the license."
      );
      return;
    }
    // SecretStorage for the extension, and the Go binary's keychain entry for
    // the CLI and a terminal-started daemon (#2027). A failed keychain write
    // keeps the SecretStorage copy and warns once.
    await persistLicenseKey(secrets, SECRET_KEYS.platformLicenseKey, key);
    // Drop any cached community/old-tier result so the next validate re-checks.
    licensePreflight?.clearCache();
    // Activating an explicit key supersedes any in-progress trial — clear the
    // local trial record so the status bar stops showing a countdown.
    await trialStore?.clear();
    logger.info("[activateLicense] license stored to SecretStorage", { tier });

    const tierLabel = tier.charAt(0).toUpperCase() + tier.slice(1);
    const action = await vscode.window.showInformationMessage(
      `Nightgauge: ${tierLabel} license activated. Reload the window to apply it.`,
      "Reload Window"
    );
    if (action === "Reload Window") {
      await vscode.commands.executeCommand("workbench.action.reloadWindow");
    }
  });
}
