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

// PullRequestFrom is the open pull request from the branch, or nil when there is none.
func (c *Client) PullRequestFrom(ctx context.Context, branch string) (*gogithub.PullRequest, error) {
	return c.pullRequestFrom(ctx, branch)
}

// ClosePullRequest closes a pull request without merging it, leaving its branch.
func (c *Client) ClosePullRequest(ctx context.Context, number int) error {
	state := "closed"
	if _, _, err := c.prGH.PullRequests.Edit(ctx, c.owner, c.repo, number, &gogithub.PullRequest{State: &state}); err != nil {
		return fmt.Errorf("close pull request %d: %w", number, err)
	}
	return nil
}

// EditPullRequestBody replaces a pull request's description. It is the pull request client
// that edits it, the one that opened it.
func (c *Client) EditPullRequestBody(ctx context.Context, number int, body string) error {
	if _, _, err := c.prGH.PullRequests.Edit(ctx, c.owner, c.repo, number, &gogithub.PullRequest{Body: &body}); err != nil {
		return fmt.Errorf("edit the description of pull request %d: %w", number, err)
	}
	return nil
}

// AddedAt is when the file was first committed on the default branch, or the zero time when
// no commit there touches it.
//
// It tells a version that was published before the time its environments were waited for
// until from one whose pull request only merged after it. The commits touching one version's
// file are few: the one adding it, and one per pull request adding environments to it.
func (c *Client) AddedAt(ctx context.Context, path string) (time.Time, error) {
	opts := &gogithub.CommitsListOptions{SHA: DefaultBranch, Path: path}
	opts.PerPage = pullRequestsPerPage
	var oldest time.Time
	for {
		commits, resp, err := c.gh.Repositories.ListCommits(ctx, c.owner, c.repo, opts)
		if err != nil {
			return time.Time{}, fmt.Errorf("list the commits of %s: %w", path, err)
		}
		for _, commit := range commits {
			if t := commit.GetCommit().GetCommitter().GetDate().Time; oldest.IsZero() || t.Before(oldest) {
				oldest = t
			}
		}
		if resp == nil || resp.NextPage == 0 {
			return oldest, nil
		}
		opts.Page = resp.NextPage
	}
}
