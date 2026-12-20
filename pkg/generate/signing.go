package generate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	genrgst "github.com/aquaproj/aqua/v2/pkg/controller/generate-registry"
	"github.com/aquaproj/ar2/pkg/migrate"
)

// inferSigning records, per environment, how the release signs that asset.
//
// A release says how it is signed by what it carries: a .sigstore.json, a .sig and
// a .pem, a cosign.pub. aqua gr reads the checksum file's signature that way, and
// the same reading applies to each asset when the generated file holds one entry per
// environment.
//
// What aqua gr can't read off an asset list is who signed, so it constrains the
// identity to a workflow of the package's own repository and leaves it at that. It
// reads a list because it reads one for every release in a package's history. Here
// there is one release, and the bundle it names is a few kilobytes beside an asset that
// is downloaded whole a moment later, so the signer is read rather than assumed.
//
// A definition that already says how the asset is signed wins. It was written by
// someone who knows the release, and it can name a signer nothing in the release does
// -- gosec's public key lives in the repository rather than in the release.
//
// Only cosign is inferred. SLSA provenance already is, by aqua gr, from an asset
// ending in .intoto.jsonl. Minisign is not: a .minisig says a signature exists but
// not which public key it should verify against, and a signature checked against no
// particular key is not a check.
//
// Who signed is read off the release, and whoever can change the release can sign it as
// themselves, so what is read is held to who signs the package: see Expectation. The
// definition says nothing about cosign here, so that is a GitHub Actions run of the
// package's own repository.
//
// It reports whether a cosign entry had to be verified against that expectation because
// who signed couldn't be read: a failure of that check is not a guess that was wrong.
func (g *Generator) inferSigning(ctx context.Context, logger *slog.Logger, input *Input, base *aquaregistry.PackageInfo, reg *Registry, assetNames map[string]struct{}) (bool, error) {
	owner, name, err := repo(input.PkgName)
	if err != nil {
		return false, err
	}
	unread := false
	for _, asset := range reg.Assets {
		// The definition may name the signing workflow by the spelling aqua has
		// deprecated. A file being generated now writes the one aqua reads first.
		asset.GitHubArtifactAttestations = migrate.Attestations(asset.GitHubArtifactAttestations)
		if asset.Asset == "" || asset.Cosign != nil {
			continue
		}
		cosign := genrgst.InferCosign(owner, name, asset.Asset, assetNames)
		if cosign == nil {
			continue
		}
		expected := packageExpectation(base, owner, name)
		held, err := g.heldToTheSigner(ctx, logger, owner, name, input.Version, cosign, expected, "the signature of "+asset.Asset)
		if err != nil {
			return false, err
		}
		unread = unread || held.unread
		asset.Cosign = held.cosign
	}
	if err := g.inferPackslip(ctx, logger, base, owner, name, input.Version, reg, assetNames); err != nil {
		return false, err
	}
	return unread, nil
}

// packageExpectation is who signs the package when the definition doesn't say: a GitHub
// Actions run of its repository. The repository is the definition's, which is where the
// release is, falling back to the package's name.
func packageExpectation(base *aquaregistry.PackageInfo, owner, name string) *Expectation {
	if base != nil && base.RepoOwner != "" && base.RepoName != "" {
		owner, name = base.RepoOwner, base.RepoName
	}
	return &Expectation{Owner: owner, Name: name}
}

