package generate

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode"
)

// signer is how a Sigstore bundle was signed, read from the bundle itself.
//
// A bundle says which of the two kinds it is. Keyless signing puts a Fulcio
// certificate in it, and the certificate names the workflow that asked for it, the
// repository whose run that was, and the issuer that vouched for it -- which is what a
// signature has to be held to for checking it to mean anything. Signing with a key puts
// a hint for the key instead and no certificate at all, and then the identity is empty:
// there is nothing to hold it to but the key, which the release doesn't have to carry.
type signer = Signer

// bundleLimit is how much of a bundle is read. One holds a signature, a certificate
// and a transparency log entry, and comes to a few kilobytes; a release asset far
// larger than this is not one, whatever it is named.
const bundleLimit = 1 << 20

// readSigner downloads a Sigstore bundle and reads how it was signed.
func readSigner(ctx context.Context, httpClient *http.Client, url string) (*signer, error) {
	b, err := readSigningMaterial(ctx, httpClient, url)
	if err != nil {
		return nil, err
	}
	return parseSigner(b)
}

// readCertificateSigner downloads the certificate beside a signature and reads who it names.
//
// A release that signs with a certificate and a signature rather than with a bundle says the
// same thing in another file: the certificate is the one Fulcio issued to whatever asked for
// it, and reading it is what tells the entry who to hold the signature to.
func readCertificateSigner(ctx context.Context, httpClient *http.Client, url string) (*signer, error) {
	b, err := readSigningMaterial(ctx, httpClient, url)
	if err != nil {
		return nil, err
	}
	return parseCertificateSigner(b)
}

// readSmallAsset downloads one of the small files beside an asset -- a bundle, a certificate --
// and reads it whole.
func readSmallAsset(ctx context.Context, httpClient *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create a request for the signing material: %w", err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request the signing material: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &DownloadError{StatusCode: resp.StatusCode, Status: resp.Status}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, bundleLimit))
	if err != nil {
		return nil, fmt.Errorf("read the signing material: %w", err)
	}
	return b, nil
}

// readSigningMaterial downloads what names who signed, refusing one larger than a bundle
// can be.
//
// Reading only the first part of it would be reading something other than what cosign and
// aqua read later: a bundle padded past the limit doesn't parse here and does there, and the
// signer it names would go unchecked. So it is read one byte further, and a file that has
// that byte isn't read at all.
func readSigningMaterial(ctx context.Context, httpClient *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create a request for the signing material: %w", err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, &DownloadError{Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &DownloadError{StatusCode: resp.StatusCode, Status: resp.Status}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, bundleLimit+1))
	if err != nil {
		return nil, &DownloadError{Err: err}
	}
	if len(b) > bundleLimit {
		return nil, fmt.Errorf("%w: it is larger than %d bytes", errSigningMaterialSize, bundleLimit)
	}
	return b, nil
}

// rawBundle is the part of the Sigstore bundle format that says who signed.
//
// Cert is where the older format cosign's sign-blob --bundle writes keeps the
// certificate: as base64 of its PEM, beside the signature and the transparency log
// entry, rather than as verification material. cosign verifies that format too, and
// some releases still publish it.
type rawBundle struct {
	Cert string `json:"cert"`

	VerificationMaterial struct {
		Certificate *struct {
			RawBytes []byte `json:"rawBytes"`
		} `json:"certificate"`
		X509CertificateChain *struct {
			Certificates []struct {
				RawBytes []byte `json:"rawBytes"`
			} `json:"certificates"`
		} `json:"x509CertificateChain"`
		PublicKey *struct {
			Hint string `json:"hint"`
		} `json:"publicKey"`
	} `json:"verificationMaterial"`
}

// parseSigner reads the bundle's verification material.
func parseSigner(b []byte) (*signer, error) {
	raw := &rawBundle{}
	if err := json.Unmarshal(b, raw); err != nil {
		return nil, fmt.Errorf("read the bundle as JSON: %w", err)
	}
	material := raw.VerificationMaterial
	var der []byte
	switch {
	case material.Certificate != nil:
		der = material.Certificate.RawBytes
	case material.X509CertificateChain != nil && len(material.X509CertificateChain.Certificates) > 0:
		der = material.X509CertificateChain.Certificates[0].RawBytes
	case material.PublicKey != nil:
		// Signed with a key. There is nothing here to constrain but the key.
		return &signer{}, nil
	case raw.Cert != "":
		return parseCertificateSigner([]byte(raw.Cert))
	default:
		return nil, errBundleMaterial
	}
	return signerOf(der)
}

