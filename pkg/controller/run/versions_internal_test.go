package run

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/google/go-cmp/cmp"
	gogithub "github.com/google/go-github/v93/github"
)

// listing is a repository's releases or tags as a fake GitHub serves them.
type listing struct {
	// tags are the tags, newest first.
	tags []string
	// prerelease says which releases are prereleases.
	prerelease func(tag string) bool
	// failAbove is the page size above which a page is answered 502, as openai/codex's
	// releases are a hundred at a time. Zero serves every size.
	failAbove int
	// noReleases serves no release, so the tags are read.
	noReleases bool
}

// listingServer serves a listing a page at a time, the way GitHub does: the Link header
// names the next page until the last.
func listingServer(t *testing.T, l *listing) (*gogithub.Client, *int) {
	t.Helper()
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if strings.HasSuffix(r.URL.Path, "/releases/latest") {
			l.serveLatest(w, r)
			return
		}
		l.servePage(t, w, r)
	}))
	t.Cleanup(srv.Close)
	gh, err := gogithub.NewClient(gogithub.WithEnterpriseURLs(srv.URL, srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	return gh, &requests
}

func (l *listing) isPrerelease(tag string) bool {
	return l.prerelease != nil && l.prerelease(tag)
}

// serveLatest serves the newest release that isn't a prerelease.
func (l *listing) serveLatest(w http.ResponseWriter, r *http.Request) {
	for _, tag := range l.tags {
		if !l.isPrerelease(tag) {
			fmt.Fprintf(w, `{"tag_name": %q}`, tag)
			return
		}
	}
	http.NotFound(w, r)
}

// servePage serves the page of releases or tags the request asks for.
func (l *listing) servePage(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(page, 1)
	size, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if l.failAbove > 0 && size > l.failAbove {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	tags := l.tags
	if strings.HasSuffix(r.URL.Path, "/releases") && l.noReleases {
		tags = nil
	}
	start := min((page-1)*size, len(tags))
	end := min(start+size, len(tags))
	items := make([]map[string]any, 0, end-start)
	for _, tag := range tags[start:end] {
		items = append(items, map[string]any{"tag_name": tag, "name": tag, "prerelease": l.isPrerelease(tag)})
	}
	if end < len(tags) {
		w.Header().Set("Link", fmt.Sprintf(`<%s%s?page=%d&per_page=%d>; rel="next"`,
			"http://"+r.Host, r.URL.Path, page+1, size))
	}
	if err := json.NewEncoder(w).Encode(items); err != nil {
		t.Error(err)
	}
}

// versionsDown is n versions, newest first.
func versionsDown(n int) []string {
	out := make([]string, n)
	for i := range n {
		out[i] = fmt.Sprintf("v0.%d.0", n-i)
	}
	return out
}

func walk(t *testing.T, l *listing, base *aquaregistry.PackageInfo, want int, held func(string) bool) (*history, int, *Controller) {
	t.Helper()
	gh, requests := listingServer(t, l)
	c := New(gh, nil, nil, &fakeRegistry{}, failingAutoMerger{}, nil, nil)
	h, err := c.walkHistory(t.Context(), discardLogger(), &state.Package{RepoOwner: "loft-sh", RepoName: "vcluster"}, base, &definition{}, want, held)
	if err != nil {
		t.Fatal(err)
	}
	return h, *requests, c
}

// The history is read to its end however deep it goes, and is held when nothing in it is
// missing.
func TestWalkHistory_toTheEnd(t *testing.T) {
	t.Parallel()
	all := versionsDown(1250)
	h, requests, c := walk(t, &listing{tags: all}, nil, 30, func(string) bool { return true })
	if len(h.versions) != 1250 || !h.complete {
		t.Errorf("read %d versions, complete %v; want 1250, complete", len(h.versions), h.complete)
	}
	if requests != 13 || c.pagesRead != 13 {
		t.Errorf("made %d requests and counted %d pages, want 13", requests, c.pagesRead)
	}
}

// A walk ends once it has found as many missing versions as the turn may try, and the
// history isn't held.
func TestWalkHistory_stopsAtWant(t *testing.T) {
	t.Parallel()
	all := versionsDown(1250)
	// The newest 250 are held, and everything older is missing.
	held := func(v string) bool { return slices.Index(all, v) < 250 }
	h, requests, _ := walk(t, &listing{tags: all}, nil, 30, held)
	if len(h.versions) != 280 || h.complete {
		t.Errorf("read %d versions, complete %v; want 280, not complete", len(h.versions), h.complete)
	}
	if requests != 3 {
		t.Errorf("made %d requests, want 3", requests)
	}
	// Read to the end, but something was missing.
	h, _, _ = walk(t, &listing{tags: versionsDown(5)}, nil, 30, func(v string) bool { return v != "v0.1.0" })
	if len(h.versions) != 5 || h.complete {
		t.Errorf("read %d versions, complete %v; want 5, not complete", len(h.versions), h.complete)
	}
}

// A page GitHub fails to serve a hundred at a time is read twenty-five at a time.
func TestWalkHistory_serverError(t *testing.T) {
	t.Parallel()
	h, requests, _ := walk(t, &listing{tags: versionsDown(160), failAbove: 50}, nil, 0, func(string) bool { return true })
	if diff := cmp.Diff(versionsDown(160), h.versions); diff != "" || !h.complete {
		t.Errorf("complete %v (-want +got):\n%s", h.complete, diff)
	}
	// Page one: 1 + 4, page two: 1 + 3, the third of which is the last.
	if requests != 9 {
		t.Errorf("made %d requests, want 9", requests)
	}
}

// A prerelease is left out of a package that has published a stable release, and kept
// when it has published nothing else -- which a first page of prereleases doesn't tell.
func TestWalkHistory_prereleases(t *testing.T) {
	t.Parallel()
	tags := append([]string{}, versionsDown(150)...)
	pre := func(tag string) bool { return slices.Index(tags, tag) < 120 }
	h, _, _ := walk(t, &listing{tags: tags, prerelease: pre}, nil, 0, func(string) bool { return true })
	if diff := cmp.Diff(tags[120:], h.versions); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
	h, _, _ = walk(t, &listing{tags: tags, prerelease: func(string) bool { return true }}, nil, 0, func(string) bool { return true })
	if len(h.versions) != 150 {
		t.Errorf("nothing but prereleases: read %d, want 150", len(h.versions))
	}
}

// A package with no release is read by its tags, and a tag written as a prerelease is
// left out unless every tag is one.
func TestWalkHistory_tags(t *testing.T) {
	t.Parallel()
	tags := []string{"v4.3.0-rc2", "v4.2.0", "v4.2.0-rc1", "v4.1.0"}
	archive := &aquaregistry.PackageInfo{Type: aquaregistry.PkgInfoTypeGitHubArchive}
	h, _, _ := walk(t, &listing{tags: tags, noReleases: true}, archive, 0, func(string) bool { return true })
	if diff := cmp.Diff([]string{"v4.2.0", "v4.1.0"}, h.versions); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
	h, _, _ = walk(t, &listing{tags: []string{"v0.2.0-alpha", "v0.1.0-alpha"}, noReleases: true}, archive, 0, func(string) bool { return true })
	if diff := cmp.Diff([]string{"v0.2.0-alpha", "v0.1.0-alpha"}, h.versions); diff != "" {
		t.Errorf("nothing but prereleases (-want +got):\n%s", diff)
	}
	// A package whose versions are its tags takes every tag.
	h, _, _ = walk(t, &listing{tags: tags}, &aquaregistry.PackageInfo{VersionSource: versionSourceTag}, 0, func(string) bool { return true })
	if diff := cmp.Diff(tags, h.versions); diff != "" {
		t.Errorf("github_tag (-want +got):\n%s", diff)
	}
}
