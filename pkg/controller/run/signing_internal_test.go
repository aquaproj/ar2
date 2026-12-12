package run

import (
	"testing"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/google/go-cmp/cmp"
)

// signed builds an asset carrying the named signing.
func signed(os, arch string, kinds ...string) *generate.Asset {
	a := &generate.Asset{OS: os, Arch: arch}
	for _, kind := range kinds {
		switch kind {
		case "cosign":
			a.Cosign = &aquaregistry.Cosign{Opts: []string{"--certificate-oidc-issuer", "https://token.actions.githubusercontent.com"}}
		case "github_artifact_attestations":
			a.GitHubArtifactAttestations = &aquaregistry.GitHubArtifactAttestations{}
		case "minisign":
			a.Minisign = &aquaregistry.Minisign{}
		case "slsa_provenance":
			a.SLSAProvenance = &aquaregistry.SLSAProvenance{Type: "github_release"}
		}
	}
	return a
}

func registryOf(assets ...*generate.Asset) *aquag2.Registry {
	return &aquag2.Registry{Assets: assets}
}

func TestLostSigning(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		older, newer *aquag2.Registry
		want         []string
	}{
		{
			name:  "nothing lost",
			older: registryOf(signed("linux", "amd64", "cosign")),
			newer: registryOf(signed("linux", "amd64", "cosign")),
		},
		{
			name:  "the release stopped signing",
			older: registryOf(signed("linux", "amd64", "cosign", "slsa_provenance")),
			newer: registryOf(signed("linux", "amd64", "cosign")),
			want:  []string{"linux/amd64: slsa_provenance"},
		},
		{
			// One platform losing its signature is a loss even when the others keep
			// theirs: that is one asset an attacker would have had to sign and
			// didn't.
			name: "only one platform lost it",
			older: registryOf(
				signed("linux", "amd64", "github_artifact_attestations"),
				signed("darwin", "arm64", "github_artifact_attestations"),
			),
			newer: registryOf(
				signed("linux", "amd64", "github_artifact_attestations"),
				signed("darwin", "arm64"),
			),
			want: []string{"darwin/arm64: github_artifact_attestations"},
		},
		{
			name:  "gaining one is not a loss",
			older: registryOf(signed("linux", "amd64")),
			newer: registryOf(signed("linux", "amd64", "minisign")),
		},
		{
			// A platform the older version didn't build for has nothing to have
			// lost.
			name:  "a new platform",
			older: registryOf(signed("linux", "amd64", "cosign")),
			newer: registryOf(signed("linux", "amd64", "cosign"), signed("linux", "arm64")),
		},
		{
			name: "variants are told apart",
			older: registryOf(
				withVariants(signed("linux", "amd64", "cosign"), map[string]string{"libc": "musl"}),
				withVariants(signed("linux", "amd64", "cosign"), map[string]string{"libc": "gnu"}),
			),
			newer: registryOf(
				withVariants(signed("linux", "amd64"), map[string]string{"libc": "musl"}),
				withVariants(signed("linux", "amd64", "cosign"), map[string]string{"libc": "gnu"}),
			),
			want: []string{"linux/amd64/libc=musl: cosign"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if diff := cmp.Diff(tt.want, lostSigning(tt.older, tt.newer)); diff != "" {
				t.Errorf("what was lost is wrong (-want +got):\n%s", diff)
			}
		})
	}
}

func withVariants(a *generate.Asset, variants map[string]string) *generate.Asset {
	a.Variants = variants
	return a
}

// A signature that is configured but switched off doesn't count as one.
func TestLostSigning_disabled(t *testing.T) {
	t.Parallel()
	no := false
	older := registryOf(&generate.Asset{OS: "linux", Arch: "amd64", Cosign: &aquaregistry.Cosign{Enabled: &no}})
	newer := registryOf(signed("linux", "amd64"))
	if lost := lostSigning(older, newer); len(lost) != 0 {
		t.Errorf("lost %v, want nothing", lost)
	}
}

