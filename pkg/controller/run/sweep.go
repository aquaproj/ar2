package run

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/github"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/aquaproj/ar2/pkg/summary"
	"github.com/suzuki-shunsuke/slog-error/slogerr"
)

// deepCheckAge is how long a package's history stands before it is walked again.
//
// A sweep sees the newest versions, and anything published after the history is
// complete appears among them. What it can't see is a release dated in the past,
// which lands further down the list, or a pull request closed without merging. Neither
// is common enough to pay for on every run and neither would ever be noticed otherwise.
// A burst bigger than the sweep looks at is noticed by the sweep that sees it: see burst. A
// definition that changed is noticed the next time it is read, which is when a new release
// is worked on or the history is walked: see noteDefinition. Until then a package that
// holds its history and was walked within this age does nothing on its turn.
const deepCheckAge = 7 * 24 * time.Hour

// sweep asks upstream for the newest versions of every package, in batches, and
// records what it found on each candidate.
//
// The second result is the repositories that answer to another name now, keyed by the
// name the registry has for them.
//
// It is one query per fifty packages and costs a point each, against a budget the
// generating doesn't touch, so the whole registry is looked at every run rather than
// whatever fraction of it a run's rate limit allowed.
func (c *Controller) sweep(ctx context.Context, logger *slog.Logger, candidates []*Candidate, pkgInfos map[string]*aquaregistry.PackageInfo) (map[string]*github.Found, map[string]string) {
	byRepo := make(map[string]*github.Found, len(candidates))
	renamed := map[string]string{}
	releases, tags, either := splitBySource(candidates, pkgInfos)

	for _, q := range []struct {
		name  string
		repos []github.Repo
		fn    func(context.Context, []github.Repo) (*github.Sweep, error)
	}{
		{"releases", releases, c.graphql.Versions},
		{"tags", tags, c.graphql.Tags},
		{"releases or tags", either, c.graphql.ReleasesOrTags},
	} {
		if len(q.repos) == 0 {
			continue
		}
		found, err := q.fn(ctx, q.repos)
		if err != nil {
			logger.Warn("failed to sweep the registry", "source", q.name, "error", err.Error())
			continue
		}
		maps.Copy(byRepo, found.Versions)
		maps.Copy(renamed, found.Names)
		if c.repoIDs == nil {
			c.repoIDs = make(map[string]int64, len(found.IDs))
		}
		maps.Copy(c.repoIDs, found.IDs)
		for repo, reason := range found.Reasons {
			logger.Debug("couldn't read a package's versions", "repository", repo, "reason", reason)
		}
	}
	logger.Info("swept the registry", "num_of_packages", len(byRepo))
	c.reportRenamed(logger, renamed)
	return byRepo, renamed
}

// reportRenamed says which repositories aren't where the registry says they are.
//
// The sweep asks every repository what it is called and GitHub answers a query made
// with an old name, so this is found without asking anything extra. Nothing is done
// about it yet: the branch holding the package's generated versions is named after the
// old name, and moving it is a run of its own.
//
// Said here rather than left in the log because it is the registry being out of date
// about what a package is, which is the kind of thing that stays that way until
// somebody reads it.
func (c *Controller) reportRenamed(logger *slog.Logger, renamed map[string]string) {
	if len(renamed) == 0 {
		return
	}
	for _, from := range slices.Sorted(maps.Keys(renamed)) {
		logger.Warn("the repository has been renamed", "repository", from, "renamed_to", renamed[from])
		c.renamed = append(c.renamed, &summary.Rename{From: from, To: renamed[from]})
	}
}

