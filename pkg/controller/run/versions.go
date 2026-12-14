package run

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	genrgst "github.com/aquaproj/aqua/v2/pkg/controller/generate-registry"
	"github.com/aquaproj/aqua/v2/pkg/expr"
	"github.com/aquaproj/ar2/pkg/forge"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/github"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/expr-lang/expr/vm"
	gogithub "github.com/google/go-github/v93/github"
)

// versionsPerPage is how many versions are looked at per page of releases or tags.
const versionsPerPage = 100

// splitPages is how many smaller pages a page of releases or tags is read as when GitHub
// fails to serve it whole. openai/codex's releases answer 502 a hundred at a time and are
// read twenty-five at a time; a hundred divides by it, so the smaller pages cover exactly
// the range of the one that failed.
const splitPages = 4

// versionSourceTag means the package's versions are its git tags rather than its
// releases. flutter is one: it tags every build and publishes the SDK elsewhere.
const versionSourceTag = "github_tag"

// history is what a walk of a package's history read.
type history struct {
	// versions are the versions of the package read, newest first as upstream lists them,
	// up to where the walk stopped.
	versions []string
	// end says the walk read to the last page: every version the package is missing is
	// among versions. Whether it holds its history is known once the turn has worked on
	// them -- see record.
	end bool
}

// walker counts what a walk reads, page by page, and says when to stop.
type walker struct {
	logger *slog.Logger
	rules  *aquaregistry.PackageInfo
	// want is how many missing versions end the walk: as many as the turn may try. Older
	// ones are the next turn's, and reading on would only cost requests.
	want int
	held func(string) bool

	versions []string
	missing  int
}

// add counts a page of tags, and says whether the walk has read enough.
func (w *walker) add(tags []string) (bool, error) {
	versions, err := filterVersions(w.logger, tags, w.rules)
	if err != nil {
		return false, err
	}
	for _, v := range versions {
		w.versions = append(w.versions, v)
		if w.held(v) {
			continue
		}
		w.missing++
		if w.want > 0 && w.missing >= w.want {
			return true, nil
		}
	}
	return false, nil
}

// done is what the walk read, which is the whole history only if it reached the end.
func (w *walker) done(end bool) *history {
	return &history{versions: w.versions, end: end}
}

// walkHistory reads the package's history, newest first, until it has found want versions
// the package is missing or has read to the end, dropping the tags that aren't versions of
// it.
//
// The history is read as deep as it goes. One page of a hundred was all a walk read, and
// supabase/cli, whose newest hundred releases are almost all prereleases, held 5 of its 673
// releases and was counted as caught up.
func (c *Controller) walkHistory(ctx context.Context, logger *slog.Logger, pkg *state.Package, base *aquaregistry.PackageInfo, def *definition, want int, held func(string) bool) (*history, error) {
	w := &walker{logger: logger, rules: versionRules(base, def), want: want, held: held}
	// A package on a forge instance publishes its versions there, and the repository is
	// the definition's.
	if info := instanceOf(def, base); info != nil {
		return c.walkInstance(ctx, info, w)
	}
	if base != nil && base.VersionSource == versionSourceTag {
		return c.walkTags(ctx, pkg, w, true)
	}
	return c.walkReleases(ctx, pkg, base, def.prerelease(), w)
}

// versionRules is the definition that says which of a repository's tags are versions of
// the package: this registry's own, which is what a person edits, or aqua-registry's when
// there is none to go by.
//
// Filtering with aqua-registry's alone left this registry's version_filter unread where
// it counts. airbytehq/abctl's says not (Version startsWith "airbox-"), since the
// repository releases airbox too, and aqua-registry's says nothing, so a run listed
// airbox-v0.1.0 and airbox-v0.1.1 as versions of abctl and opened a pull request waiting
// for a definition that already said they weren't. A definition converted from
// aqua-registry carries its version_filter and version_prefix over, so going by this
// registry's loses nothing aqua-registry said.
func versionRules(base *aquaregistry.PackageInfo, def *definition) *aquaregistry.PackageInfo {
	if def != nil && def.config != nil && def.config.PackageInfo != nil {
		return def.config.PackageInfo
	}
	return base
}

// release is what a walk needs of one release.
type release struct {
	tag        string
	prerelease bool
}

