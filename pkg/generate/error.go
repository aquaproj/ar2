package generate

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

var (
	// errTie is returned when nothing in a release's asset names tells apart the assets of
	// an environment. A filter in the definition is what settles it.
	errTie = errors.New("assets of an environment can't be told apart by their names")
	// errNoAssetForEnv is why an environment the definition's supported_envs names is left
	// out when nothing was picked for it.
	errNoAssetForEnv = errors.New("the release has no asset for an environment the definition supports")
	// errNoAsset is returned when a release holds no asset for any environment.
	errNoAsset       = errors.New("the release has no asset for any environment")
	errPkgNameFormat = errors.New("the package name must be <repo_owner>/<repo_name>")
	// errSigningMaterialSize is returned for what names who signed when it is larger than
	// one can be.
	errSigningMaterialSize = fmt.Errorf("%w: the file is too large", ErrUnreadableSigner)
	// errBundleMaterial is returned for a bundle that holds neither a certificate nor a
	// public key, which is neither of the ways cosign verifies one.
	errBundleMaterial = errors.New("the signature bundle says neither a certificate nor a key verifies it")
	// errCertificateEncoding is returned when the file beside a signature isn't a
	// certificate written either of the ways cosign reads one.
	errCertificateEncoding = errors.New("the certificate beside the signature is neither PEM nor base64")
	// errCertificateNoIdentity is returned for a certificate with no subject to hold a
	// signature to.
	errCertificateNoIdentity = errors.New("the certificate names no identity")
)

// EmptyReleaseError says the release holds no asset at all: nothing that is uploaded, let
// alone one for an environment. tokei stopped publishing builds at v13.0.0-alpha.8 and
// went on making releases.
//
// It is told apart from a release whose assets name no environment, which a definition
// can settle with asset_rules. Nothing settles this one, unless assets are still being
// uploaded, which is why it carries when the release was published.
type EmptyReleaseError struct {
	// PublishedAt is when the release was published. Zero for one never published.
	PublishedAt time.Time
}

func (e *EmptyReleaseError) Error() string {
	return "the release has no assets"
}

// UnsettledReleaseError says a release's assets changed too recently to generate it: they
// may still be being uploaded, or uploaded again. Nothing is wrong with the version, and a
// later turn generates it.
type UnsettledReleaseError struct {
	// LastUpload is when the newest asset was uploaded.
	LastUpload time.Time
	// Settle is how long the assets have to stay as they are.
	Settle time.Duration
}

func (e *UnsettledReleaseError) Error() string {
	return "the release's assets changed less than " + e.Settle.String() + " ago, at " + e.LastUpload.UTC().Format(time.RFC3339)
}

// NoAsset says the release holds assets and none of them is for any environment: a release
// of an SBOM, of deb and rpm packages, or of the source alone. The same release read under
// the same definition picks nothing again.
func NoAsset(err error) bool {
	return errors.Is(err, errNoAsset)
}

// DownloadError is a file beside an asset -- a bundle, a certificate -- that didn't download:
// the server answered with something other than the file, or didn't answer.
//
// It is about the moment rather than the release, so a version stopped by it is tried again
// on the next run, and one that keeps being stopped by it is reported as such.
type DownloadError struct {
	// StatusCode and Status are what the server answered, zero when it didn't.
	StatusCode int
	Status     string
	// Err is why the request failed, when it did.
	Err error
}

func (e *DownloadError) Error() string {
	if e.Err != nil {
		return "the signing material didn't download: " + e.Err.Error()
	}
	return "the signing material didn't download: " + e.Status
}

func (e *DownloadError) Unwrap() error {
	return e.Err
}

// Transient says the download may work on another try: the server failed or limited the
// rate, or nothing answered. A file the release lists and the server says isn't there is
// one the release is changing under the run, which is a moment too.
func (e *DownloadError) Transient() bool {
	return e.Err != nil || e.StatusCode == http.StatusTooManyRequests ||
		e.StatusCode == http.StatusNotFound || e.StatusCode >= http.StatusInternalServerError
}
