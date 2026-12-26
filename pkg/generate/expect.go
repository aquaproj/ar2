package generate

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
)

// ErrForeignSigner says a release was signed by someone other than who signs the package.
//
// What signed is read off the release, from the certificate or bundle beside the file, and
// whoever can change the release can put any certificate there: keyless signing gives one to
// anybody who asks with their own GitHub Actions run or their own account. So what was read
// is held to something the release doesn't decide, and a release signed by anyone else is
// treated the way a signature that doesn't verify is.
var ErrForeignSigner = errors.New("the release was signed by someone other than who signs the package")

// ErrUnreadableSigner says the file that names who signed a release was downloaded and can't
// be read. Whoever can change the release can make it so, and what it would have said is
// then not checked by anything, so it is treated as a signature that doesn't verify.
var ErrUnreadableSigner = errors.New("what names who signed the release can't be read")

// Signer is who signed a file, as the signing certificate records it.
type Signer struct {
	// Identity is the certificate's subject: a workflow URI for GitHub Actions, an email
	// address for a service account or a person.
	Identity string
	// Issuer is who vouched for the identity. Empty when the certificate doesn't say.
	Issuer string
	// Repository is the repository whose GitHub Actions run asked for the certificate, as
	// owner/name. It is where the workflow ran, which for a reusable workflow is not where
	// its file is: suzuki-shunsuke/pinact runs suzuki-shunsuke/go-release-workflow, and the
	// certificate names the workflow in its identity and pinact here. Empty for a
	// certificate that isn't GitHub Actions'.
	Repository string
}

// Expectation is who a package's releases are expected to be signed by.
//
// By default that is a GitHub Actions run of the package's own repository, whatever
// workflow it ran and wherever the workflow's file is. A reusable workflow can be called
// from any repository, so the workflow alone says nothing about whose release it signed;
// the repository the run belonged to does. A definition can say otherwise: a service
// account, a person, or a repository the package was renamed or moved from.
type Expectation struct {
	// Identity, IdentityRegexp and IdentityPrefix constrain the identity, at most one of
	// them. With none, it only has to be a URI on github.com.
	Identity       string
	IdentityRegexp string
	IdentityPrefix string
	// Issuer is the issuer expected. Empty means GitHub Actions'.
	Issuer string
	// Repository is the repository the run is expected to belong to, as owner/name. Empty
	// means Owner/Name.
	Repository string
	// Owner and Name are the package's repository.
	Owner string
	Name  string
}

// defaultIdentityRegexp is the identity a signer is held to when nothing says more: any
// workflow on github.com. Where it ran is held separately.
const defaultIdentityRegexp = `^https://github\.com/`

const githubPrefix = "https://github.com/"

// ExpectedRepository is the repository a GitHub Actions run is held to.
func (e *Expectation) ExpectedRepository() string {
	if e.Repository != "" {
		return e.Repository
	}
	return e.Owner + "/" + e.Name
}

// FromGitHub says whether the signer is expected to be a GitHub Actions run, which is the
// only kind of signer a certificate records a repository for.
func (e *Expectation) FromGitHub() bool {
	return e.expectedIssuer() == githubOIDCIssuer
}

// Check holds the signer to the expectation. what says which file was signed, for the
// error.
func (e *Expectation) Check(what string, s *Signer) error {
	if reason := e.mismatch(s); reason != "" {
		return &ForeignSignerError{What: what, Signer: *s, Expected: *e, Reason: reason}
	}
	return nil
}

// Opts is the expectation as cosign's flags, for verifying a signature whose signer
// couldn't be read beforehand: cosign then holds it to the same thing. The repository is
// given only for a GitHub Actions run, since no other certificate records one and cosign
// would fail every such signature.
func (e *Expectation) Opts() []string {
	var opts []string
	switch {
	case e.Identity != "":
		opts = append(opts, flagCertIdentity, e.Identity)
	case e.IdentityRegexp != "":
		opts = append(opts, flagCertIdentityRegexp, e.IdentityRegexp)
	default:
		opts = append(opts, flagCertIdentityRegexp, defaultIdentityRegexp)
	}
	opts = append(opts, flagCertOIDCIssuer, e.expectedIssuer())
	if e.FromGitHub() {
		opts = append(opts, FlagWorkflowRepository, e.ExpectedRepository())
	}
	return opts
}

// expectedIssuer is the issuer the signer is held to.
func (e *Expectation) expectedIssuer() string {
	return issuerOrGitHub(e.Issuer)
}