// inferPackslip records, on each entry the release's packslip bundle covers, who signed the
// bundle.
//
// packslip publishes one signed bundle for the whole release, packslip.sigstore.json, which
// records the digests of its artifacts. aqua gr pins the signer to a workflow of the
// package's own repository, as an identity prefix. The bundle is a few kilobytes and says
// who signed it, so the signer is read rather than assumed: the identity, ref included, and
// the issuer that vouched for it. Every entry of the release shares the one bundle, so it is
// read once.
//
// A definition saying whom to trust wins, as it does for cosign. A bundle that can't be read
// leaves aqua gr's prefix, for the verification that follows to decide. A bundle signed with
// a key has no identity, and nothing in the release says which key, so an entry pinned to
// nothing would be no check: it gets no packslip unless the definition names the key.
//
// What the bundle names is held to who signs the package (see Expectation): the definition's
// identity prefix and issuer, and a run of the package's repository. aqua checks a packslip
// bundle's identity and issuer and not the repository the run belonged to, so a bundle whose
// signer can't be read here isn't let through on a prefix: one that didn't download is tried
// again on the next run, and one that downloaded and can't be read stops the version. The
// bundle is read only when an entry needs it.
func (g *Generator) inferPackslip(ctx context.Context, logger *slog.Logger, base *aquaregistry.PackageInfo, owner, name, version string, reg *Registry, assetNames map[string]struct{}) error {
	if _, ok := assetNames[aquaregistry.BundleAssetPackslip]; !ok {
		return nil
	}
	var entries []*Asset
	for _, asset := range reg.Assets {
		if !inRelease(asset, owner, name) {
			continue
		}
		// A copy: the settings may be the definition's own, shared with every version
		// the run generates, and what this version's bundle says is this version's.
		ps := aquaregistry.Packslip{}
		if asset.Packslip != nil {
			ps = *asset.Packslip
		}
		asset.Packslip = &ps
		if !enabled(asset.Packslip.Enabled) {
			continue
		}
		entries = append(entries, asset)
	}
	if !slices.ContainsFunc(entries, func(a *Asset) bool { return !namesSigner(a.Packslip) }) {
		return nil
	}
	url := fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/%s",
		owner, name, pathEscape(version), aquaregistry.BundleAssetPackslip)
	signer, err := readSigner(ctx, g.httpClient, url)
	if err != nil {
		return unreadPackslip(url, err)
	}
	expected := packageExpectation(base, owner, name)
	for _, asset := range entries {
		ps, err := heldToPackslip(logger, asset.Packslip, signer, expected)
		if err != nil {
			return err
		}
		asset.Packslip = ps
	}
	return nil
}

// namesSigner says whether the definition names whom to trust for a packslip bundle in a
// way the bundle isn't read for.
func namesSigner(ps *aquaregistry.Packslip) bool {
	return ps.Identity != "" || ps.PublicKey != "" || ps.Pin != ""
}

// unreadPackslip is why a version stops when its packslip bundle's signer can't be read: a
// download that may work next time, or a file that downloaded and doesn't say.
func unreadPackslip(url string, err error) error {
	if _, ok := errors.AsType[*DownloadError](err); ok {
		return fmt.Errorf("read who signed the packslip bundle %s: %w", url, err)
	}
	if errors.Is(err, ErrUnreadableSigner) {
		return fmt.Errorf("read who signed the packslip bundle %s: %w", url, err)
	}
	return fmt.Errorf("%w: the packslip bundle %s: %w", ErrUnreadableSigner, url, err)
}

// heldToPackslip is the entry's packslip configuration, held to the bundle's signer when the
// definition doesn't say whom to trust.
//
// The definition's identity prefix and issuer are what the signer is held to, not what it is
// replaced with: they are the package's, and the bundle is the release's.
func heldToPackslip(logger *slog.Logger, ps *aquaregistry.Packslip, s *signer, base *Expectation) (*aquaregistry.Packslip, error) {
	if namesSigner(ps) {
		return ps, nil
	}
	if s.Identity == "" {
		if ps.IdentityPrefix != "" {
			return ps, nil
		}
		logger.Warn("the release signs its packslip bundle with a key rather than with an identity, which only a definition can name")
		return nil, nil //nolint:nilnil // no packslip is what the entry is left with
	}
	expected := *base
	expected.IdentityPrefix = ps.IdentityPrefix
	expected.Issuer = ps.Issuer
	if err := expected.Check("the packslip bundle", s); err != nil {
		return nil, err
	}
	ps.Identity = s.Identity
	ps.IdentityPrefix = ""
	ps.Issuer = issuerOrGitHub(s.Issuer)
	return ps, nil
}

