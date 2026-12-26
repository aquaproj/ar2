package sign

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/google/go-cmp/cmp"
)

const (
	goreleaserBundle = "/goreleaser/goreleaser/releases/download/v2.18.2/goreleaser.sigstore.json"
	goreleaserSAN    = "https://github.com/goreleaser/goreleaser/.github/workflows/release.yml@refs/tags/v2.18.2"
	githubIssuer     = "https://token.actions.githubusercontent.com"
)

// servingBundle is a Verifier whose downloads of goreleaser's bundle are answered with
// testdata/workflow.sigstore.json, and of anything else with 404.
func servingBundle(t *testing.T) *Verifier {
	t.Helper()
	b, err := os.ReadFile("testdata/workflow.sigstore.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != goreleaserBundle {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if _, err := w.Write(b); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)
	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &Verifier{httpClient: &http.Client{Transport: &toServer{host: base.Host}}}
}

type toServer struct{ host string }

func (s *toServer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme = "http"
	r.URL.Host = s.host
	return http.DefaultTransport.RoundTrip(r) //nolint:wrapcheck
}

func goreleaserAsset(bundle string, c *aquaregistry.Cosign) *generate.Asset {
	c.Bundle = &aquaregistry.DownloadedFile{Type: "github_release", Asset: &bundle}
	return &generate.Asset{
		OS: "linux", Arch: "amd64", Type: "github_release",
		RepoOwner: "goreleaser", RepoName: "goreleaser", Asset: "goreleaser.tar.gz",
		Cosign: c,
	}
}

// pinCase is an entry's cosign settings, and what pin makes of them.
type pinCase struct {
	name    string
	bundle  string
	cosign  *aquaregistry.Cosign
	want    []string
	foreign bool
}

func pinCases() []pinCase { //nolint:funlen // one case each
	return []pinCase{
		{
			name:   "a pattern is replaced by the name read, with where the run was",
			bundle: "goreleaser.sigstore.json",
			cosign: &aquaregistry.Cosign{Opts: []string{
				"--certificate-identity-regexp", `^https://github\.com/goreleaser/goreleaser/\.github/workflows/.+\.ya?ml@refs/tags/\Q{{.Version}}\E$`,
				"--certificate-oidc-issuer", githubIssuer,
			}},
			want: []string{
				"--certificate-identity", goreleaserSAN,
				"--certificate-oidc-issuer", githubIssuer,
				"--certificate-github-workflow-repository", "goreleaser/goreleaser",
				"--certificate-github-workflow-ref", "refs/tags/v2.18.2",
			},
		},
		{
			name:   "a pattern the name doesn't match stops the asset",
			bundle: "goreleaser.sigstore.json",
			cosign: &aquaregistry.Cosign{Opts: []string{
				"--certificate-identity-regexp", `^https://github\.com/goreleaser/goreleaser/\.github/workflows/other\.yml@`,
			}},
			foreign: true,
		},
		{
			name:   "a pattern in the field is held to as well",
			bundle: "goreleaser.sigstore.json",
			cosign: &aquaregistry.Cosign{
				CertificateIdentityRegexp: `^https://github\.com/goreleaser/goreleaser/\.github/workflows/other\.yml@`,
			},
			foreign: true,
		},
		{
			name:   "an exact name the definition gives stays, and the repository is added",
			bundle: "goreleaser.sigstore.json",
			cosign: &aquaregistry.Cosign{Opts: []string{
				"--certificate-identity", "https://github.com/goreleaser/goreleaser/.github/workflows/release.yml@refs/tags/{{.Version}}",
			}},
			want: []string{
				"--certificate-identity", "https://github.com/goreleaser/goreleaser/.github/workflows/release.yml@refs/tags/{{.Version}}",
				"--certificate-github-workflow-repository", "goreleaser/goreleaser",
			},
		},
		{
			name:   "an exact name of another repository's run stops the asset",
			bundle: "goreleaser.sigstore.json",
			cosign: &aquaregistry.Cosign{Opts: []string{
				"--certificate-identity", goreleaserSAN,
				"--certificate-github-workflow-repository", "goreleaser/nfpm",
			}},
			foreign: true,
		},
		{
			name:   "a signer that can't be read is held to the repository by cosign",
			bundle: "missing.sigstore.json",
			cosign: &aquaregistry.Cosign{Opts: []string{
				"--certificate-identity-regexp", `^https://github\.com/`,
			}},
			want: []string{
				"--certificate-identity-regexp", `^https://github\.com/`,
				"--certificate-github-workflow-repository", "goreleaser/goreleaser",
			},
		},
		{
			name:   "a signer that can't be read, expected to be an account, isn't held to a repository",
			bundle: "missing.sigstore.json",
			cosign: &aquaregistry.Cosign{Opts: []string{
				"--certificate-identity", "keyless@projectsigstore.iam.gserviceaccount.com",
				"--certificate-oidc-issuer", "https://accounts.google.com",
			}},
			want: []string{
				"--certificate-identity", "keyless@projectsigstore.iam.gserviceaccount.com",
				"--certificate-oidc-issuer", "https://accounts.google.com",
			},
		},
	}
}

// What is read off the signature is held to who signs the package before it replaces the
// pattern, and the repository the run belonged to is held to by cosign as well.
func TestPin(t *testing.T) {
	t.Parallel()
	for _, tt := range pinCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			v := servingBundle(t)
			asset := goreleaserAsset(tt.bundle, tt.cosign)
			err := v.pin(context.Background(), slog.New(slog.DiscardHandler), "goreleaser/goreleaser", "v2.18.2", asset)
			if tt.foreign {
				if !errors.Is(err, generate.ErrForeignSigner) {
					t.Fatalf("the signer wasn't refused: %v", err)
				}
				if errors.Is(err, ErrUnverified) {
					t.Error("a signer by someone else is taken for a signature that didn't verify, which a wrong guess is dropped for")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tt.want, asset.Cosign.Opts); diff != "" {
				t.Errorf("(-want +got):\n%s", diff)
			}
			if asset.Cosign.CertificateIdentityRegexp != "" {
				t.Errorf("the pattern in the field is still there: %s", asset.Cosign.CertificateIdentityRegexp)
			}
		})
	}
}