func TestCheckSigning(t *testing.T) {
	t.Parallel()
	versions := []*version{
		{Version: "v3", Registry: registryOf(signed("linux", "amd64"))},
		{Version: "v2", Registry: registryOf(signed("linux", "amd64", "cosign"))},
	}
	checkSigning(discardLogger(), "cli/cli", versions,
		registryOf(signed("linux", "amd64", "cosign")))

	if !versions[0].NeedsReview {
		t.Error("the version that lost its signature must be left for review")
	}
	if versions[1].NeedsReview {
		t.Error("the version that kept its signature must not be")
	}
	if diff := cmp.Diff([]string{"linux/amd64: cosign"}, versions[0].LostSigning); diff != "" {
		t.Errorf("what was lost is wrong (-want +got):\n%s", diff)
	}
}

// With nothing already in the repository, the oldest version of the run stands in.
// That is what catches the first sweep of a package whose newest release dropped
// what the ones before it had.
func TestCheckSigning_noBaseline(t *testing.T) {
	t.Parallel()
	versions := []*version{
		{Version: "v3", Registry: registryOf(signed("linux", "amd64"))},
		{Version: "v2", Registry: registryOf(signed("linux", "amd64", "cosign"))},
		{Version: "v1", Registry: registryOf(signed("linux", "amd64", "cosign"))},
	}
	checkSigning(discardLogger(), "cli/cli", versions, nil)

	if !versions[0].NeedsReview {
		t.Error("the newest version lost a signature and must be left for review")
	}
	if versions[1].NeedsReview || versions[2].NeedsReview {
		t.Error("the versions that kept theirs must not be")
	}
}

// One version and nothing to compare it against is the ordinary case for a package
// the repository has never held. It is not a reason to send it for review.
func TestCheckSigning_nothingToCompare(t *testing.T) {
	t.Parallel()
	versions := []*version{{Version: "v1", Registry: registryOf(signed("linux", "amd64"))}}
	checkSigning(discardLogger(), "cli/cli", versions, nil)
	if versions[0].NeedsReview {
		t.Error("a single version with no baseline must not be left for review")
	}
}

// A version is compared with the nearest older one the registry holds or the run
// generated, and the oldest of what is filled in has nothing before it.
func TestBefore(t *testing.T) {
	t.Parallel()
	versions := []string{"v3.0.0", "v2.0.0", "v1.0.8", "v1.0.7"}
	existing := map[string]struct{}{"v2.0.0": {}}
	generated := map[string]*version{"v3.0.0": {}, "v1.0.8": {}, "v1.0.7": {}}
	for tag, want := range map[string]string{
		"v3.0.0": "v2.0.0", // a new release, compared with the newest held
		"v1.0.8": "v1.0.7", // filled in, compared with the one generated before it
		"v1.0.7": "",       // the oldest: nothing before it
	} {
		if got := before(tag, versions, existing, generated); got != want {
			t.Errorf("before(%s) = %q, want %q", tag, got, want)
		}
	}
}

// A project releasing several lines interleaved has a version compared with the one
// before it in its own line: coder/coder published v2.29.30 right after v2.34.22.
func TestBefore_lines(t *testing.T) {
	t.Parallel()
	versions := []string{"v2.29.30", "v2.34.22", "v2.37.15", "v2.29.29", "v2.34.21"}
	existing := map[string]struct{}{"v2.34.22": {}, "v2.37.15": {}, "v2.29.29": {}, "v2.34.21": {}}
	generated := map[string]*version{"v2.29.30": {}}
	if got := before("v2.29.30", versions, existing, generated); got != "v2.29.29" {
		t.Errorf("before(v2.29.30) = %q, want v2.29.29", got)
	}
	// A tag with a prefix is compared with the tags of the same prefix.
	versions = []string{"faber-v1.6.0", "other-v9.0.0", "faber-v1.5.0"}
	existing = map[string]struct{}{"other-v9.0.0": {}, "faber-v1.5.0": {}}
	if got := before("faber-v1.6.0", versions, existing, nil); got != "faber-v1.5.0" {
		t.Errorf("before(faber-v1.6.0) = %q, want faber-v1.5.0", got)
	}
	// A tag that isn't a version goes by the order of the releases.
	versions = []string{"nightly-latest", "v1.0.0"}
	existing = map[string]struct{}{"v1.0.0": {}}
	if got := before("nightly-latest", versions, existing, nil); got != "v1.0.0" {
		t.Errorf("before(nightly-latest) = %q, want v1.0.0", got)
	}
}

