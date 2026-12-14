package run

import (
	"cmp"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/state"
)

// instanceServer serves a GitLab project's releases a page at a time, the way gitlab.com
// does, and counts the requests.
func instanceServer(t *testing.T, tags []string) (*http.Client, *int) {
	t.Helper()
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if !strings.HasPrefix(r.URL.EscapedPath(), "/api/v4/projects/gitlab-org%2Fcli/releases") {
			http.NotFound(w, r)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		page = max(page, 1)
		size, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		start := min((page-1)*size, len(tags))
		end := min(start+size, len(tags))
		items := make([]map[string]any, 0, end-start)
		for _, tag := range tags[start:end] {
			items = append(items, map[string]any{"tag_name": tag, "name": tag})
		}
		if err := json.NewEncoder(w).Encode(items); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)
	return &http.Client{Transport: toServer{base: srv.URL}}, &requests
}

func gitLabConfig() *aquag2.Config {
	return &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		Name: "gitlab.com/gitlab-org/cli", Type: aquaregistry.PkgInfoTypeGitLabRelease,
		RepoOwner: "gitlab-org", RepoName: "cli",
	}}
}

func walkInstance(t *testing.T, tags []string, want int, held func(string) bool) (*history, int, *Controller) {
	t.Helper()
	client, requests := instanceServer(t, tags)
	c := &Controller{httpClient: client}
	h, err := c.walkHistory(t.Context(), discardLogger(), &state.Package{}, nil,
		&definition{config: gitLabConfig(), held: true}, want, held)
	if err != nil {
		t.Fatal(err)
	}
	return h, *requests, c
}

// A forge instance's releases are read past the first page, to the end of the history.
// gitlab.com/gitlab-org/cli has 177, and a walk reading one page held the newest 100 of them.
func TestWalkHistory_instanceToTheEnd(t *testing.T) {
	t.Parallel()
	h, requests, c := walkInstance(t, versionsDown(177), 30, func(string) bool { return true })
	if len(h.versions) != 177 || !h.end {
		t.Errorf("read %d versions, end %v; want 177, the end", len(h.versions), h.end)
	}
	if requests != 2 || c.pagesRead != 2 {
		t.Errorf("made %d requests and counted %d pages, want 2", requests, c.pagesRead)
	}
}

// A walk of an instance ends once it has found as many missing versions as the turn may try,
// and doesn't take that for the end of the history.
func TestWalkHistory_instanceStopsAtWant(t *testing.T) {
	t.Parallel()
	all := versionsDown(250)
	newest := map[string]bool{}
	for _, v := range all[:120] {
		newest[v] = true
	}
	h, requests, _ := walkInstance(t, all, 5, func(v string) bool { return newest[v] })
	if h.end {
		t.Error("a walk that stopped at its want took itself for the end")
	}
	// The newest 120 are held, so the five missing ones are on the second page.
	if requests != 2 {
		t.Errorf("made %d requests, want 2", requests)
	}
}

