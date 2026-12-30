package github

import "github.com/shurcooL/graphql"

// GraphQL query/mutation types for GitHub API.
// These are structured types consumed by shurcooL/graphql.

// --- Project Board Queries ---

// projectMetaQuery fetches project metadata (id, title, url) for an org-owned project.
type projectMetaQuery struct {
	Organization struct {
		ProjectV2 struct {
			ID    graphql.String
			Title graphql.String
			URL   graphql.String
		} `graphql:"projectV2(number: $projectNumber)"`
	} `graphql:"organization(login: $owner)"`
}

// userProjectMetaQuery fetches project metadata (id, title, url) for a user-owned project.
type userProjectMetaQuery struct {
	User struct {
		ProjectV2 struct {
			ID    graphql.String
			Title graphql.String
			URL   graphql.String
		} `graphql:"projectV2(number: $projectNumber)"`
	} `graphql:"user(login: $owner)"`
}

// projectV2Query fetches all items (no server-side filter). N is the item
// node, and so the document: projectItemNode selects the issues' relationship
// connections, leanProjectItemNode none of them (see boardItemNode).
type projectV2Query[N boardItemNode] struct {
	Organization struct {
		ProjectV2 struct {
			ID    graphql.ID
			Title graphql.String
			Items struct {
				PageInfo pageInfo
				Nodes    []N
			} `graphql:"items(first: $first, after: $after)"`
		} `graphql:"projectV2(number: $projectNumber)"`
	} `graphql:"organization(login: $owner)"`
}

// projectV2UpdatedAtQuery and userProjectV2UpdatedAtQuery are the board CHANGE
// PROBE (#847): the whole project object, reduced to the one field that says
// whether it moved.
//
// It selects no connection, so GitHub scores it at **1 point** against the
// **34** a two-page board read costs on this workspace — measured, not
// estimated. That ratio is the entire reason the probe exists: on an idle
// workspace the expensive read almost always discovers that nothing changed.
//
// UpdatedAt is graphql.String, not time.Time, because the DateTime scalar
// decodes as a string through shurcooL/graphql and naming a Go time type here
// makes the client send a scalar name the schema does not have. Callers parse
// RFC3339, the same way nodeToItem already does for item timestamps.
//
// `items { totalCount }` is deliberately NOT selected. It looks like the
// obvious change signal and it is the broken one: measured on a disposable
// board, totalCount read 0 for ~3s after an item was added while updatedAt was
// already fresh on the first read. A detector keyed on a count would miss the
// very add it was watching for, silently. See ProjectUpdatedAt.
type projectV2UpdatedAtQuery struct {
	Organization struct {
		ProjectV2 struct {
			UpdatedAt graphql.String
		} `graphql:"projectV2(number: $projectNumber)"`
	} `graphql:"organization(login: $owner)"`
}

type userProjectV2UpdatedAtQuery struct {
	User struct {
		ProjectV2 struct {
			UpdatedAt graphql.String
		} `graphql:"projectV2(number: $projectNumber)"`
	} `graphql:"user(login: $owner)"`
}

// projectV2FilteredQuery fetches items with server-side status filtering.
// Uses the query: parameter for efficient single-page fetches.
type projectV2FilteredQuery[N boardItemNode] struct {
	Organization struct {
		ProjectV2 struct {
			ID    graphql.ID
			Title graphql.String
			Items struct {
				PageInfo pageInfo
				Nodes    []N
			} `graphql:"items(first: $first, after: $after, query: $query)"`
		} `graphql:"projectV2(number: $projectNumber)"`
	} `graphql:"organization(login: $owner)"`
}

// --- User-owned Project Board Queries ---
// These mirror the organization queries above but use user(login: $owner)
// for GitHub user accounts that are not organizations.

type userProjectV2Query[N boardItemNode] struct {
	User struct {
		ProjectV2 struct {
			ID    graphql.ID
			Title graphql.String
			Items struct {
				PageInfo pageInfo
				Nodes    []N
			} `graphql:"items(first: $first, after: $after)"`
		} `graphql:"projectV2(number: $projectNumber)"`
	} `graphql:"user(login: $owner)"`
}

type userProjectV2FilteredQuery[N boardItemNode] struct {
	User struct {
		ProjectV2 struct {
			ID    graphql.ID
			Title graphql.String
			Items struct {
				PageInfo pageInfo
				Nodes    []N
			} `graphql:"items(first: $first, after: $after, query: $query)"`
		} `graphql:"projectV2(number: $projectNumber)"`
	} `graphql:"user(login: $owner)"`
}

// boardItemNode is the item node of a board document. There are two, and
// BoardService picks one by the IssueRelations its caller names, because the
// document, not the decode, is what GitHub bills:
//
//   - projectItemNode selects the first page of every issue's subIssues,
//     blockedBy and blocking connections, for a read that returns any of them.
//   - leanProjectItemNode selects none of the three, for a NoRelations read.
//     It reads subIssuesSummary.total instead, an object field with no node
//     cost, so IsEpic still holds for an epic whose type:epic label is gone.
//
// TestBoardDocumentsShapedByRelations pins the difference.
type boardItemNode interface {
	projectItemNode | leanProjectItemNode
}

