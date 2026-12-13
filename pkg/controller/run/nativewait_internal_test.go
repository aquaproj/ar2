package run

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/verify"
	"github.com/google/go-cmp/cmp"
	gogithub "github.com/google/go-github/v93/github"
)

// rosetta is the darwin/arm64 entry that runs the darwin/amd64 build through Rosetta 2.
func rosetta() *generate.Asset {
	return &generate.Asset{OS: "darwin", Arch: "arm64", Rosetta2: true, Asset: "b-darwin-amd64.tar.gz"}
}

// releaseVersion is a version picked from a release's asset list whose darwin/arm64 entry runs
// the amd64 build because the release has no arm64 build yet.
func releaseVersion() *version {
	return &version{
		Version:          "v0.13.0",
		Registry:         registryOf(withFiles(signed("darwin", "amd64"), "b"), withFiles(rosetta(), "b"), signed("linux", "amd64")),
		unlisted:         func(_, _ string) bool { return true },
		fromRelease:      true,
		selectedEmulated: map[string]bool{"darwin/arm64": true},
	}
}

// A new release without the arm64 build of macOS that the version before had waits for it,
// rather than being published with the amd64 build through Rosetta 2: comtrya v0.13.0 had its
// aarch64-apple-darwin build three hours after it was published. The entry it no longer has
// doesn't leave it for review, though the one before it was signed.
func TestCompareAgainst_waitsForNative(t *testing.T) {
	t.Parallel()
	v := releaseVersion()
	compareAgainst(discardLogger(), "a/b", v, &comparison{
		tag:    "v0.12.0",
		reg:    registryOf(withFiles(signed("darwin", "amd64"), "b"), withFiles(signed("darwin", "arm64", "cosign"), "b"), signed("linux", "amd64")),
		record: true, now: genTime, pkgName: "a/b",
	})
	if v.NeedsReview {
		t.Errorf("the version is left for review: lost %v, lost signing %v", v.LostEnvironments, v.LostSigning)
	}
	if keys := assetKeys(v.Registry.Assets); !cmp.Equal(keys, []string{"darwin/amd64", "linux/amd64"}) {
		t.Errorf("entries: %v", keys)
	}
	want := &aquag2.Pending{
		Until:        "2026-12-13T23:42:00Z",
		Environments: []*aquag2.PendingEnvironment{{OS: "darwin", Arch: "arm64", From: "v0.12.0", Commands: []string{"b"}}},
	}
	if diff := cmp.Diff(want, v.Registry.Pending); diff != "" {
		t.Errorf("pending (-want +got):\n%s", diff)
	}
}

// The emulation stays where waiting for a native build isn't what the version is for.
func TestCompareAgainst_keepsEmulation(t *testing.T) {
	t.Parallel()
	native := registryOf(signed("darwin", "amd64"), signed("darwin", "arm64"), signed("linux", "amd64"))
	tests := []struct {
		name   string
		before *aquag2.Registry
		record bool
		change func(v *version)
	}{
		{name: "the version before ran the amd64 build too", before: registryOf(signed("darwin", "amd64"), rosetta(), signed("linux", "amd64")), record: true},
		{name: "the version before had no darwin/arm64", before: registryOf(signed("darwin", "amd64"), signed("linux", "amd64")), record: true},
		{name: "filling in the history", before: native},
		{
			// The amd64 build that stands in for a 32-bit ARM one is given while the entries
			// are completed: the release has an arm64 build, which won't change.
			name: "the arm64 build is 32-bit ARM", before: native, record: true,
			change: func(v *version) { v.selectedEmulated = nil },
		},
		{
			name: "supported_envs leave darwin/arm64 out", before: native, record: true,
			change: func(v *version) { v.unlisted = func(_, goarch string) bool { return goarch != "arm64" } },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			v := releaseVersion()
			if tt.change != nil {
				tt.change(v)
			}
			compareAgainst(discardLogger(), "a/b", v, &comparison{
				tag: "v0.12.0", reg: tt.before, record: tt.record, now: genTime, pkgName: "a/b",
			})
			if keys := assetKeys(v.Registry.Assets); !cmp.Equal(keys, []string{"darwin/amd64", "darwin/arm64+emulated", "linux/amd64"}) {
				t.Errorf("entries: %v", keys)
			}
			if v.Registry.Pending != nil {
				t.Errorf("the version waits for %+v", v.Registry.Pending)
			}
		})
	}
}

