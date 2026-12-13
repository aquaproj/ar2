package run

import (
	"slices"
	"testing"
	"time"

	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/verify"
	"github.com/google/go-cmp/cmp"
)

// armBuild is a Linux entry for arm64 picked from the release's asset list under the name,
// with the variants given as key and value.
func armBuild(name string, kv ...string) *generate.Asset {
	a := &generate.Asset{OS: "linux", Arch: "arm64", Type: "github_release", Asset: name}
	for i := 0; i+1 < len(kv); i += 2 {
		if a.Variants == nil {
			a.Variants = map[string]string{}
		}
		a.Variants[kv[i]] = kv[i+1]
	}
	return withFiles(a, "secretspec")
}

const (
	oldMusl = "secretspec-aarch64-unknown-linux-musl.tar.xz"
	gnu     = "secretspec-aarch64-unknown-linux-gnu.tar.xz"
)

// listed is a version picked from the release's asset list, which has no asset yet for the
// environments it lacks.
func listed(tag string, assets ...*generate.Asset) *version {
	return &version{
		Version: tag, Registry: registryOf(assets...), fromRelease: true,
		unlisted: func(string, string) bool { return true },
	}
}

var muslKey = []*aquag2.PendingEnvironment{{ //nolint:gochecknoglobals
	OS: "linux", Arch: "arm64", Variants: map[string]string{"libc": "musl"}, From: "v0.21.1", Commands: []string{"secretspec"},
}}

func TestCurrentForm(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		asset *generate.Asset
		want  map[string]string
	}{
		{name: "a musl build", asset: armBuild(oldMusl), want: map[string]string{"libc": "musl"}},
		{name: "an alpine build", asset: armBuild("cabal-install-3.10.1.0-aarch64-linux-alpine.tar.xz"), want: map[string]string{"libc": "musl"}},
		{name: "a gnu build", asset: armBuild(gnu)},
		{name: "a name saying no libc", asset: armBuild("gdu_linux_arm64.tgz")},
		{name: "variants of its own", asset: armBuild(oldMusl, "libc", "glibc"), want: map[string]string{"libc": "glibc"}},
		{name: "not Linux", asset: &generate.Asset{OS: "darwin", Arch: "arm64", Asset: "foo-musl-darwin.tar.gz"}},
		{name: "no asset name", asset: &generate.Asset{OS: "linux", Arch: "arm64"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			before := assetKey(tt.asset)
			got := currentForm(tt.asset)
			if diff := cmp.Diff(tt.want, got.Variants); diff != "" {
				t.Errorf("variants (-want +got):\n%s", diff)
			}
			if assetKey(tt.asset) != before {
				t.Errorf("the entry itself changed to %s", assetKey(tt.asset))
			}
		})
	}
}

// A version before generated before the libc variants were read off the asset names gave a
// musl build no variant: cachix/secretspec v0.21.1. A new version with only the gnu build
// doesn't cover it -- a musl machine couldn't run that -- so the musl environment is waited
// for, from v0.21.1, the way it would be from a version that has a libc=musl entry.
func TestCompareAgainst_oldMuslWaits(t *testing.T) {
	t.Parallel()
	for name, v := range map[string]*version{
		"only the gnu build":       listed("v0.22.0", armBuild(gnu, "libc", "glibc")),
		"nothing for the platform": listed("v0.22.0"),
		"a build naming no libc":   listed("v0.22.0", armBuild("secretspec_linux_arm64.tar.gz")),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			compareAgainst(discardLogger(), "cachix/secretspec", v, &comparison{
				tag: "v0.21.1", reg: registryOf(armBuild(oldMusl)), record: true, now: genTime, pkgName: "cachix/secretspec",
			})
			if v.NeedsReview {
				t.Errorf("left for review: lost %v", v.LostEnvironments)
			}
			if p := v.Registry.Pending; p == nil || !cmp.Equal(p.Environments, muslKey) {
				t.Errorf("pending: %+v", p)
			}
		})
	}
}

// Not waited for, the musl environment is lost, and the version is left for review.
func TestCompareAgainst_oldMuslNotRecorded(t *testing.T) {
	t.Parallel()
	v := listed("v0.22.0", armBuild(gnu, "libc", "glibc"))
	compareAgainst(discardLogger(), "cachix/secretspec", v, &comparison{
		tag: "v0.21.1", reg: registryOf(armBuild(oldMusl)), now: genTime, pkgName: "cachix/secretspec",
	})
	if !v.NeedsReview || !cmp.Equal(v.LostEnvironments, []string{"linux/arm64/libc=musl"}) {
		t.Errorf("needs review %v, lost %v", v.NeedsReview, v.LostEnvironments)
	}
}