// inRelease reports whether the entry downloads an asset of the package's own release on
// GitHub, which is the release whose packslip bundle covers it.
func inRelease(asset *Asset, owner, name string) bool {
	if asset.Type != aquaregistry.PkgInfoTypeGitHubRelease || asset.Host != "" || asset.Asset == "" {
		return false
	}
	return (asset.RepoOwner == "" || strings.EqualFold(asset.RepoOwner, owner)) &&
		(asset.RepoName == "" || strings.EqualFold(asset.RepoName, name))
}

// pathEscape escapes a tag for a release download URL's path.
func pathEscape(tag string) string {
	return url.PathEscape(tag)
}

// heldToTheSigner replaces what the inference assumed about the signer with what the
// release says, and drops the configuration when the release says the assumption can't
// hold.
//
// The inference constrains the identity to a workflow of the package's own repository,
// which is where most releases are signed and not where all of them are: smallstep signs
// its releases from a workflow in smallstep/workflows, so an entry naming
// smallstep/certificates is held to an identity the certificate doesn't carry and no
// version merges under it.
//
// What says who signed is a file beside the asset: a bundle, or the certificate that goes
// with a signature. Either is a few kilobytes next to an asset that is downloaded whole a
// moment later, so the signer is read rather than assumed.
//
// A bundle signed with a key has no identity in it. Holding it to one can't succeed, so an
// entry saying it does is an entry no version can merge under; what such a release needs is
// a definition naming the key, which nothing here can find.
//
// What is read is held to who signs the package first (see Expectation): whoever can change
// the release can sign it as themselves, and the signature would verify against what they
// put there. Material that can't be read is no reason to fall back on the inference's
// assumption, which names a workflow and an exact tag and not the repository the run
// belonged to; cosign is given the expectation itself, and holds the signature to it.
func (g *Generator) heldToTheSigner(ctx context.Context, logger *slog.Logger, owner, name, version string, cosign *aquaregistry.Cosign, expected *Expectation, what string) (*held, error) {
	url, read, ok := signerMaterial(owner, name, version, cosign)
	if !ok {
		return &held{cosign: cosign}, nil
	}
	signer, err := read(ctx, g.httpClient, url)
	if _, ok := errors.AsType[*DownloadError](err); ok {
		// Not read yet, which says nothing about who signed: the version waits for the
		// next run rather than being verified against a signer that may not be the kind
		// the release uses, such as a key.
		return nil, fmt.Errorf("read who signed %s: %w", what, err)
	}
	if err != nil {
		logger.Warn("failed to read what says who signed, so the signature is verified against who signs the package",
			"material", url, "error", err.Error())
		cosign.Opts = append(withoutSigner(cosign.Opts), expected.Opts()...)
		return &held{cosign: cosign, unread: true}, nil
	}
	if signer.Identity == "" {
		logger.Warn("the release signs the asset with a key rather than with an identity, which only a definition can name",
			"material", url)
		return &held{}, nil
	}
	if err := expected.Check(what, signer); err != nil {
		return nil, err
	}
	cosign.Opts = heldTo(cosign.Opts, signer)
	return &held{cosign: cosign}, nil
}

// held is a cosign configuration held to who signs the package.
type held struct {
	// cosign is nil when the release signs with a key nothing names.
	cosign *aquaregistry.Cosign
	// unread says who signed couldn't be read, and cosign is given the expectation.
	unread bool
}

// withoutSigner drops the flags that say who signed, leaving where the signature is.
func withoutSigner(opts []string) []string {
	out := make([]string, 0, len(opts))
	for i := 0; i < len(opts); i++ {
		flag, _, inline := strings.Cut(opts[i], "=")
		if !signerFlag(flag) {
			out = append(out, opts[i])
			continue
		}
		if !inline {
			i++
		}
	}
	return out
}

// signerFlag says whether a cosign flag says who signed.
func signerFlag(opt string) bool {
	switch opt {
	case flagCertIdentity, flagCertIdentityRegexp, flagCertOIDCIssuer, FlagWorkflowRepository:
		return true
	default:
		return false
	}
}

