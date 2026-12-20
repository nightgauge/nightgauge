package selfupdate

// The rc channel's source (#3477, ADR-012). staging.yml builds a vX.Y.Z-rc.N
// tag and publishes no Release: the build is that run's rc-artifacts-<tag>
// Actions artifact. A staging build is eligible only with all of:
//
//   - a successful `push` run of .github/workflows/staging.yml from the
//     source repository itself, on an exact -rc.N tag (a main build and a
//     dispatched scan run never qualify);
//   - that tag still resolving, annotated or not, to the run's commit;
//   - that commit on the default branch;
//   - an unexpired rc-artifacts-<tag> artifact of that run, with a digest.
//
// Anything that cannot be read is an error, so nothing installs on it.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const (
	stagingWorkflowFile = "staging.yml"
	stagingWorkflowPath = ".github/workflows/" + stagingWorkflowFile
	stagingRunsPerPage  = 100
	// maxStagingCandidates bounds the runs one poll checks, newest first.
	maxStagingCandidates = 10
	// maxTagDepth bounds a chain of annotated tags.
	maxTagDepth = 3
)

var (
	rcTagPattern  = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+-rc\.[0-9]+$`)
	commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestPattern = regexp.MustCompile(`^sha256:([0-9a-f]{64})$`)
)

// Artifact is a staging run's rc-artifacts-<tag> bundle.
type Artifact struct {
	// Source is the owner/repo it was built in.
	Source string `json:"source"`
	RunID  int64  `json:"run_id"`
	// URL is the API's archive download URL, built from the source and the
	// artifact id, never taken from a response.
	URL string `json:"url"`
	// SHA256 is the API's digest of the zip.
	SHA256 string `json:"sha256"`
}

type stagingRun struct {
	ID         int64  `json:"id"`
	Path       string `json:"path"`
	Event      string `json:"event"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HeadBranch string `json:"head_branch"`
	HeadSHA    string `json:"head_sha"`
	HeadRepo   struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`

	version Version
}

// qualifies applies the rules the run's own record answers.
func (run *stagingRun) qualifies(source string) bool {
	path, _, _ := strings.Cut(run.Path, "@")
	if path != stagingWorkflowPath || run.Event != "push" || run.Status != "completed" || run.Conclusion != "success" ||
		!strings.EqualFold(run.HeadRepo.FullName, source) ||
		!rcTagPattern.MatchString(run.HeadBranch) || !commitPattern.MatchString(run.HeadSHA) {
		return false
	}
	v, err := ParseVersion(run.HeadBranch)
	if err != nil {
		return false
	}
	run.version = v
	return true
}

// newestStaging is the newest eligible staging build newer than floor.
func (r GitHubResolver) newestStaging(ctx context.Context, floor *Version) (Build, bool, error) {
	var page struct {
		Runs []stagingRun `json:"workflow_runs"`
	}
	path := fmt.Sprintf("/repos/%s/actions/workflows/%s/runs?event=push&status=success&per_page=%d",
		r.Source, stagingWorkflowFile, stagingRunsPerPage)
	if err := r.getJSON(ctx, path, &page); err != nil {
		if errors.Is(err, errNotFound) {
			return Build{}, false, fmt.Errorf("%s has no readable %s workflow: %w", r.Source, stagingWorkflowFile, err)
		}
		return Build{}, false, fmt.Errorf("list staging runs of %s: %w", r.Source, err)
	}
	var runs []stagingRun
	for _, run := range page.Runs {
		if run.qualifies(r.Source) && (floor == nil || run.version.Compare(*floor) > 0) {
			runs = append(runs, run)
		}
	}
	// Stable, so the newest run of one tag (the API's order) comes first.
	slices.SortStableFunc(runs, func(a, b stagingRun) int { return b.version.Compare(a.version) })
	if len(runs) == 0 {
		return Build{}, false, nil
	}

	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := r.getJSON(ctx, "/repos/"+r.Source, &repo); err != nil {
		return Build{}, false, fmt.Errorf("read %s: %w", r.Source, err)
	}
	if repo.DefaultBranch == "" {
		return Build{}, false, fmt.Errorf("%s names no default branch", r.Source)
	}
	for i, run := range runs {
		if i >= maxStagingCandidates {
			break
		}
		b, ok, err := r.stagingBuild(ctx, run, repo.DefaultBranch)
		if err != nil {
			return Build{}, false, fmt.Errorf("check staging build %s: %w", run.HeadBranch, err)
		}
		if ok {
			return b, true, nil
		}
	}
	return Build{}, false, nil
}

// stagingBuild checks the rules that take further reads.
func (r GitHubResolver) stagingBuild(ctx context.Context, run stagingRun, branch string) (Build, bool, error) {
	tag := run.HeadBranch
	sha, ok, err := r.tagCommit(ctx, tag)
	if err != nil || !ok || sha != run.HeadSHA {
		return Build{}, false, err
	}

	var cmp struct {
		Status string `json:"status"`
	}
	path := fmt.Sprintf("/repos/%s/compare/%s...%s?per_page=1", r.Source, sha, url.PathEscape(branch))
	if err := r.getJSON(ctx, path, &cmp); err != nil {
		if errors.Is(err, errNotFound) {
			return Build{}, false, nil // no common history
		}
		return Build{}, false, err
	}
	// The branch is ahead of, or at, the commit: the commit is on it.
	if cmp.Status != "ahead" && cmp.Status != "identical" {
		return Build{}, false, nil
	}

	var list struct {
		Artifacts []struct {
			ID      int64  `json:"id"`
			Name    string `json:"name"`
			Expired bool   `json:"expired"`
			Digest  string `json:"digest"`
			Run     struct {
				ID int64 `json:"id"`
			} `json:"workflow_run"`
		} `json:"artifacts"`
	}
	name := "rc-artifacts-" + tag
	path = fmt.Sprintf("/repos/%s/actions/runs/%d/artifacts?per_page=100&name=%s", r.Source, run.ID, url.QueryEscape(name))
	if err := r.getJSON(ctx, path, &list); err != nil {
		if errors.Is(err, errNotFound) {
			return Build{}, false, nil // the run was deleted
		}
		return Build{}, false, err
	}
	for _, a := range list.Artifacts {
		if a.Name != name || a.Expired || a.ID <= 0 || a.Run.ID != run.ID {
			continue
		}
		m := digestPattern.FindStringSubmatch(a.Digest)
		if m == nil {
			continue
		}
		return Build{Tag: tag, Version: run.version, Artifact: &Artifact{
			Source: r.Source,
			RunID:  run.ID,
			URL:    fmt.Sprintf("%s/repos/%s/actions/artifacts/%d/zip", r.apiBase(), r.Source, a.ID),
			SHA256: m[1],
		}}, true, nil
	}
	return Build{}, false, nil
}

// tagCommit resolves a tag, through annotated tag objects, to its commit.
func (r GitHubResolver) tagCommit(ctx context.Context, tag string) (string, bool, error) {
	type object struct {
		Type string `json:"type"`
		SHA  string `json:"sha"`
	}
	var ref struct {
		Object object `json:"object"`
	}
	if err := r.getJSON(ctx, fmt.Sprintf("/repos/%s/git/ref/tags/%s", r.Source, tag), &ref); err != nil {
		if errors.Is(err, errNotFound) {
			return "", false, nil // the tag was deleted
		}
		return "", false, err
	}
	obj := ref.Object
	for range maxTagDepth {
		if obj.Type != "tag" || !commitPattern.MatchString(obj.SHA) {
			break
		}
		var annotated struct {
			Object object `json:"object"`
		}
		if err := r.getJSON(ctx, fmt.Sprintf("/repos/%s/git/tags/%s", r.Source, obj.SHA), &annotated); err != nil {
			return "", false, err
		}
		obj = annotated.Object
	}
	if obj.Type != "commit" || !commitPattern.MatchString(obj.SHA) {
		return "", false, nil
	}
	return obj.SHA, true, nil
}