// An environment the version before waits for counts as covered by the entry it had before,
// and is waited for again from the version that had it.
func TestCompareAgainst_waitsForNativeAgain(t *testing.T) {
	t.Parallel()
	waitedFor := &waitingEnv{
		env:   &aquag2.PendingEnvironment{OS: "darwin", Arch: "arm64", From: "v0.12.0", Commands: []string{"b"}},
		entry: withFiles(signed("darwin", "arm64"), "b"),
	}
	v := releaseVersion()
	compareAgainst(discardLogger(), "a/b", v, &comparison{
		tag: "v0.13.0", reg: registryOf(signed("darwin", "amd64"), signed("linux", "amd64")),
		waiting: []*waitingEnv{waitedFor}, record: true, now: genTime, pkgName: "a/b",
	})
	if v.NeedsReview {
		t.Errorf("the version is left for review: lost %v", v.LostEnvironments)
	}
	if v.Registry.Pending == nil || len(v.Registry.Pending.Environments) != 1 || v.Registry.Pending.Environments[0] != waitedFor.env {
		t.Errorf("the version waits for %+v, not what the one before did", v.Registry.Pending)
	}
}

// Only a version picked from a release's asset list says which environments its release has no
// arm64 build for, and the emulation that stands in for a 32-bit ARM build comes later.
func TestSelectedEmulation(t *testing.T) {
	t.Parallel()
	reg := &generate.Registry{Assets: []*generate.Asset{signed("darwin", "amd64"), rosetta()}}
	if got := selectedEmulation(&generate.Generated{Registry: reg, FromRelease: true}); !cmp.Equal(got, map[string]bool{"darwin/arm64": true}) {
		t.Errorf("from a release: %v", got)
	}
	if got := selectedEmulation(&generate.Generated{Registry: reg}); got != nil {
		t.Errorf("from a template: %v", got)
	}
}

// unreadableRegistry can't read any version.
type unreadableRegistry struct {
	*fakeRegistry
}

func (unreadableRegistry) Version(context.Context, string, string) (*aquag2.Registry, error) {
	return nil, errors.New("unreadable")
}

// An environment that had a native build waits for it until a day before the until, and then
// takes the amd64 build through emulation.
func TestHoldForNative(t *testing.T) {
	t.Parallel()
	pending := &aquag2.Pending{Until: "2026-12-13T23:42:00Z"}
	by := time.Date(2026, 12, 12, 23, 42, 0, 0, time.UTC)
	versions := map[string]*aquag2.Registry{
		"v0.12.0": registryOf(signed("darwin", "arm64")),
		"v0.11.0": registryOf(rosetta()),
	}
	tests := []struct {
		name    string
		from    string
		pending *aquag2.Pending
		now     time.Time
		reg     Registry
		held    bool
	}{
		{name: "before the time", from: "v0.12.0", pending: pending, now: by.Add(-time.Minute), held: true},
		{name: "at the time", from: "v0.12.0", pending: pending, now: by},
		{name: "the version waited for from ran the amd64 build too", from: "v0.11.0", pending: pending, now: genTime},
		{name: "an until that can't be read", from: "v0.12.0", pending: &aquag2.Pending{Until: "soon"}, now: genTime},
		{name: "the version waited for from isn't on the default branch", from: "v0.12.1", pending: pending, now: genTime, held: true},
		{
			name: "the version waited for from can't be read", from: "v0.12.0", pending: pending, now: genTime, held: true,
			reg: unreadableRegistry{&fakeRegistry{}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			reg := tt.reg
			if reg == nil {
				reg = &fakeRegistry{versions: versions}
			}
			c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
			env := &aquag2.PendingEnvironment{OS: "darwin", Arch: "arm64", From: tt.from}
			why, held := c.holdForNative(t.Context(), discardLogger(), "a/b", env, tt.pending, map[string]*aquag2.Registry{}, tt.now)
			if held != tt.held {
				t.Fatalf("held %v, %q", held, why)
			}
			if held && !strings.Contains(why, "2026-12-12T23:42:00Z") {
				t.Errorf("the reason doesn't say when: %q", why)
			}
		})
	}
}

