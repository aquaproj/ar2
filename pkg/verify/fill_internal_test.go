package verify

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/sign"
)

func TestFetches(t *testing.T) {
	t.Parallel()
	tests := []struct {
		typ  string
		want bool
	}{
		{typ: aquaregistry.PkgInfoTypeGitHubRelease, want: true},
		{typ: aquaregistry.PkgInfoTypeHTTP, want: true},
		// These build from source through another tool that verifies for itself, so
		// there is no artifact to hash.
		{typ: aquaregistry.PkgInfoTypeGoInstall, want: false},
		{typ: aquaregistry.PkgInfoTypeCargo, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.typ, func(t *testing.T) {
			t.Parallel()
			if got := fetches(&generate.Asset{Type: tt.typ}); got != tt.want {
				t.Errorf("fetches(%q) is %v, want %v", tt.typ, got, tt.want)
			}
		})
	}
}

func TestSetChecksum(t *testing.T) {
	t.Parallel()
	t.Run("records a missing checksum", func(t *testing.T) {
		t.Parallel()
		a := &generate.Asset{}
		if err := setChecksum(a, "abc"); err != nil {
			t.Fatal(err)
		}
		if a.Checksum != "abc" || a.ChecksumAlgorithm != ChecksumAlgorithm {
			t.Errorf("the checksum wasn't recorded: %+v", a)
		}
	})
	t.Run("accepts a digest that matches", func(t *testing.T) {
		t.Parallel()
		if err := setChecksum(&generate.Asset{Checksum: "abc"}, "abc"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("rejects a digest that doesn't", func(t *testing.T) {
		t.Parallel()
		// Disagreeing means the asset was replaced after it was published, which is
		// the case a checksum exists to catch.
		if err := setChecksum(&generate.Asset{Checksum: "abc", Asset: "a.tar.gz"}, "def"); err == nil {
			t.Error("a digest that doesn't match the bytes must be an error")
		}
	})
}

// A cargo entry has no artifact, so filling it asks nothing of the release and leaves
// nothing for a person to look at. Before, every version of a cargo package went out for
// review over a check that could never have run.
func TestFill_buildsRatherThanFetches(t *testing.T) {
	t.Parallel()
	reg := &generate.Registry{Assets: []*generate.Asset{
		{OS: "linux", Arch: "amd64", Type: aquaregistry.PkgInfoTypeCargo, Crate: "bat"},
		{OS: "darwin", Arch: "arm64", Type: aquaregistry.PkgInfoTypeGoInstall},
	}}
	needsReview, unresolved, err := New(nil, nil).Fill(t.Context(), discardLogger(), "crates.io/bat", "0.25.0", reg, true)
	if err != nil {
		t.Fatal(err)
	}
	if needsReview {
		t.Error("an entry with no artifact has nothing to review")
	}
	if len(unresolved) != 0 {
		t.Errorf("an entry with no artifact has no files to resolve, got %v", unresolved)
	}
	for _, a := range reg.Assets {
		if a.Checksum != "" {
			t.Errorf("%s/%s carries a checksum of nothing", a.OS, a.Arch)
		}
	}
}

// A 404 is the release saying it has no such asset, which is about the release and not
// about the moment: the entry goes, and the environments that do work keep the version.
func TestRefused(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "not there", err: fmt.Errorf("download: %w", &StatusError{Code: 404}), want: true},
		{name: "not ours", err: &StatusError{Code: 403}, want: true},
		{name: "a bad minute", err: &StatusError{Code: 500}, want: false},
		{name: "a rate limit is the moment", err: &StatusError{Code: 429}, want: false},
		{name: "not a status at all", err: errors.New("connection reset by peer"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Refused(tt.err); got != tt.want {
				t.Errorf("Refused is %v, want %v", got, tt.want)
			}
		})
	}
}

// An environment the release publishes nothing for is left out, and the ones it does
// publish keep the version.
func TestComplete_leavesTheEnvironmentOut(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "windows") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, "an asset")
	}))
	defer srv.Close()

	reg := &generate.Registry{Assets: []*generate.Asset{
		{OS: "linux", Arch: "amd64", Format: "raw", URL: srv.URL + "/linux-amd64"},
		{OS: "windows", Arch: "amd64", Format: "raw", URL: srv.URL + "/windows-amd64"},
	}}
	v := New(srv.Client(), nil)
	filled, err := v.Complete(context.Background(), discardLogger(), "a/package", "v1.0.0", reg, false)
	if err != nil {
		t.Fatal(err)
	}
	if filled.Offered != 1 {
		t.Errorf("the file offers %d environments", filled.Offered)
	}
	if len(reg.Assets) != 1 || reg.Assets[0].OS != "linux" {
		t.Fatalf("what the file holds is %+v", reg.Assets)
	}
	if len(filled.Excluded) != 1 {
		t.Fatalf("what went is %+v", filled.Excluded)
	}
	if got := filled.Excluded[0].Environment(); got != "windows/amd64" {
		t.Errorf("what went is %q", got)
	}
	if !strings.Contains(filled.Excluded[0].Reason, "404") {
		t.Errorf("why it went is %q", filled.Excluded[0].Reason)
	}
}