// mismatch says how the signer differs from the expectation, or "" when it doesn't.
func (e *Expectation) mismatch(s *Signer) string {
	if issuer := issuerOrGitHub(s.Issuer); issuer != e.expectedIssuer() {
		return fmt.Sprintf("the issuer is %s, not %s", issuer, e.expectedIssuer())
	}
	if reason := e.identityMismatch(s.Identity); reason != "" {
		return reason
	}
	if !e.FromGitHub() {
		// A service account or a person: the certificate records no run, and the identity
		// is the whole of who signed.
		return ""
	}
	want := e.ExpectedRepository()
	if s.Repository == "" {
		// A certificate from before Fulcio recorded the run, if there is one: where the
		// workflow is stands in for where it ran.
		if !hasPrefixFold(s.Identity, githubPrefix+want+"/") {
			return "the certificate doesn't say which repository the run belonged to, and the workflow isn't in " + want
		}
		return ""
	}
	if !strings.EqualFold(s.Repository, want) {
		return fmt.Sprintf("the run belonged to %s, not %s", s.Repository, want)
	}
	return ""
}

// identityMismatch says how the identity differs from what is expected, or "".
func (e *Expectation) identityMismatch(identity string) string {
	switch {
	case e.Identity != "":
		if identity != e.Identity {
			return "the identity isn't " + e.Identity
		}
	case e.IdentityRegexp != "":
		re, err := regexp.Compile(e.IdentityRegexp)
		if err != nil {
			return fmt.Sprintf("the identity pattern %s can't be read: %v", e.IdentityRegexp, err)
		}
		if !re.MatchString(identity) {
			return "the identity doesn't match " + e.IdentityRegexp
		}
	case e.IdentityPrefix != "":
		if !strings.HasPrefix(identity, e.IdentityPrefix) {
			return "the identity doesn't start with " + e.IdentityPrefix
		}
	default:
		if !strings.HasPrefix(identity, githubPrefix) {
			return "the identity isn't a workflow on github.com"
		}
	}
	return ""
}

// ForeignSignerError is a release signed by someone other than who signs the package.
type ForeignSignerError struct {
	What     string
	Signer   Signer
	Expected Expectation
	Reason   string
}

func (e *ForeignSignerError) Error() string {
	by := e.Signer.Identity
	if e.Signer.Issuer != "" {
		by += " (issuer " + e.Signer.Issuer + ")"
	}
	if e.Signer.Repository != "" {
		by += ", run from " + e.Signer.Repository
	}
	return fmt.Sprintf("%s: %s was signed by %s: %s. "+
		"If that is who signs the package's releases, the definition has to say so",
		ErrForeignSigner.Error(), e.What, by, e.Reason)
}

func (e *ForeignSignerError) Unwrap() error {
	return ErrForeignSigner
}

// hasPrefixFold is strings.HasPrefix ignoring case, which is how GitHub compares an owner
// and a repository's names.
func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// RenderVersion fills in the version where a signing setting is written with it, the two ways
// the definitions write it.
func RenderVersion(s, version string) string {
	return strings.NewReplacer(
		"{{.Version}}", version,
		"{{trimV .Version}}", strings.TrimPrefix(version, "v"),
	).Replace(s)
}

// FlagWorkflowRepository is the cosign flag naming the repository a GitHub Actions run
// belonged to.
const FlagWorkflowRepository = "--certificate-github-workflow-repository"

// ExpectationOfCosign is what a cosign configuration expects the signer to be: the flags it is
// given, and the fields a generated file holds them in. owner and name are the package's
// repository, which a GitHub Actions run is held to when nothing names another.
func ExpectationOfCosign(c *aquaregistry.Cosign, owner, name, version string) *Expectation {
	e := &Expectation{Owner: owner, Name: name}
	if c == nil {
		return e
	}
	e.Identity = c.CertificateIdentity
	e.IdentityRegexp = c.CertificateIdentityRegexp
	e.Issuer = c.CertificateOIDCIssuer
	e.Repository = c.CertificateGitHubWorkflowRepository
	applySignerOpts(e, c.Opts)
	e.Identity = RenderVersion(e.Identity, version)
	e.IdentityRegexp = RenderVersion(e.IdentityRegexp, version)
	return e
}

// applySignerOpts reads what cosign's flags say about the signer into the expectation.
//
// A flag is written either with its value after it or as --flag=value.
func applySignerOpts(e *Expectation, opts []string) {
	for i := 0; i < len(opts); i++ {
		flag, value, inline := strings.Cut(opts[i], "=")
		if !signerFlag(flag) {
			continue
		}
		if !inline {
			if i+1 >= len(opts) {
				return
			}
			i++
			value = opts[i]
		}
		switch flag {
		case flagCertIdentity:
			e.Identity, e.IdentityRegexp = value, ""
		case flagCertIdentityRegexp:
			e.IdentityRegexp, e.Identity = value, ""
		case flagCertOIDCIssuer:
			e.Issuer = value
		case FlagWorkflowRepository:
			e.Repository = value
		}
	}
}