// Filling in a history, a version lacking a platform the package gained later isn't left
// for review: volta-cli/volta's 1.0.8 had no linux/arm64 build.
func TestReviewLostSigning_history(t *testing.T) {
	t.Parallel()
	c := New(ghClient(t), nil, nil, &fakeRegistry{}, failingAutoMerger{}, nil, nil)
	generated := []*version{
		{Version: "v1.0.8", Registry: registryOf(signed("linux", "amd64"))},
		{Version: "v1.0.7", Registry: registryOf(signed("linux", "amd64"))},
	}
	c.reviewLostSigning(t.Context(), discardLogger(), "volta-cli/volta", generated,
		[]string{"v2.0.0", "v1.0.8", "v1.0.7"}, map[string]struct{}{"v2.0.0": {}}, true)
	for _, v := range generated {
		if v.NeedsReview {
			t.Errorf("%s is left for review: lost %v, gained %v", v.Version, v.LostEnvironments, v.GainedEnvironments)
		}
	}
}

// The signer read off the release is written into the definition, so that every
// version after this is held to it.
func TestPinSigner(t *testing.T) {
	t.Parallel()
	// What the run generated: the release it looked at, signed under its own tag.
	bundle := "gh_2.0.0_linux_amd64.tar.gz.sigstore.json"
	observed := &aquaregistry.Cosign{
		Bundle: &aquaregistry.DownloadedFile{Type: "github_release", Asset: &bundle},
		Opts: []string{
			"--certificate-identity", "https://github.com/cli/cli/.github/workflows/deployment.yml@refs/tags/v2.0.0",
			"--certificate-oidc-issuer", "https://token.actions.githubusercontent.com",
		},
	}
	cfg := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{}}
	pinSigner(discardLogger(), "cli/cli", cfg, []*version{
		{Version: "v2.0.0", Registry: registryOf(&generate.Asset{OS: "linux", Arch: "amd64", Asset: "gh_2.0.0_linux_amd64.tar.gz", Cosign: observed})},
	})

	// The definition applies to every version, so the one that was looked at goes
	// back to being a template.
	want := "https://github.com/cli/cli/.github/workflows/deployment.yml@refs/tags/{{.Version}}"
	if got := cfg.Cosign.Opts[1]; got != want {
		t.Errorf("the identity is %q, want %q", got, want)
	}
	if got := *cfg.Cosign.Bundle.Asset; got != "{{.Asset}}.sigstore.json" {
		t.Errorf("the bundle is %q", got)
	}
	// What the run generated is untouched: it describes one version.
	if observed.Opts[1] != "https://github.com/cli/cli/.github/workflows/deployment.yml@refs/tags/v2.0.0" {
		t.Errorf("the generated file was rewritten: %q", observed.Opts[1])
	}
}