// The package's repository is the one the entry downloads from. A run of another repository
// signing it isn't the package's, even naming a workflow the definition allows.
func TestPin_anotherRepository(t *testing.T) {
	t.Parallel()
	v := servingBundle(t)
	asset := goreleaserAsset("goreleaser.sigstore.json", &aquaregistry.Cosign{Opts: []string{
		"--certificate-identity-regexp", `^https://github\.com/`,
	}})
	// Moved: the release is downloaded from goreleaser/goreleaser, and the definition says the
	// package's runs are goreleaser/other's.
	asset.Cosign.Opts = append(asset.Cosign.Opts, "--certificate-github-workflow-repository=goreleaser/other")
	err := v.pin(context.Background(), slog.New(slog.DiscardHandler), "goreleaser/goreleaser", "v2.18.2", asset)
	if !errors.Is(err, generate.ErrForeignSigner) {
		t.Fatalf("the signer wasn't refused: %v", err)
	}
}

// An entry verified with a key names no signer, and nothing is read or added for it.
func TestPin_key(t *testing.T) {
	t.Parallel()
	v := servingBundle(t)
	asset := goreleaserAsset("missing.sigstore.json", &aquaregistry.Cosign{Opts: []string{"--key", "https://example.com/cosign.pub"}})
	if err := v.pin(context.Background(), slog.New(slog.DiscardHandler), "goreleaser/goreleaser", "v2.18.2", asset); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"--key", "https://example.com/cosign.pub"}, asset.Cosign.Opts); diff != "" {
		t.Error(diff)
	}
}
