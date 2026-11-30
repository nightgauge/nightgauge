# Artifact Verification

How to independently verify that a published Nightgauge artifact is the one
this repository built, from the source it claims, without trusting anything we
say about it. Every command below runs against public data and public tooling.

This document exists because a scanner flagged one of our releases and the only
useful answer to that is evidence a reviewer can reproduce themselves.

## What ships

Each release publishes three per-target `.vsix` files (`darwin-arm64`,
`darwin-x64`, `linux-x64`) and three CLI archives, plus `checksums.txt`,
`manifest.json` and an SPDX SBOM per archive. Each `.vsix` bundles one
statically linked Go binary at `extension/dist/bin/nightgauge`, built from
`./cmd/nightgauge` in this repository. There is no runtime download: what the
`.vsix` contains is what runs.

## 1. Build provenance — the strongest check

Every `.vsix` and archive carries a signed GitHub build-provenance attestation.
This binds the artifact's digest to the workflow, the commit and the runner that
produced it, so a modified artifact cannot present a valid attestation.

```bash
gh attestation verify nightgauge-darwin-arm64-<version>.vsix \
  --repo nightgauge/nightgauge
```

Exit `0` means verified. Add `--format json` to read the detail — it names the
building workflow, the source commit and `runnerEnvironment: github-hosted`:

```text
workflow:  https://github.com/nightgauge/nightgauge/.github/workflows/release.yml@refs/tags/<tag>
repo:      https://github.com/nightgauge/nightgauge
sha:       <commit>
issuer:    https://token.actions.githubusercontent.com
runnerEnv: github-hosted
```

Releases are built on GitHub-hosted runners, never on self-hosted hardware, so
the attestation's trust root is GitHub's OIDC issuer rather than a machine we
control.

## 2. Apple code signature and notarization (macOS targets)

