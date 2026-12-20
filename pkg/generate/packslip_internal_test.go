package generate

import (
	"context"
	"errors"
	"testing"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	"github.com/google/go-cmp/cmp"
)

// What packslip.sigstore.json said for jdx/hk v2.5.0.
func hkSigner() *signer {
	return &signer{
		Identity: "https://github.com/jdx/hk/.github/workflows/release.yml@refs/tags/v2.5.0",
		Issuer:   "https://token.actions.githubusercontent.com",
	}
}

// heldToPackslipCase is an entry's packslip settings, the bundle's signer, and what the
// entry is left with.
type heldToPackslipCase struct {
	name    string
	in      *aquaregistry.Packslip
	signer  *signer
	want    *aquaregistry.Packslip
	refused bool
}

func heldToPackslipCases() []heldToPackslipCase {
	return []heldToPackslipCase{
		{
			name:   "the bundle's signer replaces aqua gr's prefix",
			in:     &aquaregistry.Packslip{IdentityPrefix: "https://github.com/jdx/hk/", Issuer: "https://token.actions.githubusercontent.com"},
			signer: hkSigner(),
			want:   &aquaregistry.Packslip{Identity: hkSigner().Identity, Issuer: hkSigner().Issuer},
		},
		{
			name:   "a definition naming whom to trust wins",
			in:     &aquaregistry.Packslip{Pin: "ps1_snirenkjwr7m5ozgcufameodnm"},
			signer: hkSigner(),
			want:   &aquaregistry.Packslip{Pin: "ps1_snirenkjwr7m5ozgcufameodnm"},
		},
		{
			name:   "a bundle signed with a key, and nothing naming the key, is no check",
			in:     &aquaregistry.Packslip{},
			signer: &signer{},
		},
		{
			name: "a shared workflow run by the package's repository is its signer",
			in:   &aquaregistry.Packslip{IdentityPrefix: "https://github.com/suzuki-shunsuke/go-release-workflow/"},
			signer: &signer{
				Identity:   "https://github.com/suzuki-shunsuke/go-release-workflow/.github/workflows/release.yaml@abc",
				Issuer:     "https://token.actions.githubusercontent.com",
				Repository: "jdx/hk",
			},
			want: &aquaregistry.Packslip{
				Identity: "https://github.com/suzuki-shunsuke/go-release-workflow/.github/workflows/release.yaml@abc",
				Issuer:   "https://token.actions.githubusercontent.com",
			},
		},
		{
			name: "the same workflow run by another repository isn't",
			in:   &aquaregistry.Packslip{IdentityPrefix: "https://github.com/suzuki-shunsuke/go-release-workflow/"},
			signer: &signer{
				Identity:   "https://github.com/suzuki-shunsuke/go-release-workflow/.github/workflows/release.yaml@abc",
				Issuer:     "https://token.actions.githubusercontent.com",
				Repository: "attacker/fork",
			},
			refused: true,
		},
		{
			name: "a signer outside the definition's prefix isn't",
			in:   &aquaregistry.Packslip{IdentityPrefix: "https://github.com/jdx/hk/.github/workflows/release.yml"},
			signer: &signer{
				Identity:   "https://github.com/jdx/hk/.github/workflows/other.yml@refs/tags/v2.5.0",
				Issuer:     "https://token.actions.githubusercontent.com",
				Repository: "jdx/hk",
			},
			refused: true,
		},
	}
}

func TestHeldToPackslip(t *testing.T) {
	t.Parallel()
	for _, tt := range heldToPackslipCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := heldToPackslip(discardLogger(), tt.in, tt.signer, &Expectation{Owner: "jdx", Name: "hk"})
			if tt.refused {
				if !errors.Is(err, ErrForeignSigner) {
					t.Fatalf("the signer wasn't refused: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
		})
	}
}

// A bundle that can't be read isn't let through on a prefix: aqua doesn't check where the
// run was, so nothing would. One that didn't download is tried again; one that downloaded and
// doesn't read stops the version.
func TestInferPackslip_unread(t *testing.T) {
	t.Parallel()
	const bundle = "/jdx/hk/releases/download/v2.5.0/" + aquaregistry.BundleAssetPackslip
	in := &Input{PkgName: "jdx/hk", Version: "v2.5.0"}
	all := names("hk.tar.gz", aquaregistry.BundleAssetPackslip)

	reg := &Registry{Assets: []*Asset{{Type: "github_release", Asset: "hk.tar.gz"}}}
	err := serving(t, nil).inferPackslip(context.Background(), discardLogger(), nil, "jdx", "hk", in.Version, reg, all)
	if _, ok := errors.AsType[*DownloadError](err); !ok {
		t.Errorf("a bundle that didn't download isn't said to be: %v", err)
	}

	reg = &Registry{Assets: []*Asset{{Type: "github_release", Asset: "hk.tar.gz"}}}
	err = serving(t, map[string][]byte{bundle: []byte("not a bundle")}).inferPackslip(context.Background(), discardLogger(), nil, "jdx", "hk", in.Version, reg, all)
	if !errors.Is(err, ErrUnreadableSigner) {
		t.Errorf("a bundle that doesn't read isn't refused: %v", err)
	}

	reg = &Registry{Assets: []*Asset{{Type: "github_release", Asset: "hk.tar.gz", Packslip: &aquaregistry.Packslip{Pin: "ps1_x"}}}}
	if err := serving(t, nil).inferPackslip(context.Background(), discardLogger(), nil, "jdx", "hk", in.Version, reg, all); err != nil {
		t.Errorf("a bundle no entry needs was read: %v", err)
	}
}

// The bundle is the release's own, so only entries downloading from that release are
// covered by it.
func TestInRelease(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		asset *Asset
		want  bool
	}{
		{&Asset{Type: "github_release", Asset: "hk.tar.gz"}, true},
		{&Asset{Type: "github_release", RepoOwner: "JDX", RepoName: "hk", Asset: "hk.tar.gz"}, true},
		{&Asset{Type: "github_release", RepoOwner: "other", RepoName: "repo", Asset: "x.tar.gz"}, false},
		{&Asset{Type: "http", URL: "https://example.com/hk.tar.gz"}, false},
		{&Asset{Type: "forgejo_release", Host: "codeberg.org", Asset: "hk.tar.gz"}, false},
	} {
		if got := inRelease(tt.asset, "jdx", "hk"); got != tt.want {
			t.Errorf("inRelease(%+v) = %v, want %v", tt.asset, got, tt.want)
		}
	}
}

// A release that doesn't carry the bundle loses the packslip the definition gives it: the
// versions before a project started publishing one have nothing to verify against.
func TestDropUnpublished_packslip(t *testing.T) {
	t.Parallel()
	reg := &Registry{Assets: []*Asset{{Type: "github_release", Asset: "hk.tar.gz", Packslip: &aquaregistry.Packslip{IdentityPrefix: "https://github.com/jdx/hk/"}}}}
	dropUnpublished(discardLogger(), reg, map[string]struct{}{"hk.tar.gz": {}})
	if reg.Assets[0].Packslip != nil {
		t.Error("packslip was kept for a release without the bundle")
	}
	reg.Assets[0].Packslip = &aquaregistry.Packslip{IdentityPrefix: "https://github.com/jdx/hk/"}
	dropUnpublished(discardLogger(), reg, map[string]struct{}{"hk.tar.gz": {}, aquaregistry.BundleAssetPackslip: {}})
	if reg.Assets[0].Packslip == nil {
		t.Error("packslip was dropped although the release carries the bundle")
	}
}