// projectItemNodeOf is a board item with content C: projectItemContent or
// leanProjectItemContent.
type projectItemNodeOf[C any] struct {
	ID      graphql.ID
	Content C `graphql:"content"`
	// Field values are fetched via fieldValues.
	// We only read 4 project fields (Status, Priority, Size, Pipeline Stage)
	// so first:8 is double our actual need with margin. Was 20 (#3587 follow-up
	// — board scan is the highest-frequency query and its cost scales with the
	// sum of nested `first` values).
	FieldValues struct {
		Nodes []fieldValueNode
	} `graphql:"fieldValues(first: 8)"`
}

// projectItemNode is a board item with its issue's relationship first pages.
type projectItemNode = projectItemNodeOf[projectItemContent]

// leanProjectItemNode is a board item with no relationship connection.
type leanProjectItemNode = projectItemNodeOf[leanProjectItemContent]

// projectItemFieldsQuery reads one board item's field values by its item node
// id (BoardService.GetItemFields), with the same fieldValues selection as the
// board scan. It selects none of the item's content, so none of the issue's
// relationship connections.
type projectItemFieldsQuery struct {
	Node struct {
		TypeName      string `graphql:"__typename"`
		ProjectV2Item struct {
			FieldValues struct {
				Nodes []fieldValueNode
			} `graphql:"fieldValues(first: 8)"`
		} `graphql:"... on ProjectV2Item"`
	} `graphql:"node(id: $id)"`
}

// projectItemContent is the per-item fragment of the full board document
// (queryProjectItems / queryProjectItemsFiltered with projectItemNode). All
// nested `first` values here multiply by the page size (100), so each unit of
// `first` is 100 nodes of cost. The values below are tuned for the workspace's
// actual data and fall back to GetIssue / GetEpicProgress for the rare cases
// needing more.
//
// Per-item cost contribution (sum of nested first values):
//
//	before #3587: 20 (labels) + 50 (subIssues) + 50×20 (subIssue labels) + 10 + 10 = 1090
//	#3587:         8 (labels) + 12 (subIssues) + 12×3 (subIssue labels)  +  5 +  5 = 66
//	#1914:         8 (labels) + 12 (subIssues)                           +  5 +  5 = 30
//
// fieldValues(first: 8) on the item adds 8 to each. #1914 dropped the
// sub-issue labels, 36 of the 74 units an item cost, because no board reader
// consumed them: boardSubIssueNode selects none. A NoRelations read pays for
// none of the three connections (leanProjectItemContent).
//
// The relationship sizes are FIRST-PAGE sizes, not limits: an item whose
// subIssues, blockedBy or blocking connection reports a next page has the rest
// read by node(id:) follow-up queries shared across the scan
// (connection_paging.go), so only items larger than a first page pay for more.
type projectItemContent struct {
	TypeName    string `graphql:"__typename"`
	IssueFields struct {
		boardIssueFields
		// First pages only; BoardService.itemsFromNodes reads the rest.
		SubIssues boardSubIssuePage `graphql:"subIssues(first: 12)"`
		BlockedBy blockingPage      `graphql:"blockedBy(first: 5)"`
		Blocking  blockingPage      `graphql:"blocking(first: 5)"`
	} `graphql:"... on Issue"`
	PRFields boardPRFields `graphql:"... on PullRequest"`
}

// leanProjectItemContent is projectItemContent without the issue's
// relationship connections, for a board read that returns none of them.
type leanProjectItemContent struct {
	TypeName    string `graphql:"__typename"`
	IssueFields struct {
		boardIssueFields
		// SubIssuesSummary is an object field, not a connection, so it adds
		// no node cost. Its total is IsEpic's sub-issue signal.
		SubIssuesSummary struct {
			Total graphql.Int
		}
	} `graphql:"... on Issue"`
	PRFields boardPRFields `graphql:"... on PullRequest"`
}

// boardIssueFields is the issue selection both board documents share.
type boardIssueFields struct {
	// ID is the issue's node id, the handle the relationship follow-up
	// query pages from.
	ID        graphql.ID
	Number    graphql.Int
	Title     graphql.String
	State     graphql.String
	URL       graphql.String
	CreatedAt graphql.String
	UpdatedAt graphql.String
	Author    *trustActor
	// labelPage (not a bare Nodes slice) so a clipped page is detectable:
	// every label-derived board decision, including the owner-action
	// dispatch exclusion, must fail CLOSED on an incomplete set (#998).
	Labels     labelPage `graphql:"labels(first: 8)"`
	Repository struct {
		NameWithOwner graphql.String
	}
	// Parent selects the epic's own repository with its number, as
	// issueQuery's Parent does (#1181): a number alone is no coordinate
	// for an epic that lives in another repository, and the epic cascade
	// keyed on it read the sub-issue's own same-numbered issue (#2350).
	// An object field, not a connection, so it adds no query cost.
	Parent struct {
		Number     graphql.Int
		Title      graphql.String
		Repository struct {
			NameWithOwner graphql.String
		}
	}
}

