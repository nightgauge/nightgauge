package github

import (
	"context"
	"fmt"
	"strings"

	forgetypes "github.com/nightgauge/nightgauge/internal/forge/types"
	"github.com/shurcooL/graphql"
)

func idToString(id graphql.ID) string {
	return fmt.Sprintf("%v", id)
}

// Label is an alias for forgetypes.Label — the canonical, forge-agnostic
// shape lives in internal/forge/types so future GitLab adapters share the
// same struct without an import cycle.
type Label = forgetypes.Label

// LabelService provides label CRUD operations via GraphQL.
type LabelService struct {
	client *Client
	owner  string
	repo   string
}

// NewLabelService creates a LabelService for the given owner/repo.
func NewLabelService(client *Client, owner, repo string) *LabelService {
	return &LabelService{
		client: client,
		owner:  owner,
		repo:   repo,
	}
}

// List returns all labels for the repository (first 100).
//
// REST since #849 — see listRepoLabels. The IDs it returns are still GraphQL
// node IDs, so Delete and Rename below consume them unchanged.
func (s *LabelService) List(ctx context.Context) ([]*Label, error) {
	nodes, err := listRepoLabels(ctx, s.client, s.owner, s.repo)
	if err != nil {
		return nil, err
	}

	labels := make([]*Label, 0, len(nodes))
	for _, n := range nodes {
		labels = append(labels, &Label{
			ID:          n.NodeID,
			Name:        n.Name,
			Description: n.Description,
			Color:       n.Color,
		})
	}
	return labels, nil
}

// ResolveNames maps label names to the node IDs the createIssue mutation
// takes, in the order given.
//
// Callers write names — `type:bug`, `component:sdk`. Names are the only form a
// human, a skill or an issue template ever produces; a node ID is an
// implementation detail of the forge that no caller has any way to know. Before
// #1214 `issue create --labels` documented and consumed IDs, so every
// documented invocation failed with `Could not resolve to a node with the
// global id of 'type:bug'` and agents fell back to `gh issue create`, bypassing
// the binary the skill mandates.
//
// Resolution is all-or-nothing and happens BEFORE any mutation: an unknown name
// returns an error naming the label and the repository, and the caller creates
// nothing. Half-labelling an issue and reporting success is worse than
// refusing, because the missing label is what the board syncs on.
//
// Matching is exact and case-sensitive — GitHub label names are, and a
// case-insensitive match would silently apply `Type:Bug` when the caller asked
// for `type:bug`. The returned IDs pair with the canonical Label values, so a
// caller can report exactly what it applied rather than echoing its input.
func (s *LabelService) ResolveNames(ctx context.Context, names []string) ([]*Label, error) {
	if len(names) == 0 {
		return nil, nil
	}

	existing, err := s.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list labels for %s/%s: %w", s.owner, s.repo, err)
	}
	byName := make(map[string]*Label, len(existing))
	for _, l := range existing {
		byName[l.Name] = l
	}

	resolved := make([]*Label, 0, len(names))
	var missing []string
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		l, ok := byName[name]
		if !ok {
			missing = append(missing, name)
			continue
		}
		resolved = append(resolved, l)
	}

	// Report every unknown name at once. Failing on the first means a caller
	// with three bad labels learns about them over three round trips.
	if len(missing) > 0 {
		return nil, fmt.Errorf("label %s not found on %s/%s",
			quoteJoin(missing), s.owner, s.repo)
	}
	return resolved, nil
}

// Get returns the label with the given name, or nil when the repository has
// no such label. It is a single REST read (see getRepoLabel); GitHub matches
// the name case-insensitively and the returned Name is the stored spelling.
func (s *LabelService) Get(ctx context.Context, name string) (*Label, error) {
	n, err := getRepoLabel(ctx, s.client, s.owner, s.repo, name)
	if err != nil || n == nil {
		return nil, err
	}
	return &Label{ID: n.NodeID, Name: n.Name, Description: n.Description, Color: n.Color}, nil
}

