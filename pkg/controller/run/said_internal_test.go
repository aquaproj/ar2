package run

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/issuemark"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/aquaproj/ar2/pkg/verify"
	gogithub "github.com/google/go-github/v93/github"
)

// fakeSearch stands in for the search of the registry's closed issues.
type fakeSearch struct {
	closed  []*gogithub.Issue
	err     error
	queries []string
}

func (f *fakeSearch) Issues(_ context.Context, query string, _ *gogithub.SearchOptions) (*gogithub.IssuesSearchResult, *gogithub.Response, error) {
	f.queries = append(f.queries, query)
	if f.err != nil {
		return nil, nil, f.err
	}
	return &gogithub.IssuesSearchResult{Issues: f.closed}, &gogithub.Response{}, nil
}

// issueAbout is an issue about environments left out of a/b, saying the versions' environments.
func issueAbout(t *testing.T, number int, title string, versions map[string][]*generate.Asset) *gogithub.Issue {
	t.Helper()
	excluded := make([]*excludedVersion, 0, len(versions))
	for version, assets := range versions {
		v := &excludedVersion{version: version}
		for _, a := range assets {
			v.excluded = append(v.excluded, &verify.Excluded{Asset: a, Reason: "something"})
		}
		excluded = append(excluded, v)
	}
	body, err := excludedBody("a/b", excluded)
	if err != nil {
		t.Fatal(err)
	}
	return &gogithub.Issue{Number: new(number), Title: new(title), Body: new(body)}
}

// An environment is said when a record says it with its variants, or, for a record written before
// records told variants apart, says its os/arch.
func TestSaid_has(t *testing.T) {
	t.Parallel()
	s := &said{envs: map[string]map[string]struct{}{}, platforms: map[string]map[string]struct{}{}}
	s.add(&issuemark.Record{
		Versions:     map[string][]string{"v1": {"linux/amd64"}},
		Environments: map[string][]string{"v1": {"linux/amd64/libc=glibc"}},
	})
	s.add(&issuemark.Record{Versions: map[string][]string{"v2": {"linux/amd64"}}})
	for _, c := range []struct {
		version, key string
		want         bool
	}{
		{"v1", "linux/amd64/libc=glibc", true},
		{"v1", "linux/amd64/libc=musl", false},
		{"v1", "darwin/arm64", false},
		{"v2", "linux/amd64/libc=musl", true},
		{"v2", "linux/arm64", false},
		{"v3", "linux/amd64", false},
	} {
		if got := s.has(c.version, c.key); got != c.want {
			t.Errorf("%s %s: got %t", c.version, c.key, got)
		}
	}
}

// askedTry records the environments it is asked to try, and finds none of them.
func askedTry(asked *[]string) tryFunc {
	return func(_ context.Context, _ *slog.Logger, _ *Input, _, _ string, _ *aquag2.Registry, envs []*aquag2.PendingEnvironment, _ time.Duration) (map[string]*tried, error) {
		for _, env := range envs {
			*asked = append(*asked, pendingKey(env))
		}
		return map[string]*tried{}, nil
	}
}

// An environment the open issue has said already -- an asset that failed a check of its
// integrity -- isn't said again when the until passes, nor tried.
func TestExpire_saidAlready(t *testing.T) {
	t.Parallel()
	file := publishedWaiting(t, "2026-12-10T00:00:00Z")
	path := g2.PackageDir(fakeID) + "/" + file.path
	reg := &fakeRegistry{addedAt: map[string]time.Time{path: time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)}}
	open := issueAbout(t, 1, excludedTitle("a/b"), map[string][]*generate.Asset{
		"v1.1.0": {{OS: "windows", Arch: "amd64", Type: "http"}},
		"v1.0.0": {{OS: "linux", Arch: "amd64", Type: "http"}},
	})
	issues := &fakeIssues{open: []*gogithub.Issue{open}}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	c.UseIssues(issues, &fakeSearch{}, "aquaproj", "aqua-registry-g2")
	var asked []string
	c.try = askedTry(&asked)
	r := &runState{logger: discardLogger(), input: &Input{State: state.New()}, now: genTime, inFlight: map[string]struct{}{}}
	if !c.expire(t.Context(), r, discardLogger(), "a/b", "v1.1.0", file, genTime, &state.Waiting{}) {
		t.Fatal("the expiry wasn't said")
	}
	if len(asked) != 1 || asked[0] != "linux/amd64" {
		t.Errorf("tried %v", asked)
	}
	if len(issues.created) != 0 || len(issues.comments[1]) != 1 {
		t.Fatalf("%d issues opened, comments %v", len(issues.created), issues.comments)
	}
	body := issues.comments[1][0]
	if !strings.Contains(body, "`linux/amd64`") || strings.Contains(body, "`windows/amd64`") {
		t.Errorf("the comment says the wrong environments:\n%s", body)
	}
}

