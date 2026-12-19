package run

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	genrgst "github.com/aquaproj/aqua/v2/pkg/controller/generate-registry"
	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/attest"
	"github.com/aquaproj/ar2/pkg/forge"
	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/github"
	"github.com/aquaproj/ar2/pkg/sign"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/aquaproj/ar2/pkg/summary"
	"github.com/aquaproj/ar2/pkg/verify"
	gogithub "github.com/google/go-github/v93/github"
	"github.com/suzuki-shunsuke/slog-error/slogerr"
)

// Controller runs the loop.
type Controller struct {
	gh *gogithub.Client
	// httpClient reads a forge instance, which is not GitHub and has no client of
	// its own here: one is made per package, for the host its definition names.
	httpClient *http.Client
	generator  *generate.Generator
	g2         Registry
	graphql    GraphQL
	// autoMerge turns auto-merge on, where it is the app's token that must. Nil leaves
	// it to the reading client. See UseAutoMerger.
	autoMerge AutoMerger
	// issues is where an environment the registry can't offer is said. Nil says it in
	// the log and the summary and nowhere else. See UseIssues.
	issues      Issues
	issueSearch IssueSearch
	issuesOwner string
	issuesRepo  string
	verifier    *verify.Verifier
	attester    *attest.Checker
	summary     *summary.Writer
	// problems are the versions this run didn't publish. A run is read through its
	// summary, so what it left out belongs there rather than only in the log.
	problems []*summary.Problem
	// renamed is the repositories the sweep found aren't where the registry says.
	renamed []*summary.Rename
	// repoIDs is each repository's numeric id, as the sweep found it, keyed by the
	// owner/name the registry has for it.
	repoIDs map[string]int64
	// renamer moves a package to the name its repository has now. Nil reports the
	// rename and leaves it, which is what a run that can't create a branch does.
	renamer Renamer
	// pagesRead is how many pages of releases or tags this run's walks have read: see
	// maxPagesPerRun.
	pagesRead int
	// coreRemaining asks how much of the REST API's hourly budget is left. Nil, which a
	// controller without a GitHub client has, never stops a walk.
	coreRemaining func(context.Context) (int, error)
	// try tries the environments a version waits for again. Nil is tryEnvironments.
	try tryFunc
}

// maxPagesPerRun is how many pages of releases or tags a run's walks read before it walks
// nothing more. A walk reads a history to its end, and a run reaching many packages whose
// history is held -- every package, the first time -- would otherwise spend the hour's
// budget on listings in one go.
const maxPagesPerRun = 300

// minCoreRemaining is how much of the REST API's hourly budget a run leaves for generating:
// it walks nothing more once less is left. The cap on pages is per run, and runs that only
// walk are short, so more of them fit in an hour.
const minCoreRemaining = 1500

// Registry is aqua-registry-g2: what it holds, and how work is added to it.
//
// The two halves are separate because they are read differently. What the registry holds
// decides what a run does; the pull requests are how what it did reaches a person.
type Registry interface {
	Contents
	PullRequests
}

// Contents is what aqua-registry-g2 holds, and how a head branch of it is written.
type Contents interface {
	Definitions
	Branches
	Versions(ctx context.Context, logger *slog.Logger, pkgName string) (map[string]struct{}, error)
	// VersionsOnRef reads a branch other than the default one, which is where a version
	// waiting for a definition lives.
	VersionsOnRef(ctx context.Context, logger *slog.Logger, ref, pkgName string) (map[string]struct{}, error)
	Version(ctx context.Context, pkgName, version string) (*aquag2.Registry, error)
	BranchSHA(ctx context.Context, branch string) (string, error)
	PackageBase(ctx context.Context, pkgName string) (string, error)
	// File is the bytes a ref holds at a path, or "" when it holds nothing there.
	// A regeneration compares what it would commit against them.
	File(ctx context.Context, ref, path string) (string, error)
	// CommitVersions is the commit of every pull request a run or a regeneration opens: a
	// version's, the versions waiting for a definition, and the versions generated again. It
	// leaves the list of versions alone.
	CommitVersions(ctx context.Context, pkgName, branch, parent, message string, files []*g2.File) error
}

// Definitions is what the registry says a package is, and what it says about itself.
//
// ConfigOnRef reads a branch other than the default one, which is where a definition
// somebody has just written lives until its pull request merges.
type Definitions interface {
	Config(ctx context.Context, pkgName string) (*aquag2.Config, error)
	ConfigOnRef(ctx context.Context, ref, pkgName string) (*aquag2.Config, error)
	RegistryConfig(ctx context.Context, ref string) (*g2.RegistryConfig, error)
}

// Branches is where a package's work goes.
//
// A head branch is named after the package's id, so each of these answers false for a
// package the registry doesn't hold yet -- which is the package PackageBase is about to mint
// an id for.
type Branches interface {
	// Dir is the directory holding the package, which the paths of what it holds are
	// under.
	Dir(pkgName string) (string, bool)
	HeadBranch(pkgName string) (string, bool)
	VersionHeadBranch(pkgName, version string) (string, bool)
	IsVersionHeadBranch(pkgName, branch string) bool
	WaitingHeadBranch(pkgName string) (string, bool)
	ReviewHeadBranch(pkgName string) (string, bool)
	// PendingHeadBranch is the branch of a published version's pull request adding the
	// environments it was waiting for.
	PendingHeadBranch(pkgName, version string) (string, bool)
}

// PullRequests is how a run puts what it generated to a person, and how it sees what is
// already waiting for one.
type PullRequests interface {
	PackagesInFlight(ctx context.Context) (map[string]struct{}, error)
	// WaitingPullRequest is the package's open pull request of versions waiting for a
	// definition, which is what a regeneration of something unmerged works on.
	WaitingPullRequest(ctx context.Context, pkgName string) (*gogithub.PullRequest, error)
	CreatePullRequest(ctx context.Context, logger *slog.Logger, pkgName, title, body string) (*gogithub.PullRequest, error)
	// CreatePullRequestFrom opens one from a branch of its own, which is what the versions
	// waiting for a definition are on.
	CreatePullRequestFrom(ctx context.Context, logger *slog.Logger, head, base, title, body string) (*gogithub.PullRequest, error)
	// Label is how the pull requests waiting for a definition are found together.
	Label(ctx context.Context, logger *slog.Logger, number int, name string)
	// PendingDescriptions is the descriptions of the pull requests opened since the time
	// for versions that wait for environments, which is what the index of them is rebuilt
	// from when the state is lost.
	PendingDescriptions(ctx context.Context, since time.Time) ([]string, error)
	// AddedAt is when a file was first committed on the default branch, which is when the
	// pull request of the version merged.
	AddedAt(ctx context.Context, path string) (time.Time, error)
	// PullRequestFrom is the open pull request from a branch, or nil.
	PullRequestFrom(ctx context.Context, branch string) (*gogithub.PullRequest, error)
	EditPullRequestBody(ctx context.Context, number int, body string) error
	ClosePullRequest(ctx context.Context, number int) error
}

// GraphQL is the part of GitHub's GraphQL API a run uses.
//
// EnableAutoMerge is what makes CI the gate: a pull request merges itself once the
// checks pass and stays open when they don't. The star counts are for the packages
// aqua-registry has gained since the state was built.
type GraphQL interface {
	EnableAutoMerge(ctx context.Context, pullRequestID string) error
	GetStars(ctx context.Context, repos []github.Repo) (map[string]int, map[string]string, error)
	FillForbiddenStars(ctx context.Context, stars map[string]int, reasons map[string]string)
	// Versions, Tags and ReleasesOrTags are the sweep: they say what each package's
	// newest versions are, fifty packages to a request.
	Versions(ctx context.Context, repos []github.Repo) (*github.Sweep, error)
	Tags(ctx context.Context, repos []github.Repo) (*github.Sweep, error)
	ReleasesOrTags(ctx context.Context, repos []github.Repo) (*github.Sweep, error)
}

// New creates a Controller.
//
// The catalogue is not among what a run touches. A package belongs in it once the
// default branch holds its definition, which is after the pull request carrying it
// merges and not before, so adding it is the reconciliation's job rather than the run's:
// 'ar2 index' reads every definition and adds what the catalogue is missing. A run that added it as it went would leave an entry behind whenever a
// pull request didn't merge, describing a package nothing can install.
func New(gh *gogithub.Client, httpClient *http.Client, generator *generate.Generator, reg Registry, graphql GraphQL, verifier *verify.Verifier, renamer Renamer) *Controller {
	c := &Controller{
		gh: gh, httpClient: httpClient, generator: generator, g2: reg, graphql: graphql,
		verifier: verifier, renamer: renamer, attester: attest.New(gh.Repositories),
		summary: summary.New(),
	}
	if gh != nil {
		c.coreRemaining = coreRemaining(gh)
	}
	return c
}