// The pull request publishing a version says which environments wait for a native build, and
// until when.
func TestPrBody_nativeWait(t *testing.T) {
	t.Parallel()
	pending := &aquag2.Pending{
		Until:        "2026-12-13T23:42:00Z",
		Environments: []*aquag2.PendingEnvironment{{OS: "darwin", Arch: "arm64"}, {OS: "linux", Arch: "amd64"}},
	}
	waiting := []*waitingEnv{
		{env: pending.Environments[0], entry: signed("darwin", "arm64")},
		{env: pending.Environments[1], entry: signed("linux", "amd64")},
	}
	v := &version{Version: "v0.13.0", Registry: &aquag2.Registry{Pending: pending}, Waiting: waiting, fromRelease: true}
	body := prBody("a/b", []*version{v}, nil, false, releases{})
	if !strings.Contains(body, "- v0.13.0 darwin/arm64 until 2026-12-12T23:42:00Z\n") || strings.Contains(body, "linux/amd64 until") {
		t.Errorf("the body doesn't say what waits for a native build:\n%s", body)
	}
	v.fromRelease = false
	if body := prBody("a/b", []*version{v}, nil, false, releases{}); strings.Contains(body, "darwin/arm64 until") {
		t.Errorf("a version generated from a template says it waits for a native build:\n%s", body)
	}
}

// The pull request adding environments says which of its entries run the amd64 build through
// emulation, from the file it leaves, entries an earlier try added included.
func TestAddedBody_emulated(t *testing.T) {
	t.Parallel()
	a := &added{
		got: []string{"darwin/arm64", "linux/amd64"},
		reg: registryOf(signed("darwin", "amd64"), rosetta(), signed("linux", "amd64")),
	}
	body := addedBody("v0.13.0", a, nil)
	_, after, ok := strings.Cut(body, "through emulation")
	if !ok || !strings.Contains(after, "- darwin/arm64\n") || strings.Contains(after, "- linux/amd64\n") {
		t.Errorf("the body:\n%s", body)
	}
	a.reg = registryOf(signed("darwin", "amd64"), signed("darwin", "arm64"), signed("linux", "amd64"))
	if body := addedBody("v0.13.0", a, nil); strings.Contains(body, "through emulation") {
		t.Errorf("a native entry is said to be emulated:\n%s", body)
	}
}

// x86_64MachO is the header of a Mach-O executable built for x86_64, and nothing else.
func x86_64MachO() []byte {
	b := make([]byte, 32)
	binary.LittleEndian.PutUint32(b[0:], 0xfeedfacf)
	binary.LittleEndian.PutUint32(b[4:], 0x01000007) // CPU_TYPE_X86_64
	binary.LittleEndian.PutUint32(b[12:], 2)         // MH_EXECUTE
	return b
}