// Create creates a label in the repository. Idempotent: if a label with the
// same name already exists (one by-name lookup, matched case-insensitively as
// GitHub does), the stored label, with the repository's spelling of the name,
// is returned without fetching the repository ID or creating a duplicate.
// color should be a hex string without the leading "#" (e.g., "d73a4a").
func (s *LabelService) Create(ctx context.Context, name, description, color string) (*Label, error) {
	if color == "" {
		color = "cccccc"
	}

	// Idempotency check: one by-name lookup, not the full label listing
	// (#3697). Only an absent label pays for the repository-ID read and the
	// createLabel mutation.
	existing, err := s.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return existing, nil
	}

	// Fetch repository node ID required by the createLabel mutation.
	repoID, err := s.client.GetRepositoryID(ctx, s.owner, s.repo)
	if err != nil {
		return nil, fmt.Errorf("get repository ID for %s/%s: %w", s.owner, s.repo, err)
	}

	var m createLabelMutation
	input := map[string]interface{}{
		"input": CreateLabelInput{
			RepositoryID: graphql.ID(repoID),
			Name:         graphql.String(name),
			Description:  graphql.String(description),
			Color:        graphql.String(color),
		},
	}
	if err := s.client.mutate(ctx, &m, input); err != nil {
		return nil, fmt.Errorf("create label %q in %s/%s: %w", name, s.owner, s.repo, err)
	}

	node := m.CreateLabel.Label
	return &Label{
		ID:          idToString(node.ID),
		Name:        string(node.Name),
		Description: string(node.Description),
		Color:       string(node.Color),
	}, nil
}

// Delete deletes a label by its node ID.
func (s *LabelService) Delete(ctx context.Context, labelID string) error {
	var m deleteLabelMutation
	input := map[string]interface{}{
		"input": DeleteLabelInput{
			ID: graphql.ID(labelID),
		},
	}
	if err := s.client.mutate(ctx, &m, input); err != nil {
		return fmt.Errorf("delete label %q: %w", labelID, err)
	}
	return nil
}

// Rename renames a label in place, preserving every issue and pull-request
// association. GitHub's updateLabel mutation mutates the existing node, so the
// label keeps its ID and stays attached to every item that carries it. This is
// the only non-destructive way to change a label's name: a delete-then-create
// cycle produces a label with the same text but a new node ID, silently
// detaching it from every issue it was on.
//
// Idempotent by design so a partially-applied batch can be re-run: if oldName
// is absent but newName already exists, the existing label is returned without
// error. Passing oldName == newName is allowed and updates only color and
// description.
//
// description and color are optional — empty values leave the current value
// untouched rather than clearing it.
func (s *LabelService) Rename(ctx context.Context, oldName, newName, description, color string) (*Label, error) {
	if oldName == "" {
		return nil, fmt.Errorf("old label name is required")
	}
	if newName == "" {
		return nil, fmt.Errorf("new label name is required")
	}

	existing, err := s.List(ctx)
	if err != nil {
		return nil, err
	}

	var current, target *Label
	for _, l := range existing {
		switch l.Name {
		case oldName:
			current = l
		case newName:
			target = l
		}
	}

	// Already renamed by an earlier run — report success without mutating.
	if current == nil {
		if target != nil {
			return target, nil
		}
		return nil, fmt.Errorf("label %q not found in %s/%s", oldName, s.owner, s.repo)
	}

	// Renaming onto an occupied name would merge two label sets. GitHub rejects
	// it, and doing it by hand (relabel every issue, delete the old label) is a
	// different, lossy operation that this verb deliberately does not perform.
	if target != nil && oldName != newName {
		return nil, fmt.Errorf(
			"cannot rename %q to %q in %s/%s: a label named %q already exists; "+
				"merging two labels is not supported — relabel its issues first, then delete it",
			oldName, newName, s.owner, s.repo, newName)
	}

	name := graphql.String(newName)
	input := UpdateLabelInput{ID: graphql.ID(current.ID), Name: &name}
	if description != "" {
		d := graphql.String(description)
		input.Description = &d
	}
	if color != "" {
		c := graphql.String(color)
		input.Color = &c
	}

	var m updateLabelMutation
	if err := s.client.mutate(ctx, &m, map[string]interface{}{"input": input}); err != nil {
		return nil, fmt.Errorf("rename label %q to %q in %s/%s: %w", oldName, newName, s.owner, s.repo, err)
	}

	node := m.UpdateLabel.Label
	return &Label{
		ID:          idToString(node.ID),
		Name:        string(node.Name),
		Description: string(node.Description),
		Color:       string(node.Color),
	}, nil
}
