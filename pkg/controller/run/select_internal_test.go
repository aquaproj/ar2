package run

import (
	"testing"
	"time"

	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/google/go-cmp/cmp"
)

// TestOrder checks the order a run works in: most starred first, and packages whose
// star count is unknown last. Sorting the latter among the zero-star packages would
// put them ahead of packages that are genuinely more used.
func TestOrder(t *testing.T) {
	t.Parallel()
	s := &state.State{
		Packages: map[string]*state.Package{
			"a/popular":   {RepoOwner: "a", RepoName: "popular", Stars: 100},
			"b/unknown":   {},
			"c/unused":    {RepoOwner: "c", RepoName: "unused", Stars: 0},
			"d/moderate":  {RepoOwner: "d", RepoName: "moderate", Stars: 10},
			"e/moderate2": {RepoOwner: "e", RepoName: "moderate2", Stars: 10},
		},
	}
	got := make([]string, 0, len(s.Packages))
	for _, c := range sorted(s) {
		got = append(got, c.Name)
	}
	// d and e tie on stars and are ordered by name, so that the same state always
	// produces the same work in the same order.
	want := []string{"a/popular", "d/moderate", "e/moderate2", "c/unused", "b/unknown"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("order is wrong (-want +got):\n%s", diff)
	}
}

// TestOrder_rounds checks that a package the last run reached goes behind the ones it
// didn't, whatever its stars. A run is bounded, so without this the packages behind
// the cut wait on the ones in front finishing -- and one that takes a share and gets
// nowhere never finishes.
func TestOrder_rounds(t *testing.T) {
	t.Parallel()
	s := &state.State{
		Packages: map[string]*state.Package{
			// The most starred package, already reached twice.
			"a/popular": {RepoOwner: "a", RepoName: "popular", Stars: 100, Round: 2},
			// Reached once, and less popular.
			"b/seen": {RepoOwner: "b", RepoName: "seen", Stars: 50, Round: 1},
			// Never reached, and least popular of the three.
			"c/waiting": {RepoOwner: "c", RepoName: "waiting", Stars: 1},
			// Never reached either, so stars decide between the two of them.
			"d/waiting2": {RepoOwner: "d", RepoName: "waiting2", Stars: 2},
		},
	}
	got := make([]string, 0, len(s.Packages))
	for _, c := range sorted(s) {
		got = append(got, c.Name)
	}
	want := []string{"d/waiting2", "c/waiting", "b/seen", "a/popular"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("order is wrong (-want +got):\n%s", diff)
	}
}

// TestLimitBudget checks how much of a run one package may take: enough of a turn to
// reach the breadth, and no more, so that a run isn't spent on the most starred
// package while nothing else gets a version at all.
func TestLimitBudget(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		budget   int
		existing int
		want     *share
	}{
		{name: "nothing generated yet", budget: 300, existing: 0, want: &share{attempts: 10, versions: 10}},
		{name: "partly generated", budget: 300, existing: 3, want: &share{attempts: 7, versions: 7}},
		{
			// Past the breadth the package gets the step, which defaults to the
			// breadth, rather than what the run has left.
			name: "past the breadth", budget: 300, existing: 10, want: &share{attempts: 10, versions: 10},
		},
		{name: "the run is nearly spent", budget: 2, existing: 0, want: &share{attempts: 2, versions: 10}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checkShare(t, tt.budget, tt.existing, nil, tt.want)
		})
	}
}