// walkReleases reads the package's releases, or its tags when its versions needn't be
// releases and it has none.
//
// A draft is left out. A prerelease is kept when the definition asks for them or the
// repository has published nothing else, the rule the sweep follows.
func (c *Controller) walkReleases(ctx context.Context, pkg *state.Package, base *aquaregistry.PackageInfo, prerelease bool, w *walker) (*history, error) {
	first, last, err := c.releasePage(ctx, pkg, 1)
	if err != nil {
		return nil, err
	}
	if len(first) == 0 && mayBeTagged(base) {
		return c.walkTags(ctx, pkg, w, prerelease)
	}
	keep, err := c.keepPrereleases(ctx, pkg, prerelease, first, last)
	if err != nil {
		return nil, err
	}
	return c.walkReleasePages(ctx, pkg, w, first, last, keep)
}

// walkReleasePages counts the releases from the first page on, reading the rest until the
// walk has read enough or the releases end.
func (c *Controller) walkReleasePages(ctx context.Context, pkg *state.Package, w *walker, releases []release, last, keep bool) (*history, error) {
	for page := 2; ; page++ {
		stop, err := w.add(releaseTags(releases, keep))
		if err != nil {
			return nil, err
		}
		if stop || last {
			return w.done(last && !stop), nil
		}
		releases, last, err = c.releasePage(ctx, pkg, page)
		if err != nil {
			return nil, err
		}
	}
}

// releasePage reads a page of the package's releases, and says whether it was the last.
func (c *Controller) releasePage(ctx context.Context, pkg *state.Package, page int) ([]release, bool, error) {
	releases, last, err := readPage(ctx, c, page, func(ctx context.Context, opts *gogithub.ListOptions) ([]release, *gogithub.Response, error) {
		return c.listReleases(ctx, pkg, opts)
	})
	if err != nil {
		return nil, false, fmt.Errorf("list releases: %w", err)
	}
	return releases, last, nil
}

// releaseTags is the tags of the releases, leaving out the prereleases unless they are
// kept.
func releaseTags(releases []release, keepPrereleases bool) []string {
	tags := make([]string, 0, len(releases))
	for _, r := range releases {
		if r.prerelease && !keepPrereleases {
			continue
		}
		tags = append(tags, r.tag)
	}
	return tags
}

// listReleases reads a page of the repository's releases, leaving out the drafts.
func (c *Controller) listReleases(ctx context.Context, pkg *state.Package, opts *gogithub.ListOptions) ([]release, *gogithub.Response, error) {
	page, resp, err := c.gh.Repositories.ListReleases(ctx, pkg.RepoOwner, pkg.RepoName, opts)
	if err != nil {
		return nil, resp, err //nolint:wrapcheck
	}
	releases := make([]release, 0, len(page))
	for _, r := range page {
		if r.GetDraft() {
			continue
		}
		releases = append(releases, release{tag: r.GetTagName(), prerelease: r.GetPrerelease()})
	}
	return releases, resp, nil
}

// keepPrereleases says whether a walk keeps the prereleases: when the definition asks for
// them, or the repository has published nothing else.
func (c *Controller) keepPrereleases(ctx context.Context, pkg *state.Package, prerelease bool, firstPage []release, last bool) (bool, error) {
	if prerelease {
		return true, nil
	}
	stable, err := c.stable(ctx, pkg, firstPage, last)
	return !stable, err
}

// stable says whether the repository has published a release that isn't a prerelease,
// from its first page of releases, and asking GitHub when that page is all prereleases and
// isn't the last: a page of prereleases says nothing about the releases on the next one.
func (c *Controller) stable(ctx context.Context, pkg *state.Package, firstPage []release, last bool) (bool, error) {
	for _, r := range firstPage {
		if !r.prerelease {
			return true, nil
		}
	}
	if last {
		return false, nil
	}
	return c.hasStableRelease(ctx, pkg)
}

// hasStableRelease says whether the repository has published a release that is neither a
// draft nor a prerelease, which is what GitHub calls its latest release.
func (c *Controller) hasStableRelease(ctx context.Context, pkg *state.Package) (bool, error) {
	_, resp, err := c.gh.Repositories.GetLatestRelease(ctx, pkg.RepoOwner, pkg.RepoName)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return false, nil
		}
		return false, fmt.Errorf("get the latest release: %w", err)
	}
	return true, nil
}

