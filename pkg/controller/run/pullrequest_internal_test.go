package run

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/github"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/google/go-cmp/cmp"
	gogithub "github.com/google/go-github/v93/github"
)

type fakeRegistry struct {
	committed []*g2.File
	created   int
	// fromBranch is the branch the last pull request was opened from, which for a version
	// waiting for a definition is one of its own.
	fromBranch string
	// commitBranch is where the last commit went.
	commitBranch string
	// labels are what was put on the pull requests.
	labels []string
	// waiting says the last commit left the list of versions alone.
	waiting bool
	// versions are what Version answers, by version: the files on the default branch.
	versions map[string]*aquag2.Registry
	// files are what File answers, by "<ref>:<path>".
	files map[string]string
	// descriptions are what PendingDescriptions answers.
	descriptions []string
	// body is the description of the last pull request opened from a branch of its own.
	body string
	// addedAt is what AddedAt answers, by path.
	addedAt map[string]time.Time
	// open are the pull requests PullRequestFrom answers, by branch, and edited the
	// descriptions given them.
	open   map[string]*gogithub.PullRequest
	edited map[int]string
	closed []int
	// config is the package's definition.
	config *aquag2.Config
	// commitErr and createErr are what committing and opening a pull request fail with.
	commitErr error
	createErr error
}

func (f *fakeRegistry) AddedAt(_ context.Context, path string) (time.Time, error) {
	return f.addedAt[path], nil
}

func (f *fakeRegistry) PullRequestFrom(_ context.Context, branch string) (*gogithub.PullRequest, error) {
	return f.open[branch], nil
}

func (f *fakeRegistry) ClosePullRequest(_ context.Context, number int) error {
	f.closed = append(f.closed, number)
	return nil
}

func (f *fakeRegistry) EditPullRequestBody(_ context.Context, number int, body string) error {
	if f.edited == nil {
		f.edited = map[int]string{}
	}
	f.edited[number] = body
	return nil
}

// fakeID is the id whatever package a test is about is held under. What the tests check is
// which branch was written to, not how the id was arrived at.
const fakeID = "1790772767"

func (f *fakeRegistry) Dir(_ string) (string, bool) {
	return g2.PackageDir(fakeID), true
}

func (f *fakeRegistry) HeadBranch(_ string) (string, bool) {
	return g2.HeadBranchName(fakeID), true
}

func (f *fakeRegistry) VersionHeadBranch(_, version string) (string, bool) {
	return g2.VersionHeadBranchName(fakeID, version), true
}

func (f *fakeRegistry) IsVersionHeadBranch(_, branch string) bool {
	return g2.IsVersionHeadBranch(fakeID, branch)
}

func (f *fakeRegistry) WaitingHeadBranch(string) (string, bool) {
	return g2.WaitingHeadBranchName(fakeID), true
}

func (f *fakeRegistry) ReviewHeadBranch(string) (string, bool) {
	return g2.ReviewHeadBranchName(fakeID), true
}

func (f *fakeRegistry) Versions(_ context.Context, _ *slog.Logger, _ string) (map[string]struct{}, error) {
	return map[string]struct{}{}, nil
}

func (f *fakeRegistry) PackagesInFlight(_ context.Context) (map[string]struct{}, error) {
	return map[string]struct{}{}, nil
}

func (f *fakeRegistry) PackageBase(_ context.Context, _ string) (string, error) {
	return "base-sha", nil
}

// Version is the file of the version on the default branch, and nil for one the test gave
// none of.
func (f *fakeRegistry) Version(_ context.Context, _, version string) (*aquag2.Registry, error) {
	return f.versions[version], nil
}

// Config is never asked for: these tests pass the definition in, so that they see
// only the generated files.
func (f *fakeRegistry) RegistryConfig(_ context.Context, _ string) (*g2.RegistryConfig, error) {
	return &g2.RegistryConfig{}, nil
}

func (f *fakeRegistry) Config(_ context.Context, _ string) (*aquag2.Config, error) {
	return f.config, nil
}

// File is the file the test gave for the ref and path, and "" for any other.
func (f *fakeRegistry) File(_ context.Context, ref, path string) (string, error) {
	return f.files[ref+":"+path], nil
}

func (f *fakeRegistry) PendingHeadBranch(_, version string) (string, bool) {
	return g2.PendingHeadBranchName(fakeID, version), true
}

func (f *fakeRegistry) PendingDescriptions(_ context.Context, _ time.Time) ([]string, error) {
	return f.descriptions, nil
}