// moveRenamed puts the packages of a renamed repository under the names they have now.
//
// One repository can hold several packages -- kubernetes/kubernetes publishes ten
// commands -- so a rename of it is a rename of each of them, and the new name is the old
// one with the repository replaced. A package whose name doesn't begin with its
// repository can't be rewritten that way and is left for a person: the summary says the
// repository moved, and 'ar2 rename' takes the two names.
//
// It returns the packages to leave alone for the rest of the run. Their branch is under
// the new name now, and what the state says about them is the new name too, so generating
// them here would be generating under a name nothing holds.
func (c *Controller) moveRenamed(ctx context.Context, logger *slog.Logger, input *Input, renamed map[string]string) map[string]struct{} {
	if c.renamer == nil || len(renamed) == 0 {
		return nil
	}
	moved := map[string]struct{}{}
	for _, name := range slices.Sorted(maps.Keys(input.State.Packages)) {
		pkg := input.State.Packages[name]
		repo := pkg.RepoOwner + "/" + pkg.RepoName
		to, ok := renamed[repo]
		if !ok {
			continue
		}
		newName, ok := rename(name, repo, to)
		if !ok {
			logger.Warn("the repository moved but the package's name doesn't say where",
				"package", name, "repository", repo, "renamed_to", to)
			continue
		}
		if err := c.renamer.Rename(ctx, logger, name, newName); err != nil {
			if !g2.ErrNoBranchToRename(err) {
				// The next run sweeps the same repository and finds the same rename, so
				// this is worth reporting rather than stopping for.
				slogerr.WithError(logger, err).Warn("failed to move the package to its new name",
					"package", name, "renamed_to", newName)
				continue
			}
			// The registry doesn't hold the package yet, so there is nothing to carry
			// over: the name moves here and the registry only ever sees the new one.
			// Recording it is what stops every later run from finding the same rename
			// and saying the same thing about it.
			logger.Info("the package isn't in the registry yet, so only its name moves",
				"package", name, "renamed_to", newName)
		}
		input.State.Rename(name, newName)
		// Whether or not anything moved, this run must not generate the package: the
		// candidate it holds is the old name, and what it would create is a branch
		// nothing reads.
		moved[name] = struct{}{}
	}
	return moved
}

// rename is the package's name with its repository replaced.
//
// A package is usually its repository and sometimes a command inside one, so what follows
// the repository is kept: the kubectl of kubernetes/kubernetes stays the kubectl of
// wherever that repository went.
func rename(pkgName, repo, to string) (string, bool) {
	if pkgName == repo {
		return to, true
	}
	if rest, ok := strings.CutPrefix(pkgName, repo+"/"); ok {
		return to + "/" + rest, true
	}
	return "", false
}

// splitBySource divides the candidates by where their versions are published.
func splitBySource(candidates []*Candidate, pkgInfos map[string]*aquaregistry.PackageInfo) (releases, tags, either []github.Repo) {
	for _, candidate := range candidates {
		pkg := candidate.Package
		if pkg.RepoOwner == "" || pkg.RepoName == "" {
			continue
		}
		repo := github.Repo{Owner: pkg.RepoOwner, Name: pkg.RepoName}
		base := pkgInfos[candidate.Name]
		switch {
		case base != nil && base.VersionSource == versionSourceTag:
			tags = append(tags, repo)
		case mayBeTagged(base):
			either = append(either, repo)
		default:
			releases = append(releases, repo)
		}
	}
	return releases, tags, either
}

// mayBeTagged says whether the package's versions needn't be releases: what it installs
// isn't a release asset, so a project can tag a version without publishing a release for
// it. apache/spark downloads from archive.apache.org and has no release on GitHub at all.
// Its versions are its releases when it has any, and its tags when it has none.
func mayBeTagged(base *aquaregistry.PackageInfo) bool {
	if base == nil {
		return false
	}
	switch base.Type {
	case aquaregistry.PkgInfoTypeHTTP, aquaregistry.PkgInfoTypeGoInstall, aquaregistry.PkgInfoTypeGoBuild,
		aquaregistry.PkgInfoTypeGitHubContent, aquaregistry.PkgInfoTypeGitHubArchive:
		return true
	}
	return false
}

// work says what a run has to do about one package.
type work int

const (
	// workNone is a package whose newest versions are the ones the registry already
	// holds, and which hasn't gone long enough without its history being checked.
	workNone work = iota
	// workSweep is a package the sweep found something new for. The versions it
	// found are what to generate, so nothing else is asked upstream.
	workSweep
	// workDeep is a package whose whole history has to be walked: one that has
	// never been backfilled, one with a hole in its history, or one whose turn it is
	// to be checked again.
	workDeep
)

// newFound says whether the sweep found something new for the package: what it saw isn't
// what the package's last turn recorded.
//
// Such a package is worked on first in a run, ahead of the order. A package whose history
// is being filled takes a turn of up to the breadth's step on every lap, which made a lap
// take days, and a release waited all of it for its package's turn.
//
// A package whose history was never walked is walked first, as it always was, and one
// nothing was swept for is looked at by walking: neither is new in this sense.
func newFound(pkg *state.Package, swept []string) bool {
	return !pkg.LastDeepCheck.IsZero() && swept != nil && pkg.Versions != state.Fingerprint(swept)
}