// A version whose every environment a closed issue has said -- the expiry said before the state
// was lost, then closed by a person -- is let go of without saying anything, or trying anything.
// A record written before records told variants apart says the os/arch.
func TestExpire_saidInClosedIssue(t *testing.T) {
	t.Parallel()
	file := publishedWaiting(t, "2026-12-10T00:00:00Z")
	path := g2.PackageDir(fakeID) + "/" + file.path
	reg := &fakeRegistry{addedAt: map[string]time.Time{path: time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)}}
	old := `<!-- ar2-issue: {"kind":"missing-environment","package":"a/b","versions":{"v1.1.0":["linux/amd64","windows/amd64"]}} -->`
	title := excludedTitle("a/b")
	search := &fakeSearch{closed: []*gogithub.Issue{
		{Number: new(2), Title: new(title), Body: new("opened about something else")},
		// The search matches words; a title that only shares them isn't this package's.
		issueAbout(t, 3, "a/b/c: the registry can't offer every environment", map[string][]*generate.Asset{
			"v1.1.0": {{OS: "linux", Arch: "amd64"}},
		}),
	}}
	issues := &fakeIssues{comments: map[int][]string{2: {old}}}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	c.UseIssues(issues, search, "aquaproj", "aqua-registry-g2")
	var asked []string
	c.try = askedTry(&asked)
	r := &runState{logger: discardLogger(), input: &Input{State: state.New()}, now: genTime, inFlight: map[string]struct{}{}}
	if !c.expire(t.Context(), r, discardLogger(), "a/b", "v1.1.0", file, genTime, &state.Waiting{}) {
		t.Fatal("the version wasn't let go of")
	}
	if len(asked) != 0 || len(issues.created) != 0 || len(issues.comments[2]) != 1 {
		t.Errorf("tried %v, opened %d, comments %v", asked, len(issues.created), issues.comments)
	}
	want := `repo:aquaproj/aqua-registry-g2 is:issue is:closed label:"missing-environment" in:title "a/b: the registry can't offer every environment"`
	if len(search.queries) != 1 || search.queries[0] != want {
		t.Errorf("searched %q", search.queries)
	}
}

// What the issues have said can't be read: nothing is said, and the version stays for the next
// run.
func TestExpire_saidUnreadable(t *testing.T) {
	t.Parallel()
	file := publishedWaiting(t, "2026-12-10T00:00:00Z")
	path := g2.PackageDir(fakeID) + "/" + file.path
	reg := &fakeRegistry{addedAt: map[string]time.Time{path: genTime}}
	issues := &fakeIssues{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	c.UseIssues(issues, &fakeSearch{err: errors.New("403 rate limit exceeded")}, "aquaproj", "aqua-registry-g2")
	r := &runState{logger: discardLogger(), input: &Input{State: state.New()}, now: genTime, inFlight: map[string]struct{}{}}
	if c.expire(t.Context(), r, discardLogger(), "a/b", "v1.1.0", file, genTime, &state.Waiting{}) {
		t.Error("the version was let go of")
	}
	if len(issues.created) != 0 || len(issues.comments) != 0 {
		t.Error("something was said")
	}
}
