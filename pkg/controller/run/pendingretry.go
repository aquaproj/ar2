package run

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/sign"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/aquaproj/ar2/pkg/verify"
	gogithub "github.com/google/go-github/v93/github"
)

// retryEvery is how long a version's environments are left before they are tried again.
const retryEvery = time.Hour

// rebuildWindow is how far back the index is rebuilt from when the state is lost: a version
// waits pendingFor, and a day more covers a pull request that took that long to merge.
const rebuildWindow = pendingFor + 24*time.Hour

// retryPending tries again the environments the published versions wait for, and tells a
// person about the ones that didn't come in time.
//
// Every run does it, before the order and outside its limit: a version waits a few days, and
// a package's turn in the order comes round far less often. A run writing files instead of
// opening pull requests has nothing to add them with.
func (c *Controller) retryPending(ctx context.Context, r *runState) {
	s := r.input.State
	if s == nil || r.input.SkipPR {
		return
	}
	if s.Pending == nil {
		c.rebuildPending(ctx, r.logger, s, r.now)
	}
	for _, pkgName := range slices.Sorted(maps.Keys(s.Pending)) {
		for _, version := range slices.Sorted(maps.Keys(s.Pending[pkgName])) {
			if timeUp(r.input) {
				return
			}
			w := s.Pending[pkgName][version]
			if w == nil {
				s.Forget(pkgName, version)
				continue
			}
			c.retryVersion(ctx, r, pkgName, version, w)
		}
	}
}

// rebuildPending indexes again the versions that wait for environments, from the pull
// requests that published them, for a state that has no index: one written before it
// existed, or built from scratch. Failing leaves it without one, for the next run to try.
func (c *Controller) rebuildPending(ctx context.Context, logger *slog.Logger, s *state.State, now time.Time) {
	descriptions, err := c.g2.PendingDescriptions(ctx, now.Add(-rebuildWindow))
	if err != nil {
		logger.Warn("failed to find the versions that wait for environments; the next run tries again",
			"error", err.Error())
		return
	}
	s.Pending = map[string]map[string]*state.Waiting{}
	n := 0
	for _, d := range descriptions {
		for _, rec := range parsePendingMarkers(d) {
			for version, until := range rec.Versions {
				t, err := time.Parse(time.RFC3339, until)
				if err != nil {
					continue
				}
				s.Wait(rec.Package, version, t)
				n++
			}
		}
	}
	logger.Info("indexed the versions that wait for environments again", "versions", n)
}

// publishedFile is a version's registry.json as a ref holds it.
type publishedFile struct {
	// path is where it is in the package's directory.
	path string
	raw  string
	reg  *aquag2.Registry
}

// readVersionFile reads the version's registry.json on the ref, or nil when there is none.
func (c *Controller) readVersionFile(ctx context.Context, ref, pkgName, version string) (*publishedFile, error) {
	dir, ok := c.g2.Dir(pkgName)
	if !ok {
		return nil, nil //nolint:nilnil // a package the registry doesn't hold has no file
	}
	p := aquag2.Path(version)
	raw, err := c.g2.File(ctx, ref, dir+"/"+p)
	if err != nil {
		return nil, fmt.Errorf("read registry.json: %w", err)
	}
	if raw == "" {
		return nil, nil //nolint:nilnil // not there, which isn't a failure
	}
	reg := &aquag2.Registry{}
	if err := json.Unmarshal([]byte(raw), reg); err != nil {
		return nil, fmt.Errorf("parse registry.json: %w", err)
	}
	return &publishedFile{path: p, raw: raw, reg: reg}, nil
}

// retryVersion is what a run does about one version that waits for environments.
//
// The file on the default branch is what says what the version waits for and until when; the
// index only says where to look.
func (c *Controller) retryVersion(ctx context.Context, r *runState, pkgName, version string, w *state.Waiting) {
	logger := r.logger.With("package", pkgName, "version", version)
	s := r.input.State
	file, err := c.readVersionFile(ctx, g2.DefaultBranch, pkgName, version)
	if err != nil {
		logger.Warn("failed to read the version that waits for environments", "error", err.Error())
		return
	}
	if file == nil {
		if c.versionInFlight(pkgName, version, r.inFlight) {
			// Its pull request hasn't merged yet. What is published is what is tried.
			return
		}
		logger.Info("the version isn't in the registry and no pull request of it is open, so nothing is waited for")
		s.Forget(pkgName, version)
		return
	}
	until, ok := waitsUntil(logger, file.reg.Pending)
	if !ok {
		s.Forget(pkgName, version)
		return
	}
	if !r.now.Before(until) {
		// Kept when what didn't come couldn't be said, for the next run to say it.
		if c.expire(ctx, r, logger, pkgName, version, file, until, w) {
			s.Forget(pkgName, version)
		}
		return
	}
	if !w.LastTry.IsZero() && r.now.Sub(w.LastTry) < retryEvery {
		return
	}
	c.retry(ctx, r, logger, pkgName, version, file, w)
}

// versionInFlight says whether a pull request that may carry the version is open.
func (c *Controller) versionInFlight(pkgName, version string, inFlight map[string]struct{}) bool {
	for _, branch := range []func() (string, bool){
		func() (string, bool) { return c.g2.VersionHeadBranch(pkgName, version) },
		func() (string, bool) { return c.g2.ReviewHeadBranch(pkgName) },
		func() (string, bool) { return c.g2.WaitingHeadBranch(pkgName) },
	} {
		if b, ok := branch(); ok {
			if _, open := inFlight[b]; open {
				return true
			}
		}
	}
	return false
}

// tried is what trying one environment again came to. Exactly one of entries, missing,
// unusable and tampered is set.
//
// An environment waited for without a variant takes every entry of its platform that
// generating the version gives, a glibc and a musl one for instance, and takes them together:
// it comes when all of them do. Then missing, unusable and tampered are what the first entry
// that didn't come came to, and label names that entry.
type tried struct {
	// entries are the environment's entries, complete and checked, in the order generating
	// the version gives them.
	entries []*generate.Asset
	// review is why the entries have to be looked at before they merge, if they do.
	review []note
	// missing is why the asset isn't there now, which may change.
	missing string
	// unusable is why what is there doesn't work: a build for another arch, an archive
	// without a file the definition names, assets that tie.
	unusable string
	// tampered is the check of its integrity the asset failed.
	tampered string
	// label names the entry missing, unusable or tampered is about, when the environment has
	// more than one or its entry has variants the environment doesn't: "libc=musl".
	label string
	// githubRelease says the asset is a GitHub release's, which is only tried once its
	// assets have settled.
	githubRelease bool
	// failures are the entries whose asset failed a check of its integrity, and passes the
	// assetKeys of the ones whose asset didn't, for an environment that takes its entries
	// under other keys than its own. Without them the try is one entry's under the
	// environment's key: see outcomes.
	failures []*failure
	passes   []string
	// order is the order generating the version now gives its entries, which says where the
	// entry goes among those of the file. Every environment tried in one go that the
	// generation made an entry for shares it; one it made none for has no entry to place.
	order *genOrder
}