// coreRemaining asks GitHub how much of the REST API's hourly budget is left, which costs
// none of it.
func coreRemaining(gh *gogithub.Client) func(context.Context) (int, error) {
	return func(ctx context.Context) (int, error) {
		limits, _, err := gh.RateLimit.Get(ctx)
		if err != nil {
			return 0, fmt.Errorf("get the rate limit: %w", err)
		}
		if limits == nil || limits.Core == nil {
			return 0, errors.New("the rate limit says nothing about the REST API")
		}
		return limits.Core.Remaining, nil
	}
}

// AutoMerger turns a pull request over to its checks.
type AutoMerger interface {
	EnableAutoMerge(ctx context.Context, pullRequestID string) error
}

// UseAutoMerger says what turns auto-merge on, where the reading client does it otherwise.
//
// Which token does it decides what happens after the checks pass. The merge is a push onto
// the default branch, and GitHub raises no workflow run for a push GITHUB_TOKEN made.
// Turned on with the app that opened the pull request, the merge is that app's and what
// waits on the push hears about it.
//
// Reading stays with the repository's own token: the sweep is the heavy part of a run, and
// its rate limit is the repository's rather than an installation's.
func (c *Controller) UseAutoMerger(m AutoMerger) {
	c.autoMerge = m
}

// Renamer moves a package to the name its repository has now.
type Renamer interface {
	Rename(ctx context.Context, logger *slog.Logger, from, to string) error
}

// Input holds the parameters of a loop run.
type Input struct {
	// Packages are the packages to work through instead of the order. Empty is the
	// order itself, which is what a scheduled run does.
	//
	// A named package is generated and put to a pull request the way the order would
	// have, but not on the order's terms: its history is walked and its share is what is
	// left of Limit. Its turn counts only while it is still waiting for this lap's: see
	// takeTurn.
	Packages []string
	// Limit bounds how many package versions are tried in one run, generated or not: see
	// Run.
	Limit int
	// Until is when the run stops starting work, so that it finishes and saves what it
	// did within the time it is given. Zero is no limit.
	Until time.Time
	// OutputDir is where registry.json files are written. When it is empty the
	// result goes into a pull request instead.
	OutputDir string
	// SkipPR writes the files out without creating a branch, a commit, or a pull
	// request.
	SkipPR bool
	// Verify extracts every asset to check files[].src against the archive.
	Verify bool
	// State is the state to read the order from and record progress into.
	State *state.State
	// PkgInfos are aqua-registry's definitions, keyed by package name.
	PkgInfos map[string]*aquaregistry.PackageInfo
	// RegistryRef is the aqua-registry ref the definitions were read from. A
	// package's aqua gr configuration is read from the same ref, so that the two
	// halves of a definition come from one state of that repository.
	RegistryRef string
	// BaseBranch is aqua-registry-g2's default branch, where the registry's own
	// configuration is.
	BaseBranch string
	// AR2Version is the ar2 that is running. A version that failed in a way it fails
	// every time is passed over until it, aqua or the definition changes.
	AR2Version string
}

// Run generates registry.json, trying up to Limit package versions.
//
// It returns the number generated. What is generated isn't recorded in the state: the
// next run asks aqua-registry-g2 what it holds, so whatever didn't make it in is picked up
// again. The state records the turns and what each package was last found to hold.
//
// Limit counts tries, not versions generated. Counting only what succeeded meant a
// package that fails for every version — a jar with no platform in its name, say —
// consumed no budget, so the run worked through all of its versions and then through
// every other package, spending an entire run's API calls on failures.
func (c *Controller) Run(ctx context.Context, logger *slog.Logger, input *Input) (int, error) {
	// Whatever the run leaves out is written where the run is read, however it ends.
	defer c.report(logger, input.State)

	inFlight, err := c.g2.PackagesInFlight(ctx)
	if err != nil {
		return 0, fmt.Errorf("list the packages with an open pull request: %w", err)
	}
	cfg, err := c.g2.RegistryConfig(ctx, input.BaseBranch)
	if err != nil {
		return 0, fmt.Errorf("get the registry configuration: %w", err)
	}
	candidates := c.candidates(logger, input, cfg)
	// What each package's newest versions are, for the whole registry, before any of
	// it is worked on. It says which packages have anything to do at all, which is
	// most of what a run decides and used to cost a request each.
	swept, renamed := c.sweep(ctx, logger, candidates, input.PkgInfos)
	// Before anything is generated: a package whose branch has just been carried over
	// to another name would otherwise be generated under the name nothing holds.
	moved := c.moveRenamed(ctx, logger, input, renamed)
	now := time.Now()

	r := &runState{
		logger: logger, input: input, breadth: cfg.Breadth, candidates: candidates,
		inFlight: inFlight, moved: moved, swept: swept, now: now,
		taken: map[string]struct{}{},
	}
	c.retryPending(ctx, r)
	if c.runFound(ctx, r) {
		return r.generated, nil
	}
	c.runOrder(ctx, r)
	return r.generated, nil
}

// runState is what a run's two passes over the packages share.
type runState struct {
	logger     *slog.Logger
	input      *Input
	breadth    *g2.Breadth
	candidates []*Candidate
	inFlight   map[string]struct{}
	moved      map[string]struct{}
	swept      map[string]*github.Found
	now        time.Time
	// taken is the packages worked on for what the sweep found, which the order passes.
	taken     map[string]struct{}
	generated int
	attempted int
}

// add counts what one package's turn added up to: its error is said and the run goes on,
// since a repository can be deleted or renamed at any time and the rest are still worth
// doing.
func (r *runState) add(candidate *Candidate, n, tried int, err error) {
	if err != nil && tried == 0 {
		// A package that failed before reaching any version still cost API calls and
		// still has to move the run forward, or a failure every package shares walks
		// the whole registry.
		tried = 1
	}
	r.attempted += tried
	if err != nil {
		r.logger.Warn("failed to process a package", "package", candidate.Name, "error", err.Error())
		return
	}
	r.generated += n
}

// runFound works on what the sweep found first, ahead of the order: see newFound. A run
// naming its packages walks each of them, and has nothing to put first. It says whether
// the run is to stop.
func (c *Controller) runFound(ctx context.Context, r *runState) bool {
	if len(r.input.Packages) != 0 {
		return false
	}
	for _, candidate := range r.candidates {
		if stopStarting(r.logger, r.input, r.attempted) {
			return true
		}
		found := r.swept[candidate.Package.RepoOwner+"/"+candidate.Package.RepoName]
		versions := found.Pick(candidate.Package.Prerelease)
		if !newFound(candidate.Package, versions) || slowWaiting(candidate) || c.passedOver(r.logger, candidate, r.inFlight, r.moved) {
			continue
		}
		n, tried, err := c.runPackage(ctx, r.logger, r.input, candidate, r.input.Limit-r.attempted, workSweep, versions, sweptFull(found), r.breadth, r.inFlight)
		if err != nil {
			foundFailed(candidate.Package, versions)
		}
		if tried > 0 || err != nil {
			// A turn that tried nothing -- what the sweep found changed only in tags the
			// definition leaves out, or was held already -- leaves the package its turn
			// in the order, or one whose nightly tags change every run never had one.
			r.taken[candidate.Name] = struct{}{}
		}
		r.add(candidate, n, tried, err)
	}
	return false
}

// runOrder gives the packages their turns in the order.
func (c *Controller) runOrder(ctx context.Context, r *runState) {
	for _, candidate := range r.candidates {
		if _, ok := r.taken[candidate.Name]; ok {
			continue
		}
		if c.orderStops(r) {
			return
		}
		work, counted := takeTurn(r.logger, r.input.State, candidate, len(r.input.Packages) != 0)
		if !work {
			continue
		}
		todo, versions := c.todo(r.logger, candidate, r.inFlight, r.moved, r.swept, r.now, len(r.input.Packages) != 0, r.input.AR2Version)
		if todo == workNone {
			continue
		}
		if !c.budgetLeft(ctx, r.logger) {
			giveBack(candidate, counted)
			return
		}
		n, tried, err := c.runPackage(ctx, r.logger, r.input, candidate, r.input.Limit-r.attempted, todo, versions, false, r.breadth, r.inFlight)
		r.add(candidate, n, tried, err)
	}
}

// orderStops says whether the run starts no more turns in the order.
func (c *Controller) orderStops(r *runState) bool {
	if stopStarting(r.logger, r.input, r.attempted) {
		return true
	}
	if c.pagesRead >= maxPagesPerRun {
		r.logger.Info("the run has read as many pages of history as it may, so it walks nothing more",
			"pages", c.pagesRead)
		return true
	}
	return false
}

// sweptFull says whether the sweep saw as many versions as it reads: see burst.
func sweptFull(found *github.Found) bool {
	return found != nil && len(found.Versions) >= github.SweepDepth
}

// budgetLeft says whether enough of the REST API's hourly budget is left to walk a
// history: see minCoreRemaining. Not knowing stops nothing.
func (c *Controller) budgetLeft(ctx context.Context, logger *slog.Logger) bool {
	if c.coreRemaining == nil {
		return true
	}
	remaining, err := c.coreRemaining(ctx)
	if err != nil {
		logger.Debug("couldn't read the rate limit", "error", err.Error())
		return true
	}
	if remaining < minCoreRemaining {
		logger.Info("little of the hour's API budget is left, so the run walks nothing more",
			"remaining", remaining)
		return false
	}
	return true
}

