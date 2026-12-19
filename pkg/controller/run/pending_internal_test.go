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
	"github.com/google/go-cmp/cmp"
	gogithub "github.com/google/go-github/v93/github"
)

// withFiles gives an asset the commands it installs.
func withFiles(a *generate.Asset, names ...string) *generate.Asset {
	for _, name := range names {
		a.Files = append(a.Files, &generate.File{Name: name})
	}
	return a
}

// refusedFor is an exclusion of the amd64 environment whose asset the server refused.
func refusedFor(os string) *verify.Excluded {
	return &verify.Excluded{
		Asset: &generate.Asset{OS: os, Arch: "amd64", Type: "http"}, Reason: "status code 404", Unavailable: true,
	}
}

var genTime = time.Date(2026, 12, 10, 23, 42, 0, 0, time.UTC) //nolint:gochecknoglobals

// A new release missing environments the version before covered, because their assets aren't
// there yet, waits for them instead of being left for review: flutter 3.50.3 had its macOS
// build and not yet the Linux and Windows ones.
func TestCompareAgainst_waits(t *testing.T) {
	t.Parallel()
	before := registryOf(
		withFiles(signed("darwin", "arm64"), "flutter"),
		withFiles(signed("linux", "amd64"), "flutter"),
		withFiles(signed("windows", "amd64"), "flutter"),
	)
	v := &version{
		Version:  "3.50.3",
		Registry: registryOf(withFiles(signed("darwin", "arm64"), "flutter")),
		Excluded: []*verify.Excluded{refusedFor("linux"), refusedFor("windows")},
	}
	compareAgainst(discardLogger(), "flutter/flutter", v, &comparison{
		tag: "3.50.2", reg: before, record: true, now: genTime, pkgName: "flutter/flutter",
	})
	if v.NeedsReview {
		t.Errorf("the version is left for review: lost %v", v.LostEnvironments)
	}
	want := &aquag2.Pending{
		Until: "2026-12-13T23:42:00Z",
		Environments: []*aquag2.PendingEnvironment{
			{OS: "linux", Arch: "amd64", From: "3.50.2", Commands: []string{"flutter"}},
			{OS: "windows", Arch: "amd64", From: "3.50.2", Commands: []string{"flutter"}},
		},
	}
	if diff := cmp.Diff(want, v.Registry.Pending); diff != "" {
		t.Errorf("pending (-want +got):\n%s", diff)
	}
	// Nobody is told about them before they have had the time to come.
	if len(v.Excluded) != 0 {
		t.Errorf("what the issue says is %+v", v.Excluded)
	}
}

// What is there and doesn't work isn't waited for: a build for another arch stays a build for
// another arch.
func TestCompareAgainst_unusableIsNotWaited(t *testing.T) {
	t.Parallel()
	v := &version{
		Version:  "v1.1.0",
		Registry: registryOf(signed("darwin", "arm64")),
		Excluded: []*verify.Excluded{{
			Asset: &generate.Asset{OS: "linux", Arch: "arm64"}, Reason: "the executable isn't built for arm64", Absent: true,
		}},
	}
	compareAgainst(discardLogger(), "a/b", v, &comparison{
		tag: "v1.0.0", reg: registryOf(signed("darwin", "arm64"), signed("linux", "arm64")),
		record: true, now: genTime, pkgName: "a/b",
	})
	if v.Registry.Pending != nil {
		t.Errorf("the version waits for %+v", v.Registry.Pending)
	}
	if !v.NeedsReview || !cmp.Equal(v.LostEnvironments, []string{"linux/arm64"}) {
		t.Errorf("needs review %v, lost %v", v.NeedsReview, v.LostEnvironments)
	}
}

// A version that isn't to be recorded -- filling in the history, a run writing files -- is
// left for review as before.
func TestCompareAgainst_notRecorded(t *testing.T) {
	t.Parallel()
	v := &version{Version: "v1.1.0", Registry: registryOf(signed("darwin", "arm64"))}
	compareAgainst(discardLogger(), "a/b", v, &comparison{
		tag: "v1.0.0", reg: registryOf(signed("darwin", "arm64"), signed("linux", "amd64")), now: genTime,
	})
	if v.Registry.Pending != nil || !v.NeedsReview {
		t.Errorf("pending %+v, needs review %v", v.Registry.Pending, v.NeedsReview)
	}
}

// An environment the version before waits for counts as covered by the entry it had before:
// missing again it is waited for again, from the same version, and come without the signature
// it had there, the version is left for review. aws/aws-cli's builds come late every release.
func TestCompareAgainst_carriesWaiting(t *testing.T) {
	t.Parallel()
	waitedFor := &waitingEnv{
		env:   &aquag2.PendingEnvironment{OS: "linux", Arch: "amd64", From: "2.43.6", Commands: []string{"aws"}},
		entry: withFiles(signed("linux", "amd64", "cosign"), "aws"),
	}
	cmpWith := &comparison{
		tag: "2.43.7", reg: registryOf(signed("darwin", "arm64")), waiting: []*waitingEnv{waitedFor},
		record: true, now: genTime, pkgName: "aws/aws-cli",
	}

	again := &version{
		Version: "2.43.8", Registry: registryOf(signed("darwin", "arm64")),
		Excluded: []*verify.Excluded{refusedFor("linux")},
	}
	compareAgainst(discardLogger(), "aws/aws-cli", again, cmpWith)
	if again.NeedsReview {
		t.Errorf("the version is left for review: lost %v", again.LostEnvironments)
	}
	if again.Registry.Pending == nil || again.Registry.Pending.Environments[0] != waitedFor.env {
		t.Errorf("the version waits for %+v, not what the one before did", again.Registry.Pending)
	}

	unsigned := &version{Version: "2.43.8", Registry: registryOf(signed("darwin", "arm64"), signed("linux", "amd64"))}
	compareAgainst(discardLogger(), "aws/aws-cli", unsigned, cmpWith)
	if !cmp.Equal(unsigned.LostSigning, []string{"linux/amd64: cosign"}) || !unsigned.NeedsReview {
		t.Errorf("lost signing %v, needs review %v", unsigned.LostSigning, unsigned.NeedsReview)
	}
	if len(unsigned.GainedEnvironments) != 0 {
		t.Errorf("an environment waited for is counted as gained: %v", unsigned.GainedEnvironments)
	}
}