// note is a line said about an entry of an environment, with the label naming the entry when
// the environment's key doesn't: see tried.label.
type note struct {
	label string
	text  string
}

// failure is an entry whose asset failed a check of its integrity.
type failure struct {
	// key is the entry's assetKey, which the state counts its failures by.
	key           string
	label         string
	reason        string
	githubRelease bool
}

// outcomes is which entries of the environment failed a check of their integrity, and the
// assetKeys of the ones that didn't.
func (t *tried) outcomes(key string) ([]*failure, []string) {
	if t.failures != nil || t.passes != nil {
		return t.failures, t.passes
	}
	if t.tampered != "" {
		return []*failure{{key: key, label: t.label, reason: t.tampered, githubRelease: t.githubRelease}}, nil
	}
	return nil, []string{key}
}

// labelAfterKey is the label as it follows an environment's key: "linux/arm64 (libc=musl)".
func labelAfterKey(label string) string {
	if label == "" {
		return ""
	}
	return " (" + label + ")"
}

// labelBefore is the label as it starts a reason said under the environment: "(libc=musl) ".
func labelBefore(label string) string {
	if label == "" {
		return ""
	}
	return "(" + label + ") "
}

// reason is what the try came to, in a line.
func (t *tried) reason() string {
	switch {
	case len(t.entries) > 0:
		return "its asset is there"
	case t.tampered != "":
		return t.tampered
	case t.unusable != "":
		return t.unusable
	default:
		return t.missing
	}
}

// retry tries the environments the version waits for, and opens the pull request adding the
// ones that came, or updates the one already open.
func (c *Controller) retry(ctx context.Context, r *runState, logger *slog.Logger, pkgName, version string, file *publishedFile, w *state.Waiting) {
	branch, ok := c.g2.PendingHeadBranch(pkgName, version)
	if !ok {
		return
	}
	_, open := r.inFlight[branch]
	base, err := c.startingPoint(ctx, branch, open, pkgName, version, file)
	if err != nil {
		logger.Warn("failed to read the pull request adding environments", "error", err.Error())
		return
	}
	if base.reg.Pending == nil || len(base.reg.Pending.Environments) == 0 {
		return
	}
	results, err := c.tryer()(ctx, logger, r.input, pkgName, version, file.reg, base.reg.Pending.Environments, releaseSettles)
	if _, unsettled := errors.AsType[*generate.UnsettledReleaseError](err); unsettled {
		// An upload halfway through can look like an asset that isn't what it says, so
		// the release is left until it settles, the way generating it was.
		logger.Info("the release's assets changed recently, so the environments are tried once they settle")
		return
	}
	w.LastTry = r.now
	if err != nil {
		logger.Warn("failed to try the environments the version waits for again", "error", err.Error())
		return
	}
	got, tampered, kept := sortTries(results, w)
	if len(kept) > 0 {
		logger.Info("the pull request that stopped waiting for these environments was closed without merging, so they are still waited for",
			"environments", strings.Join(kept, ", "))
	}
	if len(got) == 0 && len(tampered) == 0 {
		logger.Info("no environment the version waits for is there yet")
		return
	}
	c.addEnvironments(ctx, r, logger, pkgName, version, &added{
		branch: branch, open: open, file: file, base: base, got: got, tampered: tampered, results: results, w: w,
	})
}

// startingPoint is the file a pull request adding environments starts from: the published one,
// or, while one is open, the file as it is on its branch, so that what it already adds or
// stopped waiting for isn't tried again.
func (c *Controller) startingPoint(ctx context.Context, branch string, open bool, pkgName, version string, file *publishedFile) (*publishedFile, error) {
	if !open {
		return file, nil
	}
	onBranch, err := c.readVersionFile(ctx, branch, pkgName, version)
	if err != nil || onBranch == nil {
		return file, err
	}
	return onBranch, nil
}

// sortTries tells the environments that came from the ones whose asset failed a check of its
// integrity, by key. An asset of another type than a GitHub release's that fails is taken for
// one still uploading the first time, and for what it says the second. That is counted entry
// by entry: a glibc build failing once and a musl one once is neither failing twice.
//
// An environment a pull request stopped waiting for before, which the version still waits
// for, is one a person kept by closing that pull request without merging. Its failure is
// what it was when they closed it, so it isn't stopped again: it is returned in kept, and the
// version goes on waiting for it until the deadline.
func sortTries(results map[string]*tried, w *state.Waiting) ([]string, map[string]note, []string) {
	var got, kept []string
	tampered := map[string]note{}
	for _, key := range slices.Sorted(maps.Keys(results)) {
		t := results[key]
		failures, passes := t.outcomes(key)
		for _, k := range passes {
			delete(w.Failed, k)
		}
		if len(failures) > 0 {
			if f := decisive(failures, w); f != nil {
				if w.Stopped[key] {
					kept = append(kept, key)
					continue
				}
				tampered[key] = note{label: f.label, text: f.reason}
				continue
			}
			for _, f := range failures {
				failedOnce(w, f.key)
			}
			continue
		}
		if len(t.entries) > 0 {
			got = append(got, key)
		}
	}
	return got, tampered, kept
}

// decisive is the first failure that is taken for what it says: a GitHub release's asset, or
// one that failed before.
func decisive(failures []*failure, w *state.Waiting) *failure {
	for _, f := range failures {
		if f.githubRelease || w.Failed[f.key] {
			return f
		}
	}
	return nil
}

// failedOnce records an environment whose asset failed a check of its integrity for the first
// time.
func failedOnce(w *state.Waiting, key string) {
	if w.Failed == nil {
		w.Failed = map[string]bool{}
	}
	w.Failed[key] = true
}

