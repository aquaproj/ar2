package rename

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	gogithub "github.com/google/go-github/v93/github"
)

// fakeRegistry records what a rename asked it to do.
type fakeRegistry struct {
	// renamed is the definition the rename would write, or nil when the definition
	// already names the new package.
	renamed *aquag2.Config
	// pr is the pull request the rename opened or found open, nil when it had nothing
	// to do.
	pr      *gogithub.PullRequest
	from    string
	to      string
	configs map[string]*aquag2.Config
}

func (f *fakeRegistry) RenamePackage(_ context.Context, _ *slog.Logger, from, to string) (*aquag2.Config, *gogithub.PullRequest, error) {
	f.from, f.to = from, to
	return f.renamed, f.pr, nil
}

func (f *fakeRegistry) Config(_ context.Context, pkgName string) (*aquag2.Config, error) {
	return f.configs[pkgName], nil
}

// fakeCatalogue records the rename it was told about.
type fakeCatalogue struct {
	from  string
	to    string
	cfg   *aquag2.Config
	calls int
}

func (f *fakeCatalogue) Rename(_ context.Context, _ *slog.Logger, from, to string, cfg *aquag2.Config) error {
	f.from, f.to, f.cfg = from, to, cfg
	f.calls++
	return nil
}

// fakeAutoMerger records the pull requests it was asked to turn auto-merge on for.
type fakeAutoMerger struct {
	ids []string
	err error
}

func (f *fakeAutoMerger) EnableAutoMerge(_ context.Context, pullRequestID string) error {
	f.ids = append(f.ids, pullRequestID)
	return f.err
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// The definition first, then the catalogue: what the catalogue lists the package under is a
// projection of the definition, so it is brought to what the rename writes.
func TestController_Rename(t *testing.T) {
	t.Parallel()
	cfg := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		RepoOwner: "anomalyco", RepoName: "opencode",
		Aliases: []*aquaregistry.Alias{{Name: "sst/opencode"}},
	}}
	reg := &fakeRegistry{renamed: cfg, configs: map[string]*aquag2.Config{"anomalyco/opencode": cfg}}
	cat := &fakeCatalogue{}

	if err := New(reg, cat, nil).Rename(t.Context(), discard(),
		"sst/opencode", "anomalyco/opencode"); err != nil {
		t.Fatal(err)
	}
	if reg.from != "sst/opencode" || reg.to != "anomalyco/opencode" {
		t.Errorf("moved %s to %s", reg.from, reg.to)
	}
	// The catalogue is given the definition read from the new name, which is the one
	// carrying the old name as an alias.
	if cat.cfg != cfg {
		t.Error("the catalogue wasn't given the renamed definition")
	}
	if cat.from != "sst/opencode" || cat.to != "anomalyco/opencode" {
		t.Errorf("listed %s as %s", cat.from, cat.to)
	}
}

// A definition that already names the new package is a rename that stopped before the
// catalogue, so the catalogue is still brought up to it.
func TestController_Rename_branchAlreadyThere(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistry{configs: map[string]*aquag2.Config{
		"c/c": {PackageInfo: &aquaregistry.PackageInfo{RepoOwner: "c", RepoName: "c"}},
	}}
	cat := &fakeCatalogue{}
	if err := New(reg, cat, nil).Rename(t.Context(), discard(), "a/a", "c/c"); err != nil {
		t.Fatal(err)
	}
	if cat.calls != 1 {
		t.Errorf("the catalogue was told %d times, want once", cat.calls)
	}
}

// Renaming a package to what it is called is nothing to do, and doing it carefully would
// list it twice and then remove it.
func TestController_Rename_sameName(t *testing.T) {
	t.Parallel()
	cat := &fakeCatalogue{}
	if err := New(&fakeRegistry{}, cat, nil).Rename(t.Context(), discard(), "a/a", "a/a"); err == nil {
		t.Fatal("want an error")
	}
	if cat.calls != 0 {
		t.Error("the catalogue was touched")
	}
}

// A rename a run found merges itself: the definition's pull request is turned over to its
// checks, whether the rename opened it or found it open from an earlier try.
func TestController_Rename_autoMerge(t *testing.T) {
	t.Parallel()
	cfg := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{RepoOwner: "c", RepoName: "c"}}
	reg := &fakeRegistry{
		renamed: cfg,
		pr:      &gogithub.PullRequest{Number: new(7), NodeID: new("PR_7")},
		configs: map[string]*aquag2.Config{"c/c": cfg},
	}
	cat := &fakeCatalogue{}
	merger := &fakeAutoMerger{}
	if err := New(reg, cat, merger).Rename(t.Context(), discard(), "a/a", "c/c"); err != nil {
		t.Fatal(err)
	}
	if len(merger.ids) != 1 || merger.ids[0] != "PR_7" {
		t.Errorf("auto-merge was turned on for %v, want [PR_7]", merger.ids)
	}
	if cat.calls != 1 {
		t.Errorf("the catalogue was told %d times, want once", cat.calls)
	}
}

// Auto-merge that can't be turned on leaves the pull request for a person, and the
// catalogue is brought to the new name all the same.
func TestController_Rename_autoMergeFails(t *testing.T) {
	t.Parallel()
	cfg := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{RepoOwner: "c", RepoName: "c"}}
	reg := &fakeRegistry{
		renamed: cfg,
		pr:      &gogithub.PullRequest{Number: new(7), NodeID: new("PR_7")},
		configs: map[string]*aquag2.Config{"c/c": cfg},
	}
	cat := &fakeCatalogue{}
	merger := &fakeAutoMerger{err: errors.New("auto-merge is not allowed")}
	if err := New(reg, cat, merger).Rename(t.Context(), discard(), "a/a", "c/c"); err != nil {
		t.Fatal(err)
	}
	if cat.calls != 1 {
		t.Errorf("the catalogue was told %d times, want once", cat.calls)
	}
}

// No pull request for the definition, because it already names the new package, is
// nothing to turn auto-merge on for.
func TestController_Rename_autoMergeNoPullRequest(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistry{configs: map[string]*aquag2.Config{
		"c/c": {PackageInfo: &aquaregistry.PackageInfo{RepoOwner: "c", RepoName: "c"}},
	}}
	merger := &fakeAutoMerger{}
	if err := New(reg, &fakeCatalogue{}, merger).Rename(t.Context(), discard(), "a/a", "c/c"); err != nil {
		t.Fatal(err)
	}
	if len(merger.ids) != 0 {
		t.Errorf("auto-merge was turned on for %v", merger.ids)
	}
}
