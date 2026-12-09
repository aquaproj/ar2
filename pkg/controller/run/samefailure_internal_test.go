package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	genrgst "github.com/aquaproj/aqua/v2/pkg/controller/generate-registry"
	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	aquagithub "github.com/aquaproj/aqua/v2/pkg/github"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/github"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/aquaproj/ar2/pkg/verify"
	"github.com/google/go-cmp/cmp"
	gogithub "github.com/google/go-github/v93/github"
)

// releaseOf serves one release whose assets are the names given.
type releaseOf struct {
	genrgst.RepositoriesService

	names []string
}

func (r *releaseOf) GetReleaseByTag(_ context.Context, _, _, tag string) (*aquagithub.RepositoryRelease, *aquagithub.Response, error) {
	old := gogithub.Timestamp{Time: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)}
	rel := &aquagithub.RepositoryRelease{TagName: tag, PublishedAt: &old}
	for _, name := range r.names {
		rel.Assets = append(rel.Assets, &aquagithub.ReleaseAsset{
			Name: new(name), State: new("uploaded"), CreatedAt: &old, UpdatedAt: &old,
		})
	}
	return rel, nil, nil
}

// generateErr is the error the generator returns for the definition and the release, the
// way a turn meets it.
func generateErr(t *testing.T, base *aquaregistry.PackageInfo, assets ...string) error {
	t.Helper()
	_, err := generate.New(nil, nil).Generate(t.Context(), discardLogger(), &generate.Input{
		PkgName: "foo/foo",
		Version: "v1.0.0",
		Base:    base,
		Repos:   &releaseOf{names: assets},
	})
	if err == nil {
		t.Fatal("generating succeeded, want it to fail")
	}
	return fmt.Errorf("generate registry.json: %w", err)
}

// The three failures a release fails the same way every time are told apart from the
// generator's and aqua's own errors, wrapped the way a turn meets them, and nothing else is
// taken for one of them.
func TestSameFailureReason(t *testing.T) {
	t.Parallel()
	release := &aquaregistry.PackageInfo{Type: "github_release", RepoOwner: "foo", RepoName: "foo"}
	// A github_content package without a path resolves to nothing to install anywhere: aqua's own
	// error, told apart through the wrapping a turn meets it in.
	nowhere := &aquaregistry.PackageInfo{Type: "github_content", RepoOwner: "foo", RepoName: "foo"}
	tests := []struct {
		name   string
		err    error
		reason string
	}{
		{"deb and rpm alone", generateErr(t, release, "foo.deb", "foo-1.0.0-1.x86_64.rpm"), "the release has no asset for any environment"},
		{"nothing the definition resolves to", generateErr(t, nowhere), "the package supports no environment"},
		{"only the words of aqua's error", fmt.Errorf("generate registry.json: %w", errors.New("the package supports no environment")), ""},
		{"every asset refused", fmt.Errorf("generate registry.json: %w", errPublishedNothing), "the release publishes nothing for any environment"},
		{"no assets yet", generateErr(t, release), ""},
		{"a server error", &verify.StatusError{Code: 502}, ""},
		{"a template that doesn't render", errors.New("render a template: Invalid Semantic Version"), ""},
		{"none", nil, ""},
	}
	for _, tt := range tests {
		reason, ok := sameFailureReason(tt.err)
		if reason != tt.reason || ok != (tt.reason != "") {
			t.Errorf("%s: got (%q, %v), want %q", tt.name, reason, ok, tt.reason)
		}
	}
}

func sameFailureDef(t *testing.T, asset string) *definition {
	t.Helper()
	return &definition{config: &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		Type: "github_release", RepoOwner: "foo", RepoName: "foo", Asset: asset,
	}}}
}