// parseCertificateSigner reads the certificate beside a signature.
func parseCertificateSigner(b []byte) (*signer, error) {
	der, err := certificateDER(b)
	if err != nil {
		return nil, err
	}
	return signerOf(der)
}

// certificateDER is the certificate's own bytes, however the release wrote it down.
//
// cosign's --certificate takes the certificate as PEM or as base64 of it, so a release
// publishes whichever it was given -- smallstep publishes the base64. Either way what
// says who signed is the DER inside.
func certificateDER(b []byte) ([]byte, error) {
	if block, _ := pem.Decode(b); block != nil {
		return block.Bytes, nil
	}
	decoded, err := unbase64(b)
	if err != nil {
		return nil, errCertificateEncoding
	}
	if block, _ := pem.Decode(decoded); block != nil {
		return block.Bytes, nil
	}
	return decoded, nil
}

// unbase64 decodes base64 that may have been wrapped across lines.
func unbase64(b []byte) ([]byte, error) {
	packed := bytes.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, b)
	decoded := make([]byte, base64.StdEncoding.DecodedLen(len(packed)))
	n, err := base64.StdEncoding.Decode(decoded, packed)
	if err != nil {
		return nil, fmt.Errorf("decode the certificate as base64: %w", err)
	}
	return decoded[:n], nil
}

// signerOf reads who a certificate names.
//
// A workflow is named by a URI. An account is named by its email address: Fulcio issues a
// certificate to a Google service account with the account's address as the subject, which
// is how sigstore/cosign signs its checksum file before v3 and how knative signs its
// releases, keyless@projectsigstore.iam.gserviceaccount.com and
// signer@knative-releases.iam.gserviceaccount.com. cosign's --certificate-identity matches
// either.
func signerOf(der []byte) (*signer, error) {
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("read the certificate: %w", err)
	}
	issuer := certificateIssuer(cert)
	repository := certificateRepository(cert)
	if len(cert.URIs) > 0 {
		return &signer{Identity: cert.URIs[0].String(), Issuer: issuer, Repository: repository}, nil
	}
	if len(cert.EmailAddresses) > 0 {
		return &signer{Identity: cert.EmailAddresses[0], Issuer: issuer, Repository: repository}, nil
	}
	return nil, errCertificateNoIdentity
}

// The extensions a Fulcio certificate records the repository of a GitHub Actions run in.
// The first holds owner/name as it is and is the one cosign's
// --certificate-github-workflow-repository is checked against; the second holds the
// repository's URL as a DER string and replaced it. Fulcio still writes both.
var (
	oidRepositoryV1 = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 5}  //nolint:gochecknoglobals
	oidRepositoryV2 = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 12} //nolint:gochecknoglobals
)

// certificateRepository is the repository whose run asked for the certificate, as
// owner/name, or empty when the certificate doesn't say.
func certificateRepository(cert *x509.Certificate) string {
	for _, ext := range cert.Extensions {
		if ext.Id.Equal(oidRepositoryV1) {
			return extensionString(ext.Value)
		}
	}
	for _, ext := range cert.Extensions {
		if ext.Id.Equal(oidRepositoryV2) {
			return strings.TrimPrefix(extensionString(ext.Value), githubPrefix)
		}
	}
	return ""
}

// extensionString reads an extension's value written either as a DER string or as it is.
func extensionString(b []byte) string {
	var s string
	if _, err := asn1.Unmarshal(b, &s); err == nil {
		return s
	}
	return strings.TrimSpace(string(b))
}

// The extensions a Fulcio certificate records the issuer in. The newer one holds a
// DER string, the older one the value as it is.
// https://github.com/sigstore/fulcio/blob/main/docs/oid-info.md
var (
	oidIssuerV2 = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 8} //nolint:gochecknoglobals
	oidIssuer   = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 1} //nolint:gochecknoglobals
)

// certificateIssuer is who vouched for the certificate's identity, or empty when the
// certificate doesn't say.
func certificateIssuer(cert *x509.Certificate) string {
	for _, ext := range cert.Extensions {
		if !ext.Id.Equal(oidIssuerV2) {
			continue
		}
		var s string
		if _, err := asn1.Unmarshal(ext.Value, &s); err == nil {
			return s
		}
	}
	for _, ext := range cert.Extensions {
		if ext.Id.Equal(oidIssuer) {
			return string(ext.Value)
		}
	}
	return ""
}
