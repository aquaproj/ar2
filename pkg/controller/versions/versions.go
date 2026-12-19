// Package versions brings the packages' lists of versions up to date with what the registry
// holds.
package versions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/aquaproj/ar2/pkg/g2"
	gogithub "github.com/google/go-github/v93/github"
	"github.com/suzuki-shunsuke/slog-error/slogerr"
)

// Registry is the part of aqua-registry-g2 an update of the lists reads and writes.
type Registry interface {
	VersionsListFile(ctx context.Context, logger *slog.Logger, ref, id string) (*g2.File, int, error)
	File(ctx context.Context, ref, path string) (string, error)
	BranchSHA(ctx context.Context, branch string) (string, error)
	Commit(ctx context.Context, branch, parent, message string, files []*g2.File) error
	VersionsPullRequest(ctx context.Context) (*gogithub.PullRequest, error)
	CreateVersionsPullRequest(ctx context.Context, logger *slog.Logger, base, title, body string) (*gogithub.PullRequest, error)
	StaleVersionsLists(ctx context.Context, logger *slog.Logger, blobs g2.Blobs, listRef string) ([]string, error)
}

// AutoMerger turns on auto-merge for a pull request.
type AutoMerger interface {
	EnableAutoMerge(ctx context.Context, pullRequestID string) error
}

// Controller updates the lists of versions.
type Controller struct {
	g2         Registry
	automerge  AutoMerger
	blobs      g2.Blobs
	baseBranch string
	dryRun     bool
	maxReads   int
}

// New creates a Controller. automerge may be nil, and then the pull request waits for
// somebody. blobs reads the lists when no ids are given, to find the ones behind.
func New(registry Registry, automerge AutoMerger, blobs g2.Blobs, baseBranch string) *Controller {
	return &Controller{g2: registry, automerge: automerge, blobs: blobs, baseBranch: baseBranch}
}

// DryRun makes Update say which lists are behind and commit nothing.
func (c *Controller) DryRun() {
	c.dryRun = true
}

// LimitReads bounds how many registry.json a run reads to make lists, which is what a list
// costs: one REST call for each version it doesn't hold yet or whose file changed. Zero is no
// bound.
//
// The lists fell a day behind once, when every run failed from 2026-11-26 14:12Z, and the
// first run that worked again had about 3,000 versions to read: far past the job's fifteen
// minutes and GITHUB_TOKEN's thousand requests an hour, and a run that times out commits
// nothing, so the next would have started over and timed out the same way. With a bound a
// run commits what it made and leaves the rest; nothing is remembered between runs, so the
// next one finds the lists still behind and goes on from there.
func (c *Controller) LimitReads(n int) {
	c.maxReads = n
}

var errNotID = errors.New("not a package id")

// Update makes the versions.json of each package whose id is given say what its versions
// directory on the base branch holds, in one pull request.
//
// A pull request adding a version, or generating versions again, leaves the package's list
// alone, because two pull requests open for one package would conflict on it. So the list
// falls behind when one merges, and this is what brings it up: it is run for the packages a
// merge touched.
//
// Each list is made from the base branch, and committed onto the open pull request when
// there is one, which only ever changes lists: what it holds of an older base is replaced by
// what the base holds now, and nothing else the base gained since is touched.
//
// No ids means every package whose list is behind. With a pull request open, behind is
// asked of the lists it holds rather than of the base branch's, since a list it already
// brings up to date has nothing left to do.
func (c *Controller) Update(ctx context.Context, logger *slog.Logger, ids []string) error {
	if err := checkIDs(ids); err != nil {
		return err
	}
	pr, ref, err := c.pullRequest(ctx, logger)
	if err != nil {
		return err
	}
	ids, err = c.behind(ctx, logger, ref, ids)
	if err != nil {
		return err
	}
	files, err := c.files(ctx, logger, ref, ids)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		logger.Info("every list of versions is up to date", "num_of_packages", len(ids))
		return nil
	}
	if c.dryRun {
		return nil
	}
	parent, err := c.g2.BranchSHA(ctx, ref)
	if err != nil {
		return fmt.Errorf("get the branch to commit onto: %w", err)
	}
	if err := c.g2.Commit(ctx, g2.VersionsBranch, parent, message(len(files)), files); err != nil {
		return fmt.Errorf("commit the lists of versions: %w", err)
	}
	if pr != nil {
		logger.Info("added to the open pull request", "number", pr.GetNumber(), "num_of_lists", len(files))
		return nil
	}
	return c.openPullRequest(ctx, logger, len(files))
}

// checkIDs refuses anything that isn't a package id, which a package name would be.
func checkIDs(ids []string) error {
	for _, id := range ids {
		if !g2.IsID(id) {
			return fmt.Errorf("%w: %s", errNotID, id)
		}
	}
	return nil
}

