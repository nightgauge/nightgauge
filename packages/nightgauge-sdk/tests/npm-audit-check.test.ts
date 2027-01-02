/**
 * Unit tests for scripts/npm-audit-check.js
 *
 * Strategy: spawn the script as a subprocess with a mock npm binary injected
 * via PATH and a temporary .npmauditrc.json. This tests actual exit codes and
 * stderr output without requiring internal module mocking.
 */

import { spawnSync, SpawnSyncReturns } from "child_process";
import * as fs from "fs";
import * as os from "os";
import * as path from "path";

const SCRIPT = path.resolve(__dirname, "../../../scripts/npm-audit-check.js");
const REPO_ROOT = path.resolve(__dirname, "../../..");

/** Audit JSON with no vulnerabilities */
const CLEAN_AUDIT = JSON.stringify({
  vulnerabilities: {},
  metadata: { vulnerabilities: { total: 0 } },
});

/** Audit JSON with one high vulnerability (source ID 9999) */
const HIGH_VULN_AUDIT = JSON.stringify({
  vulnerabilities: {
    "some-pkg": {
      severity: "high",
      via: [
        {
          source: 9999,
          url: "https://github.com/advisories/GHSA-test-test-test",
          title: "Test High Vulnerability",
          severity: "high",
          range: ">=1.0.0",
        },
      ],
    },
  },
});

/** Audit JSON with one critical vulnerability not in any allow-list */
const CRITICAL_VULN_AUDIT = JSON.stringify({
  vulnerabilities: {
    "critical-pkg": {
      severity: "critical",
      via: [
        {
          source: 8888,
          url: "https://github.com/advisories/GHSA-crit-crit-crit",
          title: "Critical Vulnerability",
          severity: "critical",
          range: ">=2.0.0",
        },
      ],
    },
  },
});

/** Audit JSON with a moderate vulnerability only (should not fail) */
const MODERATE_ONLY_AUDIT = JSON.stringify({
  vulnerabilities: {
    "moderate-pkg": {
      severity: "moderate",
      via: [
        {
          source: 7777,
          url: "https://github.com/advisories/GHSA-mod-mod-mod",
          title: "Moderate Vulnerability",
          severity: "moderate",
          range: ">=1.0.0",
        },
      ],
    },
  },
});

/**
 * Run the script against a mock `npm` that prints the given audit JSON and an
 * allow-list holding allowlistText. Both live in a temp directory: the
 * repository's own .npmauditrc.json is never written, because the audit and
 * format checks may be reading it at the same moment.
 */
function runWithAllowlistText(
  auditJson: string,
  allowlistText: string,
  runtimeAuditJson: string = auditJson
): SpawnSyncReturns<Buffer> {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "npm-audit-test-"));
  try {
    // The script audits twice: `npm audit --omit=dev --json` (runtime
    // dependencies) and `npm audit --json` (the whole tree).
    const mockNpm = path.join(tmpDir, "npm");
    const esc = (json: string) => json.replace(/'/g, "'\\''");
    fs.writeFileSync(
      mockNpm,
      `#!/bin/sh\ncase " $* " in\n  *" --omit=dev "*) echo '${esc(runtimeAuditJson)}' ;;\n  *) echo '${esc(auditJson)}' ;;\nesac\n`
    );
    fs.chmodSync(mockNpm, 0o755);
    const allowlistPath = path.join(tmpDir, ".npmauditrc.json");
    fs.writeFileSync(allowlistPath, allowlistText);

    return spawnSync("node", [SCRIPT], {
      cwd: REPO_ROOT,
      env: {
        ...process.env,
        PATH: `${tmpDir}:${process.env.PATH}`,
        NPM_AUDIT_CHECK_ALLOWLIST: allowlistPath,
      },
      timeout: 15000,
    });
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
}

function runWithAllowlist(
  auditJson: string,
  allowlist: object,
  runtimeAuditJson: string = auditJson
): SpawnSyncReturns<Buffer> {
  return runWithAllowlistText(auditJson, JSON.stringify({ allowlist }, null, 2), runtimeAuditJson);
}

describe("npm-audit-check.js", () => {
  describe("exit 0 — clean cases", () => {
    it("exits 0 when npm audit reports no vulnerabilities", () => {
      const result = runWithAllowlist(CLEAN_AUDIT, []);
      expect(result.status).toBe(0);
      expect(result.stdout.toString()).toContain(
        "no moderate+ runtime and no high+ dev vulnerabilities found"
      );
    });

    it("exits 0 when a moderate vulnerability is in a dev-only dependency (not gated)", () => {
      const result = runWithAllowlist(MODERATE_ONLY_AUDIT, [], CLEAN_AUDIT);
      expect(result.status).toBe(0);
    });

    it("exits 0 when a high vulnerability is covered by the allow-list", () => {
      const allowlist = [
        {
          id: "9999",
          reason: "Test entry. Tracked in #9999.",
          expires: "2099-12-31",
          addedBy: "test",
        },
      ];
      const result = runWithAllowlist(HIGH_VULN_AUDIT, allowlist);
      expect(result.status).toBe(0);
      expect(result.stdout.toString()).toContain("covered by allow-list");
    });
  });

  describe("exit 1 — violation cases", () => {
    it("exits 1 when an unallowed high vulnerability is found", () => {
      const result = runWithAllowlist(HIGH_VULN_AUDIT, []);
      expect(result.status).toBe(1);
      expect(result.stderr.toString()).toContain("NPM AUDIT");
      expect(result.stderr.toString()).toContain("[HIGH]");
      expect(result.stderr.toString()).toContain("some-pkg");
    });

    it("exits 1 when a moderate vulnerability is in a runtime dependency", () => {
      const result = runWithAllowlist(MODERATE_ONLY_AUDIT, []);
      expect(result.status).toBe(1);
      expect(result.stderr.toString()).toContain("[MODERATE] moderate-pkg");
      expect(result.stderr.toString()).toContain("runtime (--omit=dev)");
    });

    it("exits 1 when an unallowed critical vulnerability is found", () => {
      const result = runWithAllowlist(CRITICAL_VULN_AUDIT, []);
      expect(result.status).toBe(1);
      expect(result.stderr.toString()).toContain("[CRITICAL]");
      expect(result.stderr.toString()).toContain("critical-pkg");
    });

    it("exits 1 when an allow-list entry is expired", () => {
      const allowlist = [
        {
          id: "9999",
          reason: "Expired test entry.",
          expires: "2020-01-01", // past date
          addedBy: "test",
        },
      ];
      const result = runWithAllowlist(HIGH_VULN_AUDIT, allowlist);
      expect(result.status).toBe(1);
      expect(result.stderr.toString()).toContain("Expired allow-list entries found");
      expect(result.stderr.toString()).toContain("2020-01-01");
    });

    it("includes remediation instructions on violation", () => {
      const result = runWithAllowlist(HIGH_VULN_AUDIT, []);
      const stderr = result.stderr.toString();
      expect(stderr).toContain("npm audit");
      expect(stderr).toContain(".npmauditrc.json");
      expect(stderr).toContain("NPM_AUDIT_PROCESS.md");
    });
  });

  describe("exit 2 — config error cases", () => {
    it("exits 2 when .npmauditrc.json contains invalid JSON", () => {
      const result = runWithAllowlistText(CLEAN_AUDIT, "{ invalid json !!!");
      expect(result.status).toBe(2);
      expect(result.stderr.toString()).toContain("Failed to parse");
    });
  });
});