func (f *fakeRegistry) CommitPackage(_ context.Context, _ *slog.Logger, _, branch, _, _ string, files []*g2.File) error {
	f.commitBranch = branch
	f.committed = files
	return nil
}

func (f *fakeRegistry) CommitVersions(ctx context.Context, pkgName, branch, parent, message string, files []*g2.File) error {
	if f.commitErr != nil {
		return f.commitErr
	}
	f.waiting = true
	return f.CommitPackage(ctx, nil, pkgName, branch, parent, message, files)
}

// The readers of a branch that isn't a package's own are never asked here: nothing in these
// tests regenerates what is waiting for a definition.
func (f *fakeRegistry) VersionsOnRef(_ context.Context, _ *slog.Logger, _, _ string) (map[string]struct{}, error) {
	return map[string]struct{}{}, nil
}

func (f *fakeRegistry) ConfigOnRef(_ context.Context, _, _ string) (*aquag2.Config, error) {
	return nil, nil //nolint:nilnil
}

func (f *fakeRegistry) BranchSHA(_ context.Context, _ string) (string, error) {
	return "base-sha", nil
}

func (f *fakeRegistry) WaitingPullRequest(_ context.Context, _ string) (*gogithub.PullRequest, error) {
	return nil, nil //nolint:nilnil
}

func (f *fakeRegistry) Label(_ context.Context, _ *slog.Logger, _ int, name string) {
	f.labels = append(f.labels, name)
}

// CreatePullRequestFrom is what a version waiting for a definition is opened with.
func (f *fakeRegistry) CreatePullRequestFrom(_ context.Context, _ *slog.Logger, head, _, _, body string) (*gogithub.PullRequest, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	f.fromBranch = head
	f.body = body
	f.created++
	return &gogithub.PullRequest{Number: new(2), NodeID: new("node")}, nil
}

func (f *fakeRegistry) CreatePullRequest(_ context.Context, _ *slog.Logger, _, _, _ string) (*gogithub.PullRequest, error) {
	f.created++
	return &gogithub.PullRequest{Number: new(1), NodeID: new("node")}, nil
}

// failingAutoMerger stands in for GitHub refusing auto-merge, which it does on a
// branch with no required checks.
type failingAutoMerger struct{}

func (failingAutoMerger) EnableAutoMerge(_ context.Context, _ string) error {
	return errors.New("auto-merge is not allowed for this repository")
}

func (failingAutoMerger) GetStars(_ context.Context, _ []github.Repo) (map[string]int, map[string]string, error) {
	return map[string]int{}, map[string]string{}, nil
}

func (failingAutoMerger) FillForbiddenStars(_ context.Context, _ map[string]int, _ map[string]string) {
}

// These tests reach the work a package needs, not the sweep that decides which
// packages need any.
func (failingAutoMerger) Versions(_ context.Context, _ []github.Repo) (*github.Sweep, error) {
	return &github.Sweep{}, nil
}

func (failingAutoMerger) Tags(_ context.Context, _ []github.Repo) (*github.Sweep, error) {
	return &github.Sweep{}, nil
}

func (failingAutoMerger) ReleasesOrTags(_ context.Context, _ []github.Repo) (*github.Sweep, error) {
	return &github.Sweep{}, nil
}