// boardPRFields is the pull request selection both board documents share.
type boardPRFields struct {
	Number     graphql.Int
	Title      graphql.String
	State      graphql.String
	URL        graphql.String
	CreatedAt  graphql.String
	UpdatedAt  graphql.String
	Labels     labelPage `graphql:"labels(first: 8)"`
	Repository struct {
		NameWithOwner graphql.String
	}
}

type fieldValueNode struct {
	TypeName               string `graphql:"__typename"`
	ProjectV2ItemFieldText struct {
		Text  graphql.String
		Field struct {
			ProjectV2Field struct {
				Name graphql.String
			} `graphql:"... on ProjectV2Field"`
		}
	} `graphql:"... on ProjectV2ItemFieldTextValue"`
	ProjectV2ItemFieldSingleSelect struct {
		Name  graphql.String
		Field struct {
			ProjectV2SingleSelectField struct {
				Name graphql.String
			} `graphql:"... on ProjectV2SingleSelectField"`
		}
	} `graphql:"... on ProjectV2ItemFieldSingleSelectValue"`
	ProjectV2ItemFieldNumber struct {
		Number graphql.Float
		Field  struct {
			ProjectV2Field struct {
				Name graphql.String
			} `graphql:"... on ProjectV2Field"`
		}
	} `graphql:"... on ProjectV2ItemFieldNumberValue"`
}

type labelNode struct {
	Name graphql.String
}

// labelPage is one page of an issue's or PR's labels connection, read with
// totalCount so a clipped page is detectable. It is the single definition of
// what "truncated" means for a label list (#998): the connection holds more
// labels than the page returned. totalCount is a scalar on the connection,
// not a node, so selecting it adds nothing to the GraphQL node-count cost —
// only the `first:` argument on the field tag does.
//
// The `first:` size lives on the field tag, not here, so each query keeps its
// own budget (see TestBoardScanPaginationBudget); the meaning of exceeding it
// is defined once, by truncated().
type labelPage struct {
	TotalCount graphql.Int
	Nodes      []labelNode
}

// names returns the label names the page actually returned.
func (p labelPage) names() []string {
	out := make([]string, 0, len(p.Nodes))
	for _, l := range p.Nodes {
		out = append(out, string(l.Name))
	}
	return out
}

// truncated reports whether the connection holds labels the page did not
// return. A caller that derives a decision from names() must treat a
// truncated page as unknown, never as "nothing else was there".
func (p labelPage) truncated() bool {
	return int(p.TotalCount) > len(p.Nodes)
}

type pageInfo struct {
	HasNextPage graphql.Boolean
	EndCursor   graphql.String
}

// --- Issue Queries ---

// issueQuery is used by GetIssue and GetIssueWithRelations (single issue) and
// indirectly by GetEpicProgressByNumber. The relationship sizes are
// first-page sizes: the read pages on, through the follow-up queries in
// connection_paging.go, for each connection its caller names, so an epic with
// more than 25 sub-issues, or an issue with more than 5 blockers, is returned
// whole.
type issueQuery struct {
	Repository struct {
		Issue struct {
			ID          graphql.ID
			Number      graphql.Int
			Title       graphql.String
			Body        graphql.String
			State       graphql.String
			StateReason graphql.String
			URL         graphql.String
			// Parent selects the parent epic's OWN repository alongside its
			// number (#1181). Issue numbers are per-repository, so a parent
			// number without its repository is not a resolvable coordinate:
			// resolving it against the sub-issue's repo silently lands on a
			// different issue (or a PR) whenever the epic lives elsewhere.
			// This mirrors the `repository { nameWithOwner }` selection that
			// subIssueNode/blockingNode already carry.
			Parent struct {
				ID         graphql.ID
				Number     graphql.Int
				Title      graphql.String
				Repository struct {
					NameWithOwner graphql.String
				}
			}
			Labels struct {
				Nodes []labelNode
			} `graphql:"labels(first: 10)"`
			Assignees struct {
				Nodes []assigneeNode
			} `graphql:"assignees(first: 5)"`
			SubIssues subIssuePage `graphql:"subIssues(first: 25)"`
			BlockedBy blockingPage `graphql:"blockedBy(first: 5)"`
			Blocking  blockingPage `graphql:"blocking(first: 5)"`
		} `graphql:"issue(number: $number)"`
	} `graphql:"repository(owner: $owner, name: $name)"`
}

// boardSubIssueNode is the sub-issue projection of the board document. It
// selects no labels: a board item's sub-issue references carry none, so a
// label page here was 3 nodes per sub-issue, 36 of an item's 74 units, that
// every board read paid for and discarded (#1914).
type boardSubIssueNode struct {
	ID         graphql.ID
	Number     graphql.Int
	Title      graphql.String
	State      graphql.String
	Repository struct {
		NameWithOwner graphql.String
	}
}

