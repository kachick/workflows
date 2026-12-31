package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
)

const discoverGraphQLQuery = `query($cursor: String) {
  viewer {
    repositories(first: 100, after: $cursor, affiliations: [OWNER], isArchived: false, isFork: false) {
      pageInfo {
        hasNextPage
        endCursor
      }
      nodes {
        nameWithOwner
        isPrivate
        owner {
          login
        }
        workflows: object(expression: "HEAD:.github/workflows") {
          ... on Tree {
            entries {
              name
              object {
                ... on Blob {
                  text
                }
              }
            }
          }
        }
      }
    }
  }
}`

type discoverGraphQLResponse struct {
	Data struct {
		Viewer struct {
			Repositories struct {
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
				Nodes []struct {
					NameWithOwner string `json:"nameWithOwner"`
					IsPrivate     bool   `json:"isPrivate"`
					Owner         struct {
						Login string `json:"login"`
					} `json:"owner"`
					Workflows *struct {
						Entries []struct {
							Name   string `json:"name"`
							Object *struct {
								Text string `json:"text"`
							} `json:"object"`
						} `json:"entries"`
					} `json:"workflows"`
				} `json:"nodes"`
			} `json:"repositories"`
		} `json:"viewer"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

type reposConfigOutput struct {
	Repos []string `json:"repos"`
}

func runDiscover(ctx context.Context, args []string, stdout, stderr io.Writer, runner commandRunner) int {
	fs := flag.NewFlagSet("rollout discover", flag.ContinueOnError)
	fs.SetOutput(stderr)

	owner := fs.String("owner", "", "Filter results to a specific GitHub owner login (defaults to all viewer-owned repos)")
	target := fs.String("target", "kachick/workflows", "Workflow repository slug to match in .github/workflows/*")
	visibility := fs.String("visibility", "public", "Repository visibility filter: public, private, or all")
	includeSelf := fs.Bool("include-self", false, "Include --target itself in the output repository list")

	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: rollout discover [--owner <login>] [--target <owner/repo>] [--visibility public|private|all] [--include-self]\n\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "Error: discover accepts no positional arguments")
		fs.Usage()
		return 2
	}
	if strings.TrimSpace(*target) == "" || !strings.Contains(*target, "/") {
		fmt.Fprintf(stderr, "Error: invalid --target %q (expected owner/repo)\n", *target)
		return 2
	}
	switch *visibility {
	case "public", "private", "all":
	default:
		fmt.Fprintf(stderr, "Error: unsupported --visibility %q (expected public, private, or all)\n", *visibility)
		return 2
	}

	repos, err := discoverDependentRepos(ctx, runner, *owner, *target, *visibility, *includeSelf)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	data, err := json.Marshal(reposConfigOutput{Repos: repos})
	if err != nil {
		fmt.Fprintf(stderr, "Error: encode repos config JSON: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "%s\n", data)
	return 0
}

func discoverDependentRepos(ctx context.Context, runner commandRunner, ownerFilter, target, visibility string, includeSelf bool) ([]string, error) {
	var matched []string
	cursor := ""

	for {
		ghArgs := []string{"api", "graphql", "-f", "query=" + discoverGraphQLQuery}
		if cursor != "" {
			ghArgs = append(ghArgs, "-f", "cursor="+cursor)
		}

		res := runner(ctx, "", "gh", ghArgs...)
		if res.Err != nil {
			msg := strings.TrimSpace(string(res.Stderr))
			if msg == "" {
				msg = res.Err.Error()
			}
			return nil, fmt.Errorf("gh api graphql: %s", msg)
		}

		var resp discoverGraphQLResponse
		if err := json.Unmarshal(res.Stdout, &resp); err != nil {
			return nil, fmt.Errorf("decode graphql response: %w", err)
		}
		if len(resp.Errors) > 0 {
			msgs := make([]string, 0, len(resp.Errors))
			for _, e := range resp.Errors {
				msgs = append(msgs, e.Message)
			}
			return nil, fmt.Errorf("graphql error: %s", strings.Join(msgs, "; "))
		}

		for _, node := range resp.Data.Viewer.Repositories.Nodes {
			if ownerFilter != "" && !strings.EqualFold(node.Owner.Login, ownerFilter) {
				continue
			}
			switch visibility {
			case "public":
				if node.IsPrivate {
					continue
				}
			case "private":
				if !node.IsPrivate {
					continue
				}
			case "all":
			default:
				return nil, fmt.Errorf("unsupported visibility %q", visibility)
			}
			if node.Workflows == nil {
				continue
			}
			for _, entry := range node.Workflows.Entries {
				if entry.Object != nil && strings.Contains(entry.Object.Text, target) {
					matched = append(matched, node.NameWithOwner)
					break
				}
			}
		}

		pageInfo := resp.Data.Viewer.Repositories.PageInfo
		if !pageInfo.HasNextPage || pageInfo.EndCursor == "" {
			break
		}
		cursor = pageInfo.EndCursor
	}

	if includeSelf {
		matched = append(matched, target)
	}
	slices.Sort(matched)
	matched = slices.Compact(matched)
	if matched == nil {
		matched = []string{}
	}
	return matched, nil
}
