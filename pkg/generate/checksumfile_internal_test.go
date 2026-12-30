package generate

import (
	"context"
	"errors"
	"slices"
	"testing"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
)

// A checksum file cosign signs is found, held to the signer its certificate names, One nothing
// signs is left alone.
func TestSignedChecksumFiles(t *testing.T) {
	t.Parallel()
	const signedBy = "https://github.com/foo/foo/.github/workflows/release.yaml@refs/tags/v1.0.0"
	download := "/foo/foo/releases/download/v1.0.0/"
	g := serving(t, map[string][]byte{download + "checksums.txt.pem": certificatePEM(t, signedBy, issuer)})
	files, err := g.signedChecksumFiles(context.Background(), discardLogger(), &Input{PkgName: "foo/foo", Version: "v1.0.0"}, nil, names(
		"foo_linux_amd64.tar.gz",
		"checksums.txt", "checksums.txt.sig", "checksums.txt.pem",
		"other_checksums.txt",
	), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("found %d signed checksum files: %+v", len(files), files)
	}
	f := files[0]
	if f.Asset != "checksums.txt" || f.Algorithm != "sha256" {
		t.Errorf("the checksum file is %+v", f)
	}
	if f.Cosign == nil || len(f.Cosign.Opts) == 0 {
		t.Fatalf("how it is signed is %+v", f.Cosign)
	}
	found := false
	for _, opt := range f.Cosign.Opts {
		if opt == signedBy {
			found = true
		}
	}
	if !found {
		t.Errorf("the signer isn't the one the certificate names: %v", f.Cosign.Opts)
	}
}

// The options the definition gives that the release can't tell go after the ones read off
// the signature, and the signer is still the one the certificate names.
func TestSignedChecksumFiles_extra(t *testing.T) {
	t.Parallel()
	const signedBy = "https://github.com/foo/foo/.github/workflows/release.yaml@refs/tags/v1.0.0"
	download := "/foo/foo/releases/download/v1.0.0/"
	g := serving(t, map[string][]byte{download + "checksums.txt.pem": certificatePEM(t, signedBy, issuer)})
	files, err := g.signedChecksumFiles(context.Background(), discardLogger(), &Input{PkgName: "foo/foo", Version: "v1.0.0"}, nil, names(
		"checksums.txt", "checksums.txt.sig", "checksums.txt.pem",
	), nil, []string{"--insecure-ignore-sct"})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("found %d signed checksum files: %+v", len(files), files)
	}
	opts := files[0].Cosign.Opts
	if !slices.Contains(opts, signedBy) {
		t.Errorf("the signer isn't the one the certificate names: %v", opts)
	}
	if opts[len(opts)-1] != "--insecure-ignore-sct" {
		t.Errorf("the definition's option isn't added: %v", opts)
	}
}