// A definition that already says who signs was written by someone who knows the
// package. Replacing it with whatever signed the release ar2 happened to look at is
// exactly what must not happen: it is the pinned value a later release is checked
// against.
func TestPinSigner_definitionWins(t *testing.T) {
	t.Parallel()
	declared := &aquaregistry.Cosign{Opts: []string{"--certificate-identity", "the reviewed one"}}
	cfg := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{Cosign: declared}}
	pinSigner(discardLogger(), "cli/cli", cfg, []*version{
		{Version: "v2.0.0", Registry: registryOf(&generate.Asset{
			OS: "linux", Arch: "amd64",
			Cosign: &aquaregistry.Cosign{Opts: []string{"--certificate-identity", "somebody else"}},
		})},
	})
	if cfg.Cosign != declared {
		t.Errorf("the definition's signer was replaced: %+v", cfg.Cosign)
	}
}

// Nothing is recorded from a release whose signature only ever matched a pattern:
// that is the guess, not a name.
func TestPinSigner_noIdentity(t *testing.T) {
	t.Parallel()
	cfg := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{}}
	pinSigner(discardLogger(), "cli/cli", cfg, []*version{
		{Version: "v2.0.0", Registry: registryOf(&generate.Asset{
			OS: "linux", Arch: "amd64",
			Cosign: &aquaregistry.Cosign{Opts: []string{"--certificate-identity-regexp", "^https://github\\.com/cli/.+$"}},
		})},
	})
	if cfg.Cosign != nil {
		t.Errorf("a pattern was recorded as a signer: %+v", cfg.Cosign)
	}
}

// A bundle fetched from a URL has the version and the architecture written into it, and
// nothing says which part is which: cri-o/cri-o's is on storage.googleapis.com.
func TestPinSigner_httpBundle(t *testing.T) {
	t.Parallel()
	url := "https://storage.googleapis.com/cri-o/artifacts/cri-o.amd64.v1.37.2.tar.gz.bundle"
	cfg := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{}}
	pinSigner(discardLogger(), "cri-o/cri-o", cfg, []*version{
		{Version: "v1.37.2", Registry: registryOf(&generate.Asset{
			OS: "linux", Arch: "amd64",
			Cosign: &aquaregistry.Cosign{
				Bundle: &aquaregistry.DownloadedFile{Type: "http", URL: &url},
				Opts: []string{
					"--certificate-identity", "https://github.com/cri-o/packaging/.github/workflows/obs.yml@refs/heads/main",
					"--certificate-oidc-issuer", "https://token.actions.githubusercontent.com",
				},
			},
		})},
	})
	if cfg.Cosign != nil {
		t.Errorf("a bundle fetched from a URL was written as a template: %+v", cfg.Cosign.Bundle)
	}
}

// A release can name its bundles otherwise than .sigstore.json, and the definition
// keeps what it appends to the asset's name.
func TestPinSigner_bundleSuffix(t *testing.T) {
	t.Parallel()
	bundle := "tool_1.0.0_linux_amd64.tar.gz.bundle"
	cfg := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{}}
	pinSigner(discardLogger(), "o/tool", cfg, []*version{
		{Version: "v1.0.0", Registry: registryOf(&generate.Asset{
			OS: "linux", Arch: "amd64", Asset: "tool_1.0.0_linux_amd64.tar.gz",
			Cosign: &aquaregistry.Cosign{
				Bundle: &aquaregistry.DownloadedFile{Type: "github_release", Asset: &bundle},
				Opts:   []string{"--certificate-identity", "https://github.com/o/tool/.github/workflows/release.yml@refs/tags/v1.0.0"},
			},
		})},
	})
	if cfg.Cosign == nil {
		t.Fatal("the signer wasn't recorded")
	}
	if got := *cfg.Cosign.Bundle.Asset; got != "{{.Asset}}.bundle" {
		t.Errorf("the bundle is %q, want {{.Asset}}.bundle", got)
	}
}