// signerMaterial is where in the release it says who signed, and how to read it.
//
// The bundle first: a release that publishes one publishes everything in it, and a
// certificate beside it would say the same thing. A release with neither is one the
// inference had nothing to go on for, which is where this is of no help either.
//
// The bundle is named as an asset, the certificate as the argument cosign reads it from,
// so the certificate's URL arrives with the version still a template in it.
func signerMaterial(owner, name, version string, cosign *aquaregistry.Cosign) (string, reader, bool) {
	if cosign.Bundle != nil && cosign.Bundle.Asset != nil {
		return fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/%s",
			owner, name, version, *cosign.Bundle.Asset), readSigner, true
	}
	if url, ok := optValue(cosign.Opts, flagCertificate); ok {
		return strings.ReplaceAll(url, "{{.Version}}", version), readCertificateSigner, true
	}
	return "", nil, false
}

// reader reads who signed out of one of the files the release publishes to say so.
type reader func(context.Context, *http.Client, string) (*signer, error)

// The arguments the inference writes for the identity, and the one naming the
// certificate to read it from.
const (
	flagCertificate        = "--certificate"
	flagCertIdentity       = "--certificate-identity"
	flagCertIdentityRegexp = "--certificate-identity-regexp"
	flagCertOIDCIssuer     = "--certificate-oidc-issuer"
)

// heldTo holds the arguments to the signer the release names, and leaves the rest of
// them as they are.
//
// Only the identity was assumed. The certificate and the signature are where cosign
// reads the signature from, and an entry that had those dropped for an identity would
// verify nothing at all. The regexp becomes the plain identity: one signer is known
// now, and a pattern for it would only be a pattern that could match another.
//
// The repository a GitHub Actions run belonged to is held to as well, when the certificate
// records it: the workflow alone may be a reusable one anybody can call, and cosign, and aqua
// when it installs, check the repository only when they are told to.
func heldTo(opts []string, s *signer) []string {
	held := make([]string, 0, len(opts)+4) //nolint:mnd // the four an entry can be missing
	written := map[string]bool{}
	for len(opts) > 0 {
		flag := opts[0]
		opts = opts[1:]
		if !signerFlag(flag) {
			held = append(held, flag)
			continue
		}
		opts = skipValue(opts)
		// The repository goes last, and only when the certificate says it.
		with := signerOpt(flag, s)
		if with == nil || written[with[0]] {
			continue
		}
		written[with[0]] = true
		held = append(held, with...)
	}
	for _, with := range [][]string{signerOpt(flagCertIdentity, s), signerOpt(flagCertOIDCIssuer, s)} {
		if !written[with[0]] {
			held = append(held, with...)
		}
	}
	if s.Repository != "" {
		held = append(held, FlagWorkflowRepository, s.Repository)
	}
	return held
}

// signerOpt is the flag and value saying what a signer flag says, of the signer: the identity
// in place of a pattern for it, the issuer, and nothing for the repository, which heldTo
// writes last.
func signerOpt(flag string, s *signer) []string {
	switch flag {
	case flagCertIdentity, flagCertIdentityRegexp:
		return []string{flagCertIdentity, s.Identity}
	case flagCertOIDCIssuer:
		return []string{flagCertOIDCIssuer, issuerOrGitHub(s.Issuer)}
	default:
		return nil
	}
}

// skipValue drops the value of the flag just read, which a flag at the end doesn't have.
func skipValue(opts []string) []string {
	if len(opts) == 0 {
		return opts
	}
	return opts[1:]
}

// optValue is what the given flag was written with, if it was written.
func optValue(opts []string, flag string) (string, bool) {
	for i, opt := range opts {
		if opt == flag && i+1 < len(opts) {
			return opts[i+1], true
		}
	}
	return "", false
}

// githubOIDCIssuer is who vouches for a workflow's identity, and what a certificate
// that doesn't record its issuer was signed for.
const githubOIDCIssuer = "https://token.actions.githubusercontent.com"

func issuerOrGitHub(issuer string) string {
	if issuer == "" {
		return githubOIDCIssuer
	}
	return issuer
}
