package state_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aquaproj/ar2/pkg/state"
)

// A renamed package keeps what is known about it, including its place in the order: it is
// the same package and has had the same turns.
func TestState_Rename(t *testing.T) {
	t.Parallel()
	s := &state.State{Packages: map[string]*state.Package{
		"sst/opencode": {RepoOwner: "sst", RepoName: "opencode", Stars: 200000, Round: 7},
	}}
	s.Rename("sst/opencode", "anomalyco/opencode")

	if _, ok := s.Packages["sst/opencode"]; ok {
		t.Error("the old name is still held")
	}
	pkg, ok := s.Packages["anomalyco/opencode"]
	if !ok {
		t.Fatal("the new name isn't held")
	}
	if pkg.RepoOwner != "anomalyco" || pkg.RepoName != "opencode" {
		t.Errorf("the repository is %s/%s", pkg.RepoOwner, pkg.RepoName)
	}
	if pkg.Stars != 200000 || pkg.Round != 7 {
		t.Errorf("got %d stars and %d turns, want what it had", pkg.Stars, pkg.Round)
	}
	if s.Renamed["sst/opencode"] != "anomalyco/opencode" {
		t.Errorf("the old name maps to %q", s.Renamed["sst/opencode"])
	}
}

// A package renamed twice has every name it has had pointing at the newest one, so the
// oldest doesn't point at a name the registry has stopped holding.
func TestState_Rename_twice(t *testing.T) {
	t.Parallel()
	s := &state.State{Packages: map[string]*state.Package{
		"a/a": {RepoOwner: "a", RepoName: "a"},
	}}
	s.Rename("a/a", "b/b")
	s.Rename("b/b", "c/c")

	if _, ok := s.Packages["c/c"]; !ok {
		t.Fatal("the newest name isn't held")
	}
	for _, old := range []string{"a/a", "b/b"} {
		if got := s.Renamed[old]; got != "c/c" {
			t.Errorf("%s maps to %q, want the newest name", old, got)
		}
	}
}

// A package the state doesn't hold has nothing to move, and recording the rename anyway
// would keep a name out of the state that nothing had put there.
func TestState_Rename_unknown(t *testing.T) {
	t.Parallel()
	s := &state.State{Packages: map[string]*state.Package{}}
	s.Rename("a/a", "b/b")
	if len(s.Packages) != 0 || len(s.Renamed) != 0 {
		t.Errorf("got %+v and %+v", s.Packages, s.Renamed)
	}
}

// A version indexed again starts over, one taken out leaves nothing behind, and a renamed
// package keeps what it waits for.
func TestState_Wait(t *testing.T) {
	t.Parallel()
	s := state.New()
	if s.Pending != nil {
		t.Fatal("a state built from scratch has an index, so it is never rebuilt")
	}
	s.Wait("sst/opencode", "v1.0.0", time.Now())
	if s.Pending != nil {
		t.Fatal("a state without an index started one, so it is never rebuilt")
	}
	s.Pending = map[string]map[string]*state.Waiting{}
	until := time.Date(2026, 12, 13, 23, 42, 0, 0, time.UTC)
	s.Wait("sst/opencode", "v1.0.0", until)
	s.Pending["sst/opencode"]["v1.0.0"].LastTry = until.Add(-time.Hour)
	s.Wait("sst/opencode", "v1.0.0", until.Add(time.Hour))
	if got := s.Pending["sst/opencode"]["v1.0.0"]; !got.LastTry.IsZero() || !got.Until.Equal(until.Add(time.Hour)) {
		t.Errorf("indexed again: %+v", got)
	}
	s.Packages["sst/opencode"] = &state.Package{}
	s.Rename("sst/opencode", "anomalyco/opencode")
	if _, ok := s.Pending["anomalyco/opencode"]["v1.0.0"]; !ok {
		t.Errorf("the renamed package's index: %+v", s.Pending)
	}
	s.Forget("anomalyco/opencode", "v1.0.0")
	if s.Pending == nil || len(s.Pending) != 0 {
		t.Errorf("after forgetting: %+v", s.Pending)
	}
}

// An empty index is written as one, so that reading it back doesn't rebuild it; a state
// written before the index existed reads as having none.
func TestState_PendingJSON(t *testing.T) {
	t.Parallel()
	s := state.New()
	s.Pending = map[string]map[string]*state.Waiting{}
	path := filepath.Join(t.TempDir(), "state.json")
	if err := state.Write(path, s); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := state.Read(f)
	if err != nil {
		t.Fatal(err)
	}
	if got.Pending == nil {
		t.Error("an empty index read back as none")
	}
	old, err := state.Read(strings.NewReader(`{"schema_version":"0.1.0","packages":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if old.Pending != nil {
		t.Error("a state without an index reads as having one")
	}
}