// added is what one pull request adding environments carries.
type added struct {
	branch string
	open   bool
	// file is the version's file on the default branch, and base the file the pull request
	// starts from: the same, or what the open pull request has made it.
	file     *publishedFile
	base     *publishedFile
	got      []string
	tampered map[string]note
	results  map[string]*tried
	// reg is the file as the pull request leaves it, which says what each entry it adds is.
	reg *aquag2.Registry
	// w is what the state knows of the version, which records the environments the pull
	// request stops waiting for once it is open.
	w *state.Waiting
	// reopening says holdOpen closed the pull request open on the branch, to open it again for
	// review. Until it is open again nothing is open on the branch, and the environments it
	// stopped waiting for would read as kept by a person: see forgetStopped.
	reopening bool
}

// addEnvironments commits the entries that came and the environments no longer waited for, and
// opens the pull request, or adds to the one already open.
//
// The entries already in the file stay the bytes they are: the file is rendered again and
// held to what the default branch has before anything is added.
func (c *Controller) addEnvironments(ctx context.Context, r *runState, logger *slog.Logger, pkgName, version string, a *added) {
	if b, err := generate.Marshal(a.file.reg); err != nil || string(b) != a.file.raw {
		logger.Warn("the published file doesn't render back to its own bytes, so nothing is added to it")
		return
	}
	reg := withAdded(a.base.reg, a.got, a.tampered, a.results)
	a.reg = reg
	content, err := marshal(reg)
	if err != nil {
		logger.Warn("failed to render the file with the environments added", "error", err.Error())
		return
	}
	if content == a.base.raw {
		return
	}
	if !c.holdOpen(ctx, logger, a, reg) {
		return
	}
	if !c.pushAdded(ctx, r, logger, pkgName, version, content, a) && a.reopening {
		forgetStopped(a)
	}
}

// pushAdded commits the file to the branch, and opens the pull request or adds to the one
// already open. It says whether a pull request is open on the branch with it.
func (c *Controller) pushAdded(ctx context.Context, r *runState, logger *slog.Logger, pkgName, version, content string, a *added) bool {
	parent, err := c.g2.BranchSHA(ctx, g2.DefaultBranch)
	if err != nil {
		logger.Warn("failed to read the default branch", "error", err.Error())
		return false
	}
	title := addedTitle(pkgName, version, a)
	if err := c.g2.CommitVersions(ctx, pkgName, a.branch, parent, title,
		[]*g2.File{{Path: a.file.path, Content: content}}); err != nil {
		logger.Warn("failed to commit the environments that came", "error", err.Error())
		return false
	}
	// Said once the file stops waiting for them, so that a commit that failed says it again
	// on the next try rather than not at all.
	c.reportPendingTampered(ctx, logger, pkgName, version, a.base.reg, a.tampered)
	if a.open {
		logger.Info("added environments to the pull request open for them", "branch", a.branch,
			"added", strings.Join(a.got, ", "))
		c.stoppedInOpen(ctx, logger, a)
		return true
	}
	return c.openAdded(ctx, r, logger, version, title, a)
}

// stoppedInOpen records the environments this try stopped waiting for on the pull request
// already open, and says so in its description, which was written before they were.
//
// The pull request was open when the run started, and a person may have closed it since: then
// the commit went to a branch nothing is open on, and the environments weren't stopped by a
// pull request anyone saw, so they aren't recorded, and the next run stops them again. When
// that can't be told, the pull request is taken to be open, as the run found it: not recording
// them would let one that is open stop them again after a person closed it.
func (c *Controller) stoppedInOpen(ctx context.Context, logger *slog.Logger, a *added) {
	if len(a.tampered) == 0 {
		return
	}
	pr, err := c.g2.PullRequestFrom(ctx, a.branch)
	if err != nil {
		logger.Warn("failed to find the pull request adding environments, so its description doesn't say what it stops waiting for",
			"branch", a.branch, "error", err.Error())
		recordStopped(a.w, a.tampered)
		return
	}
	if pr == nil {
		logger.Info("the pull request adding environments was closed during this run", "branch", a.branch)
		return
	}
	recordStopped(a.w, a.tampered)
	var b strings.Builder
	writeStopped(&b, a.tampered)
	if err := c.g2.EditPullRequestBody(ctx, pr.GetNumber(), pr.GetBody()+b.String()); err != nil {
		logger.Warn("failed to say in the pull request what it stops waiting for", "number", pr.GetNumber(), "error", err.Error())
	}
}

// recordStopped records the environments a pull request open now stops waiting for.
func recordStopped(w *state.Waiting, stopped map[string]note) {
	if w == nil || len(stopped) == 0 {
		return
	}
	if w.Stopped == nil {
		w.Stopped = map[string]bool{}
	}
	for key := range stopped {
		w.Stopped[key] = true
	}
}

// forgetStopped takes back the record of the environments the branch stops waiting for, when
// holdOpen closed the pull request carrying them and nothing was opened again: they stopped
// being waited for in a pull request that is gone, which no person closed, and the next run
// stops them again. reg is made from the branch as it was before it was closed, so it is what
// the closed pull request carried whatever became of the branch since.
func forgetStopped(a *added) {
	if a.w == nil {
		return
	}
	for key := range stoppedOn(a) {
		delete(a.w.Stopped, key)
	}
}

// waitedFor is the environments the file waits for, by key.
func waitedFor(reg *aquag2.Registry) map[string]struct{} {
	out := map[string]struct{}{}
	if reg.Pending == nil {
		return out
	}
	for _, env := range reg.Pending.Environments {
		out[pendingKey(env)] = struct{}{}
	}
	return out
}

// stoppedOn is the environments the pull request stops waiting for: the published file waits
// for them, and the file it leaves neither waits for them nor has an entry for them. Those an
// earlier try put on the branch are among them, and say what this try found only when it
// found them again.
func stoppedOn(a *added) map[string]note {
	out := maps.Clone(a.tampered)
	if out == nil {
		out = map[string]note{}
	}
	if a.reg == nil || a.file == nil || a.file.reg.Pending == nil {
		return out
	}
	waits := waitedFor(a.reg)
	for _, env := range a.file.reg.Pending.Environments {
		key := pendingKey(env)
		if _, ok := waits[key]; ok || len(pickEntries(a.reg.Assets, env)) > 0 {
			continue
		}
		if _, ok := out[key]; ok {
			continue
		}
		out[key] = note{text: "an earlier try found it failed a check of its integrity"}
	}
	return out
}

