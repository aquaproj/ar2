package run

import (
	"context"
	"fmt"
	"log/slog"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	"github.com/aquaproj/ar2/pkg/github"
	"github.com/aquaproj/ar2/pkg/state"
)

// SyncState adds the packages aqua-registry has gained since the state was built,
// and reports whether it changed.
//
// The state is built once by 'ar2 init' and then only read. aqua-registry gains
// packages continuously, and one that isn't in the state is never ordered, so it is
// never processed at all: it would wait for the next init rather than for the next
// run. Adding it here costs one GraphQL request for however few packages are new.
//
// Star counts of packages already in the state are left alone. They go stale, but a
// stale count only shifts the order slightly. 'ar2 init' reads them all again, but it
// builds the whole state anew, so the turns and the walks go with it.
func (c *Controller) SyncState(ctx context.Context, logger *slog.Logger, s *state.State, pkgInfos map[string]*aquaregistry.PackageInfo) (bool, error) {
	added := newPackages(s, pkgInfos)
	if len(added) == 0 {
		return false, nil
	}
	logger.Info("aqua-registry has packages the state doesn't", "num_of_packages", len(added))

	repos := make([]github.Repo, 0, len(added))
	for _, pkg := range added {
		if pkg.RepoOwner == "" || pkg.RepoName == "" {
			continue
		}
		repos = append(repos, github.Repo{Owner: pkg.RepoOwner, Name: pkg.RepoName})
	}
	// A repository whose count can't be read is reported rather than fatal: the
	// package is added without one, and being processed last is better than not
	// being processed.
	stars, reasons, err := c.graphql.GetStars(ctx, repos)
	if err != nil {
		return false, fmt.Errorf("get the star counts of the new packages: %w", err)
	}
	c.graphql.FillForbiddenStars(ctx, stars, reasons)

	for name, pkg := range added {
		if repo := pkg.RepoOwner + "/" + pkg.RepoName; pkg.RepoOwner != "" {
			if star, ok := stars[repo]; ok {
				pkg.Stars = star
			} else {
				logger.Warn("failed to get the star count",
					"package", name, "repo", repo, "reason", reasons[repo])
			}
		}
		s.Packages[name] = pkg
	}
	return true, nil
}

// newPackages returns the packages aqua-registry has and the state doesn't.
//
// They join at the front of the order, which State.Front says where is.
func newPackages(s *state.State, pkgInfos map[string]*aquaregistry.PackageInfo) map[string]*state.Package {
	front := s.Front()
	added := map[string]*state.Package{}
	for name, pkgInfo := range pkgInfos {
		if _, ok := s.Packages[name]; ok {
			continue
		}
		if _, ok := s.Renamed[name]; ok {
			// The registry moved this package off that name. aqua-registry still
			// lists it until its own updater notices, and adding it back would
			// generate into the branch the rename left behind.
			continue
		}
		added[name] = &state.Package{
			RepoOwner: pkgInfo.RepoOwner,
			RepoName:  pkgInfo.RepoName,
			Round:     front,
		}
	}
	return added
}
