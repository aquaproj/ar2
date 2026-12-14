package run

import (
	"strings"
	"testing"
	"time"

	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/google/go-cmp/cmp"
)

// firstEntry is the try's first entry, or nil.
func firstEntry(t *tried) *generate.Asset {
	if t == nil || len(t.entries) == 0 {
		return nil
	}
	return t.entries[0]
}

// notes is the lines as notes about the environment's own entry.
func notes(lines ...string) []note {
	out := make([]note, len(lines))
	for i, l := range lines {
		out[i] = note{text: l}
	}
	return out
}

// An environment waited for without a variant takes every entry of its platform when it has
// none of its own: cachix/secretspec's 0.21.1 had one linux/arm64 entry, and 0.22.0 one for
// glibc and one for musl. One with a variant, or one that has its own entry, takes that alone.
func TestPickEntries(t *testing.T) {
	t.Parallel()
	split := entriesOf("darwin/arm64", "linux/arm64/libc=glibc", "linux/arm64/libc=musl", "linux/amd64")
	for _, d := range []struct {
		name string
		env  *aquag2.PendingEnvironment
		want []string
	}{
		{"own entry", &aquag2.PendingEnvironment{OS: "linux", Arch: "amd64"}, []string{"linux/amd64"}},
		{"split", &aquag2.PendingEnvironment{OS: "linux", Arch: "arm64"}, []string{"linux/arm64/libc=glibc", "linux/arm64/libc=musl"}},
		{"variant", &aquag2.PendingEnvironment{OS: "linux", Arch: "arm64", Variants: map[string]string{"libc": "musl"}}, []string{"linux/arm64/libc=musl"}},
		{"variant not there", &aquag2.PendingEnvironment{OS: "linux", Arch: "amd64", Variants: map[string]string{"libc": "musl"}}, []string{}},
		{"none", &aquag2.PendingEnvironment{OS: "windows", Arch: "amd64"}, []string{}},
	} {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			if got := assetKeys(pickEntries(split, d.env)); !cmp.Equal(got, d.want) {
				t.Errorf("got %v, wanted %v", got, d.want)
			}
		})
	}
}

// The entries an environment split into come together, or not at all, and what didn't come is
// said of the entry it is about.
func TestMergeTries(t *testing.T) {
	t.Parallel()
	glibc, musl := entryOf("linux/arm64/libc=glibc"), entryOf("linux/arm64/libc=musl")
	split := func(g, m *tried) []*entryTry {
		return []*entryTry{{asset: glibc, t: g}, {asset: musl, t: m}}
	}

	all := mergeTries("linux/arm64", split(
		&tried{entries: []*generate.Asset{glibc}, review: notes("an attestation it was published with doesn't verify")},
		&tried{entries: []*generate.Asset{musl}},
	))
	if got := assetKeys(all.entries); !cmp.Equal(got, []string{"linux/arm64/libc=glibc", "linux/arm64/libc=musl"}) {
		t.Errorf("entries %v", got)
	}
	if want := []note{{label: "libc=glibc", text: "an attestation it was published with doesn't verify"}}; !cmp.Equal(all.review, want, cmp.AllowUnexported(note{})) {
		t.Errorf("review %+v", all.review)
	}

	missing := mergeTries("linux/arm64", split(
		&tried{entries: []*generate.Asset{glibc}},
		&tried{missing: "status code 404"},
	))
	if len(missing.entries) != 0 || missing.missing != "status code 404" || missing.label != "libc=musl" {
		t.Errorf("one missing: %+v", missing)
	}

	tampered := mergeTries("linux/arm64", split(
		&tried{missing: "status code 404"},
		&tried{tampered: "the digest doesn't match", githubRelease: true},
	))
	if len(tampered.entries) != 0 || tampered.tampered != "the digest doesn't match" || tampered.label != "libc=musl" {
		t.Errorf("one tampered: %+v", tampered)
	}

	own := &tried{entries: []*generate.Asset{entryOf("linux/amd64")}}
	if got := mergeTries("linux/amd64", []*entryTry{{asset: entryOf("linux/amd64"), t: own}}); got != own {
		t.Errorf("one entry under its own key is changed: %+v", got)
	}
}

// A failed check of integrity of an asset other than a GitHub release's is counted entry by
// entry: the glibc build failing once and the musl one once isn't failing twice, a second
// failure stops the wait whatever the other entry came to, and a try that doesn't fail starts
// the count again.
func TestSortTries_split(t *testing.T) {
	t.Parallel()
	glibc, musl := entryOf("linux/arm64/libc=glibc"), entryOf("linux/arm64/libc=musl")
	try := func(g, m *tried) map[string]*tried {
		return map[string]*tried{"linux/arm64": mergeTries("linux/arm64", []*entryTry{{asset: glibc, t: g}, {asset: musl, t: m}})}
	}
	ok := func(a *generate.Asset) *tried { return &tried{entries: []*generate.Asset{a}} }
	bad := &tried{tampered: "the digest doesn't match"}

	w := &state.Waiting{}
	if _, tampered, _ := sortTries(try(bad, ok(musl)), w); len(tampered) != 0 {
		t.Fatalf("tampered after one failure: %v", tampered)
	}
	if _, tampered, _ := sortTries(try(ok(glibc), bad), w); len(tampered) != 0 {
		t.Fatalf("tampered after one failure of each entry: %v", tampered)
	}
	if !cmp.Equal(w.Failed, map[string]bool{"linux/arm64/libc=musl": true}) {
		t.Errorf("failed %v", w.Failed)
	}
	_, tampered, _ := sortTries(try(bad, bad), w)
	if want := map[string]note{"linux/arm64": {label: "libc=musl", text: "the digest doesn't match"}}; !cmp.Equal(tampered, want, cmp.AllowUnexported(note{})) {
		t.Errorf("tampered %v", tampered)
	}

	w = &state.Waiting{Failed: map[string]bool{"linux/arm64/libc=glibc": true}}
	sortTries(try(&tried{missing: "status code 404"}, ok(musl)), w)
	if len(w.Failed) != 0 {
		t.Errorf("a try that didn't fail kept the count: %v", w.Failed)
	}
}