// TestLimitBudget_configured checks the two bounds a registry can set. They are
// separate because the versions likeliest to fail are the newest, which are the ones
// a turn starts from: a package would otherwise stop short of the breadth every turn.
func TestLimitBudget_configured(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		existing int
		breadth  *g2.Breadth
		want     *share
	}{
		{
			// What the registry asks for: try twenty and stop at ten.
			name: "try twenty, stop at ten", existing: 0,
			breadth: &g2.Breadth{Versions: 10, Attempts: 20},
			want:    &share{attempts: 20, versions: 10},
		},
		{
			// One that has some already needs fewer to reach ten, but may still try
			// the whole twenty to get there.
			name: "partly generated", existing: 8,
			breadth: &g2.Breadth{Versions: 10, Attempts: 20},
			want:    &share{attempts: 20, versions: 2},
		},
		{
			// Without an attempts of its own, a turn tries as many as it wants and
			// no more, so a version that fails costs the package a lap.
			name: "only the versions are set", existing: 0,
			breadth: &g2.Breadth{Versions: 10},
			want:    &share{attempts: 10, versions: 10},
		},
		{
			name: "only the versions are set, partly generated", existing: 8,
			breadth: &g2.Breadth{Versions: 10},
			want:    &share{attempts: 2, versions: 2},
		},
		{
			// Past the breadth, a step of its own is how many more a turn gets.
			name: "past the breadth with a step", existing: 30,
			breadth: &g2.Breadth{Versions: 10, Step: 20},
			want:    &share{attempts: 20, versions: 20},
		},
		{
			name: "past the breadth with a step and attempts", existing: 30,
			breadth: &g2.Breadth{Versions: 10, Step: 20, Attempts: 25},
			want:    &share{attempts: 25, versions: 20},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checkShare(t, 300, tt.existing, tt.breadth, tt.want)
		})
	}
}

// checkShare runs limitBudget against a package that already has the given number of
// versions, whatever they are called.
func checkShare(t *testing.T, budget, existing int, breadth *g2.Breadth, want *share) {
	t.Helper()
	held := make(map[string]struct{}, existing)
	for i := range existing {
		held[string(rune('a'+i))] = struct{}{}
	}
	if diff := cmp.Diff(want, limitBudget(budget, held, breadth), cmp.AllowUnexported(share{})); diff != "" {
		t.Errorf("the share is wrong (-want +got):\n%s", diff)
	}
}