// stopStarting says whether the run has done what it may: generated as many versions as
// its limit, or used the time it was given.
func stopStarting(logger *slog.Logger, input *Input, attempted int) bool {
	if attempted >= input.Limit {
		return true
	}
	if timeUp(input) {
		logger.Info("the run's time is up, so it starts nothing more", "until", input.Until)
		return true
	}
	return false
}

// takeTurn gives the package its turn, and says whether it is to be worked on in it and
// whether the turn was counted.
//
// The run reached the package, so it goes behind the ones it hasn't. Not whether there
// was anything to do, and not whether it worked: a package that fails every time would
// otherwise take the same share of every run. One whose download took too long last time
// waits a few laps before it is tried again.
//
// A run naming the package counts its turn only while the package is still waiting for
// this lap's, which is what the order would have given it. One that has had this lap's
// turn is worked on without counting another. Counting it put it two laps ahead of the
// packages still waiting, and the next run of the order took them for packages that had
// been out of the order and moved every one of them to the back: a single run naming a
// package cost the rest of the lap its turn. The lap is the one 'ar2 state' shows, and
// it is read again for each package, since a turn the run has just counted can finish it.
func takeTurn(logger *slog.Logger, s *state.State, candidate *Candidate, named bool) (bool, bool) {
	if named {
		if lap := s.Front(); candidate.Package.Round > lap {
			logger.Info("the package has had this lap's turn, so naming it doesn't count another",
				"package", candidate.Name, "turns", candidate.Package.Round, "lap", lap)
			if slowWaiting(candidate) {
				// The wait is counted in turns, so a turn that isn't counted leaves it as
				// it was.
				logger.Debug("the package waits after a download took too long", "package", candidate.Name,
					"turns", candidate.Package.Round, "until", candidate.Package.WaitUntil)
				return false, false
			}
			return true, false
		}
	}
	candidate.Package.Round++
	if candidate.Package.Round <= candidate.Package.WaitUntil {
		logger.Debug("the package waits after a download took too long", "package", candidate.Name,
			"turns", candidate.Package.Round, "until", candidate.Package.WaitUntil)
		return false, true
	}
	return true, true
}

// giveBack undoes a turn the run counted but couldn't start, so the package keeps its
// place for the next run. A turn that wasn't counted leaves nothing to undo.
func giveBack(candidate *Candidate, counted bool) {
	if counted {
		candidate.Package.Round--
	}
}

// waiting says whether the package is waiting after a download took too long, as takeTurn
// would find on its turn in the order. Working on what the sweep found is no turn in the
// order, so it doesn't count one.
func slowWaiting(candidate *Candidate) bool {
	return candidate.Package.Round+1 <= candidate.Package.WaitUntil
}

// complete fills in the entries and checks them, taking off a kind of signing that was
// read off the release and doesn't verify.
//
// A signature the definition names that doesn't verify is a release that isn't what it
// says. One that was inferred is a guess about the release, and guesses are wrong:
// awslabs/aidlc-workflows publishes an in-toto provenance its own release workflow made,
// which slsa-verifier doesn't trust, and the guess that it was SLSA's had the version
// reported as tampered with. The entries go without it, as they would have if nothing had
// been guessed.
func (c *Controller) complete(ctx context.Context, logger *slog.Logger, input *Input, pkgName, tag string, generated *generate.Generated) (*verify.Filled, error) {
	return withoutFailedGuesses(logger, pkgName, tag, generated, func() (*verify.Filled, error) {
		return c.verifier.Complete(ctx, logger, pkgName, tag, generated.Registry, input.Verify)
	})
}

// withoutFailedGuesses completes the entries, again without a kind of signing that was
// inferred and didn't verify, until what fails, if anything, is something else.
func withoutFailedGuesses(logger *slog.Logger, pkgName, tag string, generated *generate.Generated, complete func() (*verify.Filled, error)) (*verify.Filled, error) {
	for {
		filled, err := complete()
		e, ok := errors.AsType[*sign.UnverifiedError](err)
		if !ok || !generated.Inferred[e.Kind] {
			return filled, err
		}
		logger.Warn("a signature read off the release doesn't verify, so the entries go without it",
			"package", pkgName, "version", tag, "kind", e.Kind, "error", e.Err.Error())
		generate.DropSigning(generated.Registry, e.Kind)
		delete(generated.Inferred, e.Kind)
	}
}

// timeUp says whether the run has used the time it was given.
func timeUp(input *Input) bool {
	return !input.Until.IsZero() && time.Now().After(input.Until)
}

// todo says what this package needs doing, and on which versions. workNone is
// everything the run passes over without asking anything about it.
//
// A package the run was asked for by name has its history walked whatever the state says. It
// is named because somebody wants it looked at, often because versions older than the newest
// a sweep reads are missing: anomalyco/opencode's v1.18.4 to v1.18.22, generated again after
// its definition was fixed, were further down than the sweep reaches the next day. The run's
// limit bounds what is generated, and the caps on pages and on the API's budget what is read.
//
// A package with failures recorded under another ar2 or aqua has its history walked too:
// that is what tries them again (see sameFailuresStale).
func (c *Controller) todo(logger *slog.Logger, candidate *Candidate, inFlight, moved map[string]struct{}, swept map[string]*github.Found, now time.Time, named bool, ar2 string) (work, []string) {
	if c.passedOver(logger, candidate, inFlight, moved) {
		return workNone, nil
	}
	// The prereleases count only for a package that wants them, so a project tagging a
	// release candidate doesn't make every package of it look as though it had
	// something new.
	versions := swept[candidate.Package.RepoOwner+"/"+candidate.Package.RepoName].Pick(candidate.Package.Prerelease)
	if named || needsDeep(candidate.Package, versions, now) || sameFailuresStale(candidate.Package, ar2) {
		return workDeep, versions
	}
	// The newest versions upstream were worked on when the sweep found them, and the
	// history is held and was checked recently enough. Nothing is asked about it.
	logger.Debug("nothing new for the package", "package", candidate.Name)
	return workNone, versions
}

// passedOver says whether the run leaves the package alone whatever there is to do for it.
func (c *Controller) passedOver(logger *slog.Logger, candidate *Candidate, inFlight, moved map[string]struct{}) bool {
	if _, ok := moved[candidate.Name]; ok {
		// Its branch is under another name now, and so is what the state says about
		// it. Generating here would generate under a name nothing holds.
		logger.Debug("the package was moved to another name this run", "package", candidate.Name)
		return true
	}
	if head, ok := c.g2.HeadBranch(candidate.Name); ok {
		if _, inFlight := inFlight[head]; inFlight {
			// A pull request for the package as a whole is still open on its head
			// branch: an add, a tidy, a rename, a regeneration or a removal's. Some of
			// them would cross versions generated now. A package being added isn't on
			// the default branch yet, so a version's pull request would carry the
			// definition too and conflict with it. A removal lists the versions it takes
			// out when it is opened, so a version merged meanwhile would outlive it. A
			// rename changes the name the versions are generated under. The package
			// waits for any of them rather than telling them apart.
			logger.Debug("skipping a package with an open pull request", "package", candidate.Name)
			return true
		}
	}
	return false
}

// candidates is the packages to work through, in the order the state gives them,
// without the ones the registry says to leave alone.
func (c *Controller) candidates(logger *slog.Logger, input *Input, cfg *g2.RegistryConfig) []*Candidate {
	// Dropped before the sweep, so that a repository nobody expects to answer isn't
	// asked about either.
	ordered := fromState(input.State)
	if len(input.Packages) == 0 {
		// A run naming packages reads their definitions whatever the state says, which is
		// how a package that stopped being a template is noticed.
		ordered = withoutTemplates(logger, ordered)
	}
	ordered = ignore(logger, ordered, cfg)
	// Sorted only now that it holds what the order works through. Which packages are
	// fresh depends on the fewest turns of those whose history was walked, and a package
	// left out of the order stops counting turns: one ignored since October held that at
	// 42 while the order was at 475, so no package was fresh, and the packages the
	// registry had just gained waited their lap like the rest.
	sortCandidates(ordered)
	candidates := rejoin(logger, ordered)
	return only(logger, candidates, input.Packages)
}

// only narrows the run to the packages it was asked for, in the order it would have
// reached them.
//
// The order is kept rather than the order they were named in, because what the order
// decides is which package has waited longest, and naming a few doesn't change that
// between them.
//
// A name that isn't among the candidates is said rather than ignored. It is a package
// aqua-registry doesn't have -- 'ar2 add' is what puts one in the order -- or one the
// registry is told to leave alone, and either way nothing would happen for it.
func only(logger *slog.Logger, candidates []*Candidate, pkgNames []string) []*Candidate {
	if len(pkgNames) == 0 {
		return candidates
	}
	asked := make(map[string]struct{}, len(pkgNames))
	for _, pkgName := range pkgNames {
		asked[pkgName] = struct{}{}
	}
	out := make([]*Candidate, 0, len(pkgNames))
	for _, candidate := range candidates {
		if _, ok := asked[candidate.Name]; !ok {
			continue
		}
		delete(asked, candidate.Name)
		out = append(out, candidate)
	}
	for pkgName := range asked {
		logger.Warn("the package isn't one this run could reach",
			"package", pkgName,
			"reason", "aqua-registry doesn't have it, or the registry is told to leave it alone")
	}
	return out
}