// A new version with a musl build covers it, and nothing else changes from how it was.
func TestCompareAgainst_oldMuslCovered(t *testing.T) {
	t.Parallel()
	for name, v := range map[string]*version{
		"glibc and musl": listed("v0.22.0", armBuild(gnu, "libc", "glibc"), armBuild(oldMusl, "libc", "musl")),
		"musl alone":     listed("v0.22.0", armBuild(oldMusl, "libc", "musl")),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			compareAgainst(discardLogger(), "cachix/secretspec", v, &comparison{
				tag: "v0.21.1", reg: registryOf(armBuild(oldMusl)), record: true, now: genTime, pkgName: "cachix/secretspec",
			})
			if v.NeedsReview || v.Registry.Pending != nil || len(v.GainedEnvironments) != 0 {
				t.Errorf("needs review %v (lost %v), pending %+v, gained %v",
					v.NeedsReview, v.LostEnvironments, v.Registry.Pending, v.GainedEnvironments)
			}
		})
	}
}

// An old entry whose name says no libc is compared as it was: a variant-less entry any entry
// of the platform covers.
func TestCompareAgainst_noLibcNameAsBefore(t *testing.T) {
	t.Parallel()
	v := listed("v1.1.0", armBuild("gdu_linux_arm64.tgz", "libc", "glibc"))
	compareAgainst(discardLogger(), "dundee/gdu", v, &comparison{
		tag: "v1.0.0", reg: registryOf(armBuild("gdu_linux_arm64_static.tgz")), record: true, now: genTime, pkgName: "dundee/gdu",
	})
	if v.NeedsReview || v.Registry.Pending != nil {
		t.Errorf("needs review %v (lost %v), pending %+v", v.NeedsReview, v.LostEnvironments, v.Registry.Pending)
	}
}

// A version generated from its definition rather than a release's asset list writes no libc
// variant from the asset names today either -- haskell/cabal/cabal-install's alpine builds --
// so it is compared as it was: the same entry covers it, and one the server refused is waited
// for as the environment it was.
func TestCompareAgainst_notFromReleaseAsBefore(t *testing.T) {
	t.Parallel()
	alpine := func() *generate.Asset {
		return withFiles(&generate.Asset{
			OS: "linux", Arch: "amd64", Type: "http", Asset: "cabal-install-3.18.2.0-x86_64-linux-alpine.tar.xz",
		}, "cabal")
	}
	same := &version{Version: "3.18.2.0", Registry: registryOf(alpine())}
	compareAgainst(discardLogger(), "haskell/cabal/cabal-install", same, &comparison{
		tag: "3.18.1.0", reg: registryOf(alpine()), record: true, now: genTime, pkgName: "haskell/cabal/cabal-install",
	})
	if same.NeedsReview || same.Registry.Pending != nil {
		t.Errorf("needs review %v (lost %v), pending %+v", same.NeedsReview, same.LostEnvironments, same.Registry.Pending)
	}

	refused := &version{
		Version: "3.18.2.0", Registry: registryOf(), Excluded: []*verify.Excluded{refusedFor("linux")},
	}
	compareAgainst(discardLogger(), "haskell/cabal/cabal-install", refused, &comparison{
		tag: "3.18.1.0", reg: registryOf(alpine()), record: true, now: genTime, pkgName: "haskell/cabal/cabal-install",
	})
	want := []*aquag2.PendingEnvironment{{OS: "linux", Arch: "amd64", From: "3.18.1.0", Commands: []string{"cabal"}}}
	if p := refused.Registry.Pending; refused.NeedsReview || p == nil || !cmp.Equal(p.Environments, want) {
		t.Errorf("needs review %v (lost %v), pending %+v", refused.NeedsReview, refused.LostEnvironments, p)
	}
}