// TestTurnShare checks that a package the run was asked for by name takes the run's
// whole limit, past the breadth that shares a run out among the order's packages.
func TestTurnShare(t *testing.T) {
	t.Parallel()
	held := map[string]struct{}{"v1": {}, "v2": {}, "v3": {}, "v4": {}, "v5": {}, "v6": {}, "v7": {}, "v8": {}, "v9": {}, "v10": {}, "v11": {}}
	breadth := &g2.Breadth{Versions: 10}
	if diff := cmp.Diff(&share{attempts: 150}, turnShare(150, held, breadth, true), cmp.AllowUnexported(share{})); diff != "" {
		t.Errorf("a named package's share is wrong (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(limitBudget(150, held, breadth), turnShare(150, held, breadth, false), cmp.AllowUnexported(share{})); diff != "" {
		t.Errorf("the order's share is wrong (-want +got):\n%s", diff)
	}
}

// TestRejoin checks that a package which was out of the order comes back at the end
// of it rather than at the front.
//
// A run gives a turn to the packages with the fewest, so the counts of the packages
// in the order are never more than one apart. A package further behind than that
// wasn't in the order to be counted -- it was on the registry's ignored list -- and
// left as it was it would be first in every run until it caught up.
func TestRejoin(t *testing.T) {
	t.Parallel()
	s := &state.State{
		Packages: map[string]*state.Package{
			"a/left-out": {RepoOwner: "a", RepoName: "left-out", Stars: 1, Round: 2},
			"b/waiting":  {RepoOwner: "b", RepoName: "waiting", Stars: 10, Round: 8},
			"c/popular":  {RepoOwner: "c", RepoName: "popular", Stars: 99, Round: 9},
			"d/seen":     {RepoOwner: "d", RepoName: "seen", Stars: 50, Round: 9},
		},
	}
	got := make([]string, 0, len(s.Packages))
	for _, candidate := range rejoin(discardLogger(), sorted(s)) {
		got = append(got, candidate.Name)
	}
	// The one that was left out is now at the back with the rest, where its stars
	// decide where it sits among them, rather than ahead of the whole registry.
	want := []string{"b/waiting", "c/popular", "d/seen", "a/left-out"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("order is wrong (-want +got):\n%s", diff)
	}
	if s.Packages["a/left-out"].Round != 9 {
		t.Errorf("it rejoined at %d, want 9", s.Packages["a/left-out"].Round)
	}
	// A package that is merely next in line is left alone: being one behind is what
	// waiting for a turn looks like.
	if s.Packages["b/waiting"].Round != 8 {
		t.Errorf("the package waiting its turn moved to %d, want 8", s.Packages["b/waiting"].Round)
	}
}

// Naming packages narrows the run to them, in the order it would have reached them: what
// the order decides is which package has waited longest, and naming a few doesn't change
// that between them.
func TestOnly(t *testing.T) {
	t.Parallel()
	candidates := []*Candidate{
		{Name: "cli/cli"},
		{Name: "junegunn/fzf"},
		{Name: "ko-build/ko"},
	}
	got := only(discardLogger(), candidates, []string{"ko-build/ko", "cli/cli"})
	want := []string{"cli/cli", "ko-build/ko"}
	if len(got) != len(want) {
		t.Fatalf("got %d candidates, want %d", len(got), len(want))
	}
	for i, name := range want {
		if got[i].Name != name {
			t.Errorf("candidate %d is %s, want %s", i, got[i].Name, name)
		}
	}
}

// Naming none is the order itself, which is what a scheduled run does.
func TestOnly_none(t *testing.T) {
	t.Parallel()
	candidates := []*Candidate{{Name: "cli/cli"}}
	if got := only(discardLogger(), candidates, nil); len(got) != 1 {
		t.Errorf("got %d candidates, want the order itself", len(got))
	}
}

// A name the run couldn't reach is said rather than ignored: it is a package aqua-registry
// doesn't have, or one the registry is told to leave alone, and either way nothing would
// happen for it.
func TestOnly_unreachable(t *testing.T) {
	t.Parallel()
	got := only(discardLogger(), []*Candidate{{Name: "cli/cli"}}, []string{"nobody/nothing"})
	if len(got) != 0 {
		t.Errorf("got %d candidates, want none", len(got))
	}
}

// TestOrder_fresh checks that a package whose history was never walked comes before the
// ones that were, whatever its stars and turns: the registry serves nothing of it yet. One
// that is a lap ahead of the rest -- its turn came and it is still not walked, because it
// fails -- waits for the rest like any other, so that it can't take every run.
func TestOrder_fresh(t *testing.T) {
	t.Parallel()
	walked := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
	s := &state.State{
		Packages: map[string]*state.Package{
			// Walked, popular, and with the fewest turns of the walked ones.
			"a/popular": {RepoOwner: "a", RepoName: "popular", Stars: 100, Round: 44, LastDeepCheck: walked},
			// Walked, and already had its turn in this lap.
			"b/ahead": {RepoOwner: "b", RepoName: "ahead", Stars: 90, Round: 45, LastDeepCheck: walked},
			// Never walked and in this lap: fresh, so first, stars deciding between them.
			"c/new":  {RepoOwner: "c", RepoName: "new", Stars: 1, Round: 44},
			"d/new2": {RepoOwner: "d", RepoName: "new2", Stars: 5, Round: 44},
			// Never walked, but had its turn in this lap and is still not walked.
			"e/failing": {RepoOwner: "e", RepoName: "failing", Stars: 1000, Round: 45},
		},
	}
	got := make([]string, 0, len(s.Packages))
	for _, c := range sorted(s) {
		got = append(got, c.Name)
	}
	want := []string{"d/new2", "c/new", "a/popular", "e/failing", "b/ahead"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("order is wrong (-want +got):\n%s", diff)
	}
}

// TestSettleFor checks that only a run of the order waits for a release's assets to settle:
// a person naming a package wants it generated now.
func TestSettleFor(t *testing.T) {
	t.Parallel()
	if got := settleFor(&Input{}); got != releaseSettles {
		t.Errorf("the order waits %v, want %v", got, releaseSettles)
	}
	if got := settleFor(&Input{Packages: []string{"cloudnative-pg/cloudnative-pg/kubectl-cnpg"}}); got != 0 {
		t.Errorf("a named run waits %v, want nothing", got)
	}
}

// sorted is every package in the state in the order, for a state that holds only what the
// order works through.
func sorted(s *state.State) []*Candidate {
	candidates := fromState(s)
	sortCandidates(candidates)
	return candidates
}
