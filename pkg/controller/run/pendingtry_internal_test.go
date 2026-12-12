package run

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/verify"
	"github.com/google/go-cmp/cmp"
)

// Trying again goes through what generating a version does, for the environments waited for
// only: an asset the server refuses is still not there, one built for another arch is there and
// doesn't work, and one that works is an entry, compared with the entry the environment had in
// the version it was waited for from.
func TestTryEnvironments_http(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(serveB))
	t.Cleanup(srv.Close)
	reg := &fakeRegistry{versions: map[string]*aquag2.Registry{"v1.0.0": registryOf(signed("linux", "arm64", "cosign"))}, config: &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		Type:   aquaregistry.PkgInfoTypeHTTP,
		URL:    srv.URL + "/b-{{.OS}}-{{.Arch}}",
		Format: "raw",
		Files:  []*aquaregistry.File{{Name: "b"}},
	}}}
	c := New(ghClient(t), srv.Client(), generate.New(nil, srv.Client()), reg, failingAutoMerger{}, verify.New(srv.Client(), nil), nil)
	published := &aquag2.Registry{Assets: []*generate.Asset{{OS: "darwin", Arch: "arm64", Type: "http", URL: srv.URL + "/b-darwin-arm64"}}}
	results, err := c.tryEnvironments(t.Context(), discardLogger(), &Input{Verify: true}, "a/b", "v1.1.0", published, []*aquag2.PendingEnvironment{
		{OS: "linux", Arch: "amd64", From: "v1.0.0"},
		{OS: "windows", Arch: "amd64", From: "v1.0.0"},
		{OS: "linux", Arch: "arm64", From: "v1.0.0"},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if r := results["windows/amd64"]; r.entry != nil || !strings.Contains(r.missing, "status code 404") {
		t.Errorf("windows/amd64: %+v", r)
	}
	if r := results["linux/amd64"]; r.entry != nil || r.tampered != "" || !strings.Contains(r.unusable, "built for arm64 alone") {
		t.Errorf("linux/amd64: %+v", r)
	}
	r := results["linux/arm64"]
	if r.entry == nil || r.entry.URL != srv.URL+"/b-linux-arm64" {
		t.Fatalf("linux/arm64: %+v", r)
	}
	if !cmp.Equal(r.review, []string{"can be verified with less than in v1.0.0: linux/arm64: cosign"}) {
		t.Errorf("linux/arm64 review: %v", r.review)
	}
}

// arm64ELF is the header of an ELF executable built for arm64, and nothing else.
func arm64ELF() []byte {
	b := make([]byte, 64)
	copy(b, "\x7fELF")
	b[4], b[5], b[6] = 2, 1, 1 // 64-bit, little-endian, version 1
	b[16] = 2                  // ET_EXEC
	b[18] = 183                // EM_AARCH64
	b[20] = 1
	b[52] = 64 // e_ehsize
	return b
}

// serveB serves b for linux/arm64, b built for arm64 as the one for linux/amd64, and nothing else.
func serveB(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/b-linux-arm64":
		_, _ = w.Write([]byte("#!/bin/sh\necho b\n"))
	case "/b-linux-amd64":
		_, _ = w.Write(arm64ELF())
	default:
		http.NotFound(w, r)
	}
}
