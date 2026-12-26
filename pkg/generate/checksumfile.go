package generate

import (
	"context"
	"log/slog"
	"maps"
	"slices"

	"github.com/aquaproj/aqua/v2/pkg/checksum"
	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	genrgst "github.com/aquaproj/aqua/v2/pkg/controller/generate-registry"
	"github.com/aquaproj/ar2/pkg/migrate"
)

// ChecksumFile is a checksum file of the release and the signature that vouches for it.
type ChecksumFile struct {
	// Asset is the file's name in the release.
	Asset string
	// Algorithm is the hash the file's name says it lists. What is compared goes by each
	// digest's length instead, since a name can be wrong: caddy's checksums.txt lists SHA512.
	Algorithm string
	// Cosign is how the file is signed, held to the signer the signature names.
	Cosign *aquaregistry.Cosign
}

// checksumFiles returns the signed checksum files of the release to hold the entries to, or
// none when the definition turns their signature off: see checksumSigningOff.
func (g *Generator) checksumFiles(ctx context.Context, logger *slog.Logger, input *Input, base *aquaregistry.PackageInfo, names map[string]struct{}) ([]*ChecksumFile, error) {
	if checksumSigningOff(base) {
		logger.Warn("the definition turns off the signature of the release's checksum files, so they aren't checked")
		return nil, nil
	}
	return g.signedChecksumFiles(ctx, logger, input, base, names, uninferableOpts(base))
}

// signedChecksumFiles returns the checksum files of the release that cosign signs.
//
// A checksum file is how a release vouches for its assets as a whole: goreleaser publishes
// checksums.txt with a signature, and none for each asset. Each entry carries the digest of
// its own asset, so the file adds nothing to the file generated. What it adds is a check:
// an asset whose digest disagrees with what the signed file lists isn't what the release
// published, however it got there.
//
// Whatever hash a file lists, it is read: what an asset hashes to is computed under each one
// a checksum file may list as it is downloaded. A file nothing signs vouches for nothing, and
// is left alone. The signer is read off the
// signature, the way it is for an asset.
//
// The signer is held to who signs the package (see Expectation): the one the definition's
// checksum.cosign.opts name, or else a GitHub Actions run of the package's repository.
//
// extra are the options the definition gives that the signature can't tell: see
// uninferableOpts. They go after the ones read off the signature.
func (g *Generator) signedChecksumFiles(ctx context.Context, logger *slog.Logger, input *Input, base *aquaregistry.PackageInfo, names map[string]struct{}, extra []string) ([]*ChecksumFile, error) {
	owner, name, err := repo(input.PkgName)
	if err != nil {
		return nil, nil //nolint:nilerr // a name that isn't a repository's has no release to read
	}
	var out []*ChecksumFile
	for _, file := range slices.Sorted(maps.Keys(names)) {
		cfg := checksum.GetChecksumConfigFromFilename(file, input.Version)
		if cfg == nil {
			continue
		}
		cosign := genrgst.InferCosign(owner, name, file, names)
		if cosign == nil {
			continue
		}
		held, err := g.heldToTheSigner(ctx, logger, owner, name, input.Version, cosign,
			checksumExpectation(base, owner, name, input.Version), "the checksum file "+file)
		if err != nil {
			return nil, err
		}
		if held.cosign == nil {
			continue
		}
		cosign = held.cosign
		cosign.Opts = withOpts(cosign.Opts, extra)
		out = append(out, &ChecksumFile{Asset: file, Algorithm: cfg.Algorithm, Cosign: cosign})
	}
	return out, nil
}

// checksumExpectation is who signs the package's checksum files: what the definition's
// checksum.cosign.opts say, and the package's repository for what they don't.
func checksumExpectation(base *aquaregistry.PackageInfo, owner, name, version string) *Expectation {
	expected := packageExpectation(base, owner, name)
	if base == nil || base.Checksum == nil || base.Checksum.Cosign == nil {
		return expected
	}
	applySignerOpts(expected, migrate.ChecksumSigningOpts(base.Checksum))
	expected.Identity = RenderVersion(expected.Identity, version)
	expected.IdentityRegexp = RenderVersion(expected.IdentityRegexp, version)
	return expected
}

// checksumSigningOff is checksum.cosign.enabled: false: see migrate.ChecksumSigningOff. Each
// entry is still held to the digest GitHub reports for its asset, where it reports one.
func checksumSigningOff(base *aquaregistry.PackageInfo) bool {
	if base == nil {
		return false
	}
	return migrate.ChecksumSigningOff(base.Checksum)
}

// uninferableOpts returns the options of the definition's checksum.cosign.opts that the
// signature can't tell, in the order given: see migrate.ChecksumSigningOpts. The ones naming
// who signs aren't among them: they are what the signer read off the signature is held to,
// and that signer is what the options name.
func uninferableOpts(base *aquaregistry.PackageInfo) []string {
	if base == nil {
		return nil
	}
	opts := withoutSigner(migrate.ChecksumSigningOpts(base.Checksum))
	if len(opts) == 0 {
		return nil
	}
	return opts
}

// withOpts appends the options that aren't already there.
func withOpts(opts, extra []string) []string {
	for _, opt := range extra {
		if !slices.Contains(opts, opt) {
			opts = append(opts, opt)
		}
	}
	return opts
}