// rejoin puts a package that was outside the order back at the end of it.
//
// A run takes the packages with the fewest turns and gives each of them one, so the
// counts of the packages in the order are never more than one apart: a run works
// through the lowest count from the front, and whether it finishes that group or
// stops inside it, what is left is that count and the one above. Anything further
// behind than that wasn't in the order to be counted.
//
// Which happens when a package leaves the registry's ignored list. It is dropped
// before the order is formed, so its count stops while the rest of the registry goes
// on, and left as it was it would be first in every run until it caught up -- the
// thing counting turns exists to stop. A package the registry has just gained is the
// other way in, and joins at the back when it is added.
func rejoin(logger *slog.Logger, candidates []*Candidate) []*Candidate {
	if len(candidates) == 0 {
		return candidates
	}
	back := candidates[len(candidates)-1].Package.Round
	rejoined := false
	for _, candidate := range candidates {
		if back-candidate.Package.Round <= 1 {
			// Sorted by the count, so nothing after this one is further behind.
			break
		}
		logger.Info("a package was out of the order and rejoins at the end of it",
			"package", candidate.Name, "turns", candidate.Package.Round, "turns_of_the_rest", back)
		candidate.Package.Round = back
		rejoined = true
	}
	if rejoined {
		// The counts decide the order, so changing one changes it.
		sortCandidates(candidates)
	}
	return candidates
}

// noRepository is the definition a package the state holds no repository for is generated
// from, and nil when there is none to generate from.
//
// aqua-registry gives such a package as an http or go_install package with no repository, so
// what it was converted from says nowhere to list its versions. This registry's definition can:
// a package on a forge instance -- codeberg.org/mergiraf/mergiraf, gitlab.com/gitlab-org/cli --
// lists them there, and a Go module mirrored to GitHub -- sigsum.org/sigsum-go -- lists them
// in the mirror's tags. Anything else is left as it was, and so is a package served as a
// template, which is marked so that the state can say what it is.
//
// The definition is the one on the default branch, as for every other package: one only in an
// open pull request is used once it merges.
func (c *Controller) noRepository(ctx context.Context, logger *slog.Logger, candidate *Candidate) (*definition, error) {
	pkg := candidate.Package
	cfg, err := c.g2.Config(ctx, candidate.Name)
	if err != nil {
		return nil, fmt.Errorf("get the package definition: %w", err)
	}
	if g2.IsTemplate(cfg) {
		markTemplate(logger, pkg, candidate.Name)
		return nil, nil //nolint:nilnil // nothing to generate, which isn't a failure
	}
	pkg.Template = false
	if cfg == nil || cfg.PackageInfo == nil || g2.IsClaim(cfg) {
		return nil, nil //nolint:nilnil
	}
	if onAnyInstance(cfg) {
		return onInstance(logger, candidate.Name, cfg), nil
	}
	if !takeRepository(logger, candidate, cfg) {
		return nil, nil //nolint:nilnil
	}
	def := &definition{config: cfg, held: true}
	if err := c.checkRepoID(def, pkg.RepoOwner+"/"+pkg.RepoName); err != nil {
		return nil, err
	}
	return def, nil
}

// takeRepository takes the GitHub repository a definition gives into the state, and says
// whether it did.
//
// From then on the repository is the package's as if aqua-registry had given it: the sweep
// reads it from the next run, and so does the check of its id. Like any repository the state
// holds, it isn't changed when the definition is, short of a rename -- which is why every
// version the definition describes has to agree on it before it is taken.
func takeRepository(logger *slog.Logger, candidate *Candidate, cfg *aquag2.Config) bool {
	if cfg.RepoOwner == "" || cfg.RepoName == "" {
		return false
	}
	for _, entry := range resolved(cfg) {
		if entry.RepoOwner != cfg.RepoOwner || entry.RepoName != cfg.RepoName {
			logger.Warn("the definition gives a repository its version_overrides change, so nothing is generated",
				"package", candidate.Name, "repository", cfg.RepoOwner+"/"+cfg.RepoName)
			return false
		}
		if !releaseReadFrom(candidate.Name, entry) {
			logger.Warn("the definition gives a repository the release isn't read from, so nothing is generated",
				"package", candidate.Name, "type", entry.Type, "repository", cfg.RepoOwner+"/"+cfg.RepoName)
			return false
		}
	}
	logger.Info("the state takes the package's repository from its definition",
		"package", candidate.Name, "repository", cfg.RepoOwner+"/"+cfg.RepoName)
	candidate.Package.RepoOwner, candidate.Package.RepoName = cfg.RepoOwner, cfg.RepoName
	return true
}

// resolved is what the definition says for each version it describes: the top level, and each
// of its version_overrides laid over it. Generation reads the one a version resolves to, and
// an override can change the type, the host and the repository, so a question about where the
// package comes from is asked of each of them rather than the top level alone.
func resolved(cfg *aquag2.Config) []*aquaregistry.PackageInfo {
	out := make([]*aquaregistry.PackageInfo, 0, len(cfg.VersionOverrides)+1)
	out = append(out, cfg.PackageInfo)
	for _, vo := range cfg.VersionOverrides {
		out = append(out, cfg.OverrideVersion(vo))
	}
	return out
}

// onAnyInstance says whether any version the definition describes is on a forge instance.
func onAnyInstance(cfg *aquag2.Config) bool {
	return slices.ContainsFunc(resolved(cfg), func(entry *aquaregistry.PackageInfo) bool {
		return aquaregistry.OnInstanceType(entry.Type)
	})
}

// releaseReadFrom says whether generating a version that resolves to entry reads what it
// reads of GitHub from the repository the entry gives.
//
// Two things are read from the repository the package's name begins with, not the
// definition's: a github_release package's release, with the signing and checksum files
// inferred from it, and the artifact attestations of any package whose definition declares
// them, for every environment or for some through its overrides. A package the state holds
// no repository for is rarely named after one --
// _go/sigsum.org/sigsum-go#cmd/... -- so taking the definition's into the state would list
// the versions of one repository and read the releases or the attestations of another: a
// failure every lap, every version left for review, or somebody else's. A version that reads
// neither, such as a go_install one, takes nothing from the name.
func releaseReadFrom(pkgName string, entry *aquaregistry.PackageInfo) bool {
	if entry.Type != aquaregistry.PkgInfoTypeGitHubRelease && !attested(entry) {
		return true
	}
	owner, rest, ok := strings.Cut(pkgName, "/")
	name, _, _ := strings.Cut(rest, "/")
	return ok && owner == entry.RepoOwner && name == entry.RepoName
}

// attested says whether any environment of a version that resolves to entry declares artifact
// attestations: the entry itself, or one of its per-environment overrides, which the entry
// generated for that environment carries.
func attested(entry *aquaregistry.PackageInfo) bool {
	return entry.GitHubArtifactAttestations.GetEnabled() ||
		slices.ContainsFunc(entry.Overrides, func(o *aquaregistry.Override) bool {
			return o.GitHubArtifactAttestations.GetEnabled()
		})
}

// onInstance is the definition of a package without a repository in the state that this
// registry puts on a forge instance, and nil when it says no one instance to read.
//
// The state keeps no repository for it. What it holds is a GitHub repository: the sweep, the
// star counts and the repository ids would all read the instance's owner and name from
// GitHub. Its versions are read on its turn instead, from the definition, and the turn comes
// once a lap.
//
// Every version has to be on the same instance and project. The walk lists the top level's,
// so a version_override putting some versions elsewhere -- or on GitHub -- would have them
// generated from a place the list didn't come from.
func onInstance(logger *slog.Logger, pkgName string, cfg *aquag2.Config) *definition {
	top := cfg.PackageInfo
	for _, entry := range resolved(cfg) {
		if !generate.OnInstance(entry) {
			// Only gitlab_release has a host to fall back on. The owner and the name are
			// the instance's, so taking them for a GitHub repository would read somebody
			// else's.
			logger.Warn("the definition doesn't put every version on a forge instance with a host, so nothing is generated",
				"package", pkgName, "type", entry.Type)
			return nil
		}
		if entry.Type != top.Type || entry.GetHost() != top.GetHost() ||
			entry.RepoOwner != top.RepoOwner || entry.RepoName != top.RepoName {
			logger.Warn("the definition's version_overrides put versions on another instance or project, so nothing is generated",
				"package", pkgName)
			return nil
		}
	}
	return &definition{config: cfg, held: true}
}