// A release is new for the days its environments are waited for, and a tag when it comes after
// everything the registry holds.
func TestNewRelease(t *testing.T) {
	t.Parallel()
	now := genTime
	tests := []struct {
		name      string
		v         *version
		versions  []string
		existing  map[string]struct{}
		wantFresh bool
	}{
		{
			name:      "published an hour ago",
			v:         &version{Version: "v1.0.1", Registry: &aquag2.Registry{PublishedAt: "2026-12-10T22:42:00Z"}},
			wantFresh: true,
		},
		{
			name: "published a week ago",
			v:    &version{Version: "v1.0.1", Registry: &aquag2.Registry{PublishedAt: "2026-12-03T22:42:00Z"}},
		},
		{
			name:      "a tag after everything held",
			v:         &version{Version: "2.43.8", Registry: &aquag2.Registry{}},
			versions:  []string{"2.43.8", "2.43.7"},
			existing:  map[string]struct{}{"2.43.7": {}},
			wantFresh: true,
		},
		{
			name:     "a tag of an older line",
			v:        &version{Version: "v2.29.30", Registry: &aquag2.Registry{}},
			versions: []string{"v2.29.30", "v2.34.22"},
			existing: map[string]struct{}{"v2.34.22": {}},
		},
		{
			name:      "a tag that isn't a version, first in the order",
			v:         &version{Version: "nightly-b", Registry: &aquag2.Registry{}},
			versions:  []string{"nightly-b", "nightly-a"},
			existing:  map[string]struct{}{"nightly-a": {}},
			wantFresh: true,
		},
		{
			name:     "a tag that isn't a version, filling in the history",
			v:        &version{Version: "nightly-a", Registry: &aquag2.Registry{}},
			versions: []string{"nightly-b", "nightly-a"},
			existing: map[string]struct{}{"nightly-b": {}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := newRelease(tt.v, tt.versions, tt.existing, now); got != tt.wantFresh {
				t.Errorf("newRelease = %v, want %v", got, tt.wantFresh)
			}
		})
	}
}

// A tag is new when it comes after everything the registry holds of its major: nodejs/node
// releases a patch of v26 and of the LTS v24 after the next major's prereleases are held.
func TestNewReleaseLines(t *testing.T) {
	t.Parallel()
	held := map[string]struct{}{"v24.12.0": {}, "v26.15.0": {}, "v27.0.0-alpha.0.4.0": {}}
	tests := []struct {
		name      string
		v         *version
		wantFresh bool
	}{
		{
			name:      "a patch of a line below a prerelease of the next",
			v:         &version{Version: "v26.15.1", Registry: &aquag2.Registry{}},
			wantFresh: true,
		},
		{
			name:      "a patch of an LTS line",
			v:         &version{Version: "v24.12.1", Registry: &aquag2.Registry{}},
			wantFresh: true,
		},
		{
			name: "a patch older than one held of its line",
			v:    &version{Version: "v26.14.1", Registry: &aquag2.Registry{}},
		},
		{
			name:      "the release after the prereleases of its line",
			v:         &version{Version: "v27.0.0", Registry: &aquag2.Registry{}},
			wantFresh: true,
		},
		{
			name:      "the first of a new line",
			v:         &version{Version: "v28.0.0", Registry: &aquag2.Registry{}},
			wantFresh: true,
		},
		{
			name: "the first of an old line the registry holds nothing of",
			v:    &version{Version: "v19.0.0", Registry: &aquag2.Registry{}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := newRelease(tt.v, nil, held, genTime); got != tt.wantFresh {
				t.Errorf("newRelease = %v, want %v", got, tt.wantFresh)
			}
		})
	}
}

// What the version held is compared with includes the environments it waits for, read from
// the version they are waited for from; once its until has passed they count as not covered,
// which a person has been told about already.
func TestReviewLostSigning_heldWaiting(t *testing.T) {
	t.Parallel()
	// reviewLostSigning reads the clock, so the until is the clock's.
	now := time.Now()
	until := now.Add(48 * time.Hour).UTC().Truncate(time.Second)
	reg := &fakeRegistry{versions: map[string]*aquag2.Registry{
		"2.43.6": registryOf(withFiles(signed("linux", "amd64"), "aws")),
		"2.43.7": {
			Pending: &aquag2.Pending{
				Until:        until.Format(time.RFC3339),
				Environments: []*aquag2.PendingEnvironment{{OS: "linux", Arch: "amd64", From: "2.43.6", Commands: []string{"aws"}}},
			},
			Assets: []*generate.Asset{signed("darwin", "arm64")},
		},
	}}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	generated := []*version{{
		Version: "2.43.8", Registry: registryOf(signed("darwin", "arm64")),
		Excluded: []*verify.Excluded{refusedFor("linux")},
	}}
	cmpWith, ok := c.heldComparison(t.Context(), discardLogger(), "aws/aws-cli", "2.43.7", now)
	if !ok || len(cmpWith.waiting) != 1 {
		t.Fatalf("readable %v, waiting %+v", ok, cmpWith)
	}
	after, ok := c.heldComparison(t.Context(), discardLogger(), "aws/aws-cli", "2.43.7", until)
	if !ok || len(after.waiting) != 0 {
		t.Errorf("after the until the environments still count: %+v", after)
	}
	c.reviewLostSigning(t.Context(), discardLogger(), "aws/aws-cli", generated,
		[]string{"2.43.8", "2.43.7", "2.43.6"}, map[string]struct{}{"2.43.7": {}, "2.43.6": {}}, true)
	if generated[0].NeedsReview {
		t.Errorf("left for review: lost %v", generated[0].LostEnvironments)
	}
	// It is still waited for, from the version it was waited for from.
	want := []*aquag2.PendingEnvironment{{OS: "linux", Arch: "amd64", From: "2.43.6", Commands: []string{"aws"}}}
	if p := generated[0].Registry.Pending; p == nil || !cmp.Equal(p.Environments, want) {
		t.Errorf("pending: %+v", p)
	}
}

// The pull request says what is waited for and until when, and carries it as a marker the
// index can be rebuilt from.
func TestPrBody_pending(t *testing.T) {
	t.Parallel()
	v := &version{Version: "3.50.3", Registry: &aquag2.Registry{Pending: &aquag2.Pending{
		Until:        "2026-12-13T23:42:00Z",
		Environments: []*aquag2.PendingEnvironment{{OS: "linux", Arch: "amd64"}},
	}}}
	body := prBody("flutter/flutter", []*version{v}, nil, false, releases{})
	if !strings.Contains(body, "These environments "+g2.PendingPhrase+" 2026-12-13T23:42:00Z:") ||
		!strings.Contains(body, "- 3.50.3 linux/amd64\n") {
		t.Errorf("the body doesn't say what is waited for:\n%s", body)
	}
	want := []*pendingRecord{{Package: "flutter/flutter", Versions: map[string]string{"3.50.3": "2026-12-13T23:42:00Z"}}}
	if diff := cmp.Diff(want, parsePendingMarkers(body)); diff != "" {
		t.Errorf("marker (-want +got):\n%s", diff)
	}
	if strings.Contains(prBody("a/b", []*version{{Version: "v1", Registry: &aquag2.Registry{}}}, nil, false, releases{}), "ar2-pending") {
		t.Error("a version that waits for nothing has a marker")
	}
}