// files are the lists that have to change: made from the base branch, and not already what
// ref holds.
func (c *Controller) files(ctx context.Context, logger *slog.Logger, ref string, ids []string) ([]*g2.File, error) {
	out := make([]*g2.File, 0, len(ids))
	reads := 0
	for i, id := range ids {
		if c.maxReads > 0 && reads >= c.maxReads {
			// A list is made whole or not at all, so the bound is checked before one is
			// started, and the last one made may take the run past it.
			logger.Info("the run read as many registry.json as it may, so the rest of the lists are left for the next run",
				"max_reads", c.maxReads, "num_of_reads", reads, "num_of_lists_left", len(ids)-i)
			break
		}
		file, read, err := c.g2.VersionsListFile(ctx, logger, c.baseBranch, id)
		reads += read
		if err != nil {
			return nil, fmt.Errorf("make the list of versions of %s: %w", id, err)
		}
		if file == nil {
			logger.Debug("the list of versions is up to date", "id", id)
			continue
		}
		if ref != c.baseBranch {
			held, err := c.g2.File(ctx, ref, file.Path)
			if err != nil {
				return nil, err //nolint:wrapcheck
			}
			if !file.Deleted && held == file.Content {
				logger.Debug("the open pull request already holds the list", "id", id)
				continue
			}
		}
		logger.Info("the list of versions is behind", "id", id)
		out = append(out, file)
	}
	return out, nil
}

// openPullRequest opens the pull request and has it merge itself.
//
// A list is made from the files the registry already serves, which were checked when they
// arrived, so there is nothing for a person to decide: the checks on the base branch say
// whether it is a file aqua can read, and it merges when they pass.
func (c *Controller) openPullRequest(ctx context.Context, logger *slog.Logger, n int) error {
	pr, err := c.g2.CreateVersionsPullRequest(ctx, logger, c.baseBranch, message(n), body)
	if err != nil {
		return err //nolint:wrapcheck
	}
	logger.Info("opened a pull request", "number", pr.GetNumber(), "num_of_lists", n)
	if c.automerge == nil {
		return nil
	}
	if err := c.automerge.EnableAutoMerge(ctx, pr.GetNodeID()); err != nil {
		// The pull request is open and correct; it just waits for someone.
		slogerr.WithError(logger, err).Warn("failed to turn on auto-merge", "number", pr.GetNumber())
	}
	return nil
}

// pullRequest returns the open pull request updating the lists, or nil, and the ref the lists
// are read from and committed onto: its branch, or the base branch when there is none.
func (c *Controller) pullRequest(ctx context.Context, logger *slog.Logger) (*gogithub.PullRequest, string, error) {
	pr, err := c.g2.VersionsPullRequest(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("look for an open pull request: %w", err)
	}
	if pr == nil {
		return nil, c.baseBranch, nil
	}
	c.ensureAutoMerge(ctx, logger, pr)
	return pr, g2.VersionsBranch, nil
}

// behind is the ids given, or when there are none, the packages whose list on ref is behind
// its versions directory on the base branch.
func (c *Controller) behind(ctx context.Context, logger *slog.Logger, ref string, ids []string) ([]string, error) {
	if len(ids) != 0 {
		return ids, nil
	}
	return c.g2.StaleVersionsLists(ctx, logger, c.blobs, ref) //nolint:wrapcheck // the error says what it couldn't read
}

// ensureAutoMerge turns auto-merge on for the open pull request when it is off.
//
// Commits added to the pull request don't turn it on, so a pull request GitHub turned it off
// for waited for nobody: #2967 sat open for four weeks while the lists it held fell further
// behind on the base branch. A list is made from files the registry already serves, so there
// is nothing for a person to decide, the same as when the pull request was opened.
func (c *Controller) ensureAutoMerge(ctx context.Context, logger *slog.Logger, pr *gogithub.PullRequest) {
	if c.dryRun || c.automerge == nil || pr.GetAutoMerge() != nil {
		return
	}
	if err := c.automerge.EnableAutoMerge(ctx, pr.GetNodeID()); err != nil {
		slogerr.WithError(logger, err).Warn("failed to turn on auto-merge", "number", pr.GetNumber())
		return
	}
	logger.Info("turned auto-merge on for the open pull request", "number", pr.GetNumber())
}

// message is the commit message and the pull request's title.
func message(n int) string {
	if n == 1 {
		return "chore: bring a list of versions up to date"
	}
	return fmt.Sprintf("chore: bring %d lists of versions up to date", n)
}

// body is what the pull request says.
const body = `Generated by ` + "`ar2 update-versions`" + `.

A pull request adding a version, or generating versions again, leaves the package's
versions.json alone, because two pull requests open for one package would conflict on it. These lists are made again from the versions each
package's directory holds on the default branch, and say nothing the directories don't.
`