// openAdded opens the pull request adding environments, and turns auto-merge on for it unless
// something it adds has to be looked at. It says whether it opened it.
func (c *Controller) openAdded(ctx context.Context, r *runState, logger *slog.Logger, version, title string, a *added) bool {
	review := reviewOf(a)
	pr, err := c.g2.CreatePullRequestFrom(ctx, logger, a.branch, g2.DefaultBranch, title, addedBody(version, a, review))
	if err != nil {
		logger.Warn("failed to open the pull request adding environments", "error", err.Error())
		return false
	}
	r.inFlight[a.branch] = struct{}{}
	// What its description says closing it keeps, which for one opened again for review is
	// also what an earlier try stopped waiting for on the branch.
	recordStopped(a.w, stoppedOn(a))
	logger.Info("opened a pull request adding environments the version waited for",
		"number", pr.GetNumber(), "added", strings.Join(a.got, ", "), "needs_review", len(review) > 0)
	if len(review) > 0 {
		c.g2.Label(ctx, logger, pr.GetNumber(), g2.NeedsReviewLabel)
		return true
	}
	if err := c.autoMerger().EnableAutoMerge(ctx, pr.GetNodeID()); err != nil {
		logger.Warn("failed to enable auto-merge; the pull request stays open",
			"number", pr.GetNumber(), "error", err.Error())
	}
	return true
}

// holdOpen keeps an entry that has to be looked at from merging with the pull request already
// open, which may be set to merge itself. Turning auto-merge off wouldn't hold: aqua-registry-g2
// turns it back on for ar2's pull requests. So that pull request is closed before anything is
// pushed to its branch, and opened again for review with everything the branch adds. One already
// left for review takes it as it is. It says whether to go on.
func (c *Controller) holdOpen(ctx context.Context, logger *slog.Logger, a *added, reg *aquag2.Registry) bool {
	if !a.open || len(reviewOf(a)) == 0 {
		return true
	}
	pr, err := c.g2.PullRequestFrom(ctx, a.branch)
	if err != nil {
		logger.Warn("failed to find the pull request adding environments", "branch", a.branch, "error", err.Error())
		return false
	}
	if pr == nil {
		a.open = false
		a.got = addedSince(a.file.reg, reg, a.tampered)
		return true
	}
	if slices.ContainsFunc(pr.Labels, func(l *gogithub.Label) bool { return l.Name == g2.NeedsReviewLabel }) {
		return true
	}
	if err := c.g2.ClosePullRequest(ctx, pr.GetNumber()); err != nil {
		logger.Warn("failed to close the pull request to open it again for review", "number", pr.GetNumber(), "error", err.Error())
		return false
	}
	logger.Info("closed the pull request adding environments, to open it again for review", "number", pr.GetNumber())
	a.open = false
	a.reopening = true
	a.got = addedSince(a.file.reg, reg, a.tampered)
	return true
}

// addedSince is what the file adds to the published one: the environments the published one
// waits for that the file has an entry for. One an earlier try stopped waiting for, its asset
// failing a check, has none.
func addedSince(published, reg *aquag2.Registry, tampered map[string]note) []string {
	var out []string
	for _, env := range published.Pending.Environments {
		key := pendingKey(env)
		if _, ok := tampered[key]; !ok && len(pickEntries(reg.Assets, env)) > 0 {
			out = append(out, key)
		}
	}
	return out
}

// reviewOf is why the entries a pull request adds have to be looked at, one line each. An entry
// an earlier try put on the branch has no result here, and needed no look: a pull request whose
// entry did is left for review, and holdOpen doesn't open it again.
func reviewOf(a *added) []string {
	var out []string
	for _, key := range a.got {
		t, ok := a.results[key]
		if !ok {
			continue
		}
		for _, why := range t.review {
			out = append(out, key+labelAfterKey(why.label)+": "+why.text)
		}
	}
	return out
}

// withAdded is the file with the entries that came added and those environments, and the
// ones whose asset failed a check of its integrity, no longer waited for.
func withAdded(base *aquag2.Registry, got []string, tampered map[string]note, results map[string]*tried) *aquag2.Registry {
	reg := *base
	reg.Assets = slices.Clone(base.Assets)
	gone := map[string]struct{}{}
	for _, key := range got {
		for _, entry := range results[key].entries {
			reg.Assets = insertEntry(reg.Assets, entry, results[key].order)
		}
		gone[key] = struct{}{}
	}
	for key := range tampered {
		gone[key] = struct{}{}
	}
	envs := slices.DeleteFunc(slices.Clone(base.Pending.Environments), func(env *aquag2.PendingEnvironment) bool {
		_, ok := gone[pendingKey(env)]
		return ok
	})
	if len(envs) == 0 {
		reg.Pending = nil
	} else {
		reg.Pending = &aquag2.Pending{Until: base.Pending.Until, Environments: envs}
	}
	return &reg
}

// insertEntry puts the entry where generating the version would have: right after the last
// entry of the file that the generation order puts before it, or, when none does, before the
// first one the order knows. The entries already there keep their order, so the file is theirs
// plus one.
//
// Going by the last entry before it rather than the first one after it is what keeps an entry
// ranked too late from moving it: a file's emulated arm64 entry whose environment has since
// got a native build reads as one emulate put at the end, which it can't be told apart from.
//
// Without an order, or with one that doesn't know the entry, it goes by os, arch and libc, the
// way the assets of a release are selected.
func insertEntry(assets []*generate.Asset, entry *generate.Asset, order *genOrder) []*generate.Asset {
	rank, ok := order.rank(entry)
	if !ok {
		i := slices.IndexFunc(assets, func(a *generate.Asset) bool { return compareEntries(a, entry) > 0 })
		if i < 0 {
			return append(assets, entry)
		}
		return slices.Insert(assets, i, entry)
	}
	at, first := -1, -1
	for i, a := range assets {
		r, ok := order.rank(a)
		if !ok {
			continue
		}
		if first < 0 {
			first = i
		}
		if r < rank {
			at = i + 1
		}
	}
	switch {
	case at >= 0:
		return slices.Insert(assets, at, entry)
	case first >= 0:
		return slices.Insert(assets, first, entry)
	default:
		return append(assets, entry)
	}
}

// genOrder is the order generating a version gives its entries: the order the generation
// makes them in, and after them the arm64 entries emulate gives the amd64 build because the
// arm64 one is 32-bit ARM.
type genOrder struct {
	// index is each generated entry's place, by assetKey.
	index map[string]int
	// emulated says the generated entry is itself one an arm64 machine runs through
	// emulation, which stays where the generation put it.
	emulated map[string]bool
	// generated is how many entries the generation made: the places after it are emulate's.
	generated int
}