// The old musl entry named no variant, so every machine of the platform used it: both entries
// the platform split into are held to its signing, the glibc one too.
func TestCompareAgainst_oldMuslSigningSplit(t *testing.T) {
	t.Parallel()
	old := armBuild(oldMusl)
	old.Cosign = signed("linux", "arm64", "cosign").Cosign
	v := listed("v0.22.0", armBuild(gnu, "libc", "glibc"), armBuild(oldMusl, "libc", "musl"))
	compareAgainst(discardLogger(), "cachix/secretspec", v, &comparison{
		tag: "v0.21.1", reg: registryOf(old), record: true, now: genTime, pkgName: "cachix/secretspec",
	})
	want := []string{
		"linux/arm64/libc=glibc: cosign (linux/arm64 in the version before)",
		"linux/arm64/libc=musl: cosign (linux/arm64 in the version before)",
	}
	if diff := cmp.Diff(want, v.LostSigning); diff != "" || !v.NeedsReview {
		t.Errorf("needs review %v, lost signing (-want +got):\n%s", v.NeedsReview, diff)
	}
}

// waitingMusl is v0.22.0, published with the gnu build and waiting for the musl one from
// v0.21.1's entry that named no variant.
func waitingMusl(assets ...*generate.Asset) *comparison {
	old := armBuild(oldMusl)
	old.Cosign = signed("linux", "arm64", "cosign").Cosign
	return &comparison{
		tag: "v0.22.0", reg: registryOf(assets...),
		waiting: []*waitingEnv{{env: muslKey[0], entry: old}},
		record:  true, now: genTime, pkgName: "cachix/secretspec",
	}
}

// The next version compared with one that waits for the musl environment still counts it:
// without a musl build it waits for it again from the same version, or is left for review.
func TestCompareAgainst_carriesOldMusl(t *testing.T) {
	t.Parallel()
	again := listed("v0.22.1", armBuild(gnu, "libc", "glibc"))
	compareAgainst(discardLogger(), "cachix/secretspec", again, waitingMusl(armBuild(gnu, "libc", "glibc")))
	if again.NeedsReview {
		t.Errorf("left for review: lost %v", again.LostEnvironments)
	}
	if p := again.Registry.Pending; p == nil || len(p.Environments) != 1 || p.Environments[0] != muslKey[0] {
		t.Errorf("pending: %+v", p)
	}

	notRecorded := listed("v0.22.1", armBuild(gnu, "libc", "glibc"))
	cmpWith := waitingMusl(armBuild(gnu, "libc", "glibc"))
	cmpWith.record = false
	compareAgainst(discardLogger(), "cachix/secretspec", notRecorded, cmpWith)
	if !cmp.Equal(notRecorded.LostEnvironments, []string{"linux/arm64/libc=musl"}) {
		t.Errorf("lost %v", notRecorded.LostEnvironments)
	}

	covered := listed("v0.22.1", armBuild(gnu, "libc", "glibc"), armBuild(oldMusl, "libc", "musl"))
	compareAgainst(discardLogger(), "cachix/secretspec", covered, waitingMusl(armBuild(gnu, "libc", "glibc")))
	if covered.NeedsReview || covered.Registry.Pending != nil {
		t.Errorf("needs review %v (lost %v), pending %+v", covered.NeedsReview, covered.LostEnvironments, covered.Registry.Pending)
	}
}

// The old musl entry a version waits for doesn't stand in for the version's own entry of the
// platform in what signing is compared with, and doesn't make the platform count as gained.
func TestCompareAgainst_carriedOldMuslSigningAndGained(t *testing.T) {
	t.Parallel()
	plain := func() *generate.Asset { return armBuild("secretspec_linux_arm64.tar.gz") }
	v := listed("v0.22.1", plain(), armBuild(oldMusl, "libc", "musl"))
	compareAgainst(discardLogger(), "cachix/secretspec", v, waitingMusl(plain()))
	if len(v.LostSigning) != 0 {
		t.Errorf("lost signing %v", v.LostSigning)
	}

	gained := listed("v0.22.1", armBuild(gnu, "libc", "glibc"), armBuild(oldMusl, "libc", "musl"))
	compareAgainst(discardLogger(), "cachix/secretspec", gained, waitingMusl())
	if len(gained.GainedEnvironments) != 0 || gained.NeedsReview {
		t.Errorf("gained %v, needs review %v (lost %v)", gained.GainedEnvironments, gained.NeedsReview, gained.LostEnvironments)
	}
}