// A signature is one environment's file, wherever it comes from, so a definition holding
// it as written would hold every environment to it.
func TestPinSigner_signatureFile(t *testing.T) {
	t.Parallel()
	url := "https://example.com/tool_1.0.0_linux_amd64.tar.gz.sig"
	cfg := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{}}
	pinSigner(discardLogger(), "o/tool", cfg, []*version{
		{Version: "v1.0.0", Registry: registryOf(&generate.Asset{
			OS: "linux", Arch: "amd64", Asset: "tool_1.0.0_linux_amd64.tar.gz",
			Cosign: &aquaregistry.Cosign{
				Signature: &aquaregistry.DownloadedFile{Type: "http", URL: &url},
				Opts:      []string{"--certificate-identity", "https://github.com/o/tool/.github/workflows/release.yml@refs/tags/v1.0.0"},
			},
		})},
	})
	if cfg.Cosign != nil {
		t.Errorf("one environment's signature was written for every environment: %+v", cfg.Cosign.Opts)
	}
}

// A signature named after the environment rather than the asset is one environment's all
// the same, which the version's other entries say by naming another.
func TestPinSigner_signaturePerEnvironment(t *testing.T) {
	t.Parallel()
	entry := func(arch string) *generate.Asset {
		sig := "tool_linux_" + arch + ".sig"
		return &generate.Asset{
			OS: "linux", Arch: arch, Asset: "tool_linux_" + arch + ".tar.gz",
			Cosign: &aquaregistry.Cosign{
				Signature: &aquaregistry.DownloadedFile{Type: "github_release", Asset: &sig},
				Opts:      []string{"--certificate-identity", "https://github.com/o/tool/.github/workflows/release.yml@refs/tags/v1.0.0"},
			},
		}
	}
	cfg := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{}}
	pinSigner(discardLogger(), "o/tool", cfg, []*version{
		{Version: "v1.0.0", Registry: registryOf(entry("amd64"), entry("arm64"))},
	})
	if cfg.Cosign != nil {
		t.Errorf("one environment's signature was written for every environment: %+v", cfg.Cosign.Opts)
	}
}

// goreleaser signs the checksums under a name carrying the version without its v, which
// putting the tag back as a template leaves as it is.
func TestPinSigner_versionInFileName(t *testing.T) {
	t.Parallel()
	sig := "tool_1.0.0_checksums.txt.sig"
	entry := func(arch string) *generate.Asset {
		return &generate.Asset{
			OS: "linux", Arch: arch, Asset: "tool_1.0.0_linux_" + arch + ".tar.gz", RepoOwner: "o", RepoName: "tool",
			Cosign: &aquaregistry.Cosign{
				Signature: &aquaregistry.DownloadedFile{Type: "github_release", Asset: &sig},
				Opts:      []string{"--certificate-identity", "https://github.com/o/tool/.github/workflows/release.yml@refs/tags/v1.0.0"},
			},
		}
	}
	cfg := &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{}}
	pinSigner(discardLogger(), "o/tool", cfg, []*version{
		{Version: "v1.0.0", Registry: registryOf(entry("amd64"), entry("arm64"))},
	})
	if cfg.Cosign != nil {
		t.Errorf("a signature only v1.0.0 has was written for every version: %+v", cfg.Cosign.Opts)
	}
}

// A tag with a prefix is escaped in a release URL, so what is looked for is the version
// after the prefix.
func TestStillPinned_prefixedTag(t *testing.T) {
	t.Parallel()
	cosign := &aquaregistry.Cosign{Opts: []string{
		"--signature", "https://github.com/o/r/releases/download/tool%2Fv1.0.0/tool_1.0.0_checksums.txt.sig",
	}}
	if !stillPinned(cosign, "tool/v1.0.0") {
		t.Error("a signature naming 1.0.0 was taken for one every release has")
	}
}

