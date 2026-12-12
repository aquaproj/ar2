package run

import (
	"context"
	"fmt"

	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/issuemark"
	gogithub "github.com/google/go-github/v93/github"
)

// said is what a package's issues about environments left out have said, by version.
type said struct {
	// envs are the environments as assetKey says them.
	envs map[string]map[string]struct{}
	// platforms are the os/arch of the records written before they told variants apart,
	// which say every variant of it.
	platforms map[string]map[string]struct{}
}

// has says whether the environment of the version has been said.
func (s *said) has(version, key string) bool {
	if _, ok := s.envs[version][key]; ok {
		return true
	}
	_, ok := s.platforms[version][platformOf(key)]
	return ok
}

func (s *said) add(r *issuemark.Record) {
	for version, platforms := range r.Versions {
		if envs := r.Environments[version]; len(envs) != 0 {
			addTo(s.envs, version, envs)
			continue
		}
		addTo(s.platforms, version, platforms)
	}
}

func addTo(m map[string]map[string]struct{}, version string, keys []string) {
	if m[version] == nil {
		m[version] = map[string]struct{}{}
	}
	for _, k := range keys {
		m[version][k] = struct{}{}
	}
}

// notSaid is the environments of the version that the package's issues about environments
// left out haven't said: the open one, and those closed since, by ar2 close-issues or by a
// person, who closing one has dealt with what it said. A run without issues says nothing, and
// has said nothing.
func (c *Controller) notSaid(ctx context.Context, pkgName, version string, envs []*aquag2.PendingEnvironment) ([]*aquag2.PendingEnvironment, error) {
	if c.issues == nil {
		return envs, nil
	}
	s, err := c.saidAbout(ctx, pkgName)
	if err != nil {
		return nil, err
	}
	out := make([]*aquag2.PendingEnvironment, 0, len(envs))
	for _, env := range envs {
		if !s.has(version, pendingKey(env)) {
			out = append(out, env)
		}
	}
	return out, nil
}

// saidAbout reads what the package's issues about environments left out have said, in their
// descriptions and comments.
func (c *Controller) saidAbout(ctx context.Context, pkgName string) (*said, error) {
	title := excludedTitle(pkgName)
	open, found, err := c.openIssue(ctx, title, ExcludedLabel)
	if err != nil {
		return nil, err
	}
	issues, err := c.closedIssues(ctx, title)
	if err != nil {
		return nil, err
	}
	if found {
		issues = append(issues, open)
	}
	s := &said{envs: map[string]map[string]struct{}{}, platforms: map[string]map[string]struct{}{}}
	for _, issue := range issues {
		texts, err := c.issueTexts(ctx, issue)
		if err != nil {
			return nil, err
		}
		for _, text := range texts {
			for _, r := range issuemark.Parse(text) {
				if r.Kind == issuemark.KindMissingEnvironment && r.Package == pkgName {
					s.add(r)
				}
			}
		}
	}
	return s, nil
}

// closedIssues is the closed issues of the title about environments left out. The search
// matches words of the title, so the title is held to it as it is.
func (c *Controller) closedIssues(ctx context.Context, title string) ([]*gogithub.Issue, error) {
	if c.issueSearch == nil {
		return nil, nil
	}
	query := fmt.Sprintf(`repo:%s/%s is:issue is:closed label:%q in:title %q`, c.issuesOwner, c.issuesRepo, ExcludedLabel, title)
	opts := &gogithub.SearchOptions{}
	opts.PerPage = issuesPerPage
	var out []*gogithub.Issue
	for {
		result, resp, err := c.issueSearch.Issues(ctx, query, opts)
		if err != nil {
			return nil, fmt.Errorf("search the closed issues: %w", err)
		}
		for _, issue := range result.Issues {
			if issue.GetTitle() == title {
				out = append(out, issue)
			}
		}
		if resp == nil || resp.NextPage == 0 {
			return out, nil
		}
		opts.Page = resp.NextPage
	}
}

// issueTexts is the issue's description and its comments.
func (c *Controller) issueTexts(ctx context.Context, issue *gogithub.Issue) ([]string, error) {
	out := []string{issue.GetBody()}
	opts := &gogithub.IssueListCommentsOptions{}
	opts.PerPage = issuesPerPage
	for {
		comments, resp, err := c.issues.ListComments(ctx, c.issuesOwner, c.issuesRepo, issue.GetNumber(), opts)
		if err != nil {
			return nil, fmt.Errorf("list the comments of issue %d: %w", issue.GetNumber(), err)
		}
		for _, comment := range comments {
			out = append(out, comment.GetBody())
		}
		if resp == nil || resp.NextPage == 0 {
			return out, nil
		}
		opts.Page = resp.NextPage
	}
}