// definitionToGenerate is the definition the package's versions are generated from, or nil
// when there is nothing to generate: the registry serves the package as a template.
func (c *Controller) definitionToGenerate(ctx context.Context, logger *slog.Logger, input *Input, candidate *Candidate) (*definition, error) {
	pkg := candidate.Package
	def, err := c.resolveDefinition(ctx, logger, input, candidate.Name)
	if err != nil {
		return nil, err
	}
	if def.held && g2.IsTemplate(def.config) {
		markTemplate(logger, pkg, candidate.Name)
		return nil, nil //nolint:nilnil // nothing to generate, which isn't a failure
	}
	pkg.Template = false
	if err := c.checkRepoID(def, pkg.RepoOwner+"/"+pkg.RepoName); err != nil {
		return nil, err
	}
	return def, nil
}

// markTemplate records that the package is served as a template, which leaves it out of
// every later run.
func markTemplate(logger *slog.Logger, pkg *state.Package, pkgName string) {
	logger.Info("the package is served as a template; nothing to generate", "package", pkgName)
	pkg.Template = true
}

// withoutTemplates leaves out the packages a run found served as templates: there is no
// version of theirs to generate, so a sweep listing their releases would be a request
// for nothing. A run naming a package doesn't leave it out, and reading its definition
// takes the mark off when the definition no longer declares a template.
func withoutTemplates(logger *slog.Logger, candidates []*Candidate) []*Candidate {
	out := make([]*Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.Package != nil && candidate.Package.Template {
			logger.Debug("the package is served as a template", "package", candidate.Name)
			continue
		}
		out = append(out, candidate)
	}
	return out
}

// ignore drops the packages the registry says to leave alone.
//
// They are dropped before anything asks GitHub about them: a package is usually on
// this list because its repository isn't there any more, and the sweep would spend a
// request finding that out every half hour.
func ignore(logger *slog.Logger, candidates []*Candidate, cfg *g2.RegistryConfig) []*Candidate {
	if cfg == nil || len(cfg.IgnoredPackages) == 0 {
		return candidates
	}
	out := make([]*Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		if cfg.Ignores(candidate.Name) {
			logger.Debug("the registry says to leave this package alone", "package", candidate.Name)
			continue
		}
		out = append(out, candidate)
	}
	return out
}

// report writes what the run left out, what it moved, and how far the registry has got.
//
// Failing to say any of it isn't worth failing the run over: the versions are still in
// the log, and the run generated whatever else it could.
func (c *Controller) report(logger *slog.Logger, s *state.State) {
	if c.summary == nil {
		return
	}
	if s != nil {
		// After the run rather than before it, so the turns include the ones it took.
		if err := c.summary.Progress(s.Progress()); err != nil {
			slogerr.WithError(logger, err).Warn("write the summary of how far the registry has got")
		}
	}
	if err := c.summary.Problems(c.problems); err != nil {
		slogerr.WithError(logger, err).Warn("write the summary of what wasn't published")
	}
	if err := c.summary.Renames(c.renamed); err != nil {
		slogerr.WithError(logger, err).Warn("write the summary of what was renamed")
	}
}

// runPackage generates the missing versions of one package, newest first, up to
// budget. It returns how many were generated and how many were attempted.
//
// swept is what the sweep saw of the package, and sweptFull whether that was as many as it
// reads. A turn for what the sweep found generates from those; a walk reads the history.
func (c *Controller) runPackage(ctx context.Context, logger *slog.Logger, input *Input, candidate *Candidate, budget int, todo work, swept []string, sweptFull bool, breadth *g2.Breadth, inFlight map[string]struct{}) (int, int, error) {
	pkg := candidate.Package
	def, err := c.turnDefinition(ctx, logger, input, candidate)
	if def == nil || err != nil {
		return 0, 0, err
	}

	existing, held, err := c.holdings(ctx, logger, def, candidate, input.AR2Version, inFlight)
	if err != nil {
		return 0, 0, err
	}

	share, ok := c.shareOf(logger, def, candidate.Name, turnShare(budget, existing, breadth, len(input.Packages) > 0), inFlight)
	if !ok {
		if todo == workSweep {
			// What the sweep found waits for the first pull request, and is left to
			// the walk that follows it: unrecorded, the package was taken first in
			// every run until it merged, for nothing.
			foundFailed(pkg, swept)
		}
		return 0, 0, nil
	}

	sweptVersions, versions, end, err := c.turnVersions(ctx, logger, input, candidate, def, todo, swept, sweptFull, share, held)
	if err != nil {
		return 0, 0, err
	}

	generated, stopped, attempted, failed := c.generateVersions(ctx, logger, input, def, candidate, versions,
		held.of(versions), share)
	c.reportStopped(ctx, logger, input, candidate.Name, stopped)
	if len(generated) > 0 {
		if err := c.publish(ctx, logger, input, def, candidate.Name, generated, versions, existing, inFlight); err != nil {
			return 0, attempted, err
		}
	}
	// What the registry holds is the only thing that says a package is done with, and
	// what this turn opened pull requests for is on its way there.
	for _, v := range generated {
		held.add(v.Version)
	}
	t := &turn{todo: todo, swept: swept, sweptVersions: sweptVersions, versions: versions, end: end}
	t.record(pkg, held, failed)
	return len(generated), attempted, nil
}

// turnDefinition reads the definition a package's turn generates with, and nil for a
// package that has nothing to generate.
func (c *Controller) turnDefinition(ctx context.Context, logger *slog.Logger, input *Input, candidate *Candidate) (*definition, error) {
	pkg := candidate.Package
	// The definition is read once for the package rather than once per version: it
	// is the same file for all of them, and it decides how they are generated. A
	// package whose branch has none is converted here, before anything is generated
	// from it.
	var def *definition
	var err error
	if pkg.RepoOwner == "" || pkg.RepoName == "" {
		// Nothing aqua-registry says lists its versions, so only this registry's
		// definition can.
		def, err = c.noRepository(ctx, logger, candidate)
	} else {
		def, err = c.definitionToGenerate(ctx, logger, input, candidate)
	}
	if def == nil || err != nil {
		return nil, err
	}
	// Remembered for the sweep, which picks the versions before any definition is read.
	pkg.Prerelease = def.prerelease()
	noteDefinition(pkg, def)
	return def, nil
}

// turn is what a package's turn read, which is what is recorded at its end.
type turn struct {
	todo          work
	swept         []string
	sweptVersions []string
	versions      []string
	end           bool
}

func (t *turn) record(pkg *state.Package, held *holdings, failed map[string]struct{}) {
	record(pkg, t.swept, t.sweptVersions, t.versions, held.has, t.todo, t.end, time.Now())
	if t.todo == workSweep {
		recordFound(pkg, t.swept, t.sweptVersions, held.has, failed)
		return
	}
	// Here, with the walk that had them in front of it, rather than at the start of the
	// turn: a turn that ended before generating anything -- the definition unreadable, its
	// first pull request still open -- tried none of them, and a package holding the rest
	// would then be passed over until its weekly look.
	retriedSameFailures(pkg, held.ar2, t.versions, t.end, held.settledOtherwise)
}

// publish takes what a package's turn generated to pull requests, or to files when the run
// opens none, once each version has been compared with the one before it.
func (c *Controller) publish(ctx context.Context, logger *slog.Logger, input *Input, def *definition, pkgName string, generated []*version, versions []string, existing, inFlight map[string]struct{}) error {
	// A run writing files has nothing to come back to, so it waits for nothing.
	c.reviewLostSigning(ctx, logger, pkgName, generated, versions, existing, !input.SkipPR)
	if input.SkipPR {
		return writeAll(input.OutputDir, pkgName, generated)
	}
	noteWaiting(input.State, pkgName, generated)
	return c.openPullRequests(ctx, logger, def, pkgName, generated, existing, inFlight)
}

// openPullRequests takes what a package's turn generated to the pull requests it belongs in.
//
// Each version that can be offered gets a pull request of its own, and the ones whose entry
// names a file the archive doesn't hold go together to one waiting for a definition. None
// waits for another, which is the point of telling them apart.
func (c *Controller) openPullRequests(ctx context.Context, logger *slog.Logger, def *definition, pkgName string, generated []*version, existing map[string]struct{}, inFlight map[string]struct{}) error {
	sound, unresolved := partition(generated)
	if err := c.openUnresolved(ctx, logger, def, pkgName, unresolved, inFlight); err != nil {
		return err
	}
	// After the pull requests, so that what the issue says is in the registry is on its
	// way there rather than only generated.
	defer c.reportExcluded(ctx, logger, pkgName, sound)
	toReview := make([]*version, 0, len(sound))
	for _, v := range sound {
		replaces := replacesPublished([]*version{v}, existing)
		if def.held && v.NeedsReview && !replaces {
			toReview = append(toReview, v)
			continue
		}
		if err := c.openPullRequest(ctx, logger, def, pkgName, v, replaces); err != nil {
			return err
		}
	}
	return c.openReview(ctx, logger, def, pkgName, toReview, inFlight)
}