// An environment waited for under no variant before this change -- from an old musl entry --
// is carried and tried as it was: any entry of the platform covers it, and every one is added.
func TestCompareAgainst_variantlessWaitAsBefore(t *testing.T) {
	t.Parallel()
	cmpWith := &comparison{
		tag: "v0.22.0", reg: registryOf(),
		waiting: []*waitingEnv{{
			env:   &aquag2.PendingEnvironment{OS: "linux", Arch: "arm64", From: "v0.21.1", Commands: []string{"secretspec"}},
			entry: armBuild(oldMusl),
		}},
		record: true, now: genTime, pkgName: "cachix/secretspec",
	}
	v := listed("v0.22.1", armBuild(gnu, "libc", "glibc"))
	compareAgainst(discardLogger(), "cachix/secretspec", v, cmpWith)
	if v.NeedsReview || v.Registry.Pending != nil {
		t.Errorf("needs review %v (lost %v), pending %+v", v.NeedsReview, v.LostEnvironments, v.Registry.Pending)
	}

	generated := []*generate.Asset{armBuild(gnu, "libc", "glibc"), armBuild(oldMusl, "libc", "musl")}
	if got := pickEntries(generated, cmpWith.waiting[0].env); len(got) != 2 {
		t.Errorf("entries tried: %v", assetKeys(got))
	}
}

// What comes for a libc=musl wait is the musl entry alone, as for any environment waited for
// with a variant.
func TestPickEntries_muslWait(t *testing.T) {
	t.Parallel()
	generated := []*generate.Asset{armBuild(gnu, "libc", "glibc"), armBuild(oldMusl, "libc", "musl")}
	if got := assetKeys(pickEntries(generated, muslKey[0])); !cmp.Equal(got, []string{"linux/arm64/libc=musl"}) {
		t.Errorf("entries tried: %v", got)
	}
	if got := pickEntries(generated[:1], muslKey[0]); len(got) != 0 {
		t.Errorf("the gnu build is taken for the musl environment: %v", assetKeys(got))
	}
}

// The version a libc=musl wait is from has the musl build under no variant: it is found there,
// both to carry the wait to the next version and to compare what comes for it with.
func TestHeldEntryFor(t *testing.T) {
	t.Parallel()
	old := armBuild(oldMusl)
	from := registryOf(old)
	if got := heldEntryFor(from, "linux/arm64/libc=musl"); got != old {
		t.Errorf("found %+v", got)
	}
	if got := heldEntryFor(from, "linux/arm64"); got != old {
		t.Errorf("the variant-less wait found %+v", got)
	}
	if got := heldEntryFor(from, "linux/arm64/libc=glibc"); got != nil {
		t.Errorf("the glibc wait found %+v", got)
	}
}

func TestHeldComparison_oldMusl(t *testing.T) {
	t.Parallel()
	now := time.Now()
	until := now.Add(48 * time.Hour).UTC().Truncate(time.Second)
	reg := &fakeRegistry{versions: map[string]*aquag2.Registry{
		"v0.21.1": registryOf(armBuild(oldMusl)),
		"v0.22.0": {
			Pending: &aquag2.Pending{Until: until.Format(time.RFC3339), Environments: muslKey},
			Assets:  []*generate.Asset{armBuild(gnu, "libc", "glibc")},
		},
	}}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	cmpWith, ok := c.heldComparison(t.Context(), discardLogger(), "cachix/secretspec", "v0.22.0", now)
	if !ok || len(cmpWith.waiting) != 1 || cmpWith.waiting[0].entry.Asset != oldMusl {
		t.Fatalf("readable %v, waiting %+v", ok, cmpWith)
	}
}

// What comes for a libc=musl wait is compared with the old musl build it waited from.
func TestReviewEntry_oldMusl(t *testing.T) {
	t.Parallel()
	old := armBuild(oldMusl)
	old.Cosign = signed("linux", "arm64", "cosign").Cosign
	reg := &fakeRegistry{versions: map[string]*aquag2.Registry{"v0.21.1": registryOf(old)}}
	c := New(ghClient(t), nil, nil, reg, failingAutoMerger{}, nil, nil)
	published := registryOf(armBuild(gnu, "libc", "glibc"))
	got := c.reviewEntry(t.Context(), discardLogger(), "cachix/secretspec", muslKey[0], "v0.22.0", published,
		armBuild(oldMusl, "libc", "musl"), map[string]*aquag2.Registry{})
	if !slices.Contains(got, "can be verified with less than in v0.21.1: linux/arm64/libc=musl: cosign") {
		t.Errorf("review: %q", got)
	}
}