// walkTags reads the package's tags.
//
// A package whose versions are its tags takes every tag as one, and the definition's
// filter decides. A package that fell back to its tags for having no release leaves out a
// tag written as a prerelease unless the definition asks for them or every tag is one --
// which only the last page can tell, so those are held back until a tag that isn't one is
// read, and counted at the end if none ever is.
func (c *Controller) walkTags(ctx context.Context, pkg *state.Package, w *walker, prerelease bool) (*history, error) {
	f := &tagFilter{all: prerelease}
	for page := 1; ; page++ {
		tags, last, err := readPage(ctx, c, page, func(ctx context.Context, opts *gogithub.ListOptions) ([]string, *gogithub.Response, error) {
			return c.listTags(ctx, pkg, opts)
		})
		if err != nil {
			return nil, fmt.Errorf("list tags: %w", err)
		}
		kept := f.keep(tags)
		if last {
			kept = append(kept, f.rest()...)
		}
		stop, err := w.add(kept)
		if err != nil {
			return nil, err
		}
		if stop || last {
			return w.done(last && !stop), nil
		}
	}
}

// tagFilter leaves out the tags written as prereleases once a tag that isn't one has been
// read, and holds them back until then.
type tagFilter struct {
	// all keeps every tag.
	all      bool
	stable   bool
	heldBack []string
}

// keep is the tags of a page that are kept.
func (f *tagFilter) keep(tags []string) []string {
	if f.all {
		return tags
	}
	kept := make([]string, 0, len(tags))
	for _, tag := range tags {
		if !github.IsPrerelease(tag) {
			f.stable = true
			f.heldBack = nil
			kept = append(kept, tag)
			continue
		}
		if !f.stable {
			f.heldBack = append(f.heldBack, tag)
		}
	}
	return kept
}

// rest is the tags held back, which are kept when every tag was a prerelease.
func (f *tagFilter) rest() []string {
	if f.stable {
		return nil
	}
	return f.heldBack
}

// listTags reads a page of the repository's tags.
func (c *Controller) listTags(ctx context.Context, pkg *state.Package, opts *gogithub.ListOptions) ([]string, *gogithub.Response, error) {
	page, resp, err := c.gh.Repositories.ListTags(ctx, pkg.RepoOwner, pkg.RepoName, opts)
	if err != nil {
		return nil, resp, err //nolint:wrapcheck
	}
	tags := make([]string, 0, len(page))
	for _, tag := range page {
		tags = append(tags, tag.GetName())
	}
	return tags, resp, nil
}

// readPage reads one page of a listing, and says whether it was the last.
//
// A page GitHub fails to serve is read again as splitPages smaller ones covering the same
// range. Every request counts towards the run's pages: see maxPagesPerRun.
func readPage[T any](ctx context.Context, c *Controller, page int, list func(context.Context, *gogithub.ListOptions) ([]T, *gogithub.Response, error)) ([]T, bool, error) {
	c.pagesRead++
	items, resp, err := list(ctx, &gogithub.ListOptions{Page: page, PerPage: versionsPerPage})
	if err == nil {
		return items, lastPage(resp), nil
	}
	if !serverError(err) {
		return nil, false, err
	}
	const size = versionsPerPage / splitPages
	var out []T
	for i := range splitPages {
		c.pagesRead++
		part, resp, err := list(ctx, &gogithub.ListOptions{Page: (page-1)*splitPages + i + 1, PerPage: size})
		if err != nil {
			return nil, false, err
		}
		out = append(out, part...)
		if lastPage(resp) {
			return out, true, nil
		}
	}
	return out, false, nil
}

// lastPage says whether the response names no page after it.
func lastPage(resp *gogithub.Response) bool {
	return resp == nil || resp.NextPage == 0
}

// serverError says whether GitHub failed to serve a request, rather than refusing it.
func serverError(err error) bool {
	e, ok := errors.AsType[*gogithub.ErrorResponse](err)
	return ok && e.Response != nil && e.Response.StatusCode >= http.StatusInternalServerError
}

// instanceOf is the definition of a package on a forge instance, and nil for a package on
// github.com.
//
// The branch's definition answers first, because it is what generation reads: a package
// aqua-registry still describes as an http package is generated from what its branch says
// it is.
func instanceOf(def *definition, base *aquaregistry.PackageInfo) *aquaregistry.PackageInfo {
	if def != nil && def.config != nil && generate.OnInstance(def.config.PackageInfo) {
		return def.config.PackageInfo
	}
	if generate.OnInstance(base) {
		return base
	}
	return nil
}