// A recorded failure settles the version only under the definition, aqua and ar2 it was
// recorded under: a change to any of them may be what makes it generate.
func TestSameFailureUnder(t *testing.T) {
	t.Parallel()
	def := sameFailureDef(t, "foo-{{.OS}}.tar.gz")
	pkg := &state.Package{}
	recordSameFailure(pkg, def, "0.15.60", "v1.0.0", "the release has no asset for any environment")
	logger := discardLogger()
	if !settledVersion(logger, def, pkg, "0.15.60", "v1.0.0") {
		t.Error("the version isn't settled under what it was recorded under")
	}
	if _, ok := settled(logger, def, pkg, "0.15.60", []string{"v1.0.0"}, nil)["v1.0.0"]; !ok {
		t.Error("the version isn't among the settled ones")
	}
	if settledVersion(logger, def, pkg, "0.15.60", "v0.9.0") {
		t.Error("a version never recorded is settled")
	}
	if settledVersion(logger, def, pkg, "0.15.61", "v1.0.0") {
		t.Error("the version is still settled under another ar2")
	}
	if settledVersion(logger, sameFailureDef(t, "foo-{{.OS}}-{{.Arch}}.tar.gz"), pkg, "0.15.60", "v1.0.0") {
		t.Error("the version is still settled under another definition")
	}
	pkg.SameFailures["v1.0.0"].Aqua = "v2.0.0-another"
	if settledVersion(logger, def, pkg, "0.15.60", "v1.0.0") {
		t.Error("the version is still settled under another aqua")
	}
	forgetSameFailure(pkg, "v1.0.0")
	if pkg.SameFailures != nil {
		t.Errorf("got %v, want the record gone", pkg.SameFailures)
	}
}

// A run naming its packages doesn't wait for a release's assets to settle, so it records
// only the failure that doesn't read the release.
func TestNoteSameFailure(t *testing.T) {
	t.Parallel()
	def := sameFailureDef(t, "foo-{{.OS}}.tar.gz")
	release := &aquaregistry.PackageInfo{Type: "github_release", RepoOwner: "foo", RepoName: "foo"}
	noAsset := generateErr(t, release, "foo.deb")
	noEnv := generateErr(t, &aquaregistry.PackageInfo{Type: "github_content", RepoOwner: "foo", RepoName: "foo"})
	tests := []struct {
		name   string
		settle time.Duration
		err    error
		want   bool
	}{
		{"the order, no asset", releaseSettles, noAsset, true},
		{"the order, no environment", releaseSettles, noEnv, true},
		{"the order, another failure", releaseSettles, errors.New("verify the signature"), false},
		{"named, no asset", 0, noAsset, false},
		{"named, no environment", 0, noEnv, true},
	}
	c := &Controller{}
	for _, tt := range tests {
		candidate := &Candidate{Name: "foo/foo", Package: &state.Package{}}
		c.noteSameFailure(discardLogger(), &Input{AR2Version: "0.15.60"}, def, candidate, "v1.0.0", tt.settle, tt.err)
		if _, got := candidate.Package.SameFailures["v1.0.0"]; got != tt.want {
			t.Errorf("%s: recorded %v, want %v", tt.name, got, tt.want)
		}
	}
}

// A package with failures recorded under another ar2 or aqua has its history walked on its
// next turn, which is what tries them again; once walked under this one it isn't, whatever
// was left untried.
func TestSameFailuresStale(t *testing.T) {
	t.Parallel()
	def := sameFailureDef(t, "foo-{{.OS}}.tar.gz")
	pkg := &state.Package{}
	if sameFailuresStale(pkg, "0.15.61") {
		t.Error("a package without records is walked for them")
	}
	recordSameFailure(pkg, def, "0.15.60", "v1.0.0", "the release has no asset for any environment")
	if sameFailuresStale(pkg, "0.15.60") {
		t.Error("a record made under this ar2 has the history walked for it")
	}
	if !sameFailuresStale(pkg, "0.15.61") {
		t.Error("records never walked for aren't tried")
	}
	retriedSameFailures(pkg, "0.15.61", []string{"v1.0.0"}, false, func(string) bool { return false })
	if sameFailuresStale(pkg, "0.15.61") {
		t.Error("the package is walked again under the ar2 it was just walked under")
	}
	if !sameFailuresStale(pkg, "0.15.62") {
		t.Error("the package isn't walked under a newer ar2")
	}
}