// An environment the version before it covered and this one doesn't is what an asset
// renamed to a spelling the parser doesn't know looks like: no entry at all, rather than
// a wrong one.
func TestLostEnvironments(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		older, newer *aquag2.Registry
		want         []string
	}{
		{
			name:  "an environment that went",
			older: registryOf(signed("linux", "amd64"), signed("darwin", "arm64")),
			newer: registryOf(signed("darwin", "arm64")),
			want:  []string{"linux/amd64"},
		},
		{
			name:  "every environment still there",
			older: registryOf(signed("linux", "amd64")),
			newer: registryOf(signed("linux", "amd64"), signed("darwin", "arm64")),
			want:  nil,
		},
		{
			// uv's 0.13.0 has one entry for linux/amd64; 0.13.1 has one for glibc and one
			// for musl.
			name:  "the platform split into variants",
			older: registryOf(signed("linux", "amd64")),
			newer: withVariant(registryOf(signed("linux", "amd64")), "libc", "musl"),
			want:  nil,
		},
		{
			name:  "a variant is an environment of its own",
			older: withVariant(registryOf(signed("linux", "amd64")), "libc", "musl"),
			newer: registryOf(signed("linux", "amd64")),
			want:  []string{"linux/amd64/libc=musl"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if diff := cmp.Diff(tt.want, lostEnvironments(tt.older, tt.newer)); diff != "" {
				t.Errorf("what went is wrong (-want +got):\n%s", diff)
			}
		})
	}
}

// withVariant marks every asset of the registry as one build among several.
func withVariant(reg *aquag2.Registry, key, value string) *aquag2.Registry {
	for _, a := range reg.Assets {
		a.Variants = map[string]string{key: value}
	}
	return reg
}

// A version that stopped covering an environment is left for review, so that nobody
// finds out by installing the package where it says it no longer runs.
func TestCheckSigning_lostEnvironment(t *testing.T) {
	t.Parallel()
	versions := []*version{
		{Version: "v1.1.0", Registry: registryOf(signed("darwin", "arm64"))},
	}
	baseline := registryOf(signed("linux", "amd64"), signed("darwin", "arm64"))
	checkSigning(discardLogger(), "luau-lang/luau", versions, baseline)
	if !versions[0].NeedsReview {
		t.Error("a version that lost an environment should be left for review")
	}
	if diff := cmp.Diff([]string{"linux/amd64"}, versions[0].LostEnvironments); diff != "" {
		t.Errorf("what it lost is wrong (-want +got):\n%s", diff)
	}
}

// A platform the newer version covers and the older one didn't is a gain, and a libc variant
// of a platform already covered is not a new platform.
func TestGainedEnvironments(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		older, newer *aquag2.Registry
		want         []string
	}{
		{
			name:  "a platform that came",
			older: registryOf(signed("darwin", "arm64")),
			newer: registryOf(signed("linux", "amd64"), signed("darwin", "arm64")),
			want:  []string{"linux/amd64"},
		},
		{
			name:  "nothing new",
			older: registryOf(signed("linux", "amd64"), signed("darwin", "arm64")),
			newer: registryOf(signed("darwin", "arm64")),
			want:  nil,
		},
		{
			name:  "a variant of a platform already covered",
			older: registryOf(signed("linux", "amd64")),
			newer: withVariant(registryOf(signed("linux", "amd64")), "libc", "musl"),
			want:  nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if diff := cmp.Diff(tt.want, gainedEnvironments(tt.older, tt.newer)); diff != "" {
				t.Errorf("what came is wrong (-want +got):\n%s", diff)
			}
		})
	}
}

// named builds an asset of the given name.
func named(os, arch, name string) *generate.Asset {
	a := signed(os, arch)
	a.Asset = name
	return a
}

// A version covering a platform the one before it didn't, with an asset named like its
// others, merges, with the platform said.
func TestCheckSigning_gainedEnvironment(t *testing.T) {
	t.Parallel()
	versions := []*version{
		{Version: "v0.10.0", Registry: registryOf(
			named("linux", "amd64", "git-chglog_0.10.0_linux_amd64.tar.gz"),
			named("linux", "arm64", "git-chglog_0.10.0_linux_arm64.tar.gz"),
		)},
	}
	checkSigning(discardLogger(), "git-chglog/git-chglog", versions,
		registryOf(named("linux", "amd64", "git-chglog_0.9.1_linux_amd64.tar.gz")))
	if versions[0].NeedsReview {
		t.Error("a version that gained a platform with an asset named like the rest should merge")
	}
	if diff := cmp.Diff([]string{"linux/arm64"}, versions[0].GainedEnvironments); diff != "" {
		t.Errorf("what it gained is wrong (-want +got):\n%s", diff)
	}
	if len(versions[0].StrangerEnvironments) != 0 {
		t.Errorf("no platform should be strange: %v", versions[0].StrangerEnvironments)
	}
}