// replacesPublished says whether any of the versions is one the registry already serves.
//
// A run generates only the versions the registry is missing, so this is never true unless
// something has gone wrong. A pull request it is true of would replace a published file, so
// it is marked and left for a person to merge rather than set to merge itself.
func replacesPublished(versions []*version, existing map[string]struct{}) bool {
	for _, v := range versions {
		if _, ok := existing[v.Version]; ok {
			return true
		}
	}
	return false
}

// reviewLostSigning leaves for review any version that can be verified with less
// than the one before it.
//
// The asset names and the checksums of a release an attacker published look no
// different from any other; what is missing is the signature. Nothing else in the
// generated file would say so.
//
// Each version is compared with the one before it: see before. A package the registry
// holds nothing of yet has its oldest version in this run stand in for the ones before
// the rest.
//
// record says whether a new release's environments whose assets aren't there yet are waited
// for rather than left for review: see compare. The versions are compared oldest first, so
// that one compared with another of this run sees what that one waits for.
func (c *Controller) reviewLostSigning(ctx context.Context, logger *slog.Logger, pkgName string, generated []*version, versions []string, existing map[string]struct{}, record bool) {
	if len(existing) == 0 {
		checkSigning(logger, pkgName, generated, nil)
		return
	}
	now := time.Now()
	byTag := make(map[string]*version, len(generated))
	for _, v := range generated {
		byTag[v.Version] = v
	}
	held := map[string]*comparison{}
	for _, v := range slices.Backward(generated) {
		tag := before(v.Version, versions, existing, byTag)
		if tag == "" {
			// The oldest of what is generated, older than anything the registry holds:
			// there is nothing it came after.
			continue
		}
		waits := record && newRelease(v, versions, existing, now)
		if g, ok := byTag[tag]; ok {
			compareAgainst(logger, pkgName, v, &comparison{
				tag: tag, reg: g.Registry, waiting: g.Waiting, record: waits, now: now, pkgName: pkgName,
			})
			continue
		}
		cmp, ok := held[tag]
		if !ok {
			r, readable := c.heldComparison(ctx, logger, pkgName, tag, now)
			if !readable {
				v.NeedsReview = true
				continue
			}
			cmp = r
			held[tag] = cmp
		}
		withRecord := *cmp
		withRecord.record = waits
		compareAgainst(logger, pkgName, v, &withRecord)
	}
}

// share is how much of a run one package may take.
type share struct {
	// attempts is how many versions may be tried.
	attempts int
	// versions ends the turn early once that many have been generated, or is zero
	// when the package is past the breadth and takes what it can get.
	versions int
}

// spent says whether the turn is over: as many versions tried as it may, or as many
// generated as it was for. The rest of the package's history is the next turn's.
func (s *share) spent(attempted, generated int) bool {
	return attempted >= s.attempts || s.versions > 0 && generated >= s.versions
}

// turnShare is how much of the run's remaining budget one package may take.
//
// A package the run was asked for by name takes all of it. The breadth is how the order
// shares a run out among every package, and a run that names packages shares it among
// those alone: the run's limit is what bounds it. With the breadth, tofuutils/tenv named
// with a limit of 150 got ten versions, and the hundred-odd older ones it was named for
// would have taken a dozen runs.
func turnShare(budget int, existing map[string]struct{}, breadth *g2.Breadth, named bool) *share {
	if named {
		return &share{attempts: budget}
	}
	return limitBudget(budget, existing, breadth)
}

// limitBudget limits how much of the run's remaining budget one package may take.
//
// A package that the registry holds few enough versions of gets enough of a turn to
// reach the breadth, so the run moves on instead of finishing this one. A package
// already past it gets the breadth's step: as many more each lap, so that the history
// of every package deepens together instead of the first ones taking the whole run.
//
// The two bounds are separate because the versions likeliest to fail are the newest,
// which are the ones a turn starts from: a release with no assets, or one whose
// signature can't be verified yet, produces nothing. Counting only the tries leaves a
// package short of the breadth every turn and taking one every lap forever; counting
// only what worked would let a package whose every version fails spend the whole run.
//
// A registry that asks for no attempts of its own gets as many as it wants and no
// more, which is one try per version per lap.
func limitBudget(budget int, existing map[string]struct{}, breadth *g2.Breadth) *share {
	want := breadth.GetVersions() - len(existing)
	if want <= 0 {
		want = breadth.GetStep()
	}
	attempts := want
	if a := breadth.GetAttempts(); a > 0 {
		attempts = a
	}
	return &share{
		attempts: min(budget, attempts),
		versions: want,
	}
}

// shareOf is the share of the run the package gets, and false when it gets none this time.
//
// A package the registry doesn't hold yet is taken over by one version's pull request, which
// carries its definition. Another would carry it too, and they would conflict on it, so while
// that one is open the package waits.
func (c *Controller) shareOf(logger *slog.Logger, def *definition, pkgName string, s *share, inFlight map[string]struct{}) (*share, bool) {
	if def.held {
		return s, true
	}
	if c.hasVersionInFlight(pkgName, inFlight) {
		logger.Info("the package's first pull request is open, so its other versions wait", "package", pkgName)
		return nil, false
	}
	return takeOver(s), true
}

// takeOver is the share of a package the registry doesn't hold yet: one version, whose pull
// request brings the definition. The rest are generated once it has merged, each with a pull
// request of its own that the definition already on the default branch serves.
func takeOver(s *share) *share {
	return &share{attempts: s.attempts, versions: 1}
}

// hasVersionInFlight says whether any of the package's versions has a pull request open,
// its own or the one of the versions waiting for a definition. Either carries the definition
// of a package the registry doesn't hold yet.
func (c *Controller) hasVersionInFlight(pkgName string, inFlight map[string]struct{}) bool {
	if _, ok := c.waiting(pkgName, inFlight); ok {
		return true
	}
	for branch := range inFlight {
		if c.g2.IsVersionHeadBranch(pkgName, branch) {
			return true
		}
	}
	return false
}

// holdings is what a turn passes over: the versions the registry holds or never will
// (see settled), and the ones in an open pull request -- a version's own, the one left for
// review, or the one waiting for a definition. A version waiting on its pull request is
// generated again only when that pull request is closed, so it counts as held for whether
// a package is caught up too: nothing else comes back to look once it merges.
type holdings struct {
	logger   *slog.Logger
	def      *definition
	pkg      *state.Package
	pkgName  string
	versions map[string]struct{}
	branch   func(pkgName, version string) (string, bool)
	inFlight map[string]struct{}
	// ar2 is the ar2 that is running, which a recorded failure is held to.
	ar2 string
	// existing is what the registry holds, without the pull requests.
	existing map[string]struct{}
}

// holdings reads what the package's turn passes over. It also returns what the registry
// holds, which is what a turn's share and its pull request are worked out from.
func (c *Controller) holdings(ctx context.Context, logger *slog.Logger, def *definition, candidate *Candidate, ar2 string, inFlight map[string]struct{}) (map[string]struct{}, *holdings, error) {
	existing, decided, err := c.known(ctx, logger, candidate.Name, inFlight)
	if err != nil {
		return nil, nil, err
	}
	waitingVersions, err := c.waitingVersions(ctx, logger, candidate.Name, inFlight)
	if err != nil {
		return nil, nil, err
	}
	held := newHoldings(logger, def, candidate, union(decided, waitingVersions), c.g2.VersionHeadBranch, inFlight)
	held.ar2 = ar2
	held.existing = existing
	return existing, held, nil
}

func newHoldings(logger *slog.Logger, def *definition, candidate *Candidate, versions map[string]struct{}, branch func(pkgName, version string) (string, bool), inFlight map[string]struct{}) *holdings {
	return &holdings{
		logger:   logger,
		def:      def,
		pkg:      candidate.Package,
		pkgName:  candidate.Name,
		versions: versions,
		branch:   branch,
		inFlight: inFlight,
	}
}

// settledOtherwise says whether the version is passed over for a reason that isn't a
// recorded failure and won't go away by itself: the registry holds it, or the definition or
// the state says it never will. A version in an open pull request isn't one, since the pull
// request may be closed.
func (h *holdings) settledOtherwise(v string) bool {
	if _, ok := h.existing[v]; ok {
		return true
	}
	return settledOtherwise(h.logger, h.def, h.pkg, v)
}

// has says whether the version is passed over.
func (h *holdings) has(v string) bool {
	if _, ok := h.versions[v]; ok {
		return true
	}
	if settledVersion(h.logger, h.def, h.pkg, h.ar2, v) {
		return true
	}
	if branch, ok := h.branch(h.pkgName, v); ok {
		if _, ok := h.inFlight[branch]; ok {
			return true
		}
	}
	return false
}

// add counts a version as held: one the turn has opened a pull request for.
func (h *holdings) add(v string) {
	h.versions[v] = struct{}{}
}

// of is the versions among these that are passed over, which is what generating skips.
func (h *holdings) of(versions []string) map[string]struct{} {
	out := make(map[string]struct{}, len(versions))
	for _, v := range versions {
		if h.has(v) {
			out[v] = struct{}{}
		}
	}
	return out
}