// An index lost with the state is rebuilt from the pull requests' markers.
func TestRebuildPending(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistry{descriptions: []string{
		"Generated by ar2.\n\n<!-- ar2-pending: {\"package\":\"flutter/flutter\",\"versions\":{\"3.50.3\":\"2026-12-13T23:42:00Z\"}} -->\n",
		"<!-- ar2-pending: {broken -->",
	}}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	s := indexedState()
	c.rebuildPending(t.Context(), discardLogger(), s, genTime)
	want := map[string]map[string]*state.Waiting{"flutter/flutter": {"3.50.3": {Until: time.Date(2026, 12, 13, 23, 42, 0, 0, time.UTC)}}}
	if diff := cmp.Diff(want, s.Pending); diff != "" {
		t.Errorf("index (-want +got):\n%s", diff)
	}
}

// A version is let go of once nothing is waited for: its file has no record any more, or it
// isn't in the registry and no pull request of it is open.
func TestRetryVersion_letsGo(t *testing.T) {
	t.Parallel()
	path := g2.PackageDir(fakeID) + "/" + aquag2.Path("v1.0.0")
	for name, files := range map[string]map[string]string{
		"no record":     {"main:" + path: "{\"assets\": []}\n"},
		"not published": {},
	} {
		reg := &fakeRegistry{files: files}
		c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
		s := indexedState()
		s.Wait("a/b", "v1.0.0", genTime.Add(time.Hour))
		r := &runState{logger: discardLogger(), input: &Input{State: s}, now: genTime, inFlight: map[string]struct{}{}}
		c.retryVersion(t.Context(), r, "a/b", "v1.0.0", s.Pending["a/b"]["v1.0.0"])
		if len(s.Pending) != 0 {
			t.Errorf("%s: still indexed: %+v", name, s.Pending)
		}
	}
	// One whose pull request is still open is waited for.
	reg := &fakeRegistry{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	s := indexedState()
	s.Wait("a/b", "v1.0.0", genTime.Add(time.Hour))
	branch, _ := reg.VersionHeadBranch("a/b", "v1.0.0")
	r := &runState{logger: discardLogger(), input: &Input{State: s}, now: genTime, inFlight: map[string]struct{}{branch: {}}}
	c.retryVersion(t.Context(), r, "a/b", "v1.0.0", s.Pending["a/b"]["v1.0.0"])
	if len(s.Pending) != 1 {
		t.Error("a version whose pull request is open was let go of")
	}
}

// publishedWaiting is the file of a version published for darwin and waiting for linux.
func publishedWaiting(t *testing.T, until string) *publishedFile {
	t.Helper()
	reg := &aquag2.Registry{
		Pending: &aquag2.Pending{Until: until, Environments: []*aquag2.PendingEnvironment{
			{OS: "linux", Arch: "amd64", From: "v1.0.0", Commands: []string{"b"}},
			{OS: "windows", Arch: "amd64", From: "v1.0.0", Commands: []string{"b"}},
		}},
		Assets: []*generate.Asset{
			{OS: "darwin", Arch: "arm64", Type: "http", URL: "https://example.com/b-darwin-arm64.tar.gz", Checksum: "aa"},
			{OS: "windows", Arch: "arm64", Type: "http", URL: "https://example.com/b-windows-arm64.zip", Checksum: "bb"},
		},
	}
	raw, err := generate.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	return &publishedFile{path: aquag2.Path("v1.1.0"), raw: string(raw), reg: reg}
}

// After the until a version that only reached the registry after it is said without trying,
// and let go of.
func TestRetryVersion_expired(t *testing.T) {
	t.Parallel()
	file := publishedWaiting(t, "2026-12-10T00:00:00Z")
	path := g2.PackageDir(fakeID) + "/" + file.path
	reg := &fakeRegistry{files: map[string]string{"main:" + path: file.raw}, addedAt: map[string]time.Time{path: genTime}}
	issues := &fakeIssues{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	c.UseIssues(issues, nil, "aquaproj", "aqua-registry-g2")
	s := indexedState()
	s.Wait("a/b", "v1.1.0", genTime.Add(-time.Hour))
	r := &runState{logger: discardLogger(), input: &Input{State: s}, now: genTime, inFlight: map[string]struct{}{}}
	c.retryVersion(t.Context(), r, "a/b", "v1.1.0", s.Pending["a/b"]["v1.1.0"])
	if len(s.Pending) != 0 {
		t.Errorf("still indexed: %+v", s.Pending)
	}
	if len(issues.created) != 1 {
		t.Fatalf("%d issues were opened", len(issues.created))
	}
	body := *issues.created[0].Body
	if !strings.Contains(body, "`linux/amd64`: the version was published after 2026-12-10T00:00:00Z") {
		t.Errorf("the issue doesn't say why:\n%s", body)
	}
	records := issuemark.Parse(body)
	want := []*issuemark.Record{{
		Kind: issuemark.KindMissingEnvironment, Package: "a/b",
		Versions:     map[string][]string{"v1.1.0": {"linux/amd64", "windows/amd64"}},
		Environments: map[string][]string{"v1.1.0": {"linux/amd64", "windows/amd64"}},
	}}
	if diff := cmp.Diff(want, records); diff != "" {
		t.Errorf("record (-want +got):\n%s", diff)
	}
}

// An environment a pull request still open adds isn't said when the until passes: that pull
// request is a person's already.
func TestExpire_openPullRequest(t *testing.T) {
	t.Parallel()
	file := publishedWaiting(t, "2026-12-10T00:00:00Z")
	path := g2.PackageDir(fakeID) + "/" + file.path
	reg := &fakeRegistry{files: map[string]string{"main:" + path: file.raw}, addedAt: map[string]time.Time{path: genTime}}
	branch, _ := reg.PendingHeadBranch("a/b", "v1.1.0")
	added := withAdded(file.reg, []string{"linux/amd64"}, nil, map[string]*tried{
		"linux/amd64": {entries: []*generate.Asset{{OS: "linux", Arch: "amd64", Type: "http"}}},
	})
	content, err := marshal(added)
	if err != nil {
		t.Fatal(err)
	}
	reg.files[branch+":"+path] = content
	issues := &fakeIssues{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	c.UseIssues(issues, nil, "aquaproj", "aqua-registry-g2")
	r := &runState{logger: discardLogger(), input: &Input{State: state.New()}, now: genTime, inFlight: map[string]struct{}{branch: {}}}
	c.expire(t.Context(), r, discardLogger(), "a/b", "v1.1.0", file, genTime, &state.Waiting{})
	if len(issues.created) != 1 {
		t.Fatalf("%d issues were opened", len(issues.created))
	}
	body := *issues.created[0].Body
	if strings.Contains(body, "`linux/amd64`") || !strings.Contains(body, "`windows/amd64`") {
		t.Errorf("the issue says the wrong environments:\n%s", body)
	}
}

// What came is added after the entries already there, which stay the bytes they were, and the
// record is taken off once nothing is waited for.
func TestWithAdded(t *testing.T) {
	t.Parallel()
	file := publishedWaiting(t, "2026-12-13T23:42:00Z")
	linux := &generate.Asset{OS: "linux", Arch: "amd64", Type: "http", URL: "https://example.com/b-linux-amd64.tar.gz", Checksum: "cc"}
	windows := &generate.Asset{OS: "windows", Arch: "amd64", Type: "http", URL: "https://example.com/b-windows-amd64.zip", Checksum: "dd"}
	results := map[string]*tried{"linux/amd64": {entries: []*generate.Asset{linux}}, "windows/amd64": {entries: []*generate.Asset{windows}}}

	one := withAdded(file.reg, []string{"linux/amd64"}, nil, results)
	if diff := cmp.Diff([]*generate.Asset{file.reg.Assets[0], linux, file.reg.Assets[1]}, one.Assets); diff != "" {
		t.Errorf("entries (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]*aquag2.PendingEnvironment{file.reg.Pending.Environments[1]}, one.Pending.Environments); diff != "" {
		t.Errorf("still waited for (-want +got):\n%s", diff)
	}
	if len(file.reg.Assets) != 2 || len(file.reg.Pending.Environments) != 2 {
		t.Error("the published file was changed")
	}

	all := withAdded(file.reg, []string{"linux/amd64"}, map[string]note{"windows/amd64": {text: "tampered"}}, results)
	if all.Pending != nil {
		t.Errorf("still waiting for %+v", all.Pending)
	}
	if len(all.Assets) != 3 {
		t.Errorf("entries: %+v", all.Assets)
	}
}

// An asset that fails a check of its integrity is taken for one still uploading the first time,
// unless it is a GitHub release's, which is tried only once its assets have settled.
func TestSortTries(t *testing.T) {
	t.Parallel()
	results := map[string]*tried{
		"linux/amd64":   {tampered: "the digest doesn't match"},
		"linux/arm64":   {tampered: "the signature doesn't verify", githubRelease: true},
		"darwin/arm64":  {entries: []*generate.Asset{{}}},
		"darwin/amd64":  {entries: []*generate.Asset{{}}, review: notes("its asset is named unlike the others")},
		"windows/amd64": {missing: "status code 404"},
	}
	w := &state.Waiting{Failed: map[string]bool{"windows/amd64": true}}
	got, tampered, _ := sortTries(results, w)
	if !cmp.Equal(got, []string{"darwin/amd64", "darwin/arm64"}) {
		t.Errorf("got %v", got)
	}
	if !cmp.Equal(tampered, map[string]note{"linux/arm64": {text: "the signature doesn't verify"}}, cmp.AllowUnexported(note{})) {
		t.Errorf("tampered %v", tampered)
	}
	if !cmp.Equal(w.Failed, map[string]bool{"linux/amd64": true}) {
		t.Errorf("failed %v", w.Failed)
	}
	// The second time it is what it says.
	_, tampered, _ = sortTries(results, w)
	if _, ok := tampered["linux/amd64"]; !ok {
		t.Errorf("tampered the second time: %v", tampered)
	}
}

// recordingAutoMerger remembers what it turned auto-merge on for.
type recordingAutoMerger struct {
	ids []string
}

func (m *recordingAutoMerger) EnableAutoMerge(_ context.Context, id string) error {
	m.ids = append(m.ids, id)
	return nil
}

// The pull request adding what came changes that one file, merges itself, and isn't marked as
// replacing what is published.
func TestAddEnvironments(t *testing.T) {
	t.Parallel()
	reg, merger, file, content := addLinux(t, nil)
	for line := range strings.SplitSeq(file.raw, "\n") {
		if strings.Contains(line, "example.com/b-darwin") && !strings.Contains(content, line) {
			t.Errorf("an entry already there changed: %q", line)
		}
	}
	if !strings.Contains(content, "b-linux-amd64") {
		t.Errorf("the file:\n%s", content)
	}
	if len(merger.ids) != 1 || len(reg.labels) != 0 {
		t.Errorf("auto-merge %v, labels %v", merger.ids, reg.labels)
	}
	if !strings.Contains(reg.body, "- linux/amd64\n") {
		t.Errorf("the body:\n%s", reg.body)
	}
}

// An entry that has to be looked at leaves the pull request for review.
func TestAddEnvironments_review(t *testing.T) {
	t.Parallel()
	reg, merger, _, _ := addLinux(t, []string{"its asset is named unlike the version's other assets"})
	if len(merger.ids) != 0 || !cmp.Equal(reg.labels, []string{g2.NeedsReviewLabel}) {
		t.Errorf("auto-merge %v, labels %v", merger.ids, reg.labels)
	}
}

// addLinux adds linux/amd64 to the file publishedWaiting gives, and returns what was committed.
func addLinux(t *testing.T, review []string) (*fakeRegistry, *recordingAutoMerger, *publishedFile, string) {
	t.Helper()
	file := publishedWaiting(t, "2026-12-13T23:42:00Z")
	reg := &fakeRegistry{}
	merger := &recordingAutoMerger{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	c.UseAutoMerger(merger)
	branch, _ := reg.PendingHeadBranch("a/b", "v1.1.0")
	linux := &tried{
		entries: []*generate.Asset{{OS: "linux", Arch: "amd64", Type: "http", URL: "https://example.com/b-linux-amd64.tar.gz"}},
		review:  notes(review...),
	}
	r := &runState{logger: discardLogger(), input: &Input{State: state.New()}, now: genTime, inFlight: map[string]struct{}{}}
	c.addEnvironments(t.Context(), r, discardLogger(), "a/b", "v1.1.0", &added{
		branch: branch, file: file, base: file, got: []string{"linux/amd64"},
		results: map[string]*tried{"linux/amd64": linux},
	})
	if reg.commitBranch != branch || len(reg.committed) != 1 || reg.committed[0].Path != file.path {
		t.Fatalf("committed %+v to %s", reg.committed, reg.commitBranch)
	}
	if _, ok := r.inFlight[branch]; !ok {
		t.Error("the pull request isn't counted as open")
	}
	return reg, merger, file, reg.committed[0].Content
}

// Without a generation order, insertEntry puts the entry where the selection would have,
// between the entries already there, which keep their order.
func TestInsertEntry(t *testing.T) {
	t.Parallel()
	assets := []*generate.Asset{
		{OS: "darwin", Arch: "amd64"},
		{OS: "linux", Arch: "amd64", Variants: map[string]string{"libc": "musl"}},
	}
	got := insertEntry(append([]*generate.Asset(nil), assets...), &generate.Asset{OS: "darwin", Arch: "arm64"}, nil)
	got = insertEntry(got, &generate.Asset{OS: "linux", Arch: "amd64", Variants: map[string]string{"libc": "glibc"}}, nil)
	got = insertEntry(got, &generate.Asset{OS: "windows", Arch: "amd64"}, nil)
	want := []string{"darwin/amd64", "darwin/arm64", "linux/amd64/libc=glibc", "linux/amd64/libc=musl", "windows/amd64"}
	if keys := assetKeys(got); !cmp.Equal(keys, want) {
		t.Errorf("got %v", keys)
	}
}

// entryOf is an entry for os/arch, "+rosetta2" or "+emulation" marking one an arm64 machine
// runs through emulation, and "/libc=x" giving its libc.
func entryOf(spec string) *generate.Asset {
	spec, emulation := strings.CutSuffix(spec, "+emulation")
	spec, rosetta2 := strings.CutSuffix(spec, "+rosetta2")
	parts := strings.Split(spec, "/")
	a := &generate.Asset{OS: parts[0], Arch: parts[1], Rosetta2: rosetta2, WindowsARMEmulation: emulation}
	if len(parts) == 3 {
		_, libc, _ := strings.Cut(parts[2], "=")
		a.Variants = map[string]string{"libc": libc}
	}
	return a
}

func entriesOf(specs ...string) []*generate.Asset {
	out := make([]*generate.Asset, len(specs))
	for i, s := range specs {
		out[i] = entryOf(s)
	}
	return out
}

func assetKeys(assets []*generate.Asset) []string {
	keys := make([]string, len(assets))
	for i, a := range assets {
		keys[i] = assetKey(a)
		if isEmulated(a) {
			keys[i] += "+emulated"
		}
	}
	return keys
}

// An entry tried again goes where generating the version would put it, which isn't always
// where os, arch and libc put it, and the entries already there keep their order.
func TestInsertEntry_generationOrder(t *testing.T) {
	t.Parallel()
	for name, tc := range generationOrderCases() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			order := newGenOrder(entriesOf(tc.generated...))
			got := entriesOf(tc.file...)
			for _, add := range tc.add {
				got = insertEntry(got, entryOf(add), order)
			}
			if keys := assetKeys(got); !cmp.Equal(keys, tc.want) {
				t.Errorf("got %v, want %v", keys, tc.want)
			}
		})
	}
}

// generationOrderCase is a file, the order generating its version gives, the entries tried
// again that go into it, and the file they make.
type generationOrderCase struct {
	generated []string
	file      []string
	add       []string
	want      []string
}

func generationOrderCases() map[string]generationOrderCase { //nolint:funlen // one case each
	return map[string]generationOrderCase{
		// A definition sending darwin/arm64 to the amd64 build, which the generation adds
		// after the environments supported_envs names.
		"before the emulated entry a definition adds": {
			generated: []string{"darwin/amd64", "linux/amd64", "linux/arm64", "darwin/arm64+rosetta2"},
			file:      []string{"darwin/amd64", "linux/amd64", "darwin/arm64+rosetta2"},
			add:       []string{"linux/arm64"},
			want:      []string{"darwin/amd64", "linux/amd64", "linux/arm64", "darwin/arm64+emulated"},
		},
		// supported_envs naming linux before darwin.
		"in the order of supported_envs": {
			generated: []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64"},
			file:      []string{"linux/amd64", "darwin/amd64", "darwin/arm64"},
			add:       []string{"linux/arm64"},
			want:      []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64"},
		},
		// An asset rule's entry, which the generation appends after the sorted ones.
		"before an asset rule's entry": {
			generated: []string{"darwin/amd64", "linux/amd64", "linux/arm64", "windows/amd64"},
			file:      []string{"darwin/amd64", "linux/amd64", "windows/amd64"},
			add:       []string{"linux/arm64"},
			want:      []string{"darwin/amd64", "linux/amd64", "linux/arm64", "windows/amd64"},
		},
		// windows/arm64's build turned out to be 32-bit ARM, so emulate gave it the amd64
		// build at the end; a native linux/arm64 goes before it.
		"before an entry emulate made": {
			generated: []string{"darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64", "windows/amd64", "windows/arm64"},
			file:      []string{"darwin/amd64", "darwin/arm64", "linux/amd64", "windows/amd64", "windows/arm64+emulation"},
			add:       []string{"linux/arm64"},
			want:      []string{"darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64", "windows/amd64", "windows/arm64+emulated"},
		},
		// The entry tried again is one emulate made: after every generated one.
		"an entry emulate made goes last": {
			generated: []string{"darwin/amd64", "darwin/arm64", "linux/amd64", "windows/amd64"},
			file:      []string{"darwin/amd64", "linux/amd64", "windows/amd64"},
			add:       []string{"darwin/arm64+rosetta2"},
			want:      []string{"darwin/amd64", "linux/amd64", "windows/amd64", "darwin/arm64+emulated"},
		},
		// Several at once, an emulated one with a native one, each where the order puts it.
		"several at once": {
			generated: []string{"darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64", "windows/amd64", "windows/arm64"},
			file:      []string{"linux/amd64", "windows/amd64"},
			add:       []string{"windows/arm64+emulation", "linux/arm64", "darwin/amd64", "darwin/arm64"},
			want:      []string{"darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64", "windows/amd64", "windows/arm64+emulated"},
		},
		// The libc variants of an os and arch in the order the definition's overrides give them.
		"variants in the generated order": {
			generated: []string{"linux/amd64/libc=musl", "linux/amd64/libc=glibc", "linux/arm64"},
			file:      []string{"linux/amd64/libc=musl", "linux/arm64"},
			add:       []string{"linux/amd64/libc=glibc"},
			want:      []string{"linux/amd64/libc=musl", "linux/amd64/libc=glibc", "linux/arm64"},
		},
		// An entry the generation no longer makes is passed over.
		"an entry the generation doesn't make": {
			generated: []string{"darwin/amd64", "linux/amd64", "linux/arm64"},
			file:      []string{"darwin/amd64", "linux/amd64", "freebsd/amd64"},
			add:       []string{"linux/arm64"},
			want:      []string{"darwin/amd64", "linux/amd64", "linux/arm64", "freebsd/amd64"},
		},
		// Nothing the order puts before it: before the first entry it knows.
		"first": {
			generated: []string{"darwin/amd64", "linux/amd64"},
			file:      []string{"freebsd/amd64", "linux/amd64"},
			add:       []string{"darwin/amd64"},
			want:      []string{"freebsd/amd64", "darwin/amd64", "linux/amd64"},
		},
		// The order knows none of the file's entries: at the end.
		"none known": {
			generated: []string{"linux/amd64"},
			file:      []string{"freebsd/amd64", "netbsd/amd64"},
			add:       []string{"linux/amd64"},
			want:      []string{"freebsd/amd64", "netbsd/amd64", "linux/amd64"},
		},
		// An environment the generation made twice is where it made it first, the entry the
		// retry picks.
		"the first of an environment generated twice": {
			generated: []string{"linux/amd64", "darwin/amd64", "linux/amd64"},
			file:      []string{"darwin/amd64"},
			add:       []string{"linux/amd64"},
			want:      []string{"linux/amd64", "darwin/amd64"},
		},
		// darwin/arm64 was given the amd64 build through Rosetta 2 when the version was
		// published, and has a native build now. Its entry reads as one emulate made, ranked
		// last, which doesn't move linux/arm64.
		"an emulated entry that has a native build now": {
			generated: []string{"darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64"},
			file:      []string{"darwin/amd64", "darwin/arm64+rosetta2", "linux/amd64"},
			add:       []string{"linux/arm64"},
			want:      []string{"darwin/amd64", "darwin/arm64+emulated", "linux/amd64", "linux/arm64"},
		},
	}
}

// withAdded places each entry by the order of generating the version that came with it: here
// before the entry Rosetta 2 runs, which the generation puts last and os, arch and libc don't.
func TestWithAdded_generationOrder(t *testing.T) {
	t.Parallel()
	base := &aquag2.Registry{
		Assets:  entriesOf("darwin/amd64", "linux/amd64", "darwin/arm64+rosetta2"),
		Pending: &aquag2.Pending{Until: "2026-12-31T00:00:00Z", Environments: []*aquag2.PendingEnvironment{{OS: "linux", Arch: "arm64", From: "v1.0.0"}}},
	}
	order := newGenOrder(entriesOf("darwin/amd64", "linux/amd64", "linux/arm64", "darwin/arm64+rosetta2"))
	added := withAdded(base, []string{"linux/arm64"}, nil, map[string]*tried{
		"linux/arm64": {entries: []*generate.Asset{entryOf("linux/arm64")}, order: order},
	})
	want := []string{"darwin/amd64", "linux/amd64", "linux/arm64", "darwin/arm64+emulated"}
	if keys := assetKeys(added.Assets); !cmp.Equal(keys, want) {
		t.Errorf("got %v", keys)
	}
	if added.Pending != nil {
		t.Errorf("still waits: %+v", added.Pending)
	}
}

// An environment the definition leaves out for the version through supported_envs isn't waited
// for, and neither is one nothing said about where the entries weren't picked from a release's
// asset list; one a release's list has nothing for is.
func TestCompareAgainst_onlyWhatIsMissing(t *testing.T) {
	t.Parallel()
	before := registryOf(signed("darwin", "arm64"), signed("windows", "amd64"))
	for _, unlisted := range []bool{false, true} {
		generated := &generate.Generated{FromRelease: unlisted}
		v := &version{Version: "v1.1.0", Registry: registryOf(signed("darwin", "arm64")), unlisted: generated.Unlisted}
		compareAgainst(discardLogger(), "a/b", v, &comparison{tag: "v1.0.0", reg: before, record: true, now: genTime, pkgName: "a/b"})
		if waits := v.Registry.Pending != nil; waits != unlisted {
			t.Errorf("unlisted %v: waits %v, lost %v", unlisted, waits, v.LostEnvironments)
		}
		if v.NeedsReview == unlisted {
			t.Errorf("unlisted %v: needs review %v", unlisted, v.NeedsReview)
		}
	}
}

// fakeTry answers what trying again found without anything over the network.
func fakeTry(results map[string]*tried, calls *int) tryFunc {
	return func(_ context.Context, _ *slog.Logger, _ *Input, _, _ string, _ *aquag2.Registry, _ []*aquag2.PendingEnvironment, _ time.Duration) (map[string]*tried, error) {
		*calls++
		return results, nil
	}
}

// A version that was on the default branch before its until is tried once more, and the issue
// says what that found.
func TestExpire_triedOnceMore(t *testing.T) {
	t.Parallel()
	file := publishedWaiting(t, "2026-12-10T00:00:00Z")
	path := g2.PackageDir(fakeID) + "/" + file.path
	reg := &fakeRegistry{addedAt: map[string]time.Time{path: time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)}}
	issues := &fakeIssues{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	c.UseIssues(issues, nil, "aquaproj", "aqua-registry-g2")
	calls := 0
	c.try = fakeTry(map[string]*tried{
		"linux/amd64":   {unusable: "the executable isn't built for amd64"},
		"windows/amd64": {entries: []*generate.Asset{{OS: "windows", Arch: "amd64"}}},
	}, &calls)
	r := &runState{logger: discardLogger(), input: &Input{State: state.New()}, now: genTime, inFlight: map[string]struct{}{}}
	if !c.expire(t.Context(), r, discardLogger(), "a/b", "v1.1.0", file, genTime, &state.Waiting{}) {
		t.Fatal("the expiry wasn't said")
	}
	if calls != 1 || len(issues.created) != 1 {
		t.Fatalf("tried %d times, %d issues", calls, len(issues.created))
	}
	body := *issues.created[0].Body
	for _, want := range []string{
		"`linux/amd64`: it wasn't available by 2026-12-10T23:42:00Z: the executable isn't built for amd64",
		"`windows/amd64`: it wasn't available by 2026-12-10T23:42:00Z, and has come since",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the issue doesn't say %q:\n%s", want, body)
		}
	}
}

// failingIssues can't open or comment on anything.
type failingIssues struct{ fakeIssues }

func (f *failingIssues) Create(context.Context, string, string, gogithub.CreateIssueRequest) (*gogithub.Issue, *gogithub.Response, error) {
	return nil, nil, errors.New("502 Bad Gateway")
}

// What didn't come stays indexed when it couldn't be said, for the next run to say it.
func TestRetryVersion_expiryNotSaid(t *testing.T) {
	t.Parallel()
	file := publishedWaiting(t, "2026-12-10T00:00:00Z")
	path := g2.PackageDir(fakeID) + "/" + file.path
	reg := &fakeRegistry{files: map[string]string{"main:" + path: file.raw}, addedAt: map[string]time.Time{path: genTime}}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	c.UseIssues(&failingIssues{}, nil, "aquaproj", "aqua-registry-g2")
	s := indexedState()
	s.Wait("a/b", "v1.1.0", genTime.Add(-time.Hour))
	r := &runState{logger: discardLogger(), input: &Input{State: s}, now: genTime, inFlight: map[string]struct{}{}}
	c.retryVersion(t.Context(), r, "a/b", "v1.1.0", s.Pending["a/b"]["v1.1.0"])
	if _, ok := s.Pending["a/b"]["v1.1.0"]; !ok {
		t.Error("the version was let go of without its expiry being said")
	}
}

// openRetry is a version waiting for linux/amd64 and windows/amd64 whose pull request adding
// linux/amd64 is open, as pull request 7, and a retry that finds windows/amd64 with an entry
// that needs a look.
type openRetry struct {
	c      *Controller
	reg    *fakeRegistry
	merger *recordingAutoMerger
	s      *state.State
	r      *runState
	branch string
	asked  []*aquag2.PendingEnvironment
}

func newOpenRetry(t *testing.T) *openRetry {
	t.Helper()
	file := publishedWaiting(t, "2026-12-13T23:42:00Z")
	path := g2.PackageDir(fakeID) + "/" + file.path
	o := &openRetry{reg: &fakeRegistry{files: map[string]string{"main:" + path: file.raw}}, merger: &recordingAutoMerger{}}
	o.branch, _ = o.reg.PendingHeadBranch("a/b", "v1.1.0")
	onBranch := withAdded(file.reg, []string{"linux/amd64"}, nil, map[string]*tried{
		"linux/amd64": {entries: []*generate.Asset{{OS: "linux", Arch: "amd64", Type: "http", URL: "https://example.com/b-linux-amd64.tar.gz"}}},
	})
	content, err := marshal(onBranch)
	if err != nil {
		t.Fatal(err)
	}
	o.reg.files[o.branch+":"+path] = content
	o.reg.open = map[string]*gogithub.PullRequest{o.branch: {Number: new(7), NodeID: new("pr7")}}
	o.c = New(ghClient(t), nil, nil, o.reg, failingAutoMerger{}, nil, nil)
	o.c.UseAutoMerger(o.merger)
	o.c.try = func(_ context.Context, _ *slog.Logger, _ *Input, _, _ string, _ *aquag2.Registry, envs []*aquag2.PendingEnvironment, _ time.Duration) (map[string]*tried, error) {
		o.asked = envs
		return map[string]*tried{"windows/amd64": {
			entries: []*generate.Asset{{OS: "windows", Arch: "amd64", Type: "http", URL: "https://example.com/other-windows-amd64.zip"}},
			review:  notes("its asset is named unlike the version's other assets"),
		}}, nil
	}
	o.s = indexedState()
	o.s.Wait("a/b", "v1.1.0", genTime.Add(time.Hour))
	o.r = &runState{logger: discardLogger(), input: &Input{State: o.s}, now: genTime, inFlight: map[string]struct{}{o.branch: {}}}
	return o
}

func (o *openRetry) run(t *testing.T) {
	t.Helper()
	o.c.retryVersion(t.Context(), o.r, "a/b", "v1.1.0", o.s.Pending["a/b"]["v1.1.0"])
}

// While the version's pull request adding environments is open, a retry starts from the file on
// its branch and adds to it. What needs a look isn't pushed to a pull request that may merge
// itself: that one is closed first, and the branch opened again for review, saying everything
// it adds.
func TestRetry_openPullRequest(t *testing.T) {
	t.Parallel()
	o := newOpenRetry(t)
	o.run(t)
	if len(o.asked) != 1 || pendingKey(o.asked[0]) != "windows/amd64" {
		t.Errorf("tried %+v, not only what the branch still waits for", o.asked)
	}
	reg := o.reg
	if reg.commitBranch != o.branch || !cmp.Equal(reg.closed, []int{7}) || reg.created != 1 || reg.fromBranch != o.branch {
		t.Fatalf("committed to %q, closed %v, opened %d from %q", reg.commitBranch, reg.closed, reg.created, reg.fromBranch)
	}
	if committed := reg.committed[0].Content; !containsAll(committed, "b-linux-amd64", "other-windows-amd64") || strings.Contains(committed, `"pending"`) {
		t.Errorf("the file:\n%s", committed)
	}
	o.leftForReview(t)
}

// leftForReview checks the pull request opened again says everything the branch adds, is left
// for review, and doesn't merge itself.
func (o *openRetry) leftForReview(t *testing.T) {
	t.Helper()
	if !containsAll(o.reg.body, "- linux/amd64\n", "- windows/amd64\n", "Auto-merge is off.") {
		t.Errorf("the description:\n%s", o.reg.body)
	}
	if !cmp.Equal(o.reg.labels, []string{g2.NeedsReviewLabel}) || len(o.merger.ids) != 0 {
		t.Errorf("labels %v, auto-merge %v", o.reg.labels, o.merger.ids)
	}
}

// A pull request adding environments that is already left for review takes what needs a look
// as it is.
func TestRetry_openForReview(t *testing.T) {
	t.Parallel()
	o := newOpenRetry(t)
	o.reg.open[o.branch].Labels = []*gogithub.Label{{Name: g2.NeedsReviewLabel}}
	o.run(t)
	if len(o.reg.committed) != 1 || len(o.reg.closed) != 0 || o.reg.created != 0 {
		t.Errorf("committed %d, closed %v, opened %d", len(o.reg.committed), o.reg.closed, o.reg.created)
	}
}

// An environment whose asset failed a check of its integrity is no longer waited for: an issue
// says why, and the pull request taking it out of the file merges itself.
func TestAddEnvironments_tampered(t *testing.T) {
	t.Parallel()
	file := publishedWaiting(t, "2026-12-13T23:42:00Z")
	reg := &fakeRegistry{}
	issues := &fakeIssues{}
	merger := &recordingAutoMerger{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	c.UseIssues(issues, nil, "aquaproj", "aqua-registry-g2")
	c.UseAutoMerger(merger)
	branch, _ := reg.PendingHeadBranch("a/b", "v1.1.0")
	r := &runState{logger: discardLogger(), input: &Input{State: state.New()}, now: genTime, inFlight: map[string]struct{}{}}
	c.addEnvironments(t.Context(), r, discardLogger(), "a/b", "v1.1.0", &added{
		branch: branch, file: file, base: file,
		tampered: map[string]note{"linux/amd64": {text: "the digest of b-linux-amd64.tar.gz doesn't match"}},
	})
	if len(issues.created) != 1 || !strings.Contains(*issues.created[0].Body, "`linux/amd64`: ar2 stopped waiting for it") {
		t.Fatalf("issues: %+v", issues.created)
	}
	content := reg.committed[0].Content
	// It is no longer waited for, and the environment still waited for still is.
	if strings.Contains(content, `"os": "linux"`) || !strings.Contains(content, `"arch": "amd64",
        "from"`) {
		t.Errorf("the file:\n%s", content)
	}
	if len(merger.ids) != 1 || len(reg.labels) != 0 {
		t.Errorf("auto-merge %v, labels %v", merger.ids, reg.labels)
	}
}

// Versions added to the pull request of the versions left for review that wait for environments
// are said in its description, marker and all.
func TestSayPending(t *testing.T) {
	t.Parallel()
	reg := &fakeRegistry{}
	branch, _ := reg.ReviewHeadBranch("a/b")
	reg.open = map[string]*gogithub.PullRequest{branch: {Number: new(3), Body: new("Generated by ar2.\n")}}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	v := &version{Version: "v1.1.0", Registry: &aquag2.Registry{Pending: &aquag2.Pending{
		Until: "2026-12-13T23:42:00Z", Environments: []*aquag2.PendingEnvironment{{OS: "linux", Arch: "amd64"}},
	}}}
	c.sayPending(t.Context(), discardLogger(), "a/b", branch, []*version{v})
	body := reg.edited[3]
	if !strings.HasPrefix(body, "Generated by ar2.\n") || len(parsePendingMarkers(body)) != 1 {
		t.Errorf("the description:\n%s", body)
	}
	if !strings.Contains(unresolvedBody("a/b", []*version{v}, releases{}), "ar2-pending") {
		t.Error("the pull request waiting for a definition doesn't say what its versions wait for")
	}
}

// indexedState is a state that indexes the versions waiting for environments.
func indexedState() *state.State {
	s := state.New()
	s.Pending = map[string]map[string]*state.Waiting{}
	return s
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

// A version tried less than an hour ago isn't tried again, and a GitHub release still uploading
// is left until it settles without counting as tried.
func TestRetryVersion_timing(t *testing.T) {
	t.Parallel()
	file := publishedWaiting(t, "2026-12-13T23:42:00Z")
	path := g2.PackageDir(fakeID) + "/" + file.path
	reg := &fakeRegistry{files: map[string]string{"main:" + path: file.raw}}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	calls := 0
	var answer error
	c.try = func(context.Context, *slog.Logger, *Input, string, string, *aquag2.Registry, []*aquag2.PendingEnvironment, time.Duration) (map[string]*tried, error) {
		calls++
		return map[string]*tried{}, answer
	}
	s := indexedState()
	s.Wait("a/b", "v1.1.0", genTime.Add(time.Hour))
	w := s.Pending["a/b"]["v1.1.0"]
	r := &runState{logger: discardLogger(), input: &Input{State: s}, now: genTime, inFlight: map[string]struct{}{}}

	w.LastTry = genTime.Add(-59 * time.Minute)
	c.retryVersion(t.Context(), r, "a/b", "v1.1.0", w)
	if calls != 0 {
		t.Fatal("tried again within the hour")
	}
	w.LastTry = genTime.Add(-time.Hour)
	answer = &generate.UnsettledReleaseError{}
	c.retryVersion(t.Context(), r, "a/b", "v1.1.0", w)
	if calls != 1 || !w.LastTry.Equal(genTime.Add(-time.Hour)) {
		t.Errorf("tried %d times, last try %v: a release still uploading counted as tried", calls, w.LastTry)
	}
	answer = nil
	c.retryVersion(t.Context(), r, "a/b", "v1.1.0", w)
	if calls != 2 || !w.LastTry.Equal(genTime) {
		t.Errorf("tried %d times, last try %v", calls, w.LastTry)
	}
}

// When a version was last tried is carried over to the next run through the saved state: a
// run less than an hour after the last try doesn't try again, and one an hour after does.
func TestRetryVersion_lastTrySaved(t *testing.T) {
	t.Parallel()
	file := publishedWaiting(t, "2026-12-13T23:42:00Z")
	reg := &fakeRegistry{files: map[string]string{"main:" + g2.PackageDir(fakeID) + "/" + file.path: file.raw}}
	issues := &fakeIssues{}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	c.UseIssues(issues, nil, "aquaproj", "aqua-registry-g2")
	calls := 0
	c.try = func(context.Context, *slog.Logger, *Input, string, string, *aquag2.Registry, []*aquag2.PendingEnvironment, time.Duration) (map[string]*tried, error) {
		calls++
		return map[string]*tried{}, nil
	}
	s := indexedState()
	s.Wait("a/b", "v1.1.0", genTime.Add(24*time.Hour))
	for i, run := range []struct {
		now   time.Time
		calls int
		last  time.Time
	}{
		{now: genTime, calls: 1, last: genTime},
		{now: genTime.Add(59 * time.Minute), calls: 1, last: genTime},
		{now: genTime.Add(retryEvery), calls: 2, last: genTime.Add(retryEvery)},
	} {
		if i > 0 {
			s = savedAndRead(t, s)
		}
		retryOnce(t, c, s, run.now)
		if w := s.Pending["a/b"]["v1.1.0"]; calls != run.calls || !w.LastTry.Equal(run.last) {
			t.Fatalf("run %d at %v: tried %d times, last try %v", i+1, run.now, calls, w.LastTry)
		}
		if len(reg.committed) != 0 || reg.created != 0 || len(issues.created) != 0 {
			t.Fatalf("run %d: committed %d, opened %d, issues %d", i+1, len(reg.committed), reg.created, len(issues.created))
		}
	}
}

// What a branch adds is what it has entries for: an environment an earlier try stopped waiting
// for has none, and isn't said to be added.
func TestAddedSince(t *testing.T) {
	t.Parallel()
	published := &aquag2.Registry{Pending: &aquag2.Pending{Environments: []*aquag2.PendingEnvironment{
		{OS: "linux", Arch: "amd64"}, {OS: "linux", Arch: "arm64"}, {OS: "windows", Arch: "amd64"}, {OS: "darwin", Arch: "amd64"},
	}}}
	branch := &aquag2.Registry{
		Pending: &aquag2.Pending{Environments: []*aquag2.PendingEnvironment{{OS: "darwin", Arch: "amd64"}}},
		Assets:  []*generate.Asset{{OS: "linux", Arch: "amd64"}, {OS: "windows", Arch: "amd64"}},
	}
	got := addedSince(published, branch, map[string]note{"windows/amd64": {text: "the digest doesn't match"}})
	if !cmp.Equal(got, []string{"linux/amd64"}) {
		t.Errorf("got %v", got)
	}
}
