package run

import (
	"testing"

	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/google/go-cmp/cmp"
)

// A release that publishes one build for a platform it had a glibc and a musl build of
// before has its libc environments waited for, as any environment whose asset isn't there
// yet: the entry naming no variant doesn't count as either of them.
func TestCompareAgainst_mergedWaits(t *testing.T) {
	t.Parallel()
	v := listed("v0.23.0", armBuild("secretspec_linux_arm64.tar.gz"))
	compareAgainst(discardLogger(), "cachix/secretspec", v, &comparison{
		tag: "v0.22.0", reg: registryOf(armBuild(gnu, "libc", "glibc"), armBuild(oldMusl, "libc", "musl")),
		record: true, now: genTime, pkgName: "cachix/secretspec",
	})
	if v.NeedsReview {
		t.Errorf("left for review: lost %v, lost signing %v", v.LostEnvironments, v.LostSigning)
	}
	p := v.Registry.Pending
	if p == nil {
		t.Fatal("waits for nothing")
	}
	if diff := cmp.Diff([]string{"linux/arm64/libc=glibc", "linux/arm64/libc=musl"}, pendingKeys(p.Environments)); diff != "" {
		t.Errorf("waited for (-want +got):\n%s", diff)
	}
}

// pendingKeys is the environments waited for, as assetKey says them.
func pendingKeys(envs []*aquag2.PendingEnvironment) []string {
	out := make([]string, len(envs))
	for i, env := range envs {
		out[i] = pendingKey(env)
	}
	return out
}

// signingCase is a version compared with the one before it and what it lost.
type signingCase struct {
	name         string
	older, newer *aquag2.Registry
	want         []string
}

func testLostSigning(t *testing.T, tests []signingCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if diff := cmp.Diff(tt.want, lostSigning(tt.older, tt.newer)); diff != "" {
				t.Errorf("what was lost is wrong (-want +got):\n%s", diff)
			}
		})
	}
}

// An entry with no entry of its own environment in the version before is held to the entry of
// its platform that named no variant.
func TestLostSigning_split(t *testing.T) {
	t.Parallel()
	testLostSigning(t, []signingCase{
		{
			// The entry that named no variant was every machine's, so each entry it split
			// into is held to it.
			name:  "split into variants",
			older: registryOf(signed("linux", "amd64", "cosign", "github_artifact_attestations")),
			newer: registryOf(
				libc(signed("linux", "amd64", "cosign", "github_artifact_attestations"), "glibc"),
				libc(signed("linux", "amd64", "cosign"), "musl"),
			),
			want: []string{"linux/amd64/libc=musl: github_artifact_attestations (linux/amd64 in the version before)"},
		},
		{
			name:  "split into variants, one of which isn't there yet",
			older: registryOf(signed("linux", "amd64", "cosign")),
			newer: registryOf(libc(signed("linux", "amd64"), "glibc")),
			want:  []string{"linux/amd64/libc=glibc: cosign (linux/amd64 in the version before)"},
		},
		{
			name:  "split into variants and kept the signing",
			older: registryOf(signed("linux", "amd64", "cosign")),
			newer: registryOf(libc(signed("linux", "amd64", "cosign"), "glibc"), libc(signed("linux", "amd64", "cosign"), "musl")),
		},
		{
			// An environment that only changed variants has nothing to be held to.
			name:  "a variant changed to another",
			older: registryOf(libc(signed("linux", "amd64", "cosign"), "musl")),
			newer: registryOf(libc(signed("linux", "amd64"), "glibc")),
		},
		{
			// Which variant it is doesn't matter, nor which os.
			name:  "split into a variant other than libc",
			older: registryOf(signed("windows", "amd64", "cosign")),
			newer: registryOf(withVariants(signed("windows", "amd64"), map[string]string{"msvc": "true"})),
			want:  []string{"windows/amd64/msvc=true: cosign (windows/amd64 in the version before)"},
		},
		{
			name:  "another platform's entry naming no variant",
			older: registryOf(signed("linux", "arm64", "cosign")),
			newer: registryOf(libc(signed("linux", "amd64"), "glibc")),
		},
	})
}

// An entry naming no variant with no entry of its own environment in the version before is
// held to the entries of its platform that named one, but whose environment it no longer has.
func TestLostSigning_merged(t *testing.T) {
	t.Parallel()
	testLostSigning(t, []signingCase{
		{
			// The entry naming no variant serves the machines of both, so what either had
			// it has to have.
			name: "merged from variants",
			older: registryOf(
				libc(signed("linux", "amd64", "cosign", "slsa_provenance"), "glibc"),
				libc(signed("linux", "amd64", "cosign"), "musl"),
			),
			newer: registryOf(signed("linux", "amd64")),
			want: []string{
				"linux/amd64: cosign (linux/amd64/libc=glibc, linux/amd64/libc=musl in the version before)",
				"linux/amd64: slsa_provenance (linux/amd64/libc=glibc in the version before)",
			},
		},
		{
			name:  "merged from the one variant the version before had",
			older: registryOf(libc(signed("linux", "amd64", "minisign"), "musl")),
			newer: registryOf(signed("linux", "amd64")),
			want:  []string{"linux/amd64: minisign (linux/amd64/libc=musl in the version before)"},
		},
		{
			name:  "merged and kept the signing",
			older: registryOf(libc(signed("linux", "amd64", "cosign"), "glibc"), libc(signed("linux", "amd64", "cosign"), "musl")),
			newer: registryOf(signed("linux", "amd64", "cosign")),
		},
		{
			// The machines of the variant the newer version still has use its entry, and it
			// is held to theirs alone.
			name: "merged beside a variant the newer version still has",
			older: registryOf(
				libc(signed("linux", "amd64", "slsa_provenance"), "glibc"),
				libc(signed("linux", "amd64", "cosign"), "musl"),
			),
			newer: registryOf(signed("linux", "amd64"), libc(signed("linux", "amd64", "cosign"), "musl")),
			want:  []string{"linux/amd64: slsa_provenance (linux/amd64/libc=glibc in the version before)"},
		},
	})
}

func libc(a *generate.Asset, value string) *generate.Asset {
	return withVariants(a, map[string]string{"libc": value})
}

// A version whose build split into a glibc and a musl one, and whose musl one lost a
// signature, is left for review saying which entry it was held to.
func TestCheckSigning_split(t *testing.T) {
	t.Parallel()
	versions := []*version{
		{Version: "v0.22.0", Registry: registryOf(
			libc(signed("linux", "amd64", "github_artifact_attestations"), "glibc"),
			libc(signed("linux", "amd64"), "musl"),
		)},
	}
	checkSigning(discardLogger(), "cachix/secretspec", versions,
		registryOf(signed("linux", "amd64", "github_artifact_attestations")))
	if !versions[0].NeedsReview {
		t.Error("the version that lost its signature must be left for review")
	}
	want := []string{"linux/amd64/libc=musl: github_artifact_attestations (linux/amd64 in the version before)"}
	if diff := cmp.Diff(want, versions[0].LostSigning); diff != "" {
		t.Errorf("what was lost is wrong (-want +got):\n%s", diff)
	}
}
