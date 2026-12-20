/**
 * The extension's side of the daemon's admission gate (#3477).
 *
 * While the daemon drains for a self-update, or holds admission on a build
 * that did not verify, it starts no new run on any route. Runs the daemon
 * starts, and items taken with queue.dequeueIndependent, already passed the
 * gate. The top-level starts this extension makes itself (run, resume, retry,
 * run stage) ask here. The next stage of a run in progress never asks.
 */

import * as vscode from "vscode";
import { IpcClient } from "../services/IpcClient";
import { getRepoIdentity } from "./configPathResolver";

/** The primary repository's slug, or undefined when it cannot be resolved. */
async function primaryRepoSlug(): Promise<string | undefined> {
  const root = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
  if (!root) return undefined;
  const identity = await getRepoIdentity(root);
  return identity ? `${identity.owner}/${identity.repo}` : undefined;
}

/**
 * Whether a top-level start may proceed. A connected daemon's refusal or
 * error blocks the start and shows its reason. With no connected daemon there
 * is no update to collide with, so the start proceeds.
 *
 * An admitted start is reserved in the daemon until its run registers, so
 * call this before the start changes any state.
 *
 * @param repo owner/name; the primary repository when omitted
 */
export async function admitRunStart(issueNumber: number, repo?: string): Promise<boolean> {
  const ipc = IpcClient.getInstance();
  if (!ipc.isConnected) return true;

  let reason: string;
  try {
    const answer = await ipc.pipelineAdmit(issueNumber, repo ?? (await primaryRepoSlug()));
    if (answer.admitted) return true;
    reason = answer.reason ?? "the daemon is not admitting new runs";
  } catch (error) {
    reason = `the daemon could not admit it (${error instanceof Error ? error.message : String(error)})`;
  }
  void vscode.window.showWarningMessage(`Nightgauge: #${issueNumber} was not started: ${reason}.`);
  return false;
}