// releaseServer serves a GitHub release of a/b v0.13.0 with a darwin/amd64 build and no
// darwin/arm64 one, and counts the downloads of the build.
func releaseServer(t *testing.T) (*gogithub.Client, *http.Client, *atomic.Int32) {
	t.Helper()
	var downloads atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/repos/a/b/releases/tags/v0.13.0"):
			fmt.Fprintf(w, `{"id": 1, "tag_name": "v0.13.0", "published_at": "2026-11-30T15:24:56Z", "assets": [
				{"id": 2, "name": "b-darwin-amd64", "state": "uploaded", "size": 32, "updated_at": "2026-11-30T15:24:56Z",
				 "browser_download_url": %q}]}`, srv.URL+"/download/b-darwin-amd64")
		case strings.HasSuffix(r.URL.Path, "/repos/a/b/releases/1/assets") && r.URL.Query().Get("page") <= "1":
			fmt.Fprintf(w, `[{"id": 2, "name": "b-darwin-amd64", "size": 32, "updated_at": "2026-11-30T15:24:56Z",
				"browser_download_url": %q}]`, srv.URL+"/download/b-darwin-amd64")
		case r.URL.Path == "/a/b/releases/download/v0.13.0/b-darwin-amd64":
			downloads.Add(1)
			_, _ = w.Write(x86_64MachO())
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(srv.Close)
	gh, err := gogithub.NewClient(gogithub.WithEnterpriseURLs(srv.URL, srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	// Assets are downloaded from github.com, which is the server too.
	client := &http.Client{Transport: toServer{base: srv.URL}}
	return gh, client, &downloads
}

// toServer sends every request to the test server, whatever host it names.
type toServer struct {
	base string
}

func (s toServer) RoundTrip(r *http.Request) (*http.Response, error) {
	u, err := url.Parse(s.base)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = u.Scheme, u.Host
	return http.DefaultTransport.RoundTrip(r) //nolint:wrapcheck
}

// Trying again an arm64 environment of macOS that the release still has only the amd64 build
// for doesn't take that build before the time, nor download it, when the environment had a
// native build before; after the time, or when it never had one, it takes it.
func TestTryEnvironments_holdForNative(t *testing.T) {
	t.Parallel()
	now := time.Now()
	tests := []struct {
		name  string
		from  *generate.Asset
		until time.Time
		held  bool
	}{
		{name: "before the time", from: signed("darwin", "arm64"), until: now.Add(nativeGrace + time.Hour), held: true},
		{name: "after the time", from: signed("darwin", "arm64"), until: now.Add(nativeGrace - time.Hour)},
		{name: "never had a native build", from: rosetta(), until: now.Add(nativeGrace + time.Hour)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gh, client, downloads := releaseServer(t)
			reg := &fakeRegistry{
				config: &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
					Type: aquaregistry.PkgInfoTypeGitHubRelease, RepoOwner: "a", RepoName: "b",
					Format: "raw", Files: []*aquaregistry.File{{Name: "b"}},
				}},
				versions: map[string]*aquag2.Registry{"v0.12.0": registryOf(tt.from)},
			}
			c := New(gh, client, generate.New(gh.Repositories, client), reg, failingAutoMerger{}, verify.New(client, nil), nil)
			published := &aquag2.Registry{
				Assets:  []*generate.Asset{{OS: "darwin", Arch: "amd64", Type: "github_release", RepoOwner: "a", RepoName: "b", Asset: "b-darwin-amd64"}},
				Pending: &aquag2.Pending{Until: tt.until.UTC().Format(time.RFC3339)},
			}
			results, err := c.tryEnvironments(t.Context(), discardLogger(), &Input{}, "a/b", "v0.13.0", published,
				[]*aquag2.PendingEnvironment{{OS: "darwin", Arch: "arm64", From: "v0.12.0"}}, 0)
			if err != nil {
				t.Fatal(err)
			}
			checkHeld(t, results["darwin/arm64"], tt.held, downloads.Load())
		})
	}
}

// checkHeld checks that the environment was held without its asset downloaded, or taken
// through emulation.
func checkHeld(t *testing.T, got *tried, held bool, downloads int32) {
	t.Helper()
	if held {
		if got == nil || len(got.entries) != 0 || got.missing == "" || downloads != 0 {
			t.Errorf("held: %+v, downloads %d", got, downloads)
		}
		return
	}
	if got == nil || firstEntry(got) == nil || !firstEntry(got).Rosetta2 || firstEntry(got).Asset != "b-darwin-amd64" {
		t.Errorf("taken: %+v", got)
	}
}

// Generating a version from a release records the environments the release's asset list has no
// arm64 build for, before the entries are completed.
func TestGenerate_selectedEmulation(t *testing.T) {
	t.Parallel()
	gh, client, _ := releaseServer(t)
	reg := &fakeRegistry{config: &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		Type: aquaregistry.PkgInfoTypeGitHubRelease, RepoOwner: "a", RepoName: "b",
		Format: "raw", Files: []*aquaregistry.File{{Name: "b"}},
	}}}
	c := New(gh, client, generate.New(gh.Repositories, client), reg, failingAutoMerger{}, verify.New(client, nil), nil)
	input := &Input{}
	def, err := c.resolveDefinition(t.Context(), discardLogger(), input, "a/b")
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.generate(t.Context(), discardLogger(), input, def, "a/b", "v0.13.0", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !v.fromRelease || !cmp.Equal(v.selectedEmulated, map[string]bool{"darwin/arm64": true}) {
		t.Errorf("from a release %v, selected emulation %v", v.fromRelease, v.selectedEmulated)
	}
}
