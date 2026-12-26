package generate

import (
	"context"
	"errors"
	"strings"
	"testing"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	"github.com/google/go-cmp/cmp"
)

// A provenance bundle recorded as the entry's cosign is held to who signs the package like
// any signer read off a release.
func TestApplyProvenance_foreignSigner(t *testing.T) {
	t.Parallel()
	asset := &Asset{OS: "linux", Arch: "amd64", Type: "github_release", Asset: "foo"}
	p := provenanceInfo{kind: provenanceBundle, signer: &signer{
		Identity:   "https://github.com/attacker/fork/.github/workflows/release.yml@refs/tags/v1.0.0",
		Issuer:     githubOIDCIssuer,
		Repository: "attacker/fork",
	}}
	err := applyProvenance(asset, "foo.intoto.jsonl", p, false, &Expectation{Owner: "owner", Name: "foo"})
	if !errors.Is(err, ErrForeignSigner) {
		t.Fatalf("the signer wasn't refused: %v", err)
	}
	if asset.Cosign != nil {
		t.Errorf("the bundle was recorded: %+v", asset.Cosign)
	}
}

// A packslip bundle larger than one can be isn't read in part: what aqua reads would be
// something else. It stops the version.
func TestInferPackslip_oversize(t *testing.T) {
	t.Parallel()
	const bundle = "/jdx/hk/releases/download/v2.5.0/" + aquaregistry.BundleAssetPackslip
	g := serving(t, map[string][]byte{bundle: []byte(strings.Repeat(" ", bundleLimit+1))})
	reg := &Registry{Assets: []*Asset{{Type: "github_release", Asset: "hk.tar.gz"}}}
	err := g.inferPackslip(context.Background(), discardLogger(), nil, "jdx", "hk", "v2.5.0", reg,
		names("hk.tar.gz", aquaregistry.BundleAssetPackslip))
	if !errors.Is(err, ErrUnreadableSigner) {
		t.Fatalf("an oversized bundle isn't refused: %v", err)
	}
}

// What a definition says about the checksum file's signer is filled in with the version, the
// two ways definitions write it, and written with its value after an equals sign or not.
func TestChecksumExpectation(t *testing.T) {
	t.Parallel()
	base := &aquaregistry.PackageInfo{RepoOwner: "cri-o", RepoName: "cri-o", Checksum: &aquaregistry.Checksum{Cosign: &aquaregistry.Cosign{Opts: []string{
		"--certificate-identity-regexp=^https://github\\.com/cri-o/packaging/.+@refs/tags/{{trimV .Version}}$",
		"--certificate-github-workflow-repository", "cri-o/packaging",
		"--insecure-ignore-tlog",
	}}}}
	got := checksumExpectation(base, "cri-o", "cri-o", "v1.30.0")
	want := &Expectation{
		IdentityRegexp: "^https://github\\.com/cri-o/packaging/.+@refs/tags/1.30.0$",
		Repository:     "cri-o/packaging",
		Owner:          "cri-o",
		Name:           "cri-o",
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"--insecure-ignore-tlog"}, uninferableOpts(base)); diff != "" {
		t.Errorf("the options added to what is read off the signature (-want +got):\n%s", diff)
	}
}

// The expectation as cosign's flags, for a signature whose signer couldn't be read.
func TestExpectation_Opts(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		e    *Expectation
		want []string
	}{
		{
			name: "the package's repository",
			e:    &Expectation{Owner: "o", Name: "n"},
			want: []string{"--certificate-identity-regexp", `^https://github\.com/`, "--certificate-oidc-issuer", githubOIDCIssuer, FlagWorkflowRepository, "o/n"},
		},
		{
			name: "an account records no repository",
			e:    &Expectation{Identity: "a@example.com", Issuer: "https://accounts.google.com", Owner: "o", Name: "n"},
			want: []string{"--certificate-identity", "a@example.com", "--certificate-oidc-issuer", "https://accounts.google.com"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if diff := cmp.Diff(tt.want, tt.e.Opts()); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
		})
	}
}

// Who ran the workflow is compared the way GitHub compares names, ignoring case.
func TestExpectation_Check_case(t *testing.T) {
	t.Parallel()
	e := &Expectation{Owner: "Owner", Name: "Repo"}
	s := &Signer{Identity: "https://github.com/x/y/.github/workflows/r.yml@main", Issuer: githubOIDCIssuer, Repository: "owner/repo"}
	if err := e.Check("it", s); err != nil {
		t.Error(err)
	}
}

// The packslip settings an entry starts from may be the definition's, shared with every
// version of the run. What one version's bundle says stays with that version.
func TestInferPackslip_sharedSettings(t *testing.T) {
	t.Parallel()
	const bundle = "/jdx/hk/releases/download/v2.5.0/" + aquaregistry.BundleAssetPackslip
	g := serving(t, map[string][]byte{bundle: keylessBundle(t, hkSigner().Identity, issuer, "jdx/hk")})
	shared := &aquaregistry.Packslip{IdentityPrefix: "https://github.com/jdx/hk/"}
	reg := &Registry{Assets: []*Asset{{Type: "github_release", Asset: "hk.tar.gz", Packslip: shared}}}
	if err := g.inferPackslip(context.Background(), discardLogger(), nil, "jdx", "hk", "v2.5.0", reg,
		names("hk.tar.gz", aquaregistry.BundleAssetPackslip)); err != nil {
		t.Fatal(err)
	}
	if reg.Assets[0].Packslip.Identity != hkSigner().Identity {
		t.Errorf("the entry isn't held to the bundle's signer: %+v", reg.Assets[0].Packslip)
	}
	if shared.Identity != "" || shared.IdentityPrefix != "https://github.com/jdx/hk/" {
		t.Errorf("the definition's settings were changed: %+v", shared)
	}
}