// walkInstance reads the releases of a package on a forge instance, page by page, the way a
// walk reads GitHub's.
//
// One page was all it read, and was taken for the whole history. gitlab.com/gitlab-org/cli
// has 177 releases and gitlab.com/graphviz/graphviz 130, so the oldest of them were never
// generated and nothing said they were missing.
func (c *Controller) walkInstance(ctx context.Context, info *aquaregistry.PackageInfo, w *walker) (*history, error) {
	for page := 1; ; page++ {
		tags, last, err := readPage(ctx, c, page, func(ctx context.Context, opts *gogithub.ListOptions) ([]string, *gogithub.Response, error) {
			return c.instanceVersions(ctx, info, opts)
		})
		if err != nil {
			return nil, err
		}
		stop, err := w.add(tags)
		if err != nil {
			return nil, err
		}
		if stop || last {
			return w.done(last && !stop), nil
		}
	}
}

// instanceVersions reads one page of the releases of a package on a forge instance.
//
// Only its releases: a tag on an instance says nothing this can download, and the
// version_source that reads tags instead is GitHub's. The instance decides how many a page
// holds, which may be fewer than asked for: Codeberg answers with fifty at most.
func (c *Controller) instanceVersions(ctx context.Context, info *aquaregistry.PackageInfo, opts *gogithub.ListOptions) ([]string, *gogithub.Response, error) {
	releases, resp, err := forge.For(c.httpClient, info.Type, info.GetHost()).
		ListReleases(ctx, info.RepoOwner, info.RepoName, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("list the releases of the instance: %w", err)
	}
	versions := make([]string, 0, len(releases))
	for _, release := range releases {
		if release.Draft || release.Prerelease {
			continue
		}
		versions = append(versions, release.TagName)
	}
	return versions, resp, nil
}

// filterVersions drops the tags that aren't versions of the package.
//
// Two reasons, and the first applies whether or not aqua-registry says anything. A
// tag that names a place in a release history rather than a point in it -- stable,
// latest, nightly -- moves as the repository releases, and what this generates is
// what a tag points at rather than a template resolved later: the asset name, the
// checksum, the files inside the archive. Generated for a moving tag, all of that
// stops being true the next time upstream releases, and a lock file resolved from it
// fails its checksum on every install after that.
//
// The second is what the definition says about which of a repository's tags are
// versions of the package at all: its version_filter, and its version_prefix, which
// every version carries when a repository releases more than one program from the same
// tags. bitwarden/clients tags the CLI cli-v2026.9.0 and the desktop application
// desktop-v2026.9.0, and only one of them is this package.
func filterVersions(logger *slog.Logger, versions []string, base *aquaregistry.PackageInfo) ([]string, error) {
	var prog *vm.Program
	prefix := ""
	if base != nil {
		prefix = base.VersionPrefix
		if base.VersionFilter != "" {
			p, err := expr.CompileVersionFilter(base.VersionFilter)
			if err != nil {
				return nil, fmt.Errorf("compile the version_filter: %w", err)
			}
			prog = p
		}
	}
	filtered := make([]string, 0, len(versions))
	for _, version := range versions {
		if genrgst.IsMovingTag(version) {
			logger.Debug("the tag moves, so it is no version of the package", "version", version)
			continue
		}
		if prefix != "" && !strings.HasPrefix(version, prefix) {
			logger.Debug("the tag doesn't carry the package's version_prefix, so it is no version of it",
				"version", version, "version_prefix", prefix)
			continue
		}
		if prog != nil && !keepVersion(logger, prog, version) {
			continue
		}
		filtered = append(filtered, version)
	}
	return filtered, nil
}

// keepVersion evaluates the version_filter for one version.
//
// A filter that can't be evaluated for a version says nothing about it, so the
// version is kept and the generation decides. Dropping it would leave the registry
// without that version and nothing to say why.
func keepVersion(logger *slog.Logger, prog *vm.Program, version string) bool {
	ok, err := expr.EvaluateVersionFilter(logger, prog, version)
	if err != nil {
		logger.Debug("failed to evaluate the version_filter", "version", version, "error", err.Error())
		return true
	}
	return ok
}