// newGenOrder is the order of the entries generating the version gave, before they were
// completed.
func newGenOrder(assets []*generate.Asset) *genOrder {
	o := &genOrder{index: make(map[string]int, len(assets)), emulated: map[string]bool{}, generated: len(assets)}
	for i, a := range assets {
		key := assetKey(a)
		if _, ok := o.index[key]; ok {
			continue
		}
		o.index[key] = i
		o.emulated[key] = isEmulated(a)
	}
	return o
}

// rank is where the entry comes in the order, and whether the order knows its environment.
// An emulated entry whose generated one isn't is one emulate made, which comes after every
// generated entry.
func (o *genOrder) rank(a *generate.Asset) (int, bool) {
	if o == nil {
		return 0, false
	}
	key := assetKey(a)
	i, ok := o.index[key]
	if !ok {
		return 0, false
	}
	if isEmulated(a) && !o.emulated[key] {
		return o.generated + i, true
	}
	return i, true
}

func isEmulated(a *generate.Asset) bool {
	return a.Rosetta2 || a.WindowsARMEmulation
}

func compareEntries(a, b *generate.Asset) int {
	return cmp.Or(cmp.Compare(a.OS, b.OS), cmp.Compare(a.Arch, b.Arch), cmp.Compare(a.Variants["libc"], b.Variants["libc"]))
}

func addedTitle(pkgName, version string, a *added) string {
	if len(a.got) == 0 {
		return fmt.Sprintf("fix(%s): stop waiting for %s of %s", pkgName, strings.Join(slices.Sorted(maps.Keys(a.tampered)), ", "), version)
	}
	return fmt.Sprintf("feat(%s): add %s to %s", pkgName, strings.Join(a.got, ", "), version)
}

// addedBody says what the pull request adds and what it stops waiting for.
func addedBody(version string, a *added, review []string) string {
	var b strings.Builder
	b.WriteString("Generated by ar2.\n\n")
	if len(a.got) > 0 {
		fmt.Fprintf(&b, "%s was published without these environments, whose assets weren't available yet. "+
			"They are now, so this adds them:\n\n", version)
		for _, key := range a.got {
			b.WriteString("- " + key + addedLabel(a.reg, key) + "\n")
		}
		b.WriteString("\nThe entries already in the file are as they were: this adds entries and takes the " +
			"environments out of `pending`.\n")
		writeLost(&b, emulatedAdded(a), "These run the amd64 build through emulation (Rosetta 2 on macOS, the emulation "+
			"of Windows on Arm):", "The release has no arm64 build of its own for them.")
	}
	writeStopped(&b, stoppedOn(a))
	writeLost(&b, review, "These entries have to be looked at before this merges:",
		"Each is compared with the entry the environment had in the version it was waited for from, and "+
			"with the other entries of the version, the way a new version is.")
	if len(review) > 0 {
		b.WriteString("\nAuto-merge is off.\n")
	}
	return b.String()
}

// writeStopped says which environments the pull request stops waiting for, and what closing it
// does about them.
func writeStopped(b *strings.Builder, stopped map[string]note) {
	if len(stopped) == 0 {
		return
	}
	b.WriteString("\nThese environments are no longer waited for, because their asset failed a check of its " +
		"integrity. An issue says so:\n\n")
	for _, key := range slices.Sorted(maps.Keys(stopped)) {
		t := stopped[key]
		b.WriteString("- " + key + labelAfterKey(t.label) + ": " + t.text + "\n")
	}
	b.WriteString("\nClosing this pull request without merging it keeps waiting for them until the deadline: ar2 " +
		"doesn't stop waiting for them again for this version, adds them if their assets pass, and says in the " +
		"issue at the deadline if they don't.\n")
}

// addedLabel names the entries the pull request adds for the environment, when they aren't
// one under its own key: " (libc=glibc, libc=musl)".
func addedLabel(reg *aquag2.Registry, key string) string {
	if reg == nil {
		return ""
	}
	entries := entriesFor(reg.Assets, key)
	if len(entries) == 0 || (len(entries) == 1 && assetKey(entries[0]) == key) {
		return ""
	}
	labels := make([]string, len(entries))
	for i, e := range entries {
		labels[i] = variantLabel(e)
	}
	return labelAfterKey(strings.Join(labels, ", "))
}

// emulatedAdded is the environments the pull request adds an entry for that runs the amd64 build
// through emulation. It is read off the file rather than what this try found, so that a pull
// request opened again for review says it of the entries an earlier try added too.
func emulatedAdded(a *added) []string {
	if a.reg == nil {
		return nil
	}
	var out []string
	for _, key := range a.got {
		if slices.ContainsFunc(entriesFor(a.reg.Assets, key), isEmulated) {
			out = append(out, key)
		}
	}
	return out
}

// tryEnvironments generates the version again and checks the entries of the environments it
// waits for, and nothing else: no other environment's asset is downloaded.
func (c *Controller) tryEnvironments(ctx context.Context, logger *slog.Logger, input *Input, pkgName, version string, published *aquag2.Registry, envs []*aquag2.PendingEnvironment, settle time.Duration) (map[string]*tried, error) {
	def, err := c.resolveDefinition(ctx, logger, input, pkgName)
	if err != nil {
		return nil, err
	}
	base := input.PkgInfos[pkgName]
	generated, err := c.generator.Generate(ctx, logger, &generate.Input{
		PkgName: pkgName,
		Version: version,
		Base:    base,
		Config:  def.config,
		Repos:   c.repos(def, base),
		Settle:  settle,
	})
	if err != nil {
		if verify.Tampered(err) {
			// The release is signed by someone other than who signs the package, or what
			// names who signed can't be read. It is the release that is in doubt, so every
			// environment waited for is, as when its asset failed a check.
			return everyTampered(envs, err), nil
		}
		return nil, fmt.Errorf("generate registry.json: %w", err)
	}
	generate.OwnSigning(generated.Registry)
	order := newGenOrder(generated.Registry.Assets)
	olderFiles := map[string]*aquag2.Registry{}
	out := make(map[string]*tried, len(envs))
	for _, env := range envs {
		key := pendingKey(env)
		assets := pickEntries(generated.Registry.Assets, env)
		if len(assets) == 0 {
			out[key] = leftFor(generated.Left, env)
			continue
		}
		tries := make([]*entryTry, len(assets))
		for i, asset := range assets {
			tries[i] = &entryTry{asset: asset, t: c.tryAsset(ctx, logger, input, def, pkgName, version, generated, asset, env, published, olderFiles)}
		}
		t := mergeTries(key, tries)
		t.order = order
		out[key] = t
	}
	return out, nil
}