// ghClient is a client that is never called: these tests don't reach anything that
// makes a request. It is a real one because the controller builds what it needs out
// of it when it is created.
func ghClient(t *testing.T) *gogithub.Client {
	t.Helper()
	gh, err := gogithub.NewClient()
	if err != nil {
		t.Fatal(err)
	}
	return gh
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

// TestOpenPullRequest_autoMergeFails checks that a pull request which couldn't be set
// to auto-merge still counts as done.
//
// It didn't: enabling auto-merge returned an error, the package was reported as
// having generated nothing, and the run's budget never went down. Every remaining
// package then got a pull request of its own, so asking for two versions produced
// one pull request per package instead.
func TestOpenPullRequest_autoMergeFails(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistry{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	err := c.openPullRequest(t.Context(), discardLogger(), &definition{config: &aquag2.Config{}, held: true}, "cli/cli",
		&version{Version: "v2.1.0", Registry: &generate.Registry{}}, false)
	if err != nil {
		t.Fatalf("a pull request that can't auto-merge is still a pull request: %v", err)
	}
	if reg.created != 1 {
		t.Errorf("one pull request should have been created, got %d", reg.created)
	}
}

// TestOpenPullRequest_paths checks that a version lands where the package keeps it, on a
// branch of its own, without the list of versions, which the pull requests of the package's
// other versions would conflict on.
func TestOpenPullRequest_paths(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistry{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	if err := c.openPullRequest(t.Context(), discardLogger(), &definition{config: &aquag2.Config{}, held: true}, "cli/cli",
		&version{Version: "v2.1.0", Registry: &generate.Registry{}}, false); err != nil {
		t.Fatal(err)
	}
	if want := g2.VersionHeadBranchName(fakeID, "v2.1.0"); reg.commitBranch != want || reg.fromBranch != want {
		t.Errorf("committed to %q and opened from %q, want %q", reg.commitBranch, reg.fromBranch, want)
	}
	if !reg.waiting {
		t.Error("the commit wrote the list of versions")
	}
	paths := make([]string, 0, len(reg.committed))
	for _, file := range reg.committed {
		paths = append(paths, file.Path)
	}
	if diff := cmp.Diff([]string{"versions/v2.1.0/registry-1.json"}, paths); diff != "" {
		t.Errorf("what was committed (-want +got):\n%s", diff)
	}
}

func TestPRBodyReason(t *testing.T) {
	t.Parallel()
	body := prBody("a/package", []*version{{Version: "v1.18.32"}}, []string{`Version in ["v0.1.84", "v0.1.92"]`},
		true, releases{})
	for _, want := range []string{"v1.18.32", "couldn't be turned into boundaries", `Version in ["v0.1.84", "v0.1.92"]`, "Auto-merge is off. What it is waiting on is above."} {
		if !strings.Contains(body, want) {
			t.Fatalf("the body doesn't mention %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "run's log") {
		t.Fatalf("the body sends the reader to the log although it says the reason:\n%s", body)
	}
}

// A platform gained with an asset named unlike the rest is said apart from the platforms
// gained with assets named like it, and only it keeps the pull request from merging.
func TestPRBodyGained(t *testing.T) {
	t.Parallel()
	body := prBody("a/package", []*version{{
		Version:              "v4.0.0",
		NeedsReview:          true,
		GainedEnvironments:   []string{"darwin/amd64", "linux/arm64"},
		StrangerEnvironments: []string{"darwin/amd64"},
	}}, nil, true, releases{})
	if !strings.Contains(body, "with an asset named unlike the others:\n\n- v4.0.0 darwin/amd64\n") ||
		!strings.Contains(body, "the version before them didn't:\n\n- v4.0.0 linux/arm64\n") {
		t.Fatalf("the body doesn't tell the gained platforms apart:\n%s", body)
	}
}

// The versions that can't merge go together, on the package's waiting branch, and the ones
// that can are left for pull requests of their own.
func TestOpenUnresolved(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistry{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	// Newest first, the way a run holds them.
	versions := []*version{
		{Version: "v0.9.0", Registry: &generate.Registry{}, Unresolved: []string{"darwin/arm64: exa"}},
		{Version: "v0.8.0", Registry: &generate.Registry{}, Unresolved: []string{"darwin/arm64: exa"}},
	}
	if err := c.openUnresolved(t.Context(), discardLogger(), &definition{}, "ogham/exa", versions, nil); err != nil {
		t.Fatal(err)
	}
	if want := "ar2_1790772767__needs-definition"; reg.commitBranch != want {
		t.Errorf("committed to %q, want the package's waiting branch, %q", reg.commitBranch, want)
	}
	if reg.fromBranch != reg.commitBranch {
		t.Errorf("opened from %q, want %q", reg.fromBranch, reg.commitBranch)
	}
	if len(reg.committed) != 2 {
		t.Fatalf("committed %d files, want both versions", len(reg.committed))
	}
	if reg.created != 1 {
		t.Errorf("opened %d pull requests, want one for the two of them", reg.created)
	}
	if diff := cmp.Diff([]string{g2.NeedsDefinitionLabel}, reg.labels); diff != "" {
		t.Errorf("the labels are wrong (-want +got):\n%s", diff)
	}
	if !reg.waiting {
		t.Error("the commit wrote the list of versions, which the other pull requests would conflict on")
	}
}

// A package the registry doesn't hold yet has its definition go with the versions waiting for
// one: it is what says which package the pull request's id is for, so the next run doesn't
// take the package over a second time.
func TestOpenUnresolved_newPackage(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistry{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	versions := []*version{
		{Version: "v0.9.0", Registry: &generate.Registry{}, Unresolved: []string{"darwin/arm64: exa"}},
	}
	def := &definition{config: &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{Name: "ogham/exa"}}}
	if err := c.openUnresolved(t.Context(), discardLogger(), def, "ogham/exa", versions, nil); err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, len(reg.committed))
	for _, f := range reg.committed {
		paths = append(paths, f.Path)
	}
	if diff := cmp.Diff([]string{"versions/v0.9.0/registry-1.json", g2.ConfigFileName}, paths); diff != "" {
		t.Errorf("committed (-want +got):\n%s", diff)
	}
}

// A package whose versions are already waiting is left alone: committing would reset the
// branch, and what is on it may be the definition somebody is in the middle of writing.
func TestOpenUnresolved_alreadyWaiting(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistry{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	inFlight := map[string]struct{}{"ar2_1790772767__needs-definition": {}}
	versions := []*version{
		{Version: "v0.8.0", Registry: &generate.Registry{}, Unresolved: []string{"darwin/arm64: exa"}},
	}
	if err := c.openUnresolved(t.Context(), discardLogger(), &definition{}, "ogham/exa", versions, inFlight); err != nil {
		t.Fatal(err)
	}
	if reg.created != 0 || reg.committed != nil {
		t.Errorf("opened %d pull requests and committed %+v, want neither", reg.created, reg.committed)
	}
}

// Only the package's waiting branch is the pull request of versions waiting for a
// definition: neither the package's own branch nor a version's is.
func TestWaiting(t *testing.T) {
	t.Parallel()
	c := New(ghClient(t), nil, nil, &fakeRegistry{}, failingAutoMerger{}, nil, nil)
	for _, branch := range []string{"ar2_1790772767", "ar2_1790772767_v0.7.0", "ar2_1790772768__needs-definition"} {
		if _, ok := c.waiting("ogham/exa", map[string]struct{}{branch: {}}); ok {
			t.Errorf("%s counted as the package's versions waiting", branch)
		}
	}
	if _, ok := c.waiting("ogham/exa", map[string]struct{}{"ar2_1790772767__needs-definition": {}}); !ok {
		t.Error("the package's waiting branch didn't count")
	}
}

// A version whose pull request is open isn't generated again, and the package's other
// versions are.
func TestHoldings(t *testing.T) {
	t.Parallel()
	c := New(ghClient(t), nil, nil, &fakeRegistry{}, failingAutoMerger{}, nil, nil)
	held := newHoldings(discardLogger(), &definition{}, &Candidate{Name: "cli/cli", Package: &state.Package{}},
		map[string]struct{}{"v2.0.0": {}, "v1.9.0": {}}, c.g2.VersionHeadBranch,
		map[string]struct{}{g2.VersionHeadBranchName(fakeID, "v2.1.0"): {}, "ar2_1790772767": {}})
	got := held.of([]string{"v2.2.0", "v2.1.0", "v2.0.0", "v1.9.0"})
	if diff := cmp.Diff(map[string]struct{}{"v2.0.0": {}, "v2.1.0": {}, "v1.9.0": {}}, got); diff != "" {
		t.Errorf("the versions not to generate (-want +got):\n%s", diff)
	}
	held.add("v2.2.0")
	if !held.has("v2.2.0") {
		t.Error("a version the turn opened a pull request for didn't count as held")
	}
}

// A package the registry doesn't hold yet waits while the pull request carrying its definition
// is open, whether a version's or the one of the versions waiting for a definition.
func TestHasVersionInFlight(t *testing.T) {
	t.Parallel()
	c := New(ghClient(t), nil, nil, &fakeRegistry{}, failingAutoMerger{}, nil, nil)
	for branch, want := range map[string]bool{
		g2.VersionHeadBranchName(fakeID, "v2.1.0"): true,
		g2.WaitingHeadBranchName(fakeID):           true,
		g2.HeadBranchName(fakeID):                  false,
	} {
		if got := c.hasVersionInFlight("cli/cli", map[string]struct{}{branch: {}}); got != want {
			t.Errorf("%s: got %v, want %v", branch, got, want)
		}
	}
}

// What a run does with a mixture: the ones that can merge and the ones that can't are told
// apart by whether anything went unresolved.
func TestPartition(t *testing.T) {
	t.Parallel()
	sound, unresolved := partition([]*version{
		{Version: "v0.10.0"},
		{Version: "v0.9.0", Unresolved: []string{"darwin/arm64: exa"}},
		{Version: "v0.8.0", Unresolved: []string{"darwin/arm64: exa"}},
	})
	if len(sound) != 1 || sound[0].Version != "v0.10.0" {
		t.Errorf("the sound ones are %+v", sound)
	}
	if len(unresolved) != 2 || unresolved[1].Version != "v0.8.0" {
		t.Errorf("the ones waiting are %+v", unresolved)
	}
}

// countingAutoMerger records that it was the one asked.
type countingAutoMerger struct{ calls int }

func (c *countingAutoMerger) EnableAutoMerge(_ context.Context, _ string) error {
	c.calls++
	return nil
}

// Which token turns auto-merge on decides whether the merge raises a workflow run, so a run
// told an app's client asks that rather than the one it reads with.
func TestController_UseAutoMerger(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistry{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	app := &countingAutoMerger{}
	c.UseAutoMerger(app)
	if got := c.autoMerger(); got != AutoMerger(app) {
		t.Fatalf("what turns auto-merge on is %T", got)
	}
	if err := c.autoMerger().EnableAutoMerge(context.Background(), "an id"); err != nil {
		t.Fatal(err)
	}
	if app.calls != 1 {
		t.Errorf("the app was asked %d times", app.calls)
	}
}

// A run with no app token turns it on with what it reads with, which is what a local run
// and a repository with no apps have.
func TestController_autoMergerFallsBack(t *testing.T) {
	t.Parallel()
	c := New(ghClient(t), nil, nil, &fakeRegistry{}, failingAutoMerger{}, nil, nil)
	if _, ok := c.autoMerger().(failingAutoMerger); !ok {
		t.Errorf("what turns auto-merge on is %T", c.autoMerger())
	}
}

// A pull request with a version the registry already serves is labelled and left for a
// person to merge rather than set to merge itself.
func TestOpenPullRequest_replacesPublished(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistry{}
	merger := &countingAutoMerger{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	c.UseAutoMerger(merger)
	versions := []*version{{Version: "v2.1.0", Registry: &generate.Registry{}}}
	if !replacesPublished(versions, map[string]struct{}{"v2.1.0": {}}) {
		t.Fatal("a published version wasn't seen")
	}
	if replacesPublished(versions, map[string]struct{}{"v2.0.0": {}}) {
		t.Fatal("a version the registry is missing was seen as published")
	}
	if err := c.openPullRequest(t.Context(), discardLogger(), &definition{config: &aquag2.Config{}, held: true}, "cli/cli", versions[0], true); err != nil {
		t.Fatal(err)
	}
	if merger.calls != 0 {
		t.Errorf("auto-merge was enabled %d times", merger.calls)
	}
	if diff := cmp.Diff([]string{g2.ReplacesPublishedLabel}, reg.labels); diff != "" {
		t.Errorf("the labels are wrong (-want +got):\n%s", diff)
	}
}

// A version something is in doubt about is labelled needs-review and left for a person, so the
// pull requests waiting for one can be listed by the label.
func TestOpenPullRequest_needsReview(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistry{}
	merger := &countingAutoMerger{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	c.UseAutoMerger(merger)
	v := &version{Version: "v2.1.0", Registry: &generate.Registry{}, NeedsReview: true}
	if err := c.openPullRequest(t.Context(), discardLogger(), &definition{config: &aquag2.Config{}, held: true}, "cli/cli", v, false); err != nil {
		t.Fatal(err)
	}
	if merger.calls != 0 {
		t.Errorf("auto-merge was enabled %d times", merger.calls)
	}
	if diff := cmp.Diff([]string{g2.NeedsReviewLabel}, reg.labels); diff != "" {
		t.Errorf("the labels are wrong (-want +got):\n%s", diff)
	}
}

// Versions of a package with no definition to commit are left for review: merged, they
// would leave the package not taken over, and the next run would take it over again.
func TestOpenPullRequest_noDefinition(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistry{}
	merger := &countingAutoMerger{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	c.UseAutoMerger(merger)
	v := &version{Version: "v1.161.0", Registry: &generate.Registry{}}
	if err := c.openPullRequest(t.Context(), discardLogger(), &definition{}, "docker/docker-agent", v, false); err != nil {
		t.Fatal(err)
	}
	if merger.calls != 0 {
		t.Errorf("auto-merge was enabled %d times", merger.calls)
	}
	if diff := cmp.Diff([]string{g2.NeedsReviewLabel}, reg.labels); diff != "" {
		t.Errorf("the labels are wrong (-want +got):\n%s", diff)
	}
}
