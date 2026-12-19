// Package rename moves a package to the name its repository has now.
//
// A package's name is part of everything: the branch its generated versions live on, the
// path aqua fetches them from, the entry the catalogue lists it under. A repository that
// is renamed or transferred leaves all of it under a name nobody uses, and the versions
// are not something to generate again -- each one was downloaded, hashed and opened on
// six machines to get there.
//
// So the branch is carried over and the old name becomes an alias, which is how a
// configuration still asking for it resolves.
package rename

import (
	"context"
	"fmt"
	"log/slog"

	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	gogithub "github.com/google/go-github/v93/github"
	"github.com/suzuki-shunsuke/slog-error/slogerr"
)

// Registry is what a rename reads and writes.
type Registry interface {
	RenamePackage(ctx context.Context, logger *slog.Logger, from, to string) (*aquag2.Config, *gogithub.PullRequest, error)
	Config(ctx context.Context, pkgName string) (*aquag2.Config, error)
}

// Catalogue is the index a renamed package has to be listed in under its new name.
type Catalogue interface {
	Rename(ctx context.Context, logger *slog.Logger, from, to string, cfg *aquag2.Config) error
}

// AutoMerger turns a pull request over to its checks.
type AutoMerger interface {
	EnableAutoMerge(ctx context.Context, pullRequestID string) error
}

// Controller renames a package.
type Controller struct {
	g2        Registry
	index     Catalogue
	automerge AutoMerger
}

// New creates a Controller. automerge may be nil, and then the definition's pull request
// waits for someone: a rename a person dispatched is theirs to merge, and one a run found
// is the run's to see through.
func New(registry Registry, index Catalogue, automerge AutoMerger) *Controller {
	return &Controller{g2: registry, index: index, automerge: automerge}
}

// Rename moves the package from one name to the other.
//
// The definition first, then the catalogue. The directory stays where it is -- it is named
// after the package's id, which is what an id is for -- so what moves is what the
// definition says the directory holds, and after it the entry the catalogue lists the
// package under.
//
// The catalogue can go ahead of the pull request that carries the definition, because both
// names point at the same directory: a reader resolves either one to it, and what it holds for
// each version doesn't change. What the pull request settles is which name the registry
// will answer for once a run asks again.
func (c *Controller) Rename(ctx context.Context, logger *slog.Logger, from, to string) error {
	if from == to {
		return fmt.Errorf("%w: %s", errSameName, from)
	}
	logger = logger.With("package", from, "renamed_to", to)

	cfg, pr, err := c.g2.RenamePackage(ctx, logger, from, to)
	if err != nil {
		return fmt.Errorf("rename the package's definition: %w", err)
	}
	if pr != nil {
		c.enableAutoMerge(ctx, logger, pr)
	}
	if cfg == nil {
		// The definition already names the new package, from a rename that stopped
		// before the catalogue. Saying so is the difference between a rename that had
		// nothing to do and one that was half done.
		logger.Info("the definition already names the package; bringing the catalogue up to it")
		cfg, err = c.g2.Config(ctx, to)
		if err != nil {
			return fmt.Errorf("get the definition of the renamed package: %w", err)
		}
	}
	if err := c.index.Rename(ctx, logger, from, to, cfg); err != nil {
		return fmt.Errorf("bring the catalogue to the new name: %w", err)
	}
	return nil
}

// enableAutoMerge turns auto-merge on for the definition's pull request, and warns rather
// than fails when it can't: the pull request is open and correct, and just waits for
// someone. The catalogue is still brought to the new name, which it can be ahead of the
// definition.
//
// It is done for a pull request an earlier rename opened too, since the commit just made
// onto it may have turned auto-merge off, or the earlier rename may have failed to turn it
// on.
func (c *Controller) enableAutoMerge(ctx context.Context, logger *slog.Logger, pr *gogithub.PullRequest) {
	if c.automerge == nil {
		return
	}
	if err := c.automerge.EnableAutoMerge(ctx, pr.GetNodeID()); err != nil {
		slogerr.WithError(logger, err).Warn("failed to turn on auto-merge for the pull request that renames the package",
			"number", pr.GetNumber())
	}
}