// subIssueNode is the sub-issue projection of the issue reads (issueQuery and
// the batch read), whose sub-issue references carry labels. Reducing labels
// here from 20 → 3 is a 17-per-node savings that compounds because subIssues
// is itself a nested connection.
type subIssueNode struct {
	boardSubIssueNode
	Labels struct {
		Nodes []labelNode
	} `graphql:"labels(first: 3)"`
}

type blockingNode struct {
	ID         graphql.ID
	Number     graphql.Int
	Title      graphql.String
	State      graphql.String
	Repository struct {
		NameWithOwner graphql.String
	}
}

type assigneeNode struct {
	Login graphql.String
}

// --- GraphQL Enum Types ---
// Named types matching GitHub's GraphQL enum names are required by the
// shurcooL client, which derives GraphQL type names via reflect.Type.Name().

// PullRequestState is the GitHub GraphQL PullRequestState enum.
type PullRequestState string

// --- GraphQL Input Types ---
// Named types are REQUIRED by the shurcooL graphql client.
// Anonymous structs produce empty type names via reflect.Type.Name(),
// causing "Missing type definition for variable" errors from GitHub's API.

type CreateIssueInput struct {
	RepositoryID graphql.ID     `json:"repositoryId"`
	Title        graphql.String `json:"title"`
	Body         graphql.String `json:"body"`
	LabelIds     []graphql.ID   `json:"labelIds,omitempty"`
}

type CloseIssueInput struct {
	IssueID graphql.ID `json:"issueId"`
}

type ReopenIssueInput struct {
	IssueID graphql.ID `json:"issueId"`
}

type AddLabelsToLabelableInput struct {
	LabelableID graphql.ID   `json:"labelableId"`
	LabelIDs    []graphql.ID `json:"labelIds"`
}

type RemoveLabelsFromLabelableInput struct {
	LabelableID graphql.ID   `json:"labelableId"`
	LabelIDs    []graphql.ID `json:"labelIds"`
}

type CreatePullRequestInput struct {
	RepositoryID graphql.ID     `json:"repositoryId"`
	Title        graphql.String `json:"title"`
	Body         graphql.String `json:"body"`
	HeadRefName  graphql.String `json:"headRefName"`
	BaseRefName  graphql.String `json:"baseRefName"`
}

type MergePullRequestInput struct {
	PullRequestID graphql.ID     `json:"pullRequestId"`
	MergeMethod   graphql.String `json:"mergeMethod"`
	// CommitHeadline / CommitBody set the squash commit explicitly (#2728),
	// so a WIP-preservation commit never becomes the subject on the base.
	CommitHeadline *graphql.String `json:"commitHeadline,omitempty"`
	CommitBody     *graphql.String `json:"commitBody,omitempty"`
}

type DeleteRefInput struct {
	RefID graphql.ID `json:"refId"`
}

type AddCommentInput struct {
	SubjectID graphql.ID     `json:"subjectId"`
	Body      graphql.String `json:"body"`
}

// --- Issue Mutations ---

type createIssueMutation struct {
	CreateIssue struct {
		Issue struct {
			ID     graphql.ID
			Number graphql.Int
			URL    graphql.String
		}
	} `graphql:"createIssue(input: $input)"`
}

type closeIssueMutation struct {
	CloseIssue struct {
		Issue struct {
			ID graphql.ID
		}
	} `graphql:"closeIssue(input: $input)"`
}

type reopenIssueMutation struct {
	ReopenIssue struct {
		Issue struct {
			ID graphql.ID
		}
	} `graphql:"reopenIssue(input: $input)"`
}

type addLabelsMutation struct {
	AddLabelsToLabelable struct {
		Labelable struct {
			TypeName string `graphql:"__typename"`
		}
	} `graphql:"addLabelsToLabelable(input: $input)"`
}

type removeLabelsMutation struct {
	RemoveLabelsFromLabelable struct {
		Labelable struct {
			TypeName string `graphql:"__typename"`
		}
	} `graphql:"removeLabelsFromLabelable(input: $input)"`
}

type addCommentMutation struct {
	AddComment struct {
		CommentEdge struct {
			Node struct {
				ID graphql.ID
			}
		}
	} `graphql:"addComment(input: $input)"`
}

// --- PR Queries ---

type pullRequestQuery struct {
	Repository struct {
		PullRequest struct {
			ID               graphql.ID
			Number           graphql.Int
			Title            graphql.String
			Body             graphql.String
			State            graphql.String
			HeadRefName      graphql.String
			BaseRefName      graphql.String
			URL              graphql.String
			Mergeable        graphql.String
			MergeStateStatus graphql.String
			IsDraft          graphql.Boolean
			ReviewDecision   graphql.String
			Additions        graphql.Int
			Deletions        graphql.Int
			// ChangedFiles is a pointer so an absent count reads as unknown (#3012).
			ChangedFiles *graphql.Int
			// MergedAt + MergeCommit are populated only once the PR is MERGED —
			// the post-merge ground-truth breadcrumb (#4133). MergeCommit is a
			// pointer because it is null on un-merged PRs.
			MergedAt    graphql.String
			CreatedAt   graphql.String
			MergeCommit *struct {
				OID graphql.String
			}
			// MergedBy is the actor who merged the PR (#1283); null on an
			// un-merged PR or a deleted account.
			MergedBy *struct {
				Login graphql.String
			}
			Labels struct {
				Nodes []labelNode
			} `graphql:"labels(first: 20)"`
			Commits struct {
				Nodes []struct {
					Commit struct {
						StatusCheckRollup *struct {
							State graphql.String
						}
					}
				}
			} `graphql:"commits(last: 1)"`
		} `graphql:"pullRequest(number: $number)"`
	} `graphql:"repository(owner: $owner, name: $name)"`
}