// The entries an environment split into go where generating the version puts them.
func TestWithAdded_split(t *testing.T) {
	t.Parallel()
	generated := entriesOf("darwin/arm64", "linux/arm64/libc=glibc", "linux/arm64/libc=musl", "windows/amd64")
	base := &aquag2.Registry{
		Assets: entriesOf("darwin/arm64", "windows/amd64"),
		Pending: &aquag2.Pending{Until: "2026-12-10T00:00:00Z", Environments: []*aquag2.PendingEnvironment{
			{OS: "linux", Arch: "arm64", From: "v0.21.1"},
		}},
	}
	added := withAdded(base, []string{"linux/arm64"}, nil, map[string]*tried{
		"linux/arm64": {entries: entriesOf("linux/arm64/libc=glibc", "linux/arm64/libc=musl"), order: newGenOrder(generated)},
	})
	if got := assetKeys(added.Assets); !cmp.Equal(got, assetKeys(generated)) {
		t.Errorf("got %v", got)
	}
	if added.Pending != nil {
		t.Errorf("still waiting for %+v", added.Pending)
	}
}

// An entry is held to the one the environment had before even when it splits into variants.
func TestLostSigningOf_split(t *testing.T) {
	t.Parallel()
	before := signed("linux", "arm64", "cosign")
	after := signed("linux", "arm64")
	after.Variants = map[string]string{"libc": "musl"}
	if got := lostSigningOf(before, after); !cmp.Equal(got, []string{"linux/arm64/libc=musl: cosign"}) {
		t.Errorf("got %v", got)
	}
}

// The pull request names the entries an environment split into; one entry under the
// environment's own key is said as it was.
func TestAddedBody_split(t *testing.T) {
	t.Parallel()
	reg := &aquag2.Registry{Assets: entriesOf("linux/amd64", "linux/arm64/libc=glibc", "linux/arm64/libc=musl")}
	a := &added{
		got: []string{"linux/amd64", "linux/arm64"},
		reg: reg,
		results: map[string]*tried{
			"linux/amd64": {entries: entriesOf("linux/amd64"), review: notes("its asset is named unlike the version's other assets")},
			"linux/arm64": {entries: entriesOf("linux/arm64/libc=glibc", "linux/arm64/libc=musl"), review: []note{
				{label: "libc=musl", text: "can be verified with less than in v0.21.1: linux/arm64/libc=musl: cosign"},
			}},
		},
		tampered: map[string]note{"windows/amd64": {text: "the digest doesn't match"}, "linux/386": {label: "libc=musl", text: "the digest doesn't match"}},
	}
	body := addedBody("v0.22.0", a, reviewOf(a))
	for _, want := range []string{
		"- linux/amd64\n",
		"- linux/arm64 (libc=glibc, libc=musl)\n",
		"- linux/amd64: its asset is named unlike the version's other assets\n",
		"- linux/arm64 (libc=musl): can be verified with less than in v0.21.1: linux/arm64/libc=musl: cosign\n",
		"- windows/amd64: the digest doesn't match\n",
		"- linux/386 (libc=musl): the digest doesn't match\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the body doesn't say %q:\n%s", want, body)
		}
	}
}

// What the issue says of an environment that didn't come names the entry it is about, and is
// as it was for one entry under the environment's own key.
func TestExpiredReason_split(t *testing.T) {
	t.Parallel()
	stamp := "2026-12-10T00:00:00Z"
	if got := expiredReason(stamp, &tried{missing: "status code 404", label: "libc=musl"}, nil); got != "it wasn't available by "+stamp+": (libc=musl) status code 404" {
		t.Errorf("got %q", got)
	}
	if got := expiredReason(stamp, &tried{missing: "status code 404"}, nil); got != "it wasn't available by "+stamp+": status code 404" {
		t.Errorf("got %q", got)
	}
}

// An environment a pull request still open adds as the entries it split into isn't said in the
// issue about the ones that didn't come.
func TestExpire_openPullRequestSplit(t *testing.T) {
	t.Parallel()
	file := publishedWaiting(t, "2026-12-10T00:00:00Z")
	path := g2.PackageDir(fakeID) + "/" + file.path
	reg := &fakeRegistry{files: map[string]string{"main:" + path: file.raw}, addedAt: map[string]time.Time{path: genTime}}
	branch, _ := reg.PendingHeadBranch("a/b", "v1.1.0")
	glibc, musl := entryOf("linux/amd64/libc=glibc"), entryOf("linux/amd64/libc=musl")
	glibc.Type, musl.Type = "http", "http"
	added := withAdded(file.reg, []string{"linux/amd64"}, nil, map[string]*tried{
		"linux/amd64": {entries: []*generate.Asset{glibc, musl}},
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