// waitingVersions is the versions in the package's open pull request of those waiting for
// a definition. Generated again, they would be thrown away -- the pull request is already
// open -- having cost the turn an attempt each, and a walk on every turn would never get
// past them.
func (c *Controller) waitingVersions(ctx context.Context, logger *slog.Logger, pkgName string, inFlight map[string]struct{}) (map[string]struct{}, error) {
	branch, ok := c.waiting(pkgName, inFlight)
	if !ok {
		return map[string]struct{}{}, nil
	}
	versions, err := c.g2.VersionsOnRef(ctx, logger, branch, pkgName)
	if err != nil {
		return nil, fmt.Errorf("list the versions waiting for a definition: %w", err)
	}
	return versions, nil
}

// tooSlow says whether the version's download took too long, and puts the package back
// when it did. The server is slow enough that the next version would be too, so the
// package's turn ends there and it waits before its next one.
func (c *Controller) tooSlow(logger *slog.Logger, candidate *Candidate, tag string, err error) bool {
	if !verify.Slow(err) {
		return false
	}
	putBack(candidate.Package)
	logger.Warn("a download took too long, so the package waits before it is tried again",
		"package", candidate.Name, "version", tag, "laps", candidate.Package.PutBack, "error", err.Error())
	c.problems = append(c.problems, &summary.Problem{Package: candidate.Name, Version: tag, Reason: err.Error()})
	return true
}

// endsTurn says whether the error ends the package's turn: a download that took too long,
// or assets that tie in every environment. Either way the next version would fail the same.
func (c *Controller) endsTurn(logger *slog.Logger, def *definition, candidate *Candidate, tag string, err error, out *stopped) bool {
	if c.tooSlow(logger, candidate, tag, err) {
		return true
	}
	if v := c.tie(logger, def, candidate, tag, err); v != nil {
		out.tied = append(out.tied, v)
		return true
	}
	return false
}

// tie records a version whose assets tie in every environment, and returns it as the
// environments left out, for the issue that says so. It returns nil for any other error.
//
// The version is passed over until the definition changes, and the package's turn ends
// here: its other versions are named the same way and would tie too, and each try would
// have cost the turn one. peripheryapp/periphery and smallstep/cli spent five of a run's
// twenty on that every run.
func (c *Controller) tie(logger *slog.Logger, def *definition, candidate *Candidate, tag string, err error) *version {
	e, ok := errors.AsType[*generate.TieError](err)
	if !ok {
		return nil
	}
	tied(candidate.Package, def, tag)
	logger.Warn("the release's assets tie in every environment, so the version waits for a filter in the definition",
		"package", candidate.Name, "version", tag, "error", err.Error())
	c.problems = append(c.problems, &summary.Problem{Package: candidate.Name, Version: tag, Reason: err.Error()})
	where := &generate.Registry{Assets: []*generate.Asset{tiedSource(def, candidate.Package)}}
	return &version{Version: tag, Excluded: excludedOf(e.Left, where)}
}

// tiedSource is where the release of a version whose assets tie is, for the record of what it
// leaves out: the instance the definition puts the package on, or else the GitHub repository
// the state holds. A package on an instance has no repository in the state, and recorded as
// GitHub's it would point at nothing, or at somebody else's repository of the same name.
func tiedSource(def *definition, pkg *state.Package) *generate.Asset {
	if info := instanceOf(def, nil); info != nil {
		return &generate.Asset{
			Type:      info.Type,
			RepoOwner: info.RepoOwner,
			RepoName:  info.RepoName,
			Host:      info.GetHost(),
		}
	}
	return &generate.Asset{
		Type:      aquaregistry.PkgInfoTypeGitHubRelease,
		RepoOwner: pkg.RepoOwner,
		RepoName:  pkg.RepoName,
	}
}

// reportStopped says, as issues, what stopped the versions of a package's turn.
func (c *Controller) reportStopped(ctx context.Context, logger *slog.Logger, input *Input, pkgName string, stopped *stopped) {
	c.reportTampered(ctx, logger, input, pkgName, stopped.tampered)
	c.reportKeepsFailing(ctx, logger, input, pkgName, stopped.keepsFailing)
	if !input.SkipPR {
		c.reportExcluded(ctx, logger, pkgName, stopped.tied)
	}
}

// stopped is the versions a package's turn couldn't generate that are reported as an issue
// rather than only logged.
type stopped struct {
	// tampered are the ones a check of the release's integrity stopped.
	tampered []*tamperedVersion
	// keepsFailing are the ones that have now failed failuresBeforeIssue runs in a row for a
	// reason that should pass on another try.
	keepsFailing []*tamperedVersion
	// tied are the ones whose assets nothing told apart in any environment.
	tied []*version
}

// noteFailed counts a version whose attempt failed.
func noteFailed(failed map[string]struct{}, tag string, err error) {
	if err != nil {
		failed[tag] = struct{}{}
	}
}

// turnVersions is the versions a turn works on: what the sweep found that are versions of
// the package, and either those or what a walk of the history read. It also says whether
// the walk read to the end.
func (c *Controller) turnVersions(ctx context.Context, logger *slog.Logger, input *Input, candidate *Candidate, def *definition, todo work, swept []string, sweptFull bool, share *share, held *holdings) ([]string, []string, bool, error) {
	base := input.PkgInfos[candidate.Name]
	var sweptVersions []string
	if swept != nil {
		var err error
		sweptVersions, err = filterVersions(logger, swept, versionRules(base, def))
		if err != nil {
			return nil, nil, false, err
		}
	}
	if todo == workDeep {
		h, err := c.walkHistory(ctx, logger, candidate.Package, base, def, share.attempts, held.has)
		if err != nil {
			return nil, nil, false, err
		}
		return sweptVersions, h.versions, h.end, nil
	}
	if burst(sweptFull, sweptVersions, held.has) {
		logger.Info("the sweep found only versions the registry doesn't hold, so more may be further down",
			"package", candidate.Name)
		candidate.Package.HistoryHeld = false
	}
	return sweptVersions, sweptVersions, false, nil
}

// generateVersions generates the versions the repository is missing, newest first,
// within the share of the run the package has. It also returns the versions it couldn't that
// are reported as an issue rather than only logged, and records in the package's state how
// each attempt went, which is what tells a version that keeps failing from a bad minute.
//
// The last result is the versions that were tried and failed, which a turn for what the
// sweep found tells apart from the ones it didn't get to: see recordFound.
func (c *Controller) generateVersions(ctx context.Context, logger *slog.Logger, input *Input, def *definition, candidate *Candidate, versions []string, existing map[string]struct{}, budget *share) ([]*version, *stopped, int, map[string]struct{}) {
	pkgName := candidate.Name
	generated := make([]*version, 0, budget.attempts)
	out := &stopped{}
	attempted := 0
	failed := map[string]struct{}{}
	settle := settleFor(input)
	for _, tag := range versions {
		if budget.spent(attempted, len(generated)) || timeUp(input) {
			return generated, out, attempted, failed
		}
		if _, ok := existing[tag]; ok {
			continue
		}
		v, err := c.generate(ctx, logger, input, def, pkgName, tag, settle)
		if passOver(logger, candidate, tag, err) {
			continue
		}
		attempted++
		if countFailure(candidate.Package, tag, err) {
			out.keepsFailing = append(out.keepsFailing, &tamperedVersion{version: tag, reason: err.Error()})
		}
		noteFailed(failed, tag, err)
		if c.endsTurn(logger, def, candidate, tag, err, out) {
			return generated, out, attempted, failed
		}
		if err != nil {
			// A single version failing is normal: a release can have no assets at
			// all, a server can have a bad minute, and a signature that can't be
			// verified stops the version rather than being dropped from it. The next
			// run sees the version still missing and tries again.
			logger.Warn("failed to generate registry.json",
				"package", pkgName, "version", tag, "error", err.Error())
			c.problems = append(c.problems, &summary.Problem{
				Package: pkgName, Version: tag, Reason: err.Error(),
			})
			if verify.Tampered(err) {
				out.tampered = append(out.tampered, &tamperedVersion{version: tag, reason: err.Error()})
			}
			c.noteSameFailure(logger, input, def, candidate, tag, settle, err)
			continue
		}
		candidate.Package.PutBack = 0
		delete(candidate.Package.Ties, tag)
		forgetSameFailure(candidate.Package, tag)
		generated = append(generated, v)
	}
	return generated, out, attempted, failed
}

// noteSameFailure records a version whose attempt failed the way it fails every time, so that
// it is passed over until the definition, aqua or ar2 changes (see sameFailureReason).
//
// A run that doesn't wait for a release's assets to settle -- settle is zero for one naming
// its packages -- records only what doesn't read the release: one read halfway through its
// upload, with checksums.txt up and the builds not yet, has no asset for any environment
// for the next few minutes and not after.
func (c *Controller) noteSameFailure(logger *slog.Logger, input *Input, def *definition, candidate *Candidate, tag string, settle time.Duration, err error) {
	reason, ok := sameFailureReason(err)
	if !ok || settle <= 0 && readsRelease(reason) {
		return
	}
	recordSameFailure(candidate.Package, def, input.AR2Version, tag, reason)
	logger.Info("the version fails the same way under this definition, aqua and ar2, so it is passed over until one of them changes",
		"package", candidate.Name, "version", tag, "reason", reason)
}