// The ar2 a package is walked for is the turn's: a package whose records are stale is
// walked even though it holds everything and was looked at recently.
func TestTodo_staleSameFailures(t *testing.T) {
	t.Parallel()
	now := time.Now()
	swept := map[string]*github.Found{"anomalyco/opencode": {Versions: []string{"v1.19.1"}, Stable: true}}
	newCandidate := func() *Candidate {
		pkg := &state.Package{
			RepoOwner: "anomalyco", RepoName: "opencode",
			Versions: state.Fingerprint([]string{"v1.19.1"}), CaughtUp: true, HistoryHeld: true, LastDeepCheck: now,
		}
		recordSameFailure(pkg, sameFailureDef(t, "foo"), "0.15.60", "v1.0.0", "the release has no asset for any environment")
		pkg.SameFailuresRetried = build("0.15.60")
		return &Candidate{Name: "anomalyco/opencode", Package: pkg}
	}
	c := New(ghClient(t), nil, nil, &fakeRegistry{}, failingAutoMerger{}, nil, nil)
	inFlight := map[string]struct{}{}
	if todo, _ := c.todo(discardLogger(), newCandidate(), inFlight, nil, swept, now, false, "0.15.60"); todo != workNone {
		t.Errorf("under the same ar2: got %v, want nothing to do", todo)
	}
	if todo, _ := c.todo(discardLogger(), newCandidate(), inFlight, nil, swept, now, false, "0.15.61"); todo != workDeep {
		t.Errorf("under another ar2: got %v, want the history walked", todo)
	}
}

// At the end of a walk, a record nothing will try again is dropped: the version is settled
// for another reason, or a walk that read to the end didn't find it.
func TestRetriedSameFailures(t *testing.T) {
	t.Parallel()
	def := sameFailureDef(t, "foo")
	fresh := func() *state.Package {
		pkg := &state.Package{}
		for _, v := range []string{"v3.0.0", "v2.0.0", "v1.0.0"} {
			recordSameFailure(pkg, def, "0.15.60", v, "the release has no asset for any environment")
		}
		return pkg
	}
	heldOtherwise := func(v string) bool { return v == "v3.0.0" }
	history := []string{"v3.0.0", "v2.0.0"}

	pkg := fresh()
	retriedSameFailures(pkg, "0.15.60", history, true, heldOtherwise)
	if diff := cmp.Diff([]string{"v2.0.0"}, keysOf(pkg.SameFailures)); diff != "" {
		t.Errorf("read to the end (-want +got):\n%s", diff)
	}
	if pkg.SameFailuresRetried != build("0.15.60") {
		t.Errorf("got %q, want the walk recorded", pkg.SameFailuresRetried)
	}

	// A walk that stopped short says nothing about the versions it didn't read.
	pkg = fresh()
	retriedSameFailures(pkg, "0.15.60", history, false, heldOtherwise)
	if diff := cmp.Diff([]string{"v1.0.0", "v2.0.0"}, keysOf(pkg.SameFailures)); diff != "" {
		t.Errorf("stopped short (-want +got):\n%s", diff)
	}

	pkg = fresh()
	retriedSameFailures(pkg, "0.15.60", nil, true, heldOtherwise)
	if pkg.SameFailures != nil || pkg.SameFailuresRetried != "" {
		t.Errorf("got %v and %q, want nothing left", pkg.SameFailures, pkg.SameFailuresRetried)
	}
}

// What the registry holds and what the definition settles count as settled otherwise; a
// version in an open pull request doesn't, since the pull request may be closed.
func TestHoldingsSettledOtherwise(t *testing.T) {
	t.Parallel()
	inFlight := map[string]struct{}{"foo-v2.0.0": {}}
	held := newHoldings(discardLogger(), &definition{}, &Candidate{Name: "foo/foo", Package: &state.Package{EmptyReleases: []string{"v4.0.0"}}},
		map[string]struct{}{"v1.0.0": {}, "v3.0.0": {}},
		func(_, version string) (string, bool) { return "foo-" + version, true }, inFlight)
	held.existing = map[string]struct{}{"v1.0.0": {}}
	for v, want := range map[string]bool{
		"v1.0.0": true,  // the registry holds it
		"v2.0.0": false, // its pull request is open
		"v3.0.0": false, // in the pull request left for review
		"v4.0.0": true,  // its release is empty
		"v5.0.0": false,
	} {
		if got := held.settledOtherwise(v); got != want {
			t.Errorf("%s: got %v, want %v", v, got, want)
		}
	}
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