// everyTampered is each environment waited for having failed the check err says.
func everyTampered(envs []*aquag2.PendingEnvironment, err error) map[string]*tried {
	out := make(map[string]*tried, len(envs))
	for _, env := range envs {
		out[pendingKey(env)] = &tried{tampered: err.Error(), githubRelease: true}
	}
	return out
}

// tryAsset completes and checks one entry of the environment, and says why it has to be
// looked at, if it does.
func (c *Controller) tryAsset(ctx context.Context, logger *slog.Logger, input *Input, def *definition, pkgName, version string, generated *generate.Generated, asset *generate.Asset, env *aquag2.PendingEnvironment, published *aquag2.Registry, olderFiles map[string]*aquag2.Registry) *tried {
	if generated.FromRelease && isEmulated(asset) {
		if why, held := c.holdForNative(ctx, logger, pkgName, env, published.Pending, olderFiles, time.Now()); held {
			return &tried{missing: why}
		}
	}
	t := c.tryEntry(ctx, logger, input, def, pkgName, version, generated, asset, published)
	for _, entry := range t.entries {
		for _, why := range c.reviewEntry(ctx, logger, pkgName, env, version, published, entry, olderFiles) {
			t.review = append(t.review, note{text: why})
		}
	}
	return t
}

// entryTry is what trying one of an environment's entries came to.
type entryTry struct {
	asset *generate.Asset
	t     *tried
}

// mergeTries is what trying the environment's entries came to together: every entry when all
// of them came, and otherwise what the first that didn't came to, a failed check of integrity
// before anything else. One entry under the environment's own key is what it came to as it is.
func mergeTries(key string, tries []*entryTry) *tried {
	if len(tries) == 1 && assetKey(tries[0].asset) == key {
		return tries[0].t
	}
	m := &tried{}
	for _, e := range tries {
		if e.t.tampered != "" {
			m.failures = append(m.failures, &failure{
				key: assetKey(e.asset), label: variantLabel(e.asset), reason: e.t.tampered, githubRelease: e.t.githubRelease,
			})
			continue
		}
		m.passes = append(m.passes, assetKey(e.asset))
	}
	if len(m.failures) > 0 {
		f := m.failures[0]
		m.tampered, m.label, m.githubRelease = f.reason, f.label, f.githubRelease
		return m
	}
	for _, e := range tries {
		if len(e.t.entries) == 0 {
			m.missing, m.unusable, m.label = e.t.missing, e.t.unusable, variantLabel(e.asset)
			return m
		}
	}
	for _, e := range tries {
		m.entries = append(m.entries, e.t.entries...)
		for _, why := range e.t.review {
			m.review = append(m.review, note{label: variantLabel(e.asset), text: why.text})
		}
	}
	return m
}

// variantLabel names an entry by its variants: "libc=musl".
func variantLabel(a *generate.Asset) string {
	parts := make([]string, 0, len(a.Variants))
	for _, k := range slices.Sorted(maps.Keys(a.Variants)) {
		parts = append(parts, k+"="+a.Variants[k])
	}
	return strings.Join(parts, ", ")
}

// holdForNative says why an environment the release has only the amd64 build for, which
// generating the version gave through emulation, isn't taken that way yet: it waits for a native
// build until nativeBy. See waitsForNative. A version whose environment it is waited for from
// can't be read, or isn't on the default branch -- a version published in the same run whose
// pull request hasn't merged -- is held: what comes at nativeBy is the same either way, and
// taking the emulation early can't be undone.
func (c *Controller) holdForNative(ctx context.Context, logger *slog.Logger, pkgName string, env *aquag2.PendingEnvironment, p *aquag2.Pending, olderFiles map[string]*aquag2.Registry, now time.Time) (string, bool) {
	by, ok := nativeBy(p)
	if !ok || !now.Before(by) {
		return "", false
	}
	why := "the release has no arm64 build yet; the amd64 one, run through emulation, is taken from " +
		by.UTC().Format(time.RFC3339)
	from, readable := c.olderFile(ctx, logger, pkgName, env.From, olderFiles)
	if !readable || from == nil {
		return why, true
	}
	if !waitsForNative(heldEntryFor(from, pendingKey(env))) {
		return "", false
	}
	return why, true
}

// olderFile is the version's file an environment is waited for from, read once for every
// environment of the version, and false when it couldn't be read.
func (c *Controller) olderFile(ctx context.Context, logger *slog.Logger, pkgName, version string, olderFiles map[string]*aquag2.Registry) (*aquag2.Registry, bool) {
	if r, ok := olderFiles[version]; ok {
		return r, true
	}
	r, readable := c.signingBaseline(ctx, logger, pkgName, version)
	if !readable {
		return nil, false
	}
	olderFiles[version] = r
	return r, true
}

// pickEntries is the generated entries for the environment: the one of its variants, or, for an
// environment naming none that has no entry of its own, every entry of its platform, a glibc and
// a musl one for instance, in the order generating the version gives them.
func pickEntries(assets []*generate.Asset, env *aquag2.PendingEnvironment) []*generate.Asset {
	return entriesFor(assets, pendingKey(env))
}

// entriesFor is pickEntries for an environment as assetKey says it.
func entriesFor(assets []*generate.Asset, key string) []*generate.Asset {
	for _, a := range assets {
		if assetKey(a) == key {
			return []*generate.Asset{a}
		}
	}
	if platformOf(key) != key {
		return nil
	}
	var out []*generate.Asset
	for _, a := range assets {
		if a.OS+"/"+a.Arch == key {
			out = append(out, a)
		}
	}
	return out
}

// leftFor is what nothing being generated for the environment means: assets that tie are there
// and don't work, and otherwise the release has no asset for it.
func leftFor(left []*generate.Left, env *aquag2.PendingEnvironment) *tried {
	for _, l := range left {
		if l.OS != env.OS || l.Arch != env.Arch {
			continue
		}
		if l.Absent {
			return &tried{missing: l.Reason}
		}
		return &tried{unusable: l.Reason}
	}
	return &tried{missing: "the release has no asset for the environment"}
}