// passOver says whether the version's error is one that isn't an attempt: a release with
// nothing to generate, which is passed over from now on, or one whose assets are still
// changing, which waits for a later turn. Neither is a failure.
func passOver(logger *slog.Logger, candidate *Candidate, tag string, err error) bool {
	if emptyRelease(candidate.Package, tag, err, time.Now()) {
		logger.Info("the release has no assets, so the version is passed over from now on",
			"package", candidate.Name, "version", tag)
		return true
	}
	if e, ok := errors.AsType[*generate.EmptyReleaseError](err); ok && !e.PublishedAt.IsZero() {
		// Published before its assets were uploaded, which is how many projects release:
		// the version is still missing on a later turn, which generates it once they are
		// there. Counted as an attempt, a release found in the minutes between took a try,
		// and a turn for what the sweep found took it for a failure and left the release
		// for the next lap.
		logger.Info("the release has no assets yet, so the version waits for a later turn",
			"package", candidate.Name, "version", tag, "published_at", e.PublishedAt)
		return true
	}
	if e, ok := errors.AsType[*generate.UnsettledReleaseError](err); ok {
		// The version is still missing on the next turn, which generates it.
		logger.Info("the release's assets changed recently, so the version waits for a later turn",
			"package", candidate.Name, "version", tag, "last_upload", e.LastUpload)
		return true
	}
	return false
}

// repos is what a package's releases are read from: the instance's client when the
// definition says the package is on one, and nil otherwise, which the generator reads as
// GitHub.
func (c *Controller) repos(def *definition, base *aquaregistry.PackageInfo) genrgst.RepositoriesService {
	info := instanceOf(def, base)
	if info == nil {
		return nil
	}
	return forge.For(c.httpClient, info.Type, info.GetHost())
}

// releaseSettles is how long a release's assets have to stay as they are before a run of
// the order generates it. See generate.Input.Settle.
const releaseSettles = time.Hour

// settleFor is how long the run waits for a release's assets to settle: releaseSettles for
// a run of the order, and nothing for one that names its packages, since a person naming a
// package wants it generated now and can see what the release holds.
func settleFor(input *Input) time.Duration {
	if len(input.Packages) > 0 {
		return 0
	}
	return releaseSettles
}

// generate builds registry.json for one package version and completes it. settle is how
// long the release's assets have to have stayed as they are; zero doesn't wait.
func (c *Controller) generate(ctx context.Context, logger *slog.Logger, input *Input, def *definition, pkgName, tag string, settle time.Duration) (*version, error) {
	generated, err := c.generator.Generate(ctx, logger, &generate.Input{
		PkgName: pkgName,
		Version: tag,
		Base:    input.PkgInfos[pkgName],
		Config:  def.config,
		Repos:   c.repos(def, input.PkgInfos[pkgName]),
		Settle:  settle,
	})
	if err != nil {
		return nil, fmt.Errorf("generate registry.json: %w", err)
	}
	reg, left := generated.Registry, generated.Left
	// Before anything is checked or recorded on an entry: what is recorded is about this
	// version, and the objects came from the definition every version shares.
	generate.OwnSigning(reg)
	// Before the entries are completed, which is where a 32-bit ARM build is given the amd64
	// one through emulation too.
	selected := selectedEmulation(generated)
	filled, err := c.complete(ctx, logger, input, pkgName, tag, generated)
	if err != nil {
		return nil, fmt.Errorf("complete registry.json: %w", err)
	}
	// After Fill too, because what is held to the checksum file is the digest Fill made
	// sure every entry has.
	if input.Verify {
		if err := c.verifier.CheckChecksumFiles(ctx, logger, pkgName, tag, reg, generated.ChecksumFiles); err != nil {
			return nil, err //nolint:wrapcheck // it names the checksum file and why
		}
	}
	// After Fill, because an attestation is held against the artifact's digest and
	// Fill is what makes sure every asset has one.
	dropped, err := c.attester.Check(ctx, logger, pkgName, reg)
	if err != nil {
		return nil, fmt.Errorf("check the attestations: %w", err)
	}
	// Whatever the definition wrote as a template is filled in here: the file
	// describes one version of one environment and shouldn't leave anything to be
	// worked out at install time.
	for _, asset := range reg.Assets {
		sign.Render(asset, tag)
		sign.Structure(asset, tag)
	}
	generate.StampRepoID(reg, def.config)
	v := &version{
		Version:          tag,
		Registry:         reg,
		NeedsReview:      filled.NeedsReview || dropped,
		Excluded:         append(excludedOf(left, reg), filled.Excluded...),
		unlisted:         generated.Unlisted,
		fromRelease:      generated.FromRelease,
		selectedEmulated: selected,
	}
	if filled.Offered == 0 {
		if err := publishedNothing(filled); err != nil {
			return nil, err
		}
		// Nothing to publish: what the file would say is that the registry holds this
		// version for nowhere. Such a version goes to the pull request of the ones
		// waiting for a definition, carrying what was generated for it.
		v.NeedsReview = true
		v.Unresolved = filled.Unresolved
	}
	return v, nil
}

// excludedOf is the environments the generator left out, as the entries the issue about them
// carries. Nothing was picked for them, so the entry says only the environment and where the
// package comes from; there is no asset for 'ar2 test' to try.
func excludedOf(left []*generate.Left, reg *generate.Registry) []*verify.Excluded {
	out := make([]*verify.Excluded, 0, len(left))
	for _, l := range left {
		asset := &generate.Asset{OS: l.OS, Arch: l.Arch}
		if l.Libc != "" {
			asset.Variants = map[string]string{"libc": l.Libc}
		}
		if len(reg.Assets) != 0 {
			a := reg.Assets[0]
			asset.Type, asset.RepoOwner, asset.RepoName, asset.Host = a.Type, a.RepoOwner, a.RepoName, a.Host
		}
		// An environment the release has no asset for is one it may upload later; one whose
		// assets tie has them, and waiting tells nothing apart.
		out = append(out, &verify.Excluded{Asset: asset, Reason: l.Reason, Absent: l.Absent, Unavailable: l.Absent})
	}
	return out
}

// errPublishedNothing is a version whose release has nothing for any environment.
var errPublishedNothing = errors.New("the release publishes nothing for any environment")

// publishedNothing says, for a version that offers no environment, whether that is because
// the release has nothing to offer rather than because the definition can't be read
// against what it has.
//
// Such a version is a release without its assets -- container-diff v0.19.0 was tagged and
// never uploaded -- and no definition makes it installable. Going to a pull request, it
// carried every entry without a checksum and failed every check; it is a failure to generate
// instead, the way a release with no assets at all is, so the next run looks again in case
// they are uploaded later. A version whose archive lacks a file the definition names is
// different: a definition fixes that, and it still goes to the pull request waiting for one.
func publishedNothing(filled *verify.Filled) error {
	if len(filled.Unresolved) > 0 || len(filled.Excluded) == 0 {
		return nil
	}
	return errPublishedNothing
}

// writeAll writes the generated files out instead of opening a pull request.
func writeAll(dir, pkgName string, versions []*version) error {
	for _, v := range versions {
		if err := write(dir, pkgName, v.Version, v.Registry); err != nil {
			return err
		}
	}
	return nil
}

// write stores registry.json at the path it has in the package's directory.
func write(dir, pkgName, version string, reg *generate.Registry) error {
	// The layout mirrors aqua-registry-g2: the package's directory holds
	// versions/<version>/registry-1.json, and the package name is a directory here so
	// that one run's output holds more than one package.
	path := filepath.Join(dir, filepath.Join(strings.Split(pkgName, "/")...), filepath.FromSlash(aquag2.Path(version)))
	if err := os.MkdirAll(filepath.Dir(path), dirPerm); err != nil {
		return fmt.Errorf("create a directory for registry.json: %w", err)
	}
	b, err := generate.Marshal(reg)
	if err != nil {
		return err //nolint:wrapcheck // the error says what it couldn't marshal
	}
	if err := os.WriteFile(path, b, filePerm); err != nil { //nolint:gosec // registry.json is public data meant to be read; --output (os.Create) writes it no less readable
		return fmt.Errorf("write registry.json: %w", err)
	}
	return nil
}

const dirPerm = 0o750

// filePerm is the mode registry.json is written with.
const filePerm = 0o644

// partition splits the versions into the ones that can merge and the ones that have to wait
// for a definition.
func partition(versions []*version) (sound, unresolved []*version) {
	for _, v := range versions {
		if len(v.Unresolved) > 0 {
			unresolved = append(unresolved, v)
			continue
		}
		sound = append(sound, v)
	}
	return sound, unresolved
}

// autoMerger is what turns auto-merge on: the one it was told, or the reading client, which
// is what a run with no app token has.
func (c *Controller) autoMerger() AutoMerger {
	if c.autoMerge != nil {
		return c.autoMerge
	}
	return c.graphql
}
