package github

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// OwnerType distinguishes GitHub organizations from user accounts.
// GitHub's GraphQL API uses different root resolvers for each:
//   - organization(login: $owner) { projectV2(...) { ... } }
//   - user(login: $owner) { projectV2(...) { ... } }
type OwnerType string

const (
	OwnerTypeOrg  OwnerType = "org"
	OwnerTypeUser OwnerType = "user"
)

// IsUser returns true if this is a user-owned project.
func (o OwnerType) IsUser() bool {
	return o == OwnerTypeUser
}

// ParseOwnerType normalizes a configured string to OwnerType: anything but
// "user" maps to org. It does not determine an owner's type; use
// DetectOwnerType when the type is unknown rather than relying on the default.
func ParseOwnerType(s string) OwnerType {
	if s == "user" {
		return OwnerTypeUser
	}
	return OwnerTypeOrg
}

// DetectOwnerType asks GitHub whether login is an organization or a user
// account. It never defaults: a transport error, a GraphQL error, an unknown
// owner or an unexpected type is returned as an error naming the login.
func DetectOwnerType(ctx context.Context, c *Client, login string) (OwnerType, error) {
	const query = `query($login: String!) { repositoryOwner(login: $login) { __typename } }`
	raw, err := c.queryRaw(ctx, query, map[string]interface{}{"login": login})
	if err != nil {
		return "", fmt.Errorf("look up account type of %s: %w", login, err)
	}
	var env struct {
		Data struct {
			RepositoryOwner *struct {
				Typename string `json:"__typename"`
			} `json:"repositoryOwner"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", fmt.Errorf("look up account type of %s: decode: %w", login, err)
	}
	if len(env.Errors) > 0 {
		msgs := make([]string, 0, len(env.Errors))
		for _, e := range env.Errors {
			msgs = append(msgs, e.Message)
		}
		return "", fmt.Errorf("look up account type of %s: %s", login, strings.Join(msgs, "; "))
	}
	if env.Data.RepositoryOwner == nil {
		return "", fmt.Errorf("look up account type of %s: owner not found", login)
	}
	switch env.Data.RepositoryOwner.Typename {
	case "Organization":
		return OwnerTypeOrg, nil
	case "User":
		return OwnerTypeUser, nil
	default:
		return "", fmt.Errorf("look up account type of %s: unexpected owner type %q", login, env.Data.RepositoryOwner.Typename)
	}
}