// tryEntry completes and checks one environment's entry the way generating a version does.
//
// An arm64 build of macOS or Windows that turns out to be 32-bit ARM gets the published amd64
// entry of its OS through emulation, as generating the version with it there would have given.
func (c *Controller) tryEntry(ctx context.Context, logger *slog.Logger, input *Input, def *definition, pkgName, version string, generated *generate.Generated, asset *generate.Asset, published *aquag2.Registry) *tried {
	t := &tried{githubRelease: asset.Type == aquaregistry.PkgInfoTypeGitHubRelease}
	one := &generate.Generated{
		Registry: &generate.Registry{
			PublishedAt: generated.Registry.PublishedAt,
			Prerelease:  generated.Registry.Prerelease,
			Assets:      []*generate.Asset{asset},
		},
		ChecksumFiles: generated.ChecksumFiles,
		Inferred:      maps.Clone(generated.Inferred),
	}
	filled, err := c.complete(ctx, logger, input, pkgName, version, one)
	if err != nil {
		if verify.Tampered(err) {
			t.tampered = err.Error()
		} else {
			t.missing = err.Error()
		}
		return t
	}
	if emulated := filled.EmulateFrom(logger, published.Assets); len(emulated) == 1 {
		t.entries = emulated[:1]
		return t
	}
	if filled.Offered == 0 {
		if len(filled.Excluded) == 0 || filled.Excluded[0].Unavailable {
			t.missing = excludedReason(filled.Excluded)
		} else {
			t.unusable = excludedReason(filled.Excluded)
		}
		return t
	}
	return c.finishEntry(ctx, logger, input, def, pkgName, version, generated, one.Registry, filled, t)
}

// finishEntry checks a completed entry against the checksum files and the attestations and
// renders it, the rest of what generating a version does to it.
func (c *Controller) finishEntry(ctx context.Context, logger *slog.Logger, input *Input, def *definition, pkgName, version string, generated *generate.Generated, reg *generate.Registry, filled *verify.Filled, t *tried) *tried {
	if input.Verify {
		if err := c.verifier.CheckChecksumFiles(ctx, logger, pkgName, version, reg, generated.ChecksumFiles); err != nil {
			if verify.Tampered(err) {
				t.tampered = err.Error()
			} else {
				t.unusable = err.Error()
			}
			return t
		}
	}
	dropped, err := c.attester.Check(ctx, logger, pkgName, reg)
	if err != nil {
		t.missing = err.Error()
		return t
	}
	for _, a := range reg.Assets {
		sign.Render(a, version)
		sign.Structure(a, version)
	}
	generate.StampRepoID(reg, def.config)
	t.entries = reg.Assets[:1]
	if filled.NeedsReview {
		t.review = append(t.review, note{text: "its files couldn't be checked against the archive"})
	}
	if dropped {
		t.review = append(t.review, note{text: "an attestation it was published with doesn't verify"})
	}
	return t
}

// excludedReason is why the environment went, or a placeholder when nothing said.
func excludedReason(excluded []*verify.Excluded) string {
	if len(excluded) == 0 {
		return "the release has nothing for the environment"
	}
	return excluded[0].Reason
}

// reviewEntry is why an entry that came has to be looked at, the way a new version would be:
// it can be verified with less than the entry the environment had before, or its asset is
// named unlike the version's other assets.
func (c *Controller) reviewEntry(ctx context.Context, logger *slog.Logger, pkgName string, env *aquag2.PendingEnvironment, version string, published *aquag2.Registry, entry *generate.Asset, olderFiles map[string]*aquag2.Registry) []string {
	var review []string
	from, readable := c.olderFile(ctx, logger, pkgName, env.From, olderFiles)
	if !readable {
		return append(review, "the version it is compared with, "+env.From+", couldn't be read")
	}
	if before := heldEntryFor(from, pendingKey(env)); before != nil {
		for _, lost := range lostSigningOf(before, entry) {
			review = append(review, "can be verified with less than in "+env.From+": "+lost)
		}
	}
	platform := entry.OS + "/" + entry.Arch
	withEntry := &aquag2.Registry{Assets: append(slices.Clone(published.Assets), entry)}
	if len(strangerEnvironments(withEntry, version, []string{platform})) > 0 {
		review = append(review, "its asset is named unlike the version's other assets")
	}
	return review
}

// expire tells a person about the environments a version waited for that didn't come in time,
// and says whether it did, which is when the version is let go of.
//
// A version whose file was on the default branch before its until is tried once more, so the
// issue says what was last found; what comes then isn't added, since no pull request is opened
// after the until. One that only got there after it -- its pull request waited for a review --
// isn't tried, and the issue says so. The environments a pull request still open adds aren't
// said: that pull request is a person's already. Neither are the ones the package's issues
// have said already -- an asset that failed a check of its integrity, an expiry said before
// the state that let go of the version was lost -- which aren't tried either, unless a person
// kept waiting for them by closing the pull request that stopped waiting for them.
func (c *Controller) expire(ctx context.Context, r *runState, logger *slog.Logger, pkgName, version string, file *publishedFile, until time.Time, w *state.Waiting) bool {
	envs := c.notInOpenPullRequest(ctx, r, pkgName, version, file.reg.Pending.Environments)
	if len(envs) == 0 {
		return true
	}
	envs, err := c.notSaidOrKept(ctx, r, pkgName, version, envs, w)
	if err != nil {
		logger.Warn("failed to read what the issues have said; the next run tries again", "error", err.Error())
		return false
	}
	if len(envs) == 0 {
		logger.Info("the issues have said every environment that didn't come already")
		return true
	}
	dir, _ := c.g2.Dir(pkgName)
	added, err := c.g2.AddedAt(ctx, dir+"/"+file.path)
	if err != nil {
		logger.Warn("failed to read when the version was published", "error", err.Error())
		return false
	}
	stamp := until.UTC().Format(time.RFC3339)
	reasons := make(map[string]string, len(envs))
	if !added.Before(until) {
		for _, env := range envs {
			reasons[pendingKey(env)] = "the version was published after " + stamp + ", the last time it was to be tried, so it wasn't tried"
		}
	} else {
		results, err := c.tryer()(ctx, logger, r.input, pkgName, version, file.reg, envs, 0)
		for _, env := range envs {
			reasons[pendingKey(env)] = expiredReason(stamp, results[pendingKey(env)], err)
		}
	}
	return c.reportWaitedFor(ctx, logger, pkgName, version, file.reg, envs, reasons)
}

