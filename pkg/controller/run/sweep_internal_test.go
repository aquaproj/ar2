package run

import (
	"slices"
	"testing"
	"time"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/github"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/google/go-cmp/cmp"
)

func TestNewFound(t *testing.T) {
	t.Parallel()
	recent := time.Date(2026, 9, 22, 11, 0, 0, 0, time.UTC)
	swept := []string{"v2.0.0", "v1.0.0"}
	fp := state.Fingerprint(swept)
	for _, tt := range []struct {
		name  string
		pkg   *state.Package
		swept []string
		want  bool
	}{
		{"the same as last time", &state.Package{Versions: fp, LastDeepCheck: recent}, swept, false},
		{"a new version appeared", &state.Package{Versions: state.Fingerprint([]string{"v1.0.0"}), LastDeepCheck: recent}, swept, true},
		// Walked first in the order, as it always was.
		{"never walked", &state.Package{}, swept, false},
		{"nothing swept", &state.Package{Versions: fp, LastDeepCheck: recent}, nil, false},
	} {
		if got := newFound(tt.pkg, tt.swept); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestNeedsDeep(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-time.Hour)
	stale := now.Add(-deepCheckAge - time.Hour)
	swept := []string{"v2.0.0", "v1.0.0"}
	for _, tt := range []struct {
		name  string
		pkg   *state.Package
		swept []string
		want  bool
	}{
		{"held and checked recently", &state.Package{HistoryHeld: true, LastDeepCheck: recent}, swept, false},
		{"never walked", &state.Package{HistoryHeld: true}, swept, true},
		// A release dated in the past doesn't appear among the newest.
		{"due a look", &state.Package{HistoryHeld: true, LastDeepCheck: stale}, swept, true},
		// A hole is filled turn by turn, not once a week.
		{"a hole in the history", &state.Package{LastDeepCheck: recent}, swept, true},
		{"the sweep found nothing", &state.Package{HistoryHeld: true, LastDeepCheck: recent}, nil, true},
	} {
		if got := needsDeep(tt.pkg, tt.swept, now); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

func heldOf(versions ...string) func(string) bool {
	return func(v string) bool { return slices.Contains(versions, v) }
}

// What the registry holds is the only thing that says a package is done with. A pull
// request that fails CI is never merged, and a package marked done for work that didn't
// land would never be looked at again.
func TestRecord(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)
	swept := []string{"v2.0.0", "v2.0.0-nightly", "v1.0.0"}
	sweptVersions := []string{"v2.0.0", "v1.0.0"}
	history := []string{"v2.0.0", "v1.0.0", "v0.9.0"}

	// caught_up is about the newest, so a hole further down leaves it.
	pkg := &state.Package{}
	record(pkg, swept, sweptVersions, history, heldOf("v2.0.0", "v1.0.0"), workDeep, false, now)
	if !pkg.CaughtUp {
		t.Error("the package holds the newest and isn't caught up")
	}
	if pkg.HistoryHeld {
		t.Error("a walk that didn't hold everything left the history held")
	}
	if pkg.Versions != state.Fingerprint(swept) {
		t.Error("the fingerprint isn't the sweep's")
	}
	if !pkg.LastDeepCheck.Equal(now) {
		t.Error("the walk wasn't recorded")
	}
}

// A walk that read to the end holds the history once nothing it read is missing, counting
// what the turn opened pull requests for, and the newest still decide caught_up.
func TestRecord_complete(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)
	swept := []string{"v2.0.0", "v2.0.0-nightly", "v1.0.0"}
	sweptVersions := []string{"v2.0.0", "v1.0.0"}
	history := []string{"v2.0.0", "v1.0.0", "v0.9.0"}
	pkg := &state.Package{}
	record(pkg, swept, sweptVersions, history, heldOf("v1.0.0", "v0.9.0"), workDeep, true, now)
	if pkg.CaughtUp {
		t.Error("a newest version the registry doesn't hold left the package caught up")
	}
	if pkg.HistoryHeld {
		t.Error("a walk to the end with a version missing held the history")
	}
	if pkg.Versions != "" {
		t.Error("a walk recorded what the sweep found with the newest version missing")
	}

	// v2.0.0 was missing when the walk read it, and the turn opened its pull request.
	pkg = &state.Package{}
	record(pkg, swept, sweptVersions, history, heldOf("v2.0.0", "v1.0.0", "v0.9.0"), workDeep, true, now)
	if !pkg.CaughtUp || !pkg.HistoryHeld {
		t.Errorf("a walk to the end with nothing left missing recorded %+v", pkg)
	}

	// A turn for what the sweep found judges caught_up and leaves the rest.
	pkg = &state.Package{HistoryHeld: true}
	record(pkg, swept, sweptVersions, sweptVersions, heldOf("v2.0.0", "v1.0.0"), workSweep, false, now)
	if !pkg.CaughtUp || !pkg.HistoryHeld || pkg.Versions != "" || !pkg.LastDeepCheck.IsZero() {
		t.Errorf("a sweep turn recorded %+v", pkg)
	}
}

// What the sweep found is recorded once nothing it found is left untried, and a failure
// leaves it to the walk.
func TestRecordFound(t *testing.T) {
	t.Parallel()
	swept := []string{"v2.0.0", "v1.0.0"}
	fp := state.Fingerprint(swept)

	pkg := &state.Package{HistoryHeld: true}
	recordFound(pkg, swept, swept, heldOf("v2.0.0", "v1.0.0"), nil)
	if pkg.Versions != fp || !pkg.HistoryHeld {
		t.Errorf("everything held: %+v", pkg)
	}

	pkg = &state.Package{HistoryHeld: true}
	recordFound(pkg, swept, swept, heldOf("v1.0.0"), nil)
	if pkg.Versions != "" || !pkg.HistoryHeld {
		t.Errorf("a version left untried: %+v", pkg)
	}

	pkg = &state.Package{HistoryHeld: true}
	recordFound(pkg, swept, swept, heldOf("v1.0.0"), map[string]struct{}{"v2.0.0": {}})
	if pkg.Versions != fp || pkg.HistoryHeld {
		t.Errorf("a version failed: %+v", pkg)
	}
}

func TestBurst(t *testing.T) {
	t.Parallel()
	versions := []string{"v1.2.0", "v1.1.0"}
	if !burst(true, versions, heldOf()) {
		t.Error("a full sweep of versions none of which is held isn't a burst")
	}
	if burst(true, versions, heldOf("v1.1.0")) {
		t.Error("a sweep reaching a held version is a burst")
	}
	if burst(false, versions, heldOf()) {
		t.Error("a sweep that saw fewer than it reads is a burst")
	}
	// Only prereleases the package doesn't want.
	if burst(true, nil, heldOf()) {
		t.Error("a sweep of nothing wanted is a burst")
	}
}

func TestNoteDefinition(t *testing.T) {
	t.Parallel()
	def := &definition{config: &aquag2.Config{}}
	pkg := &state.Package{HistoryHeld: true}
	noteDefinition(pkg, def)
	if pkg.Definition == "" || !pkg.HistoryHeld {
		t.Errorf("the first definition: %+v", pkg)
	}
	noteDefinition(pkg, def)
	if !pkg.HistoryHeld {
		t.Error("the same definition stopped the history being held")
	}
	pkg.Definition = "something else"
	noteDefinition(pkg, def)
	if pkg.HistoryHeld || pkg.Definition != def.fingerprint() {
		t.Errorf("a changed definition: %+v", pkg)
	}
}

// Packages versioned by their tags are asked for differently from those versioned
// by their releases, and a package whose versions needn't be releases is asked for both.
func TestSplitBySource(t *testing.T) {
	t.Parallel()
	candidates := []*Candidate{
		{Name: "cli/cli", Package: &state.Package{RepoOwner: "cli", RepoName: "cli"}},
		{Name: "flutter/flutter", Package: &state.Package{RepoOwner: "flutter", RepoName: "flutter"}},
		{Name: "apache/spark", Package: &state.Package{RepoOwner: "apache", RepoName: "spark"}},
		// Nothing to ask GitHub about.
		{Name: "no/repo", Package: &state.Package{}},
	}
	releases, tags, either := splitBySource(candidates, map[string]*aquaregistry.PackageInfo{
		"cli/cli":         {Type: aquaregistry.PkgInfoTypeGitHubRelease},
		"flutter/flutter": {Type: aquaregistry.PkgInfoTypeHTTP, VersionSource: versionSourceTag},
		"apache/spark":    {Type: aquaregistry.PkgInfoTypeHTTP},
	})
	if diff := cmp.Diff([]github.Repo{{Owner: "cli", Name: "cli"}}, releases); diff != "" {
		t.Errorf("the release packages are wrong (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]github.Repo{{Owner: "flutter", Name: "flutter"}}, tags); diff != "" {
		t.Errorf("the tag packages are wrong (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]github.Repo{{Owner: "apache", Name: "spark"}}, either); diff != "" {
		t.Errorf("the packages read by releases or tags are wrong (-want +got):\n%s", diff)
	}
}

// One repository can hold several packages, so a rename of it is a rename of each of
// them, and what follows the repository in a package's name is kept.
func TestRename(t *testing.T) {
	t.Parallel()
	for _, d := range []struct {
		pkgName string
		repo    string
		to      string
		want    string
		ok      bool
	}{
		{
			pkgName: "sst/opencode", repo: "sst/opencode", to: "anomalyco/opencode",
			want: "anomalyco/opencode", ok: true,
		},
		{
			pkgName: "kubernetes/kubernetes/kubectl", repo: "kubernetes/kubernetes", to: "k8s/kubernetes",
			want: "k8s/kubernetes/kubectl", ok: true,
		},
		// A name that doesn't begin with its repository can't be rewritten this way,
		// and guessing would move the package to a name nobody chose.
		{pkgName: "something/else", repo: "sst/opencode", to: "anomalyco/opencode"},
	} {
		t.Run(d.pkgName, func(t *testing.T) {
			t.Parallel()
			got, ok := rename(d.pkgName, d.repo, d.to)
			if ok != d.ok {
				t.Fatalf("ok is %v, want %v", ok, d.ok)
			}
			if got != d.want {
				t.Errorf("got %q, want %q", got, d.want)
			}
		})
	}
}