// needsDeep says whether the package's history is to be walked on its turn.
func needsDeep(pkg *state.Package, swept []string, now time.Time) bool {
	if pkg.LastDeepCheck.IsZero() || now.Sub(pkg.LastDeepCheck) > deepCheckAge {
		return true
	}
	// A hole in the history is filled turn by turn rather than once a week: a week of
	// ten versions was how cli/cli held 32 of its 213 releases.
	if !pkg.HistoryHeld {
		return true
	}
	// Nothing was swept for it: the repository is gone, renamed, or refused the
	// request. Looking is the safe way round.
	return swept == nil
}

// record writes down what the registry turned out to hold after a turn, so the next run
// can tell whether there is anything to do without asking.
//
// caught_up is about the newest versions, the ones the sweep saw, on every turn: judged
// on what a walk read instead, a package with a hole further down stopped being caught up
// without anything new having been released. It is judged after the turn, with what the
// turn opened pull requests for counted as held, since nothing comes back to look again
// until something changes.
//
// What is fingerprinted on a walk is what the sweep found, when it found anything, since
// that is what the next run compares it with -- once the package holds all of it. A newest
// version left untried, a release whose assets are still being uploaded, is left for the
// front of the next run rather than the walk a lap later. A turn for what the sweep found
// records it itself: see recordFound.
//
// A walk that read to the end holds the history once nothing it read is missing, counting
// what the turn opened pull requests for: judged before generating, a package whose last
// missing versions the turn generated was walked again in full only to find none.
func record(pkg *state.Package, swept, sweptVersions, versions []string, held func(string) bool, todo work, end bool, now time.Time) {
	judged := versions
	if swept != nil {
		judged = sweptVersions
	}
	pkg.CaughtUp = !slices.ContainsFunc(judged, func(v string) bool { return !held(v) })
	if todo != workDeep {
		return
	}
	switch {
	case swept == nil:
		pkg.Versions = state.Fingerprint(versions)
	case pkg.CaughtUp:
		pkg.Versions = state.Fingerprint(swept)
	}
	pkg.HistoryHeld = end && !slices.ContainsFunc(versions, func(v string) bool { return !held(v) })
	pkg.LastDeepCheck = now
}

// recordFound records how a turn for what the sweep found ended.
//
// What the sweep saw is recorded once nothing it saw is left, which takes the package out
// of the front of the next run. A version left untried -- its assets still being uploaded,
// or the turn or the run out of room -- leaves it unrecorded, so the next run tries again
// from the front rather than a lap later. A version that failed is left to the walk: the
// history stops being held, so the package's next turn in the order walks it, and a
// version that fails every time doesn't take the front of every run.
func recordFound(pkg *state.Package, swept, sweptVersions []string, held func(string) bool, failed map[string]struct{}) {
	anyFailed := false
	for _, v := range sweptVersions {
		if held(v) {
			continue
		}
		if _, ok := failed[v]; !ok {
			return
		}
		anyFailed = true
	}
	if anyFailed {
		pkg.HistoryHeld = false
	}
	pkg.Versions = state.Fingerprint(swept)
}

// foundFailed records a turn for what the sweep found that ended before anything was
// generated: the definition couldn't be read, or what the registry holds couldn't. The
// walk tries again on the package's turn in the order, for the reason recordFound gives.
func foundFailed(pkg *state.Package, swept []string) {
	pkg.Versions = state.Fingerprint(swept)
	pkg.HistoryHeld = false
}

// burst says whether what the sweep found may have pushed versions past where it looks:
// it saw as many versions as it reads, and the package holds none of them. Eleven
// releases at once leave the eleventh unseen -- subtrace/subtrace published twelve -- so
// the history is walked again.
//
// A sweep that saw only prereleases a package doesn't want says nothing either way, and
// counting it would walk every package that publishes release candidates on every lap.
func burst(sweptFull bool, sweptVersions []string, held func(string) bool) bool {
	return sweptFull && len(sweptVersions) > 0 && !slices.ContainsFunc(sweptVersions, held)
}

// noteDefinition records the definition the package is worked on with, and stops its
// history being held when it changed: see state.Package.Definition. A package with none
// recorded yet only has it recorded.
func noteDefinition(pkg *state.Package, def *definition) {
	fp := def.fingerprint()
	if fp == "" {
		return
	}
	if pkg.Definition != "" && pkg.Definition != fp {
		pkg.HistoryHeld = false
	}
	pkg.Definition = fp
}
