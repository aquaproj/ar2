package g2

import (
	"context"
	"fmt"
	"time"

	gogithub "github.com/google/go-github/v93/github"
)

// PendingPhrase is in the description of every pull request ar2 opens for a version that
// waits for environments, which is what PendingDescriptions searches for.
const PendingPhrase = "aren't available yet; ar2 retries them until"

// PendingDescriptions is the descriptions of the pull requests opened since the time that
// say a version waits for environments, open or not.
//
// It is how what a run tries again is found when the state that indexed it is lost: the
// descriptions carry the versions, and the files on the default branch say the rest. The
// search is one request a page where reading the commits of the days the versions wait would
// be one a commit.
func (c *Client) PendingDescriptions(ctx context.Context, since time.Time) ([]string, error) {
	query := fmt.Sprintf(`repo:%s/%s is:pr created:>=%s in:body "%s"`,
		c.owner, c.repo, since.UTC().Format("2006-01-02"), PendingPhrase)
	opts := &gogithub.SearchOptions{}
	opts.PerPage = pullRequestsPerPage
	var out []string
	for {
		result, resp, err := c.gh.Search.Issues(ctx, query, opts)
		if err != nil {
			return nil, fmt.Errorf("search the pull requests of versions that wait for environments: %w", err)
		}
		for _, issue := range result.Issues {
			out = append(out, issue.GetBody())
		}
		if resp == nil || resp.NextPage == 0 {
			return out, nil
		}
		opts.Page = resp.NextPage
	}
}