type pullRequestListQuery struct {
	Repository struct {
		PullRequests struct {
			Nodes []pullRequestListNode
		} `graphql:"pullRequests(first: $first, states: $states, headRefName: $headRef)"`
	} `graphql:"repository(owner: $owner, name: $name)"`
}

type pullRequestListByStateQuery struct {
	Repository struct {
		PullRequests struct {
			Nodes []pullRequestListNode
		} `graphql:"pullRequests(first: $first, states: $states)"`
	} `graphql:"repository(owner: $owner, name: $name)"`
}

// pullRequestListNode carries the mergeability triple (mergeStateStatus,
// reviewDecision, statusCheckRollup) alongside the identity fields. Listing
// them costs nothing extra on a query that is already paying for the
// connection, and it is the difference between one list call and one list call
// plus a GetPR per PR for any caller that needs to know which open PRs are
// actually blocked.
type pullRequestListNode struct {
	ID               graphql.ID
	Number           graphql.Int
	Title            graphql.String
	State            graphql.String
	HeadRefName      graphql.String
	BaseRefName      graphql.String
	URL              graphql.String
	IsDraft          graphql.Boolean
	CreatedAt        graphql.String
	Mergeable        graphql.String
	MergeStateStatus graphql.String
	ReviewDecision   graphql.String
	Labels           struct {
		Nodes []labelNode
	} `graphql:"labels(first: 20)"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup *struct {
					State graphql.String
				}
			}
		}
	} `graphql:"commits(last: 1)"`
}

type createPullRequestMutation struct {
	CreatePullRequest struct {
		PullRequest struct {
			ID         graphql.ID
			Number     graphql.Int
			URL        graphql.String
			Repository struct {
				Name  graphql.String
				Owner struct {
					Login graphql.String
				}
			}
		}
	} `graphql:"createPullRequest(input: $input)"`
}

type mergePullRequestMutation struct {
	MergePullRequest struct {
		PullRequest struct {
			ID          graphql.ID
			State       graphql.String
			MergeCommit *struct {
				OID graphql.String
			}
		}
	} `graphql:"mergePullRequest(input: $input)"`
}

// repositoryRefQuery fetches a git ref's node ID for deletion.
type repositoryRefQuery struct {
	Repository struct {
		Ref *struct {
			ID graphql.ID
		} `graphql:"ref(qualifiedName: $ref)"`
	} `graphql:"repository(owner: $owner, name: $name)"`
}

// deleteRefMutation deletes a git ref (branch) by node ID.
type deleteRefMutation struct {
	DeleteRef struct {
		ClientMutationID *graphql.String
	} `graphql:"deleteRef(input: $input)"`
}

// --- Issue Update ---

// UpdateIssueInput is the named input type for the updateIssue mutation.
// All fields except ID are optional; pointer + omitempty lets callers
// patch any subset of attributes in a single mutation.
type UpdateIssueInput struct {
	ID          graphql.ID      `json:"id"`
	Title       *graphql.String `json:"title,omitempty"`
	Body        *graphql.String `json:"body,omitempty"`
	LabelIDs    *[]graphql.ID   `json:"labelIds,omitempty"`
	AssigneeIDs *[]graphql.ID   `json:"assigneeIds,omitempty"`
	State       *graphql.String `json:"state,omitempty"` // "OPEN" or "CLOSED"
	MilestoneID *graphql.ID     `json:"milestoneId,omitempty"`
}

type updateIssueMutation struct {
	UpdateIssue struct {
		Issue struct {
			ID     graphql.ID
			Number graphql.Int
			Title  graphql.String
			Body   graphql.String
			State  graphql.String
		}
	} `graphql:"updateIssue(input: $input)"`
}

// --- PR Update / Close ---

// UpdatePullRequestInput is the named input type for the updatePullRequest
// mutation. All fields except PullRequestID are optional.
type UpdatePullRequestInput struct {
	PullRequestID graphql.ID      `json:"pullRequestId"`
	Title         *graphql.String `json:"title,omitempty"`
	Body          *graphql.String `json:"body,omitempty"`
	BaseRefName   *graphql.String `json:"baseRefName,omitempty"`
	State         *graphql.String `json:"state,omitempty"` // "OPEN" or "CLOSED"
}

type updatePullRequestMutation struct {
	UpdatePullRequest struct {
		PullRequest struct {
			ID          graphql.ID
			Number      graphql.Int
			Title       graphql.String
			Body        graphql.String
			State       graphql.String
			HeadRefName graphql.String
			BaseRefName graphql.String
			IsDraft     graphql.Boolean
		}
	} `graphql:"updatePullRequest(input: $input)"`
}

// ClosePullRequestInput is the named input type for the closePullRequest
// mutation.
type ClosePullRequestInput struct {
	PullRequestID graphql.ID `json:"pullRequestId"`
}

type closePullRequestMutation struct {
	ClosePullRequest struct {
		PullRequest struct {
			ID    graphql.ID
			State graphql.String
		}
	} `graphql:"closePullRequest(input: $input)"`
}

// --- Search Query ---

// searchIssueNode represents an issue node inside a search result.
//
// search() returns SearchResultItem, a union. Only __typename may be selected
// on it directly; every other field needs an inline fragment naming a concrete
// member. Selecting them at the top level made GitHub reject the whole query
// before the search ran, so the --search flag never worked at all (#1094).
type searchIssueNode struct {
	TypeName    string `graphql:"__typename"`
	IssueFields struct {
		ID     graphql.ID
		Number graphql.Int
		Title  graphql.String
		// Body lets a caller confirm a marker the search matched (the
		// follow-up idempotency marker, #3278); without it FindByMarker
		// compared against an empty string and never found a filed issue.
		Body  graphql.String
		State graphql.String
		URL   graphql.String
		// Author lets a caller trust only issues it filed itself (the
		// stranded-follow-up tracking issue, #2688).
		Author     *trustActor
		Repository struct {
			NameWithOwner graphql.String
		}
		Labels struct {
			Nodes []labelNode
		} `graphql:"labels(first: 10)"`
	} `graphql:"... on Issue"`
}

// searchIssuesQuery uses the top-level search() field to find issues.
type searchIssuesQuery struct {
	Search struct {
		IssueCount graphql.Int
		Nodes      []searchIssueNode
	} `graphql:"search(query: $q, type: ISSUE, first: $limit)"`
}

// --- Project Field Introspection (full) ---

type projectFieldsFullQuery struct {
	Organization struct {
		ProjectV2 struct {
			ID     graphql.String
			Fields struct {
				Nodes []projectFieldFullNode
			} `graphql:"fields(first: 30)"`
		} `graphql:"projectV2(number: $projectNumber)"`
	} `graphql:"organization(login: $owner)"`
}

type userProjectFieldsFullQuery struct {
	User struct {
		ProjectV2 struct {
			ID     graphql.String
			Fields struct {
				Nodes []projectFieldFullNode
			} `graphql:"fields(first: 30)"`
		} `graphql:"projectV2(number: $projectNumber)"`
	} `graphql:"user(login: $owner)"`
}

type projectFieldFullNode struct {
	TypeName     string `graphql:"__typename"`
	GenericField struct {
		ID       graphql.String
		Name     graphql.String
		DataType graphql.String
	} `graphql:"... on ProjectV2Field"`
	SingleSelect struct {
		ID      graphql.String
		Name    graphql.String
		Options []struct {
			ID   graphql.String
			Name graphql.String
		}
	} `graphql:"... on ProjectV2SingleSelectField"`
	Iteration struct {
		ID            graphql.String
		Name          graphql.String
		Configuration struct {
			Iterations []struct {
				ID    graphql.String
				Title graphql.String
			}
		} `graphql:"configuration"`
	} `graphql:"... on ProjectV2IterationField"`
}

// --- Project Item Add ---

type addProjectItemMutation struct {
	AddProjectV2ItemById struct {
		Item struct {
			ID graphql.String
		}
	} `graphql:"addProjectV2ItemById(input: $input)"`
}

type AddProjectV2ItemByIdInput struct {
	ProjectID graphql.ID `json:"projectId"`
	ContentID graphql.ID `json:"contentId"`
}

// --- Project Item Lookup (for findItemID) ---

// issueProjectItemsQuery looks up an issue's project board item ID directly
// via the issue's projectItems connection. This is O(1) vs the old approach
// of paginating through all project items.
type issueProjectItemsQuery struct {
	Repository struct {
		Issue struct {
			ProjectItems struct {
				Nodes []struct {
					ID graphql.String
					// ProjectNumbersForIssue skips archived items (#4532);
					// ProjectService.findItem does not read this.
					IsArchived graphql.Boolean
					Project    struct {
						Number graphql.Int
					}
					// The item's current Status, read in the same query so a
					// status write can report what it replaced (#3670).
					Status struct {
						SingleSelect struct {
							Name graphql.String
						} `graphql:"... on ProjectV2ItemFieldSingleSelectValue"`
					} `graphql:"status: fieldValueByName(name: \"Status\")"`
				}
			} `graphql:"projectItems(first: 10)"`
		} `graphql:"issue(number: $number)"`
	} `graphql:"repository(owner: $owner, name: $name)"`
}

// issueProjectItemWithFieldsQuery looks up an issue's project board item ID
// and its field values in a single query. Used to read the current Estimate
// value before conditionally setting it.
type issueProjectItemWithFieldsQuery struct {
	Repository struct {
		Issue struct {
			ProjectItems struct {
				Nodes []struct {
					ID      graphql.String
					Project struct {
						Number graphql.Int
					}
					FieldValues struct {
						Nodes []fieldValueNode
					} `graphql:"fieldValues(first: 20)"`
				}
			} `graphql:"projectItems(first: 10)"`
		} `graphql:"issue(number: $number)"`
	} `graphql:"repository(owner: $owner, name: $name)"`
}

// projectItemsLookupQuery is the legacy scan-all-items approach (kept for
// PR lookups where projectItems is not available on PullRequest type).
//
//nolint:unused // kept for backward compatibility
type projectItemsLookupQuery struct {
	Organization struct {
		ProjectV2 struct {
			Items struct {
				PageInfo pageInfo
				Nodes    []projectItemLookupNode
			} `graphql:"items(first: $first, after: $after)"`
		} `graphql:"projectV2(number: $projectNumber)"`
	} `graphql:"organization(login: $owner)"`
}

type projectItemLookupNode struct {
	ID      graphql.String
	Content struct {
		TypeName      string `graphql:"__typename"`
		IssueFragment struct {
			Number     graphql.Int
			Repository struct {
				NameWithOwner graphql.String
			}
		} `graphql:"... on Issue"`
		PRFragment struct {
			Number     graphql.Int
			Repository struct {
				NameWithOwner graphql.String
			}
		} `graphql:"... on PullRequest"`
	}
}

// --- Field Update Mutations ---

// UpdateProjectV2ItemFieldValueInput matches GitHub's GraphQL input type exactly.
// The shurcooL library derives the GraphQL type name from the Go struct name.
type UpdateProjectV2ItemFieldValueInput struct {
	ProjectID graphql.ID          `json:"projectId"`
	ItemID    graphql.ID          `json:"itemId"`
	FieldID   graphql.ID          `json:"fieldId"`
	Value     ProjectV2FieldValue `json:"value"`
}

// ProjectV2FieldValue matches GitHub's GraphQL input type.
// All fields are optional (omitempty) — set only the one relevant to the field type.
type ProjectV2FieldValue struct {
	SingleSelectOptionID *graphql.String `json:"singleSelectOptionId,omitempty"`
	Number               *graphql.Float  `json:"number,omitempty"`
	Text                 *graphql.String `json:"text,omitempty"`
	IterationID          *graphql.String `json:"iterationId,omitempty"`
	Date                 *graphql.String `json:"date,omitempty"`
}

type updateProjectFieldMutation struct {
	UpdateProjectV2ItemFieldValue struct {
		ClientMutationID *graphql.String
	} `graphql:"updateProjectV2ItemFieldValue(input: $input)"`
}

// ClearProjectV2ItemFieldValueInput matches GitHub's GraphQL input type.
type ClearProjectV2ItemFieldValueInput struct {
	ProjectID graphql.ID `json:"projectId"`
	ItemID    graphql.ID `json:"itemId"`
	FieldID   graphql.ID `json:"fieldId"`
}

type clearProjectFieldMutation struct {
	ClearProjectV2ItemFieldValue struct {
		ClientMutationID *graphql.String
	} `graphql:"clearProjectV2ItemFieldValue(input: $input)"`
}

// --- Project Field Creation/Update Mutations ---

// SingleSelectFieldOption is a single option for a SINGLE_SELECT project field.
// Color must be a ProjectV2SingleSelectFieldOptionColor enum value (e.g. BLUE, RED, GREEN).
type SingleSelectFieldOption struct {
	Name        graphql.String `json:"name"`
	Color       graphql.String `json:"color"`
	Description graphql.String `json:"description"`
}

// CreateProjectV2FieldInput matches GitHub's GraphQL input type for createProjectV2Field.
type CreateProjectV2FieldInput struct {
	ProjectID           graphql.ID                `json:"projectId"`
	DataType            graphql.String            `json:"dataType"`
	Name                graphql.String            `json:"name"`
	SingleSelectOptions []SingleSelectFieldOption `json:"singleSelectOptions,omitempty"`
}

type createProjectV2FieldMutation struct {
	CreateProjectV2Field struct {
		ProjectV2Field struct {
			ProjectV2FieldCommon struct {
				ID graphql.String
			} `graphql:"... on ProjectV2FieldCommon"`
		} `graphql:"projectV2Field"`
	} `graphql:"createProjectV2Field(input: $input)"`
}

// UpdateProjectV2FieldInput matches GitHub's GraphQL input type for updateProjectV2Field.
// SingleSelectOptions replaces the full option set on the field.
type UpdateProjectV2FieldInput struct {
	FieldID             graphql.ID                `json:"fieldId"`
	SingleSelectOptions []SingleSelectFieldOption `json:"singleSelectOptions,omitempty"`
}

type updateProjectV2FieldMutation struct {
	UpdateProjectV2Field struct {
		ProjectV2Field struct {
			ProjectV2FieldCommon struct {
				ID graphql.String
			} `graphql:"... on ProjectV2FieldCommon"`
		} `graphql:"projectV2Field"`
	} `graphql:"updateProjectV2Field(input: $input)"`
}

// --- Label Queries and Mutations ---

// labelDetailNode holds full label fields for mutation responses.
// Distinct from labelNode (name only) which is used for issue label queries.
type labelDetailNode struct {
	ID          graphql.ID
	Name        graphql.String
	Description graphql.String
	Color       graphql.String
}

// CreateLabelInput is the named input type required by shurcooL/graphql for the
// createLabel mutation. The type name is derived via reflect.Type.Name().
type CreateLabelInput struct {
	RepositoryID graphql.ID     `json:"repositoryId"`
	Name         graphql.String `json:"name"`
	Description  graphql.String `json:"description"`
	Color        graphql.String `json:"color"`
}

// DeleteLabelInput is the named input type for the deleteLabel mutation.
type DeleteLabelInput struct {
	ID graphql.ID `json:"id"`
}

type createLabelMutation struct {
	CreateLabel struct {
		Label labelDetailNode
	} `graphql:"createLabel(input: $input)"`
}

type deleteLabelMutation struct {
	DeleteLabel struct {
		ClientMutationID *graphql.String
	} `graphql:"deleteLabel(input: $input)"`
}

// UpdateLabelInput is the named input type for the updateLabel mutation.
// Name, Description and Color are pointers because updateLabel treats an
// omitted field as "leave unchanged" but an empty string as "set to empty" —
// sending a zero-value Description would silently clear the label's text.
type UpdateLabelInput struct {
	ID          graphql.ID      `json:"id"`
	Name        *graphql.String `json:"name,omitempty"`
	Description *graphql.String `json:"description,omitempty"`
	Color       *graphql.String `json:"color,omitempty"`
}

type updateLabelMutation struct {
	UpdateLabel struct {
		Label labelDetailNode
	} `graphql:"updateLabel(input: $input)"`
}

// --- View Queries ---

// viewNode holds the fields returned by the projectV2.views GraphQL query.
type viewNode struct {
	ID     graphql.ID
	Name   graphql.String
	Layout graphql.String
}

// projectV2ViewsQuery fetches all views for an organization-owned project board.
type projectV2ViewsQuery struct {
	Organization struct {
		ProjectV2 struct {
			Views struct {
				Nodes []viewNode
			} `graphql:"views(first: 100)"`
		} `graphql:"projectV2(number: $projectNumber)"`
	} `graphql:"organization(login: $owner)"`
}

// userProjectV2ViewsQuery fetches all views for a user-owned project board.
type userProjectV2ViewsQuery struct {
	User struct {
		ProjectV2 struct {
			Views struct {
				Nodes []viewNode
			} `graphql:"views(first: 100)"`
		} `graphql:"projectV2(number: $projectNumber)"`
	} `graphql:"user(login: $owner)"`
}

// --- Node Query (for cross-repo lookups) ---

// nodeQuery is GetEpicProgress's read of an epic by node id. subIssues is a
// first page; GetEpicProgress reads the rest before counting.
type nodeQuery struct {
	Node struct {
		TypeName string `graphql:"__typename"`
		Issue    struct {
			ID         graphql.ID
			Number     graphql.Int
			Title      graphql.String
			State      graphql.String
			Repository struct {
				NameWithOwner graphql.String
			}
			SubIssues subIssuePage `graphql:"subIssues(first: 50)"`
		} `graphql:"... on Issue"`
	} `graphql:"node(id: $id)"`
}

// --- Project-Linked Repositories Queries ---
// Used by FetchProjectLinkedRepos to enumerate repos linked to a ProjectV2.
// Capped at 100 — sufficient for any real workspace.

type projectLinkedReposQuery struct {
	Organization struct {
		ProjectV2 struct {
			Repositories struct {
				Nodes []struct {
					Name  graphql.String
					Owner struct {
						Login graphql.String
					}
				}
			} `graphql:"repositories(first: 100)"`
		} `graphql:"projectV2(number: $number)"`
	} `graphql:"organization(login: $owner)"`
}

type userProjectLinkedReposQuery struct {
	User struct {
		ProjectV2 struct {
			Repositories struct {
				Nodes []struct {
					Name  graphql.String
					Owner struct {
						Login graphql.String
					}
				}
			} `graphql:"repositories(first: 100)"`
		} `graphql:"projectV2(number: $number)"`
	} `graphql:"user(login: $owner)"`
}

// repositoryLinkedProjectsQuery enumerates ProjectV2 boards linked to one
// repository. The repository owner is also the project owner for linkable
// organization/user projects, so callers can use the requested owner as the
// stable display/routing owner without querying the ProjectV2Owner union.
type repositoryLinkedProjectsQuery struct {
	Repository struct {
		ProjectsV2 struct {
			Nodes []struct {
				ID     graphql.ID
				Number graphql.Int
				Title  graphql.String
			}
		} `graphql:"projectsV2(first: 100)"`
	} `graphql:"repository(owner: $owner, name: $name)"`
}
