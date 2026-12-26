package migrate

import (
	"strings"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
)

// checksumSigningFlags are the cosign options a definition may give for a checksum file's
// signature: the ones that say how far to trust it, which nothing in the release says.
//
// Where the signature and certificate are is read off the release, so a definition naming
// them would only be a second answer that can be wrong. Who signed is read off it too, and is
// held to the signer a definition names: see checksumSignerFlags. Whether to accept
// a certificate without an embedded SCT, or a signature missing from the transparency log, is
// a person's decision about one release: orlangure/gocovsh's v0.5.0 and v0.5.1 sign
// checksums.txt with a certificate that carries no SCT, which cosign refuses today, and the
// signer is still the release workflow.
var checksumSigningFlags = map[string]struct{}{ //nolint:gochecknoglobals
	"--insecure-ignore-sct":  {},
	"--insecure-ignore-tlog": {},
}

// checksumSignerFlags are the cosign options a definition may give to say who signs the
// release's checksum files, each followed by its value.
//
// Who signed is read off the release, and whoever can change the release can sign it as
// themselves. What is read is held to who signs the package, which is a GitHub Actions run of
// the package's repository unless these say otherwise: sigstore/cosign signed its checksum
// file as a Google service account before v3, and cri-o/cri-o signs from a run of
// cri-o/packaging.
var checksumSignerFlags = map[string]struct{}{ //nolint:gochecknoglobals
	"--certificate-identity":                   {},
	"--certificate-identity-regexp":            {},
	"--certificate-oidc-issuer":                {},
	"--certificate-github-workflow-repository": {},
}

// IsChecksumSigningFlag reports whether a checksum.cosign option is one a definition is read
// for: see checksumSigningFlags and checksumSignerFlags. A signer flag is read with the value
// after it.
//
// A flag may be written with its value after an equals sign, which is read as it is.
func IsChecksumSigningFlag(opt string) bool {
	flag, _, _ := strings.Cut(opt, "=")
	_, signing := checksumSigningFlags[flag]
	_, signer := checksumSignerFlags[flag]
	return signing || signer
}

// IsChecksumSignerFlag reports whether a checksum.cosign option says who signs the checksum
// files, and is followed by the value it says it with: see checksumSignerFlags.
func IsChecksumSignerFlag(opt string) bool {
	_, ok := checksumSignerFlags[opt]
	return ok
}

// ChecksumSigningOff reports whether the checksum settings say checksum.cosign.enabled: false,
// which a definition says for a version whose checksum files are signed in a way that can't
// be checked any more.
//
// charmbracelet/skate's v0.1.4 to v0.2.0 sign checksums.txt with a certificate from the
// Sigstore of 2022, which the trusted root cosign verifies against today no longer vouches
// for: "leaf certificate verification failed". Nothing about the release is wrong, and
// nothing a definition can say makes the signature check out. A person who has looked says
// so, for those versions.
func ChecksumSigningOff(c *aquaregistry.Checksum) bool {
	if c == nil || c.Cosign == nil {
		return false
	}
	return c.Cosign.Enabled != nil && !*c.Cosign.Enabled
}

// ChecksumSigningOpts returns the options of checksum.cosign.opts that are signing flags, in
// the order given, each signer flag with its value. Any other option there is left out, and
// so is a signer flag with no value after it.
func ChecksumSigningOpts(c *aquaregistry.Checksum) []string {
	if c == nil || c.Cosign == nil {
		return nil
	}
	var opts []string
	given := c.Cosign.Opts
	for i := 0; i < len(given); i++ {
		opt := given[i]
		switch {
		case IsChecksumSignerFlag(opt):
			if i+1 < len(given) {
				opts = append(opts, opt, given[i+1])
			}
			i++
		case IsChecksumSigningFlag(opt):
			opts = append(opts, opt)
		}
	}
	return opts
}

// ChecksumSigning returns the part of a definition's checksum settings that generating a
// version reads, or nil when there is none.
//
// The generator finds a release's checksum file in its asset list and checks the file's
// signature, so where the definition says the file is, and how it is signed, is read by
// nobody. What is read is whether to check the signature at all and how far to trust it,
// which only a person can say. With the check turned off the options aren't read either, so
// they don't stay.
func ChecksumSigning(c *aquaregistry.Checksum) *aquaregistry.Checksum {
	if ChecksumSigningOff(c) {
		off := false
		return &aquaregistry.Checksum{Cosign: &aquaregistry.Cosign{Enabled: &off}}
	}
	if opts := ChecksumSigningOpts(c); len(opts) > 0 {
		return &aquaregistry.Checksum{Cosign: &aquaregistry.Cosign{Opts: opts}}
	}
	return nil
}

// OverrideChecksumSigning returns what a version_override's checksum settings become, given
// whether the definition's own keep some.
//
// A version_override's checksum replaces the definition's whole rather than adding to it. One
// that says where the checksum file is and nothing about signing is what keeps the
// definition's signing settings from those versions, so when the definition keeps some it
// can't simply go: those versions would start skipping or loosening a check they make today.
// It becomes the shortest thing that still replaces them, saying the signature is checked.
// One that says nothing stays nil, inheriting as it does today.
func OverrideChecksumSigning(c *aquaregistry.Checksum, parentKeeps bool) *aquaregistry.Checksum {
	if c == nil {
		return nil
	}
	if kept := ChecksumSigning(c); kept != nil {
		return kept
	}
	if !parentKeeps {
		return nil
	}
	on := true
	return &aquaregistry.Checksum{Cosign: &aquaregistry.Cosign{Enabled: &on}}
}
