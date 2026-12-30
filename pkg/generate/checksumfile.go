package generate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strings"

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
func (g *Generator) checksumFiles(ctx context.Context, logger *slog.Logger, input *Input, base *aquaregistry.PackageInfo, names map[string]struct{}, assets []*Asset) ([]*ChecksumFile, error) {
	if checksumSigningOff(base) {
		logger.Warn("the definition turns off the signature of the release's checksum files, so they aren't checked")
		return nil, nil
	}
	return g.signedChecksumFiles(ctx, logger, input, base, names, assets, uninferableOpts(base))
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
// checksum.cosign.opts name, or else a GitHub Actions run of the package's repository. A
// file someone else signed is left alone when it lists none of assets, the entries' own:
// see listsNone.
//
// extra are the options the definition gives that the signature can't tell: see
// uninferableOpts. They go after the ones read off the signature.
func (g *Generator) signedChecksumFiles(ctx context.Context, logger *slog.Logger, input *Input, base *aquaregistry.PackageInfo, names map[string]struct{}, assets []*Asset, extra []string) ([]*ChecksumFile, error) {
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
		if errors.Is(err, ErrForeignSigner) {
			none, e := g.listsNone(ctx, owner, name, input.Version, file, cfg, assets)
			if e != nil {
				return nil, e
			}
			if none {
				logger.Warn("someone other than who signs the package signed a checksum file that lists none of the entries' assets, so it is left alone",
					"checksum_file", file, "reason", err.Error())
				continue
			}
		}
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

// listsNone says whether the checksum file lists other files of the release and none of the
// entries' assets.
//
// A release can carry a second product with a checksum file of its own, signed from that
// product's repository: yvgude/lean-ctx's has COCKPIT_SHA256SUMS beside SHA256SUMS. Such a
// file has nothing to say about the entries, so who signed it is no reason to stop them, and
// a definition can name only one signer. Nothing is lost by leaving it alone: whoever could
// put it in the release could as well have taken a checksum file out of it.
//
// Only a file read as listing something else counts. One that can't be read, or that gives a
// digest without saying whose, may be about the entries, and so may any file when an entry
// has no asset name to look for.
func (g *Generator) listsNone(ctx context.Context, owner, name, version, file string, cfg *aquaregistry.Checksum, assets []*Asset) (bool, error) {
	if len(assets) == 0 {
		return false, nil
	}
	url := fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/%s", owner, name, pathEscape(version), file)
	b, err := readSigningMaterial(ctx, g.httpClient, url)
	if _, ok := errors.AsType[*DownloadError](err); ok {
		return false, fmt.Errorf("read what the checksum file %s lists: %w", file, err)
	}
	if err != nil {
		return false, nil //nolint:nilerr // what it lists isn't known, so the signer stops the version
	}
	listed, _, err := checksum.ParseChecksumFile(string(b), cfg)
	if err != nil || len(listed) == 0 {
		return false, nil //nolint:nilerr // as above
	}
	for _, asset := range assets {
		if asset.Asset == "" {
			return false, nil
		}
		for l := range listed {
			if strings.EqualFold(path.Base(l), path.Base(asset.Asset)) {
				return false, nil
			}
		}
	}
	return true, nil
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
