# Release Binaries Ship Unstripped

**Date:** 2026-11-09
**Status:** Decided
**Issue:** #3091, #3102, #3104, #3161, #3192

---

## Decision

Every Go binary Nightgauge ships is built **without** the linker strip flags
`-s` and `-w`. That covers the darwin and linux binaries in the release
archives, the binaries bundled in each VSIX, and the Homebrew cask's. Each
binary keeps its symbol table and its DWARF debug information, and the release
targets keep that DWARF uncompressed (`-compressdwarf=false`). The toolchain is
go1.27.5. Every RC also scans its shipped binaries at three neighbouring version
strings, and a release is promoted only from an RC whose margin scan was clean
([Linux amd64 margin and the margin scan](#linux-amd64-margin-and-the-margin-scan-3192)).

A scan finding is fixed at its cause. Owner rule: a finding is never reported
to the vendor as a false positive (no WDSI or "incorrectly detected"
submission), never allowlisted, and never called a false positive as a reason
to publish. A false-positive submission once got the Marketplace publishing
account banned.

One standing exception predates the rule, and the owner kept it (#3019,
reconfirmed in #3106): the `Windows_API_Function` entry in `scripts/vt-scan.sh`'s
YARA allowlist. InQuest's rule matches the Windows API names that every Go
binary's standard library carries (`os.ReadFile`, `os.WriteFile`). It describes
itself as "not an indication of malicious behavior", gives no verdict, and is
not an engine detection, so it does not count in VirusTotal's detection ratio.
It is never hidden: every scan report records it under `yara_allowlisted`, and
the summary line names it for each file. The rule above governs everything
else. Any engine verdict, and any other YARA match, is a finding fixed at its
cause. Adding an allowlist entry is an owner decision, never a session's.

## Context

The bounded RC scan of v0.8.3-rc.2 (`44d3e102`) reported
`engine Microsoft: malicious Trojan:Script/Wacatac.C!ml` on
`nightgauge_0.8.3-rc.2_linux_amd64.tar.gz/nightgauge` (sha256 `d52cc29c…`),
the same binary the linux-x64 VSIX bundles. Every other engine, YARA rule and
file was clean. v0.8.2's Linux binary (`72250c70…`) scanned clean. It was
built with the same toolchain (go1.26.10) and the same flags, and it is 4 KB
smaller. No embedded file or script-like string differs between the two. The
model scores this Go ELF right at its threshold, and a small code change
tipped it over.

The flagged binary was reproduced byte for byte from `44d3e102`. Variants that
differ only in linker flags were then built with
`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "<flags> -X main.version=<v> -X 'main.vendor=Edibu, LLC'"`
and each was scanned with `scripts/vt-scan.sh`:

| Build                                 | Linker strip flags | Symbol table | DWARF | sha256 (first 12) | Microsoft    |
| ------------------------------------- | ------------------ | ------------ | ----- | ----------------- | ------------ |
| 0.8.3-rc.2 (shipped bytes)            | `-s -w`            | no           | no    | `d52cc29caf10`    | Wacatac.C!ml |
| 0.8.3 final (what release.yml builds) | `-s -w`            | no           | no    | `7322424b3632`    | Wacatac.B!ml |
| 0.8.3-rc.2                            | `-w`               | yes          | no    | `4fd21621f311`    | Wacatac.C!ml |
| 0.8.3 final                           | `-w`               | yes          | no    | `989965811236`    | Wacatac.C!ml |
| 0.8.3-rc.2                            | none               | yes          | yes   | `78205f1a011a`    | clean        |
| 0.8.3 final                           | none               | yes          | yes   | `0db431e73d44`    | clean        |

In this sample every build without DWARF was flagged and both builds with it
were clean. The symbol table alone did not help. That made DWARF the best
available lever, not a guarantee: v0.8.4 below shipped an unstripped binary
with DWARF and was still flagged. Across the builds scanned so far, all four
stripped or `-w` builds were flagged and three of four unstripped builds were
clean. Each file's report is on the VirusTotal web UI
under its sha256.

## v0.8.4 counterexample

The v0.8.4 release scan (`release.yml` run 42611150909, tag `v0.8.4` at
`f8d3fe03`) held the draft. Microsoft flagged the final unstripped Linux binary
(sha256 `3ba7e66c…`) as `Wacatac.B!ml` with DWARF present, and
`release-dwarf-check` printed `ok` for it. The v0.8.4-rc.1 binary built from
the same commit (`29fe75c6…`) scanned clean; the two differ only in the
embedded version string. Unstripped binaries remain the release rule, but DWARF
does not keep a binary clean. The cause was the dependency set; see
[Dependencies that move the Microsoft model's score](#dependencies-that-move-the-microsoft-models-score).

| Build                    | Linker strip flags | Symbol table | DWARF | sha256 (first 8) | Microsoft    |
| ------------------------ | ------------------ | ------------ | ----- | ---------------- | ------------ |
| 0.8.4-rc.1 (`f8d3fe03`)  | none               | yes          | yes   | `29fe75c6`       | clean        |
| 0.8.4 final (`f8d3fe03`) | none               | yes          | yes   | `3ba7e66c`       | Wacatac.B!ml |

The same scan matched InQuest's YARA rule `Microsoft_Excel_Hidden_Macrosheet`
in `extension/dist/extension.cjs`: the bundle assigned the string `hidden` to
a `displayState` field. That is fixed at its cause in
`StallStatusBarItem.ts`, and the check below keeps it from shipping again.

## YARA text-pattern check

`cmd/release-text-pattern-check` fails a release when a shipped text file
matches a YARA text pattern that has already flagged a Nightgauge release.

- The patterns live in `configs/release-text-patterns.yaml`. Each entry carries
  the `rule`, its `source`, the `release` it hit, and the rule's string as a Go
  RE2 `pattern` (`(?i)` for YARA's `/i`). It is seeded with both text
  alternatives of `Microsoft_Excel_Hidden_Macrosheet` (v0.8.4).
- It reads every regular entry of each `.tar.gz` and `.vsix` (or a raw file).
  An entry is text when its first 8 KiB hold no NUL byte and it is not an ELF
  or Mach-O binary; each text entry is matched line by line.
- It exits `0` when at least one text file was checked and none matched, and
  `1` on any match, naming the entry, line, rule and release. It exits `2` with
  a `HARNESS ERROR` line when it asserted nothing: bad usage, an unreadable
  path or patterns file, an empty or invalid pattern list, or no text file.
- `staging.yml` runs it in the `dry-run` job and `release.yml` runs it before
  the draft is scanned, both right after the DWARF check. Tests in the same
  package prove the step's position and that it fails closed, and that a
  fixture containing `displayState = "hidden"` fails while the fixed bundle
  text passes. `scripts/ci-local.sh` runs them through `go test ./...`.
- When a new YARA rule matches a release, add its text strings here with the
  release that hit, and fix the matching text at its cause. Never allowlist it.

## Rejected: `-w` only

Dropping `-s` but keeping `-w` restores the symbol table and still omits DWARF.
Rows 3 and 4 show that it was still flagged. It saves size and fixes nothing.

## Cost

Each binary grows from about 36.7 MB to about 51.7 MB. That is the price of
not shipping a binary Defender quarantines. `scripts/vt-scan.sh` already sends
files over 32 MB through VirusTotal's large-file upload URL (#3011), so the
scan needs no change.

## Enforcement

- `Makefile` `LDFLAGS`/`RELEASE_LDFLAGS` and `.goreleaser.yml` `ldflags` carry
  no `-s` or `-w`. Each has a comment that cites this record.
  `TestNoLinkerStripFlags` in `cmd/release-dwarf-check` fails, naming this
  record, if either flag returns. `TestReleaseBuildsKeepDWARFUncompressed`
  fails if a release target in the Makefile, or the `.goreleaser.yml` ldflags,
  lose `-compressdwarf=false`.
- `RELEASE_LDFLAGS`, the `.goreleaser.yml` ldflags and the clean-install build
  also carry `-X …/internal/platform.GitHubOAuthClientID=<id>`, only when
  `NIGHTGAUGE_RELEASE_GITHUB_CLIENT_ID` is set (#4124).
  `make check-release-client-id` rejects a value outside `[A-Za-z0-9._-]`.
  The tests in `cmd/release-dwarf-check/clientid_test.go` pin both and forbid a literal ID.
- `TestReleaseBinaryCarriesNoScriptPayload` in `cmd/release-dwarf-check`
  builds the CLI with the release flags and fails if its bytes carry a bash
  shebang, `child_process` or a `curl -fsSL` download (#3383).
- `cmd/release-dwarf-check` reads the packaged files, not the flags. It opens
  every Go binary in each `.tar.gz` and `.vsix` (or a raw binary) with Go's
  `debug/elf` or `debug/macho` and requires `DWARF()` to yield data, stored
  uncompressed: no ELF `.debug_*` section flagged `SHF_COMPRESSED`, no
  `.zdebug_*` and no Mach-O `__zdebug_*`. It exits `0` when every binary
  carries uncompressed DWARF and `1` when any lacks DWARF or compresses it. It exits `2`
  with a `HARNESS ERROR` line when it checked nothing: no path, an unreadable
  path, or an archive with no Go binary.
- `staging.yml` runs it in the `dry-run` job, which the dispatched RC scan's
  `rc-scan` job needs. `release.yml` runs it before the draft is scanned. Both run it right
  after `scripts/verify-archive-binaries.sh dist bin "${{ github.sha }}"`, and
  both fail on exit `1` or `2`. That script also fails any archive that ships
  a `skills/` path: VirusTotal's script analysis flagged the rc.11 tarballs
  that carried one (#3798), so tarball and Homebrew installs resolve stage
  skills from the Claude plugin.
  Tests in the same package prove the step's position and that it fails
  closed.
- The detector's regression tests build a small program for linux/amd64 and
  darwin/arm64 stripped, with compressed DWARF and with uncompressed DWARF, and
  check each raw, in a `.tar.gz` and in a `.vsix`. `scripts/ci-local.sh` runs
  them through `go test ./...`.
- The checker also fails a Linux amd64 binary over 30 MiB stripped.
  Pull-request CI's `go` job builds the release-flagged CLI with
  `make build-release-linux-amd64` and runs the checker on it (#3674), so an
  oversize PR fails before merge.
- `TestGcflagsOnlyOnLinuxReleaseBuilds` in `cmd/release-dwarf-check` fails if a
  Linux release path loses the
  [first-party inlining argument](#first-party-inlining-4369) or spells it any
  other way (an `all=` pattern, no package pattern, `-N`), or if a darwin build
  or `build-cli` gains it. `TestGcflagsGuardRejects` proves each rejection.
- A test fails if the release CLI links go-git, `modernc.org/` packages or `go/types`. See
  [Structural fix](#structural-fix-the-release-cli-drops-go-git-and-sqlite).
- The margin scan and the release gate are described in
  [their own section](#linux-amd64-margin-and-the-margin-scan-3192).

## A Microsoft `!ml` finding on a Go binary

Check it against this record first. Are the binaries still unstripped, and did
`release-dwarf-check` pass in the run that built them? If not, restore DWARF.
A finding in an RC's margin builds counts the same as one in its own files; see
[the margin scan](#linux-amd64-margin-and-the-margin-scan-3192).
Then check that `go.mod` still holds the pinned dependency set below
(`TestScoreSensitiveModulesStayPinned`). If they are unstripped, pinned and
still flagged, the cause is something else. Find it and fix it there. Never report it to the vendor as a
false positive, never allowlist it, and never publish on the grounds that it
is one.

## First-sight findings (#3398)

Microsoft's cloud ML engine flags many Go binaries the first time VirusTotal
analyses them, and clears the same bytes on a later analysis. Measured
2026-11-17/18 (#3192), every scan with `scripts/vt-scan.sh`, Microsoft the only
engine reporting anything (1 of 74):

| File                              | sha256         | First sight                  | Reanalysed     | Reanalysis     |
| --------------------------------- | -------------- | ---------------------------- | -------------- | -------------- |
| v0.8.6 Linux amd64 release binary | `1d07e758c382` | `Trojan:Script/Wacatac.C!ml` | 1 to 3 h later | clean          |
| rc.47 Linux amd64                 | `c03278a56d07` | `Wacatac` `!ml`              | 1 to 3 h later | clean          |
| rc.50 set, `0.8.6-rc.51` build    | `2ef6d047f696` | `Wacatac` `!ml`              | 1 to 3 h later | clean          |
| rc.49 margin build                | `6011e2a5350c` | `Wacatac` `!ml`              | 1 to 3 h later | clean          |
| rc.49 margin build                | `670ff344274d` | `Wacatac` `!ml`              | 1 to 3 h later | clean          |
| rc.34 VSIX, linux-x64 binary      | `9c13fabf984e` | `Trojan:Script/Wacatac.B!ml` | 69 min later   | clean          |
| rc.34 set, `0.8.7-rc.35` margin   | `d95c636e277e` | `Trojan:Script/Wacatac.C!ml` | 68 min later   | clean          |
| rc.34 set, `0.8.8-rc.1` margin    | `a9ca6f89ea3e` | `Trojan:Script/Wacatac.B!ml` | 65 min later   | `Wacatac.C!ml` |
| v0.7.2 Linux amd64 (published)    | `684835d5deef` | clean                        | forced, 00:28Z | clean          |
| v0.8.5 Linux amd64 (published)    | `cdfc327a8c6d` | clean                        | forced, 00:28Z | clean          |
| rc.9 Linux amd64                  | `3b5952cb5fb0` | clean                        | forced, 00:28Z | clean          |
| rc.49 Linux amd64                 | `1b70cdb19bc2` | clean                        | forced, 00:28Z | clean          |

v0.8.6 shipped from rc.49 after its rc-scan was re-dispatched on the same tag:
every reused report was clean, and `release.yml`'s own scan was clean. The flag
tracks no build feature found: removing a 430 KB embedded catalog left the
verdict per string unchanged. What this record previously called "the
verdict flips with the version string" is this: a different version string moves about
860 KB of layout, so each build is a never-seen file, judged on its first
sight. The build changes recorded below stand on their own measurements; the
first-sight effect is why one scan of one fresh file was never evidence.

The three rc.34 rows come from staging run 45160221048 (2026-11-23), whose
re-check ran about 65 minutes after first sight. Two cleared; `a9ca6f89ea3e`
still read `Trojan:Script/Wacatac.C!ml`, so the scan failed. A re-run would
have seen all three as known to VirusTotal and judged their labels at once, so
it could never pass (#3541).

**The re-check.** A report is pending when its only findings are Microsoft
results ending in `!ml` (no other engine, no unnamed count, no YARA match, no
non-benign Code insights verdict) and its `last_analysis_date` is earlier than
the file's `first_submission_date + VT_ML_RECHECK_DELAY`. The default delay is
10800 seconds, the longest gap measured above before such a label cleared.
The test uses VirusTotal's own dates, so it holds whether this run uploaded the
file or VirusTotal already knew it: a re-run behaves like the first run. A
pending report is not judged. After the poll pass the scan sleeps once, until
the latest due time among the pending files, then re-uploads every one of them
before it polls any (#3519; a re-upload since #4213, below). The re-checks
share one deadline, `VT_ML_RECHECK_TIMEOUT` (default 3600 seconds) after the
last re-check upload, and every report that arrives by then is judged by every
rule. A finding that persists in any of them fails the scan (exit 1).
Otherwise a re-check that missed the deadline is exit 2, one HARNESS ERROR
naming every such file, and the report's status is `ml-recheck-pending`. Its
`ml_recheck_pending` lists each such file: path, sha256,
`first_submission_date`, due time, deadline, first-sight findings and when its
re-check was requested.

**A refresh is a re-upload (#4213).** A known file whose report is not reused,
and every first-sight `!ml` re-check, is refreshed by uploading its bytes again
(`POST /files`, through `upload_url` over 32 MB), as an unknown file is. The
scan never sends `POST /files/{sha256}/analyse`. On the v0.8.13 scan
VirusTotal accepted that reanalysis request for five byte-identical VSIX text
files and never processed it: each analysis object answered 404 and each
file's dates stayed unchanged, while uploads in the same run were analysed in
minutes. Only the request changed: the `source` stays `reanalysed` or
`reanalysed-after-ml`, `lookup_analysis_date` is the lookup's, and a report is
judged only when it is newer than the lookup's and inside the file's window.
A refresh counts as an upload, so `requests_by_class.reanalysis` keeps its key
and reads 0, and `ml_recheck_pending[].reanalysis_requested_at` keeps its name
and records when the re-check upload was sent.

**An analysis that misses its deadline (#4064).** Each file submitted in the
first pass, uploaded or re-uploaded for a refresh, must have its report within
`VT_ANALYSIS_TIMEOUT` (default 1800 seconds) of its own submission; every file
gets at least one poll, so several slow analyses cost one timeout, not one
each. A file that misses its deadline no longer stops the scan: the other files
are still polled and judged, and the report lists it under `analysis_pending`
(path, sha256, `source` `uploaded` or `reanalysed`, `lookup_analysis_date`,
null for an upload, and `submitted_at`). It is never in `files[]` and never
counted as clean. A finding anywhere still fails the scan (exit 1); otherwise
the run is exit 2, one HARNESS ERROR naming every pending file, and the
report's status is `analysis-pending`. It ranks after `findings` and
`ml-recheck-expired` and before `ml-recheck-pending`; `ml_recheck_pending` is
still written beside it. Every other harness error (an HTTP error, a 429,
`VT_MAX_REQUESTS`, a rejected upload, an analysis completed without a newer
report, an unknown analysis status) still stops the scan with status `error`.

**The lookup re-judge (#3803).** A re-run of that scan would find the same
first-sight report, re-upload it and wait the same hour, so it
could fail the same way forever. Re-judge it by lookup instead, naming the
dispatched staging run whose scan ended `ml-recheck-pending` or
`analysis-pending`:

```bash
gh workflow run staging.yml --ref vX.Y.Z-rc.N -f rejudge-run=<run id>
```

That run builds nothing. Its scan job, still named `VirusTotal scan of the RC`
and limited to 60 minutes, checks that the named run is a completed dispatched
staging run of this RC tag at the same commit, downloads its `rc-artifacts`, `rc-margin` and
`vt-scan-report-rc`, and passes that report to `vt-scan.sh --prior-report`.
Before its first request vt-scan refuses a report with no entry in either
`ml_recheck_pending` or `analysis_pending`, a report of any other status, a
report that lists one file under both arrays, and any file set but the one the
report covers (`files[]` plus both arrays; exit 2, naming the missing and extra
sha256s).

A file listed in `analysis_pending` is looked up once. With no report (404),
or a `last_analysis_date` no later than the recorded `lookup_analysis_date`, it
is still pending: nothing is uploaded or sent for it, its record is
carried into the new report unchanged, and without a finding the run is exit 2,
status `analysis-pending`. Otherwise it is judged as any known file is, by
`VT_MIN_ENGINES`, the first-sight `!ml` rule, the reuse windows, engine
findings, YARA and Code insights. When a re-judge stays pending, a normal scan
(dispatch without `rejudge-run`) is the recourse.

A file listed in `ml_recheck_pending` is looked up once, with no new
upload. Its lookup must carry the
`first_submission_date` the report recorded, or the scan exits 2: it is not the
file that was first seen.

- a report dated at or after the file's due time is judged by every rule; a
  standing `!ml` label fails the scan (exit 1);
- an older report, before `first_submission_date + VT_ML_RECHECK_DEADLINE`
  (default 86400 seconds), is exit 2 with status `ml-recheck-pending`, naming
  the file and that deadline: dispatch the re-judge again later, naming the
  same original run;
- an older report past that deadline is exit 2 with status
  `ml-recheck-expired`: the RC is not released; cut a new one.

Only a clean re-judge uploads `rc-margin-scan-<tag>`, and
`release-rc-margin-check.sh` reads the latest dispatched run on the tag, so it
sees the re-judge. Until a re-judge passes, the RC commit reads red in
`scripts/post-merge-check.sh`: its latest `VirusTotal scan of the RC` check is
the failed one. No flag or variable yields exit 0 without a judged report for
every file. A report with any other status (an older `error`) cannot be
re-judged; dispatch a normal scan.

A Microsoft `!ml`-only report dated at or after its due time is not deferred:
the measured window has passed. A report fresh enough to reuse fails at once
(exit 1) with no refresh; an older one gets the usual first-pass refresh
re-upload and is judged on that. A would-be pending report with no numeric
`first_submission_date`, or one later than its last analysis, is exit 2 naming
the file. Each
file gets at most one refresh per run, and there is never a second
re-check. A Microsoft `!ml` finding beside any other finding fails at once as
before. The report lists each re-checked file under `judged_on_reanalysis`
(first-sight findings and both dates), its `source` is `reanalysed-after-ml`,
and the summary names it. rc-scan and release.yml's scan step carry 180 more
minutes of timeout for the sleep and 60 more for the batch deadline. Nothing is
called a false positive, nothing is submitted to a vendor, and nothing is
allowlisted.

## Dependencies that move the Microsoft model's score

v0.8.4's unstripped Linux binary was flagged too (`Trojan:Script/Wacatac.B!ml`,
sha256 `3ba7e66c…`), with DWARF present. The rc.1 build of the same commit was
clean, and the two differ only in their version string. Session 86 rescanned the
published v0.7.2 binary on that day's model (clean, 0/64) and then swapped
dependency sets between 0.7.2's code and newer code. Every build was Linux
amd64, scanned with `scripts/vt-scan.sh`:

| Dependency set                                                                                | Code                                  | Builds | Flagged by Microsoft |
| --------------------------------------------------------------------------------------------- | ------------------------------------- | ------ | -------------------- |
| `modernc.org/sqlite` 1.60.1, `libc` 1.77.1, `go-humanize` 1.0.1, `oapi-codegen/runtime` 1.7.0 | 0.7.2, 0.8.4 and `main` at `8c0df4d4` | 11     | 0                    |
| `modernc.org/sqlite` 1.61.1, `libc` 1.79.0, `go-humanize` 1.1.0, `oapi-codegen/runtime` 1.8.0 | 0.8.2 to 0.8.5                        | 12     | 6                    |
| As above, with `oapi-codegen/runtime` 1.7.0                                                   | 0.8.4                                 | 1      | 1                    |

On the newer set builds that differ only in the version string got opposite
first-sight verdicts (see [First-sight findings](#first-sight-findings-3398)), and no
script-like string differs between the two sets. The newer `libc` and
`sqlite`, a C-to-Go translation of SQLite, add about 3,000 unique strings of
translated C and symbol data. That shifts the statistical profile the model
scores. Stripping does not decide it. DWARF made unstripped builds better
odds, but it is not a guarantee.

So these four modules are pinned to the clean set (#3104).
`TestScoreSensitiveModulesStayPinned` in `cmd/release-dwarf-check` fails if
`go.mod` moves any of them, and `.github/dependabot.yml` ignores version updates
for them. Advisories still surface as Dependabot alerts. `go-humanize` moves
with `sqlite`, because `go mod tidy` raises it to 1.1.0 when `sqlite` 1.61.x is
required.

**Raising a pinned module.** Build the Linux amd64 binary from the candidate
`go.mod` at four or more version strings, for example `X.Y.Z-rc.1`, `X.Y.Z`,
`X.Y.Z-rc.2` and `X.Y+1.0-rc.1`. Build each in a clone that holds only the tag
`vX.Y.Z…`:
`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-X main.version=<v> -X 'main.vendor=Edibu, LLC'" ./cmd/nightgauge`.
Scan each one with `scripts/vt-scan.sh`, and raise the pin in the same pull
request only if every build is clean. If a security advisory forces a raise
that does not scan clean, the release waits until a clean set exists.

## Homebrew cask quarantine hook (#3067)

`homebrew_casks[].hooks.post.install` in `.goreleaser.yml` runs
`xattr -dr com.apple.quarantine` on the installed binary. Release binaries are
Developer ID signed (#3064), but notarization in `release.yml` is optional and
best-effort: it needs `APPLE_ID`, `APPLE_TEAM_ID` and `APPLE_APP_PASSWORD`, and a
notary failure is only a warning. A signature alone does not qualify, because
Gatekeeper's install assessment needs a notarization ticket registered with
Apple. A bare Mach-O cannot have one stapled, so Gatekeeper fetches it online.

The hook may be removed only once a release's macOS binaries pass
`spctl -a -vvv -t install <binary>` with `source=Notarized Developer ID`.
Before that, notarization must be made required in `release.yml`.

## darwin/amd64 and the code signature (#3161)

v0.8.6-rc.2's darwin/amd64 binary was flagged (`Trojan:Script/Wacatac.B!ml`,
sha256 `10008b958313…`). The VSIX and the tarball ship that one build (#3064),
so unifying them cannot fix it. Every variant below is darwin/amd64, built
`CGO_ENABLED=0 go build -trimpath` with go1.26.10 and scanned with
`scripts/vt-scan.sh`. "Signed" means ad-hoc `codesign --sign - --options
runtime`, which reproduces the Developer ID verdicts.

**Session 88 (rounds 1 to 3).** Unsigned default builds were flagged at 2 of 4
version strings. Unsigned `-compressdwarf=false` builds were clean at 7 of 7.
Signing put the score back over the threshold. Signed, the default build was
clean at 1 of 3 version strings, `-compressdwarf=false` at 2 of 3, and
`CGO_ENABLED=1 -linkmode=external` at 2 of 3. The full table is on #3161.

**Round 4.** Every candidate uses `-compressdwarf=false` and is signed.

| Candidate                                    | 0.8.6-rc.3             | 0.8.6                | 0.8.6-rc.4           | 0.8.7-rc.1                 | 0.8.7                      |
| -------------------------------------------- | ---------------------- | -------------------- | -------------------- | -------------------------- | -------------------------- |
| `CGO_ENABLED=1 -linkmode=external`           | `cc58ce923761` flagged | not scanned          | not scanned          | not scanned                | not scanned                |
| `codesign --pagesize 16384`                  | `35f857bbf97f` flagged | not scanned          | not scanned          | not scanned                | not scanned                |
| `codesign --pagesize 65536`                  | `f7c1a48ba209` clean   | not scanned          | not scanned          | not scanned                | not scanned                |
| `GOAMD64=v3`                                 | `49a479dddf18` flagged | not scanned          | not scanned          | not scanned                | not scanned                |
| Probe manifest not embedded (diagnostic)     | `34e54fd85b19` clean   | `d9e78389fc61` clean | `55fb76f74ae0` clean | `843069d4ebd1` **flagged** | `008b1c75820a` **flagged** |
| OpenCode plugin JS not embedded (diagnostic) | `ae87835f7ec2` clean   | `e1f3a73bd89e` clean | `3be849d9bd7d` clean | `827c339484ba` clean       | `a947d90717d1` **flagged** |

A candidate flagged at `0.8.6-rc.3` was not scanned further. A `--pagesize`
other than 4096 cannot ship whatever it scans. XNU refuses a CodeDirectory
whose page shift is neither 4K nor the kernel's own page size
(`bsd/kern/ubc_subr.c`), and an Intel Mac's page size is 4K. The two
diagnostic builds replaced the embedded files' content and are not shippable
code.

**Round 5: universal Mach-O.** darwin/amd64 and darwin/arm64 built as above
(`-compressdwarf=false`, the release's version and vendor strings), joined with
`lipo -create`, then signed. Each file is 162 MB and carries `x86_64 arm64`, and
`release-dwarf-check` passes. The round spent 31 VirusTotal requests.

| Version      | sha256         | Verdict                |
| ------------ | -------------- | ---------------------- |
| `0.8.6-rc.3` | `ad838c98ee55` | clean, 0 of 75 engines |
| `0.8.6`      | `bfb622fdf0d2` | clean, 0 of 75 engines |
| `0.8.6-rc.4` | `60e88d257564` | clean, 0 of 75 engines |
| `0.8.7-rc.1` | `748130d4d4fe` | clean, 0 of 75 engines |
| `0.8.7`      | `42b363b59461` | clean, 0 of 75 engines |

**Cause.** The thin darwin/amd64 Mach-O sits at the threshold of Microsoft's
model. The version string or a few kilobytes of embedded data flip the verdict,
and the 4K-page code signature pushes the score up. No build, link or signing
option for the thin file was clean when signed at every version string tested.
The signed universal file was clean at all five, including the two
(`0.8.7-rc.1`, `0.8.7`) that flagged both round 4 diagnostic builds.

**What ships.** `make build-all` builds the darwin binaries with
`-compressdwarf=false`, and `make darwin-universal` joins them into
`bin/nightgauge-darwin-universal`. staging.yml and release.yml sign that one
file and copy it over `bin/nightgauge-darwin-amd64` and
`bin/nightgauge-darwin-arm64`, so both darwin VSIXs, both darwin archives and
the cask carry identical bytes. `scripts/verify-darwin-universal.sh` fails the
run when a darwin VSIX or bin/ binary is not that file. Each darwin download is
about twice the size of a thin one. The universal file stayed clean on go1.27.3
at the same five version strings (#3192).

**Rule.** A darwin binary change ships only if the signed build is clean at five
or more version strings, `0.8.6-rc.3` among them. Shipping a thin darwin binary
again is such a change. Nothing here is allowlisted or reported as a false
positive. A flagged darwin binary holds the release.

## macOS notifier app (#3249)

Notification Center attributes a banner to the bundle that posts it. The
Notification hook used `osascript`, so every banner read "Script Editor" and a
click opened `Untitled.scpt`. A bare Mach-O has no bundle identity, so the
release ships a small helper app instead:

- **Source and build.** `cmd/nightgauge-notifier/` (`main.swift`,
  `Info.plist`); `make darwin-notifier` runs `scripts/build-darwin-notifier.sh`,
  which builds `bin/nightgauge-notifier.app` universal (x86_64 + arm64),
  macOS 12+, `LSUIElement` (no Dock icon). The bundle id
  `com.nightgauge.notifier` is permanent: macOS keys notification permission
  on it. The banner icon is `Contents/Resources/nightgauge.icns`, named by
  `CFBundleIconFile` and built with `sips` and `iconutil` from
  `packages/nightgauge/resources/nightgauge-icon.png` (#4104); a missing or
  unreadable icon source fails the build.
- **Delivery.** `notifyMacOS` finds the bundle with `internal/shippedfiles`
  (`dist/nightgauge-notifier.app` in the VSIX, beside the binary in an archive,
  `bin/` in a checkout) and runs
  its executable with `--title`/`--message` argv, no shell. There is no
  `osascript` fallback. A banner click relaunches the helper, which exits.
- **Signing.** `sign-macos-binaries.sh` signs the bundle with the same
  Developer ID and hardened runtime as the CLI, notarizes it, and staples the
  ticket (an `.app` can be stapled; a bare Mach-O cannot).
- **Verification.** `verify-darwin-universal.sh` requires the bundle in
  `bin/`, a universal executable, and byte-identical copies in both darwin
  VSIXs. "Verify VSIX contents" checks its signature and that the linux VSIX
  does not carry it.
- **Not pinned.** Unlike the script payloads, the bundle is located without a
  sha256 check: it is re-signed every release, so the binary cannot pin its
  bytes, and it sits beside the binary at the binary's own trust level.
- **Archives and cask.** `.goreleaser.yml` builds and archives darwin and
  linux separately, so only the darwin archives carry the signed
  `bin/nightgauge-notifier.app` at `<exe dir>/nightgauge-notifier.app`. The
  cask clears its quarantine with the binary's. `verify-archive-binaries.sh`
  fails a darwin archive whose notifier executable differs from `bin/` or is
  absent, and a linux archive that carries one. It also fails a darwin
  archive whose bundle lacks `Contents/Info.plist` or its `_CodeSignature`
  seal, and, on macOS, one that fails `codesign --verify --deep --strict` or
  whose `TeamIdentifier` differs from the archived `nightgauge` (#4103); off
  macOS it prints a notice and skips the codesign checks. On every OS it
  fails a bundle whose `Info.plist` names no usable `CFBundleIconFile`
  (absent, a path or a dotfile), or whose named icon is missing or empty in
  `Contents/Resources` (#4110). It reads the plist with `plutil` where
  present and parses the XML otherwise; a plist it cannot parse (a binary
  plist without `plutil`) is a `HARNESS ERROR`.
  `TestNotifierShipsOnlyInDarwinArchivesAndCask` pins the per-OS builds, the
  darwin-only archive entry and the cask's quarantine clear. A `go install` build has no
  helper and reports `notifier not found` on macOS.

## Linux amd64 margin and the margin scan (#3192)

v0.8.6-rc.3's Linux amd64 binary was flagged (`Trojan:Script/Wacatac.B!ml`,
sha256 `fc38f3df…`, reproduced byte for byte from `adc53828`). 86 builds were
measured, each scanned with `scripts/vt-scan.sh` only. Every build is Linux
amd64, `CGO_ENABLED=0 go build -trimpath` with the release's version and
vendor strings, and differs from rc.3's tree by the one named change. Each was
built at several version strings and nothing else.

| Variant                                                      | Builds | Flagged by Microsoft |
| ------------------------------------------------------------ | -----: | -------------------: |
| rc.3's tree as staging built it, go1.26.11                   |      6 |                    3 |
| go1.26.10 (toolchain bump reverted)                          |      5 |                    3 |
| `x/sys` 0.49.0, `x/oauth2` 0.37.0 (dependency bump reverted) |      6 |                    1 |
| rc.2's code (`10a3d0f3`) on go1.26.11                        |      3 |                    2 |
| `-compressdwarf=false`                                       |      6 |                    1 |
| Embedded text assets gzipped (diagnostic)                    |      6 |                    4 |
| go1.27.3                                                     |      5 |                    1 |
| `-buildmode=pie`                                             |      5 |                    3 |
| `GOAMD64=v2`                                                 |      5 |                    3 |
| v0.8.5's tree (`a70689f4`) on go1.26.11                      |      5 |                    1 |
| `8c0df4d4`, before the #3104 pin                             |      5 |                    5 |
| `modernc.org/sqlite` driver import removed (diagnostic)      |      6 |                    2 |
| **go1.27.3 and `-compressdwarf=false`**                      | **18** |      **1** (`0.8.9`) |
| darwin universal, go1.27.3 (the #3161 recipe)                |      5 |                    0 |

The four variants the cause turns on are recorded per build in
[Cause measurement](#cause-measurement-the-four-required-variants). The
other variants' per-build sha256 and verdicts are on #3192.

**Cause.** No change between rc.2 and rc.3 caused it. Each suspected change,
reverted alone, was still flagged. First-sight verdicts differ by version string in
every variant (each string is a never-seen file; see
[First-sight findings](#first-sight-findings-3398)): rc.3's tree was flagged at `0.8.6-rc.3`, `0.8.6` and `0.8.7`,
and clean at `0.8.6-rc.4`, `0.8.6-rc.5` and `0.8.7-rc.1`. The Linux ELF as a
whole sits at this model's threshold, at least since v0.8.5. rc.1 and rc.2 were
each clean at one string, and that was read as a fix. It was not.

**What ships.** `-compressdwarf=false` on every release target
(`RELEASE_LDFLAGS` in the `Makefile`, mirrored in `.goreleaser.yml`) on the
go1.27 toolchain: the lowest rate measured, 1 of 18 on go1.27.3, against 3 of 6
as rc.3 was built. Neither change alone did as well. `go.mod` names go1.27.5,
not go1.27.3: GO-2026-6859, a `net/http` vulnerability this code reaches, is
fixed only in go1.27.4 (main's go1.26.11 already had the fix), and
GO-2026-7052, in the standard library's HTTP/2 code, is fixed only in
go1.27.5, so either older patch would fail `govulncheck`. A new patch release
is unmeasured until the first RC built on it: that RC's own scan and its three
margin strings measure it at four version strings, and the release gate holds
the release until they are clean. The residual is not zero, so the
build is paired with the margin scan. Uncompressed DWARF adds about 17 MB to
the Linux binary before compression. The Linux amd64 build alone also compiles
first-party packages without inlining
([First-party inlining](#first-party-inlining-4369)).

**Rule.** One clean scan is not evidence. A build change, or a raise of a
score-sensitive pin, is accepted only when it is clean at four or more version
strings, the release string among them. A margin finding is fixed by changing
the build, never by picking another version number. It is never reported to
the vendor as a false positive and never allowlisted.

**The margin scan.** For an RC `X.Y.Z-rc.N`, `scripts/release-margin-builds.sh`
builds the Linux amd64 binary and the signed universal darwin file at `X.Y.Z`
(the release string), `X.Y.Z-rc.(N+1)` and `X.Y.(Z+1)-rc.1`. It uses the
Makefile's `build-release-targets` and `darwin-universal` targets, so the flags
are the RC's own. Each string is built in a scratch clone of the RC checkout
made with `--no-tags`, at the same commit, carrying one local, never-pushed tag
`v<v>`, so Go stamps `mod github.com/nightgauge/nightgauge v<v>`. The `X.Y.Z`
build therefore carries the stamp `release.yml`'s build from tag `vX.Y.Z` does.
Built in the RC's own checkout it carried `vX.Y.Z-rc.N` and differed from the
release binary by about 860 KB (#3398). A checkout with uncommitted tracked
changes fails the step. `release-dwarf-check` fails any
`nightgauge-margin_<v>_*` file whose build info is not that module at `v<v>`
(`TestMarginStamp`). `-trimpath`, `CGO_ENABLED=0` and the same toolchain make
the build reproducible; the stamp is pinned, a cross-host hash is not. It
writes six raw, executable `nightgauge-margin_<v>_<target>`
binaries and a `margin-manifest.txt` (`<version> <file> <sha256>` per line).
They are not archived: the scan gate scans an archive and then the binary
inside it, so an archive cost each build two uploads (#3202). They are built
and scanned only in the `staging.yml` run dispatched on the RC chosen to become
the release (`gh workflow run staging.yml --ref vX.Y.Z-rc.N`, #3213); an RC tag
push builds neither them nor the VirusTotal scan. In that run:

- `dry-run` builds them, DWARF-checks them and uploads `rc-margin-<tag>`. They
  never enter `rc-artifacts-*` or a GitHub Release.
- `rc-scan` fails unless it holds six binaries and the manifest, then scans them
  with the RC's own files in one `release-scan-gate.sh local` call. Any finding
  fails the RC. After a clean scan it uploads `rc-margin-scan-<tag>` (the
  manifest and the report), kept 90 days.

**The release gate.** `release.yml`'s first step after checkout runs
`scripts/release-rc-margin-check.sh`. It passes only when an RC tag
`vX.Y.Z-rc.N` points at the release tag's commit, the latest staging run
dispatched on that tag has a successful `rc-scan`, and its unexpired `rc-margin-scan-*` manifest names
`X.Y.Z`. Otherwise nothing is built. It has no override. An expired record
(after 90 days) means a new RC on the commit.

**Tests.** `TestStagingWorkflowBuildsMarginBinaries`,
`TestRCScanScansMarginBinaries` and `TestReleaseWorkflowRequiresMarginScannedRC`
in `cmd/release-dwarf-check` fail if a step is removed, moved, made
non-failing, or stops feeding the scan. `scripts/test-release-margin.sh` (run by
`scripts/ci-local.sh`) covers the version strings, the six-binary count, and
each verdict of the release gate against a stub `gh`.

### Structural fix: the release CLI drops go-git and SQLite

The residual above is a margin, not a cause. The cause is how much code the
Linux binary carries that this model scores. Two dependencies were most of it:
go-git (with its SSH stack, OpenPGP and a second SHA-1) and `modernc.org/sqlite`,
an embedded C-to-Go SQLite engine. A build without them measured 28.84 MB
stripped, against 36.86 MB for `main`. The release CLI no longer links either:

- `internal/git` runs the `git` CLI for every read as well as every mutation.
  The test-only init, commit and remote helpers live in `internal/gittest`.
  `go.mod` no longer requires go-git or the modules only it needed.
- The GitLab webhook dedupe cache is a JSON file store with the same window
  semantics (`internal/gitlab/webhook_dedup.go`).
- The model-stream watchdog reads OpenCode's `opencode.db` through the `sqlite3`
  CLI. When `sqlite3` is not on `PATH` it logs that once and uses the plugin's
  stream-heartbeat file alone. Without the CLI it cannot see a running tool, so
  it stops the stage only after ten bounds with no heartbeat or stream event.
- `modernc.org/sqlite` and its pinned dependencies stay in `go.mod` through a
  test-only import (the watchdog's fixture database), so
  `TestScoreSensitiveModulesStayPinned` still holds the pins. The binary does
  not link them.

The binary still ships unstripped, with uncompressed DWARF. Since #4369 the
Linux amd64 build also compiles first-party packages without inlining
([First-party inlining](#first-party-inlining-4369)). Two guards in
`cmd/release-dwarf-check` keep the dependencies out:

- `TestReleaseCLIDoesNotLinkGoGitSQLiteOrGoTypes` runs `go list -deps` for the
  linux/amd64 CLI and fails, naming the importer, on any `github.com/go-git/`,
  `modernc.org/`, ProtonMail or circl package, or on an exact entry of
  `unlinkedPackages` (`go/types`, `log/slog`, `testing/fstest`,
  `github.com/Masterminds/semver/v3`, `archive/tar`, `archive/zip`).
- The checker itself fails (exit `1`) a Linux amd64 binary whose stripped size —
  file size less its DWARF sections, `.symtab` and `.strtab` — exceeds 30 MiB.
  `staging.yml` and `release.yml` run it on every packaged binary, and
  `ci.yml` runs it on every heavy-path pull request (#3674).

The RC margin scan stays the gate. An RC cut after this change must pass it,
and the operator scans `main`'s Linux amd64 binary at eight or more version
strings and records each verdict on #3192.

#### go/types (#3675)

One `types.ExprString` call in the PR-create acceptance-criteria matcher linked
`go/types`, and with it `go/constant`, `go/version`, `internal/types/errors`,
`internal/gover`, `internal/goversion`, `container/heap` and `hash/maphash`. The
linux/amd64 CLI measured 30.07 MiB stripped, over the limit. A package-local
port of the printer (`acExprString`, tested for parity with `types.ExprString`)
replaced the call; `go list -deps` lost only those eight packages, and the CLI
built with the release flags measures 28.97 MiB. `go/types` is in
`unlinkedPackages`, so the guard above fails if it returns. Test files may still
import it.

#### log/slog and testing/fstest (#4197)

The linux/amd64 CLI measured 31,506,729 bytes stripped at `ecdf1e266`, over the
31,457,280-byte limit. Each package had one production caller: a `slog.Warn` in
the Copilot adapter and an `fstest.MapFS` serving the OpenCode plugin tree. A
`log.Print` of the same line (tested byte for byte against `slog.Warn`) and a
package-local read-only `fs.FS` (tested with `fstest.TestFS`) replaced them.
`go list -deps` lost only `log/slog`, `log/slog/internal`,
`log/slog/internal/buffer`, `testing/fstest` and `testing/iotest`, and the CLI
built with the release flags measures 31,383,849 bytes (29.93 MiB). Both are in
`unlinkedPackages`; test files may still import them.

#### Masterminds semver (#4278)

The linux/amd64 CLI measured 31,453,480 bytes stripped at `35c07ce83`, 3,800
bytes under the limit. `github.com/Masterminds/semver/v3` had one production
caller: the version-downgrade gate's range parser, which only needed a
(major, minor, patch) triple and `LessThan`. A package-local parser of the
library's default (coerced, loose) grammar replaced it, checked against the
library by a table and a fuzz target. `go list -deps` lost only
`github.com/Masterminds/semver/v3`, and the CLI built with the release flags
measures 31,412,516 bytes (29.96 MiB), 40,964 bytes smaller. The module is in
`unlinkedPackages`; the parity test still imports it.

#### archive/tar and archive/zip (#4279)

The linux/amd64 CLI measured 31,449,384 bytes stripped at `168e9cfa9`, 7,896
bytes under the limit. `archive/tar` and `archive/zip` had one production
caller: the bin-dir guard's `tar -P` and `unzip -:` checks, which only need each
member's name and whether it is a link. Package-local listers replaced them
(`internal/hooks/careful_bindir_tar.go`, `careful_bindir_zip.go`). Each ports
the Go 1.27.5 reader step for step (`tar.Reader.Next`; `zip.Reader.init` and
`FileHeader.Mode`), and differential tests and two fuzz targets hold it to the
library: when the library errors the lister errors, and when the library
succeeds the lister returns the same names in the same order or errors. The
member and byte caps are unchanged, and the tar lister reads the same bytes per
header, so the byte cap trips at the same point. `go list -deps` lost only
`archive/tar` and `archive/zip`, and the CLI built with the release flags
measures 31,301,929 bytes (29.85 MiB), 147,455 bytes smaller. Both are in
`unlinkedPackages`; the parity tests still import them.

Both honour `GODEBUG` `tarinsecurepath=0` and `zipinsecurepath=0` as the
library does, reading the variable with the runtime's last-wins rule. The one
divergence fails closed: a tar global PAX header (`g`) with a record the
library's `mergePAX` rejects (an unparsable `uid`, `gid`, `size` or time) is an
error. The library ignores that error and returns a name that depends on map
iteration order.

#### OpenCode catalog map (#4362)

The linux/amd64 CLI measured 31,465,765 bytes stripped at `6100d7478`, 8,485
bytes over the limit, with no new package linked. The largest generated function
in first-party code was the initializer of `openCodeCatalogEnv`, a 327-entry
`map[string][]string` literal: 42,968 bytes of code, because Go builds a map
literal with slice values one insert at a time. The entries are now static rows
(`openCodeCatalogEnvRows`) that a short loop loads into the same map at start. The
CLI built with the release flags measures 31,441,189 bytes (29.98 MiB), 24,576
bytes smaller. `TestOpenCodeCatalogEnvMatchesThePinnedCatalog` holds the map to
the pinned catalog and fails on a repeated row.

#### Conversation tool schemas (#4345)

The linux/amd64 CLI measured 31,465,767 bytes stripped at `eace3d39d`, 8,487
bytes over the limit, with no new package linked. The initializer of the
conversation tool registry was 20,315 bytes of code, because the compiler inlined
the schema helpers (`object`, `str`, `integer`, `oneOf`) and expanded a map build
at every call. They are now `//go:noinline`. The CLI built with the release flags
measures 31,449,382 bytes (29.99 MiB), 16,385 bytes smaller.

#### First-party inlining (#4369)

The Linux amd64 release build passes exactly this argument to `go build`:

```text
-gcflags=github.com/nightgauge/nightgauge/...=-l
```

`-l` turns inlining off for the packages the pattern matches: this module's own.
The standard library and other modules still compile with inlining.

**Scope.** Three build paths carry it: `make build-release-linux-amd64` (through
`RELEASE_LINUX_GCFLAGS`, which only that target uses), the `linux` build in
`.goreleaser.yml`, and the bundled build in `scripts/clean-install-e2e.sh`. The
darwin builds and `build-cli` do not.

**Size.** At `c245a306d` the CLI measured 31,441,189 bytes stripped, 16,091 bytes
under the limit. With the argument the same commit measures 28,991,781 bytes
(27.65 MiB), 2,449,408 bytes smaller, with no source change. Most of the saving
is standard-library code, such as `fmt.Errorf`, that the compiler otherwise
copies into first-party call sites.

**Scan.** Measured at `c245a306d` with go1.27.5, one `--no-tags` clone per
version string, scanned with `scripts/vt-scan.sh`. All four strings the
**Rule** above requires were clean:

| Version        | sha256                                                             | Verdict           |
| -------------- | ------------------------------------------------------------------ | ----------------- |
| `0.8.14`       | `75ecc2106a3efe6b6f69f54a6249308d586d236bb637315d4e7598b1e139cded` | clean, 74 engines |
| `0.8.14-rc.19` | `c3847a3a7a90aecc88c6394553020cb3b9140b2eab28a227f5324271988d4b99` | clean, 74 engines |
| `0.8.14-rc.20` | `e3e9c85e114bcb922f063e2f2f6e5304e00b287bd6f553d26348722031e8ed4b` | clean, 74 engines |
| `0.8.15-rc.1`  | `b1fa122420d1caaf5e296f1e78331d621710623d628834ed2e0fd2446e3fa0a5` | clean, 74 engines |

This does not replace the dispatched RC scan and its margin builds, which stay
the release gate.

**Behavior and speed.** `go test ./...` with the argument passes in all 161
packages that have tests. Median user CPU time over five runs on darwin/arm64:

| Command                                      | Without | With    |
| -------------------------------------------- | ------- | ------- |
| `preflight links`                            | 0.098 s | 0.100 s |
| `preflight skill-shell-state`                | 0.072 s | 0.069 s |
| `preflight secrets --workdir internal/hooks` | 0.144 s | 0.140 s |

### Cause measurement: the four required variants

Method, as the operator ran it on 2026-11-11. Every build is the following,
from a clean clone, with the one named change:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-X main.version=<v> -X 'main.vendor=Edibu, LLC'" ./cmd/nightgauge
```

Every scan used `scripts/vt-scan.sh` only: no browser upload, no vendor
false-positive form, no allowlist, no `--allow-red-job`. A build counts as
clean only when every engine reports it clean. Microsoft was the only engine
that reported anything.

The flagged ELF reproduces byte for byte: `adc53828` built at `0.8.6-rc.3` this
way is `fc38f3df02e9abf2e88acf840e4bce7c420f2d9569cc72d13ab9bc3ddf691f9d`,
the sha256 staging shipped.

**A. rc.3's tree (`adc53828`) as staging builds it, go1.26.11.** Flagged 3 of 6.

| Version      | sha256                                                             | Microsoft                    |
| ------------ | ------------------------------------------------------------------ | ---------------------------- |
| `0.8.6-rc.3` | `fc38f3df02e9abf2e88acf840e4bce7c420f2d9569cc72d13ab9bc3ddf691f9d` | `Trojan:Script/Wacatac.B!ml` |
| `0.8.6-rc.4` | `328c8c7a8fe323081828b9804977bc6f88f5d05bf0e327ab554179a290c944cb` | clean                        |
| `0.8.6`      | `90b1f2634f733aacb6ea8cb381ed9541913d977979abeab194bd350895eda1a3` | `Trojan:Script/Wacatac.C!ml` |
| `0.8.7-rc.1` | `bf3a478caeb463640d2a128ccdafc4204550343c2a7f0772684591eeb3752b51` | clean                        |
| `0.8.6-rc.5` | `d05613e7a0f8c885dc1c8179159032c2df5cf475a88c3db7e688357bae659044` | clean                        |
| `0.8.7`      | `48ff20516a77db6cb378798ccd689fc997009418644d6d535a0e88ee2bf5ed15` | `Trojan:Script/Wacatac.B!ml` |

**B. go1.26.11 reverted to go1.26.10, the only change.** Flagged 3 of 5: the
toolchain bump is not the cause.

| Version      | sha256                                                             | Microsoft                    |
| ------------ | ------------------------------------------------------------------ | ---------------------------- |
| `0.8.6-rc.3` | `f9d9c0e94ccd42a296d6ab15a21195f6e82789a5c4b975eebde8fb06fd446ff4` | clean                        |
| `0.8.6-rc.4` | `0f1b73f0bee301f12373023513ea29ed9add63604b5e2ad9e49bfb8d0cc8517e` | `Trojan:Script/Wacatac.B!ml` |
| `0.8.6`      | `7dd567b9fc641e7dfc11f9e658724694cf768099fa65df1c173e288a5611e622` | clean                        |
| `0.8.6-rc.5` | `195dbd7203bea6c290a2dab0dc8b2c8833077d7bf798bea64f36a66f86e771a5` | `Trojan:Script/Wacatac.B!ml` |
| `0.8.7`      | `eaef6f531f3e41d5ab88d108e1f54ac0d7d3a8f8755f2a57b05559750b571c79` | `Trojan:Script/Wacatac.B!ml` |

**C. `x/sys` 0.49.0 and `x/oauth2` 0.37.0, the dependency bump reverted, the
only change.** Flagged 1 of 6: the dependency bump is not the cause.

| Version      | sha256                                                             | Microsoft                    |
| ------------ | ------------------------------------------------------------------ | ---------------------------- |
| `0.8.6-rc.3` | `29d7c1d7c973b8debf1378da02056c02a42e13400cb7ed0417d217240c70dd82` | clean                        |
| `0.8.6-rc.4` | `0cd485ec1c0b6d888a02c2b35bffd65c01e51b87d4fd5245b2866e2a1798ae29` | `Trojan:Script/Wacatac.C!ml` |
| `0.8.6`      | `17cbb0188666d94a730fcb0f5616f298452e748a8febdb7baf8736c00a242665` | clean                        |
| `0.8.7-rc.1` | `92b6e811249c3cbae21bd989ef047be40b96d22089547509502f7ee19604c9b5` | clean                        |
| `0.8.6-rc.5` | `d912802f5237716661f4ca0396e689b139777b16a42dc6cf9ab75d7ca0528808` | clean                        |
| `0.8.7`      | `7efced5d6f8b602287a138adcee72248a54285454f45b75affd5762469593c2d` | clean                        |

**D. rc.2's code (`10a3d0f3`) on go1.26.11.** Flagged 2 of 3: rc.2's own code
is flagged, so nothing between rc.2 and rc.3 is the cause.

| Version      | sha256                                                             | Microsoft                    |
| ------------ | ------------------------------------------------------------------ | ---------------------------- |
| `0.8.6-rc.3` | `9d618aa0c0e364cdc0a46473d320a5fb5e96729faf9750cffbaf38f688f5a51e` | clean                        |
| `0.8.6-rc.4` | `97d6db8db647c3235cbd37d7f3c393efc74c13ce55342582b6cb58aff1c6857c` | `Trojan:Script/Wacatac.B!ml` |
| `0.8.6`      | `739449b1d4beb6725e53ccc69d2ae28181a4c2ee2f0718cba7498451e1ec16fd` | `Trojan:Script/Wacatac.B!ml` |

In all four, builds that differ only in the version string got opposite
first-sight verdicts; see [First-sight findings](#first-sight-findings-3398).

### The RC scan request budget

The free VirusTotal key allows 4 requests a minute and 500 a day. One RC scan,
margin builds included, is budgeted at 160 requests (`VT_MAX_REQUESTS: "160"`
on `staging.yml`'s rc-scan step), so a second RC and a release fit in the same
day. A scan that would pass the budget stops before sending the request, with a
HARNESS ERROR, and the RC fails. The scan runs once per release, dispatched on
the chosen RC (#3213), not on every RC tag push.

Before its first lookup, every `vt-scan.sh` run reads the key's remaining
daily quota (one request, `GET /users/{key}/overall_quotas`). It estimates its
own cost as if VirusTotal knew none of its files: one lookup, one upload (two
over 32 MB) and one poll per unique file, seven more per unique file of any
kind for a first-sight `!ml` re-check (a re-upload and the six polls sent at
the default backoff when it completes within 15 minutes; one more, for
`upload_url`, over 32 MB), plus the quota read,
capped at
`VT_MAX_REQUESTS`. When fewer requests remain today, the scan stops with a
HARNESS ERROR naming both numbers, before it spends anything else. An answer
it cannot read is logged and the scan continues; a 429 on it is a HARNESS
ERROR. The report records `quota_remaining` and `quota_estimate`.

- **The RC's own files: about 60.** rc.3 sent 108 requests for 31 unique files.
  63 of them re-analysed 21 unchanged, clean hooks and scripts whose last
  analysis was older than 24 hours. A text file now reuses a clean, complete
  report for 14 days (`VT_REUSE_MAX_AGE_TEXT`), so it costs one lookup.
  Binaries, VSIXes and archives keep the 24-hour window
  (`VT_REUSE_MAX_AGE`): a classifier verdict on them moves without a byte
  changing. A report with any finding is never reused under the long window.
  The kind comes from the bytes: an ELF, Mach-O, PE, zip or gzip header, or a
  NUL byte in the first 8 KiB, makes a file a binary. `scripts/test-vt-scan.sh`
  replays rc.3's file list through the offline API double: 108 requests
  recorded, 52 under these rules.
- **The text files' window running out: about 58 more.** Reuse never moves
  VirusTotal's report date, so an RC cut 14 or more days after the text files
  were last analysed re-analyses all of them again. The same replay with every
  text file re-analysed takes 111 requests: rc.3's 21 reanalyses took 35
  polls, not one each. Their new reports then carry the next 14 days.
- **The six margin binaries: about 24.** Each is new to VirusTotal: a lookup,
  `upload_url` (they are over 32 MB), the upload and a poll.
- **Headroom: about 26**, shared by first-sight `!ml` re-checks (#3398) and
  polls of slow analyses. A re-check is a re-upload (two requests over 32 MB)
  plus up to six polls within 15 minutes, so the headroom holds about three when the text window
  has run out;
  more re-checks than that end the scan at the budget with a HARNESS ERROR.
  The budget stays at 160 so two RC scans and a release fit in the day's 500:
  the release scan's own budget is 180 (`VT_MAX_REQUESTS: "180"` on
  `release.yml`'s scan step), about 130 for its files and 50 for seven
  re-checks.
  On slow analyses: a report counts as
  reanalysed only when its date is later than the lookup's and within the
  file's window: 24 hours for a binary, VSIX, archive or any report with a
  finding, the long window only for a clean text file. A file poll that shows no
  newer date switches to polling the analysis object alone, one request per
  poll, until it completes; then the file is read again. When that analysis
  completes without a newer report (2026-11-11), the scan stops at once with
  exit 2 and the step is re-run; the lookup's report is never judged as the
  reanalysis. A newer analysis may mean the file object lags, so the file is
  read up to three more times; if its date still has not moved, the scan stops
  with exit 2 the same way (VirusTotal dates an analysis when it is created, so
  a folded one can look newer). A report that did move past the lookup's but
  sits outside the file's window is not lagging: it is polled until the
  timeout, never judged. An analysis object that answers 404 (rc.11:
  the upload was accepted, the analysis 404'd, and the file's report later
  showed a newer date) is not fatal: the file alone is polled until its
  report is newer and inside its window, then judged like any other, or the
  scan times out with exit 2.

Every `vt-scan.sh` run ends with a line counting its requests by class
(quota, lookups, uploads, reanalyses, polls; refresh re-uploads count as uploads and
reanalyses reads 0 since #4213), and the report carries the same counts
as `requests_by_class`; each entry records the reuse window that applied
(`reuse_window`) and the analysis date.

A measurement scan, such as an ad-hoc `vt-scan.sh` or `release-scan-gate.sh
local` run to test a hypothesis, spends the same daily quota as the release
path. Plan it against the day's remaining quota before the first request is
sent: count the requests already spent today (each report's `requests`), add
the planned scan's estimate from the rules above, and keep room for any RC or
release still due that day. Set `VT_MAX_REQUESTS` to that estimate so the scan
stops instead of spending the rest.

### Script payloads ship beside the binary (#3383)

Measured on `439968af` (#3192), the Linux amd64 CLI was flagged in 3 of 8
version strings with three script payloads in its bytes and 1 of 8 without
them. Removing them lowers the measured rate; it is not by itself shown to
clear it. The control is `439968af` unchanged; the variant is the same commit
with the three payloads replaced by a placeholder. Both were built with the
release flags and scanned with `scripts/vt-scan.sh`:

| Version     | Control                     | Variant (no payloads)       |
| ----------- | --------------------------- | --------------------------- |
| 0.8.6       | clean `10ed0810a549`        | clean `ec93494ed3fd`        |
| 0.8.6-rc.47 | Wacatac.C!ml `c03278a56d07` | clean `db3d5a5e179a`        |
| 0.8.6-rc.48 | clean `47f56da5f26b`        | clean `f868b9e2fcc4`        |
| 0.8.6-rc.49 | Wacatac.B!ml `30f399242d2f` | clean `a15e3fad9614`        |
| 0.8.7-rc.1  | clean `9a59d5cea0f5`        | clean `8d70e6d6f153`        |
| 0.8.7       | Wacatac.C!ml `daa875c98a4a` | clean `c2d1936662be`        |
| 0.8.8       | clean `7a5261f41d9e`        | Wacatac.B!ml `831d2e5967c2` |
| 0.9.0       | clean `dcdbffb797c0`        | clean `605a2bdbaad1`        |

Eight strings each are too few to call the difference proven. None of the
three payloads is in the binary now:

- the OpenCode plugin ships as `opencode-plugin/` beside the binary;
- the git pre-push hook ships as `git-hooks/pre-push`, which
  `nightgauge pre-push install` copies;
- the managed OpenCode install is `nightgauge opencode install`, which
  downloads the pinned installer, checks its sha256 in Go and only then runs
  it, so no shell download command is carried or printed.

`internal/shippedfiles` finds an entry `<name>` at, in order:
`$NIGHTGAUGE_SHIPPED_FILES_DIR/<name>` or the checkout path under it;
`<exe dir>/<name>` (release archive, Homebrew cask, symlinks resolved);
`<exe dir>/../<name>` (the VSIX's `dist/`); and `<exe dir>/../<source path>`
(a checkout's `bin/`). A miss names every path tried. A `go install` binary
has nothing beside it: set `NIGHTGAUGE_SHIPPED_FILES_DIR` to a checkout.
`.goreleaser.yml` `archives.files` and `bundle-marketplace.sh` ship both. Each
of these two must match the sha256 the binary pins for it, so a file found on
any path cannot replace the gate or the hook. The macOS notifier app is
located the same way but not pinned; see
[macOS notifier app](#macos-notifier-app-3249).