// A version the release publishes nothing for at all is not a file: the entries stay as
// they were generated, and what becomes of it is the caller's.
func TestComplete_nothingIsLeft(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	reg := &generate.Registry{Assets: []*generate.Asset{
		{OS: "linux", Arch: "amd64", Format: "raw", URL: srv.URL + "/linux-amd64"},
	}}
	v := New(srv.Client(), nil)
	filled, err := v.Complete(context.Background(), discardLogger(), "a/package", "v1.0.0", reg, false)
	if err != nil {
		t.Fatal(err)
	}
	if filled.Offered != 0 {
		t.Errorf("the file offers %d environments", filled.Offered)
	}
	if len(reg.Assets) != 1 {
		t.Errorf("what the file holds is %+v", reg.Assets)
	}
}

// A server error, a rate limit and a connection that failed are the moment rather than the
// release, and so is nothing else.
func TestTransient(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "a server error", err: fmt.Errorf("download: %w", &StatusError{Code: 502}), want: true},
		{name: "a rate limit", err: &StatusError{Code: 429}, want: true},
		{name: "a connection that failed", err: &url.Error{Op: "Get", URL: "https://example.com", Err: errors.New("connection reset by peer")}, want: true},
		{name: "not there", err: &StatusError{Code: 404}, want: false},
		{name: "a digest that disagrees", err: fmt.Errorf("%w: the digest", ErrTampered), want: false},
		{name: "anything else", err: errors.New("unarchive"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Transient(tt.err); got != tt.want {
				t.Errorf("Transient is %v, want %v", got, tt.want)
			}
		})
	}
}

// A digest that disagrees with the bytes and a signature that doesn't verify both say the
// release can't be trusted as it stands.
func TestTampered(t *testing.T) {
	t.Parallel()
	if err := setChecksum(&generate.Asset{Checksum: "abc", Asset: "a.tar.gz"}, "def"); !Tampered(err) {
		t.Errorf("a digest that disagrees isn't tampering: %v", err)
	}
	if !Tampered(fmt.Errorf("check: %w", sign.ErrUnverified)) {
		t.Error("a signature that doesn't verify isn't tampering")
	}
	if Tampered(&StatusError{Code: 500}) {
		t.Error("a server error is tampering")
	}
}

// A server having a bad minute stops the version, for the next run to try again, rather than
// sending it out for review or leaving the environment out.
func TestComplete_stopsOnAServerError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "windows") {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, "an asset")
	}))
	defer srv.Close()

	reg := &generate.Registry{Assets: []*generate.Asset{
		{OS: "linux", Arch: "amd64", Format: "raw", URL: srv.URL + "/linux-amd64"},
		{OS: "windows", Arch: "amd64", Format: "raw", URL: srv.URL + "/windows-amd64"},
	}}
	_, err := New(srv.Client(), nil).Complete(context.Background(), discardLogger(), "a/package", "v1.0.0", reg, false)
	if !Transient(err) {
		t.Fatalf("got %v, want an error the next run tries again", err)
	}
}

// A refused asset of a GitHub release is the release not having it; any other type's URL is
// the definition's, so a 404 there is left for a person to look at.
func TestFilled_refused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		typ    string
		absent bool
	}{
		{typ: "github_release", absent: true},
		{typ: "http", absent: false},
	} {
		filled := &Filled{}
		filled.refused(&generate.Asset{OS: "linux", Arch: "amd64", Type: tc.typ}, "status code 404")
		if len(filled.Excluded) != 1 {
			t.Fatalf("%s: what went is %+v", tc.typ, filled.Excluded)
		}
		if got := filled.Excluded[0].Absent; got != tc.absent {
			t.Errorf("%s: absent is %v", tc.typ, got)
		}
		// Either way the asset isn't there now, which is what may change later.
		if !filled.Excluded[0].Unavailable {
			t.Errorf("%s: a refused asset isn't said to be unavailable", tc.typ)
		}
	}
}

// A build for another arch is the release's answer, and waiting doesn't change it.
func TestFilled_wrongArchIsNotUnavailable(t *testing.T) {
	t.Parallel()
	filled := &Filled{}
	filled.wrongArch(&generate.Asset{OS: "linux", Arch: "arm64", Type: "github_release"}, errNotArm64)
	if len(filled.Excluded) != 1 || filled.Excluded[0].Unavailable {
		t.Errorf("what went is %+v", filled.Excluded)
	}
}
