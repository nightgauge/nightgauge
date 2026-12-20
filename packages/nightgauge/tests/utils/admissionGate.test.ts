/**
 * The extension's side of the admission gate (#3477): admitted, refused, the
 * daemon's error, and no daemon.
 */

import { beforeEach, describe, expect, it, vi } from "vitest";

const mocks = vi.hoisted(() => ({
  connected: true,
  pipelineAdmit: vi.fn(),
  showWarningMessage: vi.fn(),
  getRepoIdentity: vi.fn(),
}));

vi.mock("vscode", () => ({
  window: { showWarningMessage: mocks.showWarningMessage },
  workspace: { workspaceFolders: [{ uri: { fsPath: "/workspace/acme" } }] },
}));

vi.mock("../../src/services/IpcClient", () => ({
  IpcClient: {
    getInstance: () => ({ isConnected: mocks.connected, pipelineAdmit: mocks.pipelineAdmit }),
  },
}));

vi.mock("../../src/utils/configPathResolver", () => ({
  getRepoIdentity: mocks.getRepoIdentity,
}));

import { admitRunStart } from "../../src/utils/admissionGate";

describe("admitRunStart (#3477)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mocks.connected = true;
    mocks.getRepoIdentity.mockResolvedValue({ owner: "octocat", repo: "acme" });
  });

  it("starts what the daemon admits, reserved under the primary repository", async () => {
    mocks.pipelineAdmit.mockResolvedValue({ admitted: true });
    await expect(admitRunStart(7)).resolves.toBe(true);
    expect(mocks.pipelineAdmit).toHaveBeenCalledWith(7, "octocat/acme");
    expect(mocks.showWarningMessage).not.toHaveBeenCalled();
  });

  it("reserves under the repository the caller names", async () => {
    mocks.pipelineAdmit.mockResolvedValue({ admitted: true });
    await admitRunStart(7, "octocat/web");
    expect(mocks.pipelineAdmit).toHaveBeenCalledWith(7, "octocat/web");
    expect(mocks.getRepoIdentity).not.toHaveBeenCalled();
  });

  it("blocks a refused start and shows the daemon's reason", async () => {
    mocks.pipelineAdmit.mockResolvedValue({ admitted: false, reason: "draining for v1.2.3" });
    await expect(admitRunStart(7)).resolves.toBe(false);
    expect(mocks.showWarningMessage.mock.calls[0][0]).toContain("draining for v1.2.3");
  });

  it("names a default reason and asks by number alone when the repository is unknown", async () => {
    mocks.getRepoIdentity.mockResolvedValue(null);
    mocks.pipelineAdmit.mockResolvedValue({ admitted: false });
    await expect(admitRunStart(7)).resolves.toBe(false);
    expect(mocks.pipelineAdmit).toHaveBeenCalledWith(7, undefined);
    expect(mocks.showWarningMessage.mock.calls[0][0]).toContain("not admitting new runs");
  });

  it("blocks on a connected daemon's error", async () => {
    mocks.pipelineAdmit.mockRejectedValue(new Error("pipe closed"));
    await expect(admitRunStart(7)).resolves.toBe(false);
    expect(mocks.showWarningMessage.mock.calls[0][0]).toContain("pipe closed");
  });

  it("leaves the start alone with no connected daemon", async () => {
    mocks.connected = false;
    await expect(admitRunStart(7)).resolves.toBe(true);
    expect(mocks.pipelineAdmit).not.toHaveBeenCalled();
  });
});