// A package the state holds no repository for is generated from this registry's definition
// when it puts the package on a forge instance or gives a GitHub repository, and from nothing
// otherwise.
func TestController_noRepository(t *testing.T) { //nolint:funlen
	t.Parallel()
	giteaNoHost := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		Name: "gitea.com/gitea/tea", Type: aquaregistry.PkgInfoTypeGiteaRelease, RepoOwner: "gitea", RepoName: "tea",
	}}
	mirror := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		Name: "_go/sigsum.org/sigsum-go#cmd/sigsum-key", Type: aquaregistry.PkgInfoTypeGoInstall,
		Path: "sigsum.org/sigsum-go/cmd/sigsum-key", RepoOwner: "sigsum", RepoName: "sigsum-go",
	}}
	releaseElsewhere := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		Name: "example.org/cli", Type: aquaregistry.PkgInfoTypeGitHubRelease, RepoOwner: "example", RepoName: "cli",
	}}
	releaseOwn := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		Name: "example/cli", Type: aquaregistry.PkgInfoTypeGitHubRelease, RepoOwner: "example", RepoName: "cli",
	}}
	// Newer versions published as binaries, whose release would be read from the name's
	// repository rather than the mirror.
	mirrorThenRelease := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		Name: "_go/sigsum.org/sigsum-go#cmd/sigsum-key", Type: aquaregistry.PkgInfoTypeGoInstall,
		Path: "sigsum.org/sigsum-go/cmd/sigsum-key", RepoOwner: "sigsum", RepoName: "sigsum-go",
		VersionOverrides: []*aquaregistry.VersionOverride{
			{VersionConstraints: `semver(">= 2.0.0")`, Type: aquaregistry.PkgInfoTypeGitHubRelease},
			{VersionConstraints: "true"},
		},
	}}
	// The top level an http package, and its versions on gitlab.com: the owner and the name
	// are GitLab's.
	httpThenGitLab := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		Name: "gitlab.com/gitlab-org/cli", Type: "http", URL: "https://example.com/{{.Version}}",
		RepoOwner: "gitlab-org", RepoName: "cli",
		VersionOverrides: []*aquaregistry.VersionOverride{
			{VersionConstraints: "true", Type: aquaregistry.PkgInfoTypeGitLabRelease},
		},
	}}
	gitLabMoved := gitLabConfig()
	gitLabMoved.VersionOverrides = []*aquaregistry.VersionOverride{
		{VersionConstraints: `semver("< 1.0.0")`, RepoOwner: "old"},
		{VersionConstraints: "true"},
	}
	gitLabFiles := gitLabConfig()
	gitLabFiles.VersionOverrides = []*aquaregistry.VersionOverride{
		{VersionConstraints: `semver("< 1.0.0")`, Files: []*aquaregistry.File{{Name: "glab-old"}}},
		{VersionConstraints: "true"},
	}
	// Attestations are looked up in the name's repository too.
	attestedElsewhere := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		Name: "example.org/cli", Type: "http", URL: "https://example.org/{{.Version}}",
		RepoOwner: "example", RepoName: "cli",
		GitHubArtifactAttestations: &aquaregistry.GitHubArtifactAttestations{},
	}}
	// And so are those one environment declares.
	attestedOnWindows := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		Name: "_go/sigsum.org/sigsum-go#cmd/sigsum-key", Type: aquaregistry.PkgInfoTypeGoInstall,
		Path: "sigsum.org/sigsum-go/cmd/sigsum-key", RepoOwner: "sigsum", RepoName: "sigsum-go",
		Overrides: []*aquaregistry.Override{
			{GOOS: "windows", GitHubArtifactAttestations: &aquaregistry.GitHubArtifactAttestations{}},
		},
	}}
	claim := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{Name: "example/cli"}}
	httpNoRepo := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		Name: "example/cli", Type: "http", URL: "https://example.com/{{.Version}}",
	}}
	for name, tc := range map[string]struct {
		pkgName      string
		cfg          *aquag2.Config
		before       bool
		wantDef      bool
		wantTemplate bool
		wantRepo     string
	}{
		"template":             {cfg: templateConfig(), wantTemplate: true},
		"no longer a template": {cfg: httpNoRepo, before: true},
		"no definition":        {cfg: nil},
		"a claim":              {cfg: claim},
		"http without a repo":  {cfg: httpNoRepo},
		"on gitlab.com":        {cfg: gitLabConfig(), before: true, wantDef: true},
		"gitea without a host": {cfg: giteaNoHost},
		"a GitHub mirror":      {cfg: mirror, wantDef: true, wantRepo: "sigsum/sigsum-go"},
		// The release would be read from the name's repository, not the one given.
		"a release elsewhere": {pkgName: "example.org/cli", cfg: releaseElsewhere},
		"its own release":     {cfg: releaseOwn, wantDef: true, wantRepo: "example/cli"},
		// An override can change where a version comes from, and every version has to agree.
		"a mirror, then releases":           {cfg: mirrorThenRelease},
		"http, then gitlab.com":             {cfg: httpThenGitLab},
		"gitlab.com, older versions moved":  {cfg: gitLabMoved},
		"gitlab.com, older versions' files": {cfg: gitLabFiles, wantDef: true},
		"attestations elsewhere":            {pkgName: "example.org/cli", cfg: attestedElsewhere},
		"attestations on one environment":   {cfg: attestedOnWindows},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := &Controller{g2: &definitionRegistry{cfg: tc.cfg}}
			candidate := &Candidate{Name: cmp.Or(tc.pkgName, "example/cli"), Package: &state.Package{Template: tc.before}}
			def, err := c.noRepository(t.Context(), discardLogger(), candidate)
			if err != nil {
				t.Fatal(err)
			}
			if (def != nil) != tc.wantDef {
				t.Errorf("got a definition %v, want %v", def != nil, tc.wantDef)
			}
			if def != nil && (def.config != tc.cfg || !def.held) {
				t.Errorf("the definition to generate from isn't the registry's: %+v", def)
			}
			if candidate.Package.Template != tc.wantTemplate {
				t.Errorf("template is %v, want %v", candidate.Package.Template, tc.wantTemplate)
			}
			repo := ""
			if candidate.Package.RepoOwner != "" {
				repo = candidate.Package.RepoOwner + "/" + candidate.Package.RepoName
			}
			if repo != tc.wantRepo {
				t.Errorf("the state's repository is %q, want %q", repo, tc.wantRepo)
			}
		})
	}
}

// A version of a package on a forge instance whose assets tie is recorded as the instance's,
// not as a GitHub repository the state doesn't hold.
func TestTiedSource(t *testing.T) {
	t.Parallel()
	got := tiedSource(&definition{config: gitLabConfig(), held: true}, &state.Package{})
	if got.Type != aquaregistry.PkgInfoTypeGitLabRelease || got.Host != "gitlab.com" ||
		got.RepoOwner != "gitlab-org" || got.RepoName != "cli" {
		t.Errorf("got %+v, want gitlab-org/cli on gitlab.com", got)
	}
	got = tiedSource(&definition{}, &state.Package{RepoOwner: "cli", RepoName: "cli"})
	if got.Type != aquaregistry.PkgInfoTypeGitHubRelease || got.Host != "" || got.RepoOwner != "cli" {
		t.Errorf("got %+v, want cli/cli on GitHub", got)
	}
}