// A platform gained with an asset named unlike the rest -- another program of the release
// -- is left for review.
func TestCheckSigning_strangerEnvironment(t *testing.T) {
	t.Parallel()
	versions := []*version{
		{Version: "v4.0.0", Registry: registryOf(
			named("linux", "amd64", "gh-action-linux-amd64"),
			named("darwin", "amd64", "gh-action-yaml-gen-darwin-amd64"),
		)},
	}
	checkSigning(discardLogger(), "DeNA/unity-meta-check/gh-action", versions,
		registryOf(named("linux", "amd64", "gh-action-linux-amd64")))
	if !versions[0].NeedsReview {
		t.Error("a platform gained with another program's asset should be left for review")
	}
	if diff := cmp.Diff([]string{"darwin/amd64"}, versions[0].StrangerEnvironments); diff != "" {
		t.Errorf("what is strange is wrong (-want +got):\n%s", diff)
	}
}

type strangerTest struct {
	name    string
	version string
	reg     *aquag2.Registry
	gained  []string
	want    []string
}

func TestStrangerEnvironments(t *testing.T) {
	t.Parallel()
	for _, tt := range strangerTests() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if diff := cmp.Diff(tt.want, strangerEnvironments(tt.reg, tt.version, tt.gained)); diff != "" {
				t.Errorf("what is strange is wrong (-want +got):\n%s", diff)
			}
		})
	}
}

func strangerTests() []strangerTest {
	return []strangerTest{
		{
			name:    "another program's installer",
			version: "v2.3.1",
			reg: registryOf(
				named("linux", "amd64", "teip-2.3.1.x86_64-unknown-linux-musl.tar.gz"),
				named("windows", "amd64", "teip_installer-2.3.1-x86_64-pc-windows-msvc.exe"),
			),
			gained: []string{"windows/amd64"},
			want:   []string{"windows/amd64"},
		},
		{
			name:    "a separator that differs",
			version: "v3.8.2",
			reg: registryOf(
				named("linux", "amd64", "dysk_3.8.2.zip"),
				named("windows", "amd64", "dysk-v3.8.2-x86_64-pc-windows-gnu.zip"),
			),
			gained: []string{"windows/amd64"},
			want:   nil,
		},
		{
			name:    "a name saying no os",
			version: "v0.20.1",
			reg: registryOf(
				named("linux", "amd64", "fclones-0.20.1.tgz"),
				named("darwin", "amd64", "fclones-0.20.1-apple-darwin.x86_64.zip"),
				named("darwin", "arm64", "fclones-0.20.1-apple-darwin.x86_64.zip"),
			),
			gained: []string{"darwin/amd64", "darwin/arm64"},
			want:   nil,
		},
		{
			name:    "an odd spelling of the arch",
			version: "v0.14.2",
			reg: registryOf(
				named("linux", "amd64", "zk-v0.14.2-linux-amd64.tar.gz"),
				named("windows", "amd64", "zk-v0.14.2-windows_x64_86.tar.gz"),
			),
			gained: []string{"windows/amd64"},
			want:   nil,
		},
		{
			name:    "nothing to compare with",
			version: "v1.0.0",
			reg:     registryOf(named("windows", "amd64", "foo-windows-amd64.zip")),
			gained:  []string{"windows/amd64"},
			want:    []string{"windows/amd64"},
		},
	}
}