// notSaidOrKept is the environments the issues haven't said, and those a person kept waiting
// for by closing the pull request that stopped waiting for them. The issue says those were no
// longer waited for, which closing the pull request undid, so what came of them is said too.
// One a pull request open now stops waiting for again isn't kept: that pull request is a
// person's already.
func (c *Controller) notSaidOrKept(ctx context.Context, r *runState, pkgName, version string, envs []*aquag2.PendingEnvironment, w *state.Waiting) ([]*aquag2.PendingEnvironment, error) {
	notSaid, err := c.notSaid(ctx, pkgName, version, envs)
	if err != nil {
		return nil, err
	}
	if w == nil || len(w.Stopped) == 0 {
		return notSaid, nil
	}
	keep := map[string]struct{}{}
	for _, env := range notSaid {
		keep[pendingKey(env)] = struct{}{}
	}
	stillWaited := c.waitedForOnOpenBranch(ctx, r, pkgName, version)
	for _, env := range envs {
		key := pendingKey(env)
		if !w.Stopped[key] {
			continue
		}
		if stillWaited != nil {
			if _, ok := stillWaited[key]; !ok {
				continue
			}
		}
		keep[key] = struct{}{}
	}
	return slices.DeleteFunc(slices.Clone(envs), func(env *aquag2.PendingEnvironment) bool {
		_, ok := keep[pendingKey(env)]
		return !ok
	}), nil
}

// waitedForOnOpenBranch is the environments the file on the branch of the pull request open for
// the version waits for, or nil when none is open. One that can't be read waits for none, so
// that what a pull request open may stop waiting for isn't said.
func (c *Controller) waitedForOnOpenBranch(ctx context.Context, r *runState, pkgName, version string) map[string]struct{} {
	branch, ok := c.g2.PendingHeadBranch(pkgName, version)
	if !ok {
		return nil
	}
	if _, open := r.inFlight[branch]; !open {
		return nil
	}
	onBranch, err := c.readVersionFile(ctx, branch, pkgName, version)
	if err != nil || onBranch == nil {
		return map[string]struct{}{}
	}
	return waitedFor(onBranch.reg)
}

// waitsUntil is when the file waits for its environments until, and false when it waits for
// none: every environment came, the version was generated again, or the until can't be read.
func waitsUntil(logger *slog.Logger, p *aquag2.Pending) (time.Time, bool) {
	if p == nil || len(p.Environments) == 0 {
		return time.Time{}, false
	}
	until, err := time.Parse(time.RFC3339, p.Until)
	if err != nil {
		logger.Warn("the version's until can't be read, so nothing is waited for", "until", p.Until)
		return time.Time{}, false
	}
	return until, true
}

// tryFunc is tryEnvironments, which a test replaces to try nothing over the network.
type tryFunc func(ctx context.Context, logger *slog.Logger, input *Input, pkgName, version string, published *aquag2.Registry, envs []*aquag2.PendingEnvironment, settle time.Duration) (map[string]*tried, error)

func (c *Controller) tryer() tryFunc {
	if c.try != nil {
		return c.try
	}
	return c.tryEnvironments
}

// notInOpenPullRequest is the environments that a pull request still open for the version
// doesn't add.
func (c *Controller) notInOpenPullRequest(ctx context.Context, r *runState, pkgName, version string, envs []*aquag2.PendingEnvironment) []*aquag2.PendingEnvironment {
	branch, ok := c.g2.PendingHeadBranch(pkgName, version)
	if !ok {
		return envs
	}
	if _, open := r.inFlight[branch]; !open {
		return envs
	}
	onBranch, err := c.readVersionFile(ctx, branch, pkgName, version)
	if err != nil || onBranch == nil {
		return envs
	}
	return slices.DeleteFunc(slices.Clone(envs), func(env *aquag2.PendingEnvironment) bool {
		return len(pickEntries(onBranch.reg.Assets, env)) > 0
	})
}

// expiredReason is what the issue says about an environment that didn't come by stamp, from
// what trying it once more came to.
func expiredReason(stamp string, t *tried, err error) string {
	switch {
	case err != nil:
		return "it wasn't available by " + stamp + ", and trying it once more failed: " + err.Error()
	case t == nil:
		return "it wasn't available by " + stamp
	case len(t.entries) > 0:
		return "it wasn't available by " + stamp + ", and has come since: `ar2 regenerate` adds it"
	default:
		return "it wasn't available by " + stamp + ": " + labelBefore(t.label) + t.reason()
	}
}

// reportPendingTampered says, as an issue, which environments are no longer waited for because
// their asset failed a check of its integrity.
func (c *Controller) reportPendingTampered(ctx context.Context, logger *slog.Logger, pkgName, version string, reg *aquag2.Registry, tampered map[string]note) {
	if len(tampered) == 0 {
		return
	}
	envs := make([]*aquag2.PendingEnvironment, 0, len(tampered))
	reasons := make(map[string]string, len(tampered))
	for _, env := range reg.Pending.Environments {
		key := pendingKey(env)
		if t, ok := tampered[key]; ok {
			envs = append(envs, env)
			reasons[key] = "ar2 stopped waiting for it, because its asset failed a check of its integrity: " +
				labelBefore(t.label) + t.text
		}
	}
	c.reportWaitedFor(ctx, logger, pkgName, version, reg, envs, reasons)
}

// reportWaitedFor says, in the package's issue about environments left out, which
// environments the version waited for and goes without, and why. Once a file of the version
// covers one, ar2 close-issues closes it, as it does any other. It says whether it was said;
// a run without issues says it nowhere and is done with it.
func (c *Controller) reportWaitedFor(ctx context.Context, logger *slog.Logger, pkgName, version string, reg *aquag2.Registry, envs []*aquag2.PendingEnvironment, reasons map[string]string) bool {
	if c.issues == nil || len(envs) == 0 {
		return true
	}
	excluded := make([]*verify.Excluded, 0, len(envs))
	for _, env := range envs {
		asset := &generate.Asset{OS: env.OS, Arch: env.Arch, Variants: env.Variants}
		if len(reg.Assets) != 0 {
			a := reg.Assets[0]
			asset.Type, asset.RepoOwner, asset.RepoName, asset.Host = a.Type, a.RepoOwner, a.RepoName, a.Host
		}
		excluded = append(excluded, &verify.Excluded{Asset: asset, Reason: reasons[pendingKey(env)]})
	}
	body, err := excludedBody(pkgName, []*excludedVersion{{version: version, excluded: excluded}})
	if err != nil {
		logger.Warn("failed to say which environments didn't come", "error", err.Error())
		return false
	}
	if err := c.say(ctx, logger, pkgName, excludedTitle(pkgName), ExcludedLabel, body); err != nil {
		logger.Warn("failed to report the environments that didn't come", "error", err.Error())
		return false
	}
	return true
}