// A checksum file listing a hash other than SHA256 is read too: what is compared goes by
// each digest's length, and every algorithm a file may list is computed as the asset is
// downloaded.
func TestSignedChecksumFiles_sha512(t *testing.T) {
	t.Parallel()
	const signedBy = "https://github.com/foo/foo/.github/workflows/release.yaml@refs/tags/v1.0.0"
	download := "/foo/foo/releases/download/v1.0.0/"
	g := serving(t, map[string][]byte{download + "sha512sums.txt.pem": certificatePEM(t, signedBy, issuer)})
	files, err := g.signedChecksumFiles(context.Background(), discardLogger(), &Input{PkgName: "foo/foo", Version: "v1.0.0"}, nil, names(
		"foo_linux_amd64.tar.gz", "sha512sums.txt", "sha512sums.txt.sig", "sha512sums.txt.pem",
	), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Asset != "sha512sums.txt" || files[0].Algorithm != "sha512" {
		t.Fatalf("the signed checksum files are %+v", files)
	}
}

// The definition can name who signs the checksum file, and the signer read off it is held to
// that: sigstore/cosign signed it as a Google service account before v3.
func TestSignedChecksumFiles_definitionNamesTheSigner(t *testing.T) {
	t.Parallel()
	const (
		account = "keyless@projectsigstore.iam.gserviceaccount.com"
		google  = "https://accounts.google.com"
	)
	download := "/sigstore/cosign/releases/download/v1.13.0/"
	base := &aquaregistry.PackageInfo{Checksum: &aquaregistry.Checksum{Cosign: &aquaregistry.Cosign{Opts: []string{
		"--certificate-identity", account, "--certificate-oidc-issuer", google,
	}}}}
	for _, tt := range []struct {
		name    string
		signer  string
		issuer  string
		refused bool
	}{
		{name: "the account the definition names", signer: account, issuer: google},
		{name: "another account", signer: "someone@example.com", issuer: google, refused: true},
		{name: "a workflow of the package's repository", signer: "https://github.com/sigstore/cosign/.github/workflows/release.yml@refs/tags/v1.13.0", issuer: issuer, refused: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := serving(t, map[string][]byte{download + "cosign_checksums.txt.pem": certificatePEM(t, tt.signer, tt.issuer)})
			files, err := g.signedChecksumFiles(context.Background(), discardLogger(), &Input{PkgName: "sigstore/cosign", Version: "v1.13.0"}, base, names(
				"cosign_checksums.txt", "cosign_checksums.txt.sig", "cosign_checksums.txt.pem",
			), nil, uninferableOpts(base))
			if tt.refused {
				if !errors.Is(err, ErrForeignSigner) {
					t.Fatalf("the signer wasn't refused: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != 1 || !slices.Contains(files[0].Cosign.Opts, account) {
				t.Fatalf("the signed checksum files are %+v", files)
			}
			if slices.Contains(files[0].Cosign.Opts, FlagWorkflowRepository) {
				t.Errorf("an account's signature is held to a repository: %v", files[0].Cosign.Opts)
			}
		})
	}
}

// A checksum file someone else signed stops the version unless it is about other files
// alone, the way another product's released beside this one is.
func TestSignedChecksumFiles_anotherProduct(t *testing.T) {
	t.Parallel()
	const (
		signedBy = "https://github.com/foo/foo/.github/workflows/release.yaml@refs/tags/v1.0.0"
		foreign  = "https://github.com/foo/bar/.github/workflows/release.yaml@refs/heads/main"
		asset    = "foo_linux_amd64.tar.gz"
		digest   = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	)
	download := "/foo/foo/releases/download/v1.0.0/"
	entries := []*Asset{{OS: "linux", Arch: "amd64", Asset: asset}}
	for _, tt := range []struct {
		name string
		// listed is what the foreign checksum file holds. Empty means it isn't served.
		listed  string
		assets  []*Asset
		foreign bool
		retried bool
	}{
		{name: "lists another product", listed: digest + "  bar_linux_amd64.tar.gz\n", assets: entries},
		{name: "lists an entry's asset too", listed: digest + "  bar_linux_amd64.tar.gz\n" + digest + "  " + asset + "\n", assets: entries, foreign: true},
		{name: "lists an entry's asset under a directory", listed: digest + "  dist/" + asset + "\n", assets: entries, foreign: true},
		{name: "doesn't say whose the digest is", listed: digest + "\n", assets: entries, foreign: true},
		{name: "lists nothing", listed: "\n", assets: entries, foreign: true},
		{name: "an entry has no asset name", listed: digest + "  bar_linux_amd64.tar.gz\n", assets: []*Asset{{OS: "linux", Arch: "amd64"}}, foreign: true},
		{name: "no entry", listed: digest + "  bar_linux_amd64.tar.gz\n", foreign: true},
		{name: "can't be downloaded", assets: entries, retried: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			bodies := map[string][]byte{
				download + "SHA256SUMS.pem":     certificatePEM(t, signedBy, issuer),
				download + "BAR_SHA256SUMS.pem": certificatePEM(t, foreign, issuer),
			}
			if tt.listed != "" {
				bodies[download+"BAR_SHA256SUMS"] = []byte(tt.listed)
			}
			files, err := serving(t, bodies).signedChecksumFiles(context.Background(), discardLogger(), &Input{PkgName: "foo/foo", Version: "v1.0.0"}, nil, names(
				asset, "bar_linux_amd64.tar.gz",
				"SHA256SUMS", "SHA256SUMS.sig", "SHA256SUMS.pem",
				"BAR_SHA256SUMS", "BAR_SHA256SUMS.sig", "BAR_SHA256SUMS.pem",
			), tt.assets, nil)
			if tt.foreign {
				if !errors.Is(err, ErrForeignSigner) {
					t.Fatalf("the signer wasn't refused: %v", err)
				}
				return
			}
			if tt.retried {
				if _, ok := errors.AsType[*DownloadError](err); !ok {
					t.Fatalf("the version isn't tried again: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != 1 || files[0].Asset != "SHA256SUMS" {
				t.Fatalf("the signed checksum files are %+v", files)
			}
		})
	}
}