The bundled macOS binary is always Developer ID signed with the hardened runtime
and a secure timestamp. It is notarized by Apple — meaning Apple's own malware
scanning has cleared that exact binary — only when that release's optional,
best-effort notary step succeeded. `spctl` tells which: a notarized binary
reports `source=Notarized Developer ID`; a signed-only one reports
`source=Developer ID` and is rejected. See
[the cask quarantine hook](RELEASE_BINARIES.md#homebrew-cask-quarantine-hook-3067).

```bash
unzip -p <vsix> extension/dist/bin/nightgauge > /tmp/ng
codesign -dv --verbose=4 /tmp/ng     # Authority, TeamIdentifier, flags
codesign --verify --strict /tmp/ng   # signature integrity
spctl -a -vvv -t install /tmp/ng     # Gatekeeper + notarization (needs network)
```

Expected:

```text
Authority=Developer ID Application: Edibu LLC (RZJPN7Y7BG)
TeamIdentifier=RZJPN7Y7BG
CodeDirectory ... flags=0x10000(runtime)
source=Notarized Developer ID     # signed-only: source=Developer ID, rejected
```

A bare Mach-O cannot have a notarization ticket stapled to it — `stapler` works
on `.app`, `.dmg` and `.pkg` only — so `stapler validate` reports no ticket by
design. `spctl` performs the online check, and that is the authoritative one.

## 3. Checksums

`checksums.txt` on each GitHub Release lists the SHA-256 of every asset.

```bash
shasum -a 256 -c checksums.txt --ignore-missing
```

## 4. Rebuild and compare

Go builds are `-trimpath`'d in both the Makefile and `.goreleaser.yml`, so a
build of a given commit does not embed the builder's filesystem paths and can
be reproduced by anyone with the matching Go toolchain:

```bash
git checkout <tag>
make build-all VERSION=<version>
```

## 5. Inspect the dependency tree

The binary ships unstripped ([RELEASE_BINARIES.md](RELEASE_BINARIES.md)) and
retains Go build info, so the full module graph is enumerable without our
cooperation:

```bash
go version -m extension/dist/bin/nightgauge
```

This prints the main module, its version, and every dependency with its hash.
An SPDX SBOM is also attached to each release.

## What we scan before publishing

- **ClamAV** over every `.vsix` and every built binary, once, in `release.yml`, before attestation. `marketplace-publish.yml`
  publishes those same scanned files and builds nothing (#2151). The
  JSON report is retained as a run artifact. See `scripts/malware-scan.sh`.
- **VirusTotal**, multi-engine, over the release itself while it is still a
  draft (#2946). `release.yml` creates a draft GitHub Release, attaches every
  asset, then `scripts/release-scan-gate.sh` downloads the draft's own bytes
  and submits every asset plus every binary and JS bundle inside each `.vsix`
  and tarball to the VirusTotal API (`scripts/vt-scan.sh`). The release is
  published only when no engine flags any file malicious or suspicious, no
  crowdsourced YARA rule matches, and no Code insights verdict other than
  benign is present. Anything else, including an API error or a missing key,
  leaves the draft. The per-file record, `vt-scan-report.json`, is attached to
  the release. The Homebrew cask, the Marketplace and Open VSX move only after
  `release-scan-gate.sh verify` finds that record clean and covering every
  digest in `checksums.txt`.
- **`govulncheck`** over the Go module graph, gating on reachable
  vulnerabilities.
- **`npm audit`** over the JavaScript tree bundled into the extension.
- **CodeQL** static analysis, and a full-history credential scan.

The malware scan deliberately does not treat `clamscan`'s exit code as the
verdict. `clamscan` exits `0` both for a clean artifact and for one it never
read — with `--max-filesize=1M` the real `.vsix` reports `Data scanned: 0 B`
and still exits `0`. The gate additionally asserts a floor on bytes actually
scanned, so a misconfigured scan fails closed instead of reporting success.
Before it reads any artifact it streams the EICAR test string to `clamscan`
and stops unless that is detected, so a scanner that detects nothing cannot
pass either. All three signature databases must be present and the scan must
load at least 3,000,000 signatures, because `freshclam` exits `0` on a 429 from
the signature CDN with only part of the database.

## On antivirus false positives

A VS Code extension that bundles a ~28 MB statically linked Go binary is a
recurring false-positive shape for heuristic and ML-based engines, which score
"large stripped executable inside an archive" without a corresponding family
signature. Detections of this kind are generic by name (`Malware-gen`,
`TR/Malware`, `Trojan.Malware`, or a bare ML score) and appear on a small
minority of engines while every major vendor reports the file clean.

### The v0.4.4 case, and how to read it

The `darwin-arm64` .vsix for v0.4.4 was flagged by 6 of 66 engines on
VirusTotal. The important detail is what happened to the executable inside it.

VirusTotal unpacks archives and scans the contained files as their own
reports. The .vsix and its bundled Go binary therefore have separate verdicts:

| File                 | SHA-256           | Verdict    |
| -------------------- | ----------------- | ---------- |
| The .vsix container  | `30d9182a…f89fa5` | 6 / 66     |
| The Mach-O inside it | `d6855c8d…96c2`   | **0 / 66** |

Every engine that flagged the container reports the executable itself
`Undetected` — Avast, AVG, Avira, WithSecure, Ikarus and Cynet included. The
binary's report is public:

```text
https://www.virustotal.com/gui/file/d6855c8d71521e01bb4e09e3a67ec227429af70d1414c7700bd90685706796c2
```

This is the shape of a container-level false positive. Archive scanning scores
structure — entropy, layout, a large opaque executable sitting beside a set of
shell scripts — while file scanning analyses the code itself. The first found
something structurally unusual; the second, looking at the actual executable,
found nothing.

### What carries information when assessing a flag

A valid provenance attestation and an Apple notarization (when `spctl` reports
one) together establish that the artifact is exactly what this repository built
from the named commit, and that Apple's malware scanning cleared it. Alongside a
0/66 verdict on the executable from the scanner that raised the flag, that is
three independent organisations — Apple, GitHub and VirusTotal — reaching the
same conclusion by different methods.

A generic heuristic name from a minority of engines, with no prevalence and no
family attribution, does not carry comparable weight.

To report a suspected false positive or any security concern, see
[SECURITY.md](SECURITY.md).
