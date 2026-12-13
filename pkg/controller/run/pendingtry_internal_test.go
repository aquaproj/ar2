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
	if r := results["windows/amd64"]; len(r.entries) != 0 || !strings.Contains(r.missing, "status code 404") {
		t.Errorf("windows/amd64: %+v", r)
	}
	if r := results["linux/amd64"]; len(r.entries) != 0 || r.tampered != "" || !strings.Contains(r.unusable, "built for arm64 alone") {
		t.Errorf("linux/amd64: %+v", r)
	}
	r := results["linux/arm64"]
	if firstEntry(r) == nil || firstEntry(r).URL != srv.URL+"/b-linux-arm64" {
		t.Fatalf("linux/arm64: %+v", r)
	}
	if !cmp.Equal(r.review, notes("can be verified with less than in v1.0.0: linux/arm64: cosign"), cmp.AllowUnexported(note{})) {
		t.Errorf("linux/arm64 review: %v", r.review)
	}
	sharesOrder(t, results)
}

// sharesOrder checks that every environment tried in one go has the order of generating the
// version, the same one.
func sharesOrder(t *testing.T, results map[string]*tried) {
	t.Helper()
	var order *genOrder
	for key, r := range results {
		if order == nil {
			order = r.order
		}
		if r.order == nil || r.order != order {
			t.Errorf("%s: the order of generating the version isn't shared: %+v", key, r)
		}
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

// An arm64 build of macOS that turns out to be 32-bit ARM gets the published amd64 entry of the
// OS through emulation, as generating the version with it there would have given.
func TestTryEnvironments_emulated(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/b-darwin-arm" {
			http.NotFound(w, r)
			return
		}
		b := arm64ELF()
		b[18] = 40 // EM_ARM
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	reg := &fakeRegistry{config: &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
		Type:         aquaregistry.PkgInfoTypeHTTP,
		URL:          srv.URL + "/b-{{.OS}}-{{.Arch}}",
		Format:       "raw",
		Files:        []*aquaregistry.File{{Name: "b"}},
		Replacements: aquaregistry.Replacements{"arm64": "arm"},
	}}}
	c := New(ghClient(t), srv.Client(), generate.New(nil, srv.Client()), reg, failingAutoMerger{}, verify.New(srv.Client(), nil), nil)
	amd64 := &generate.Asset{OS: "darwin", Arch: "amd64", Type: "http", URL: srv.URL + "/b-darwin-amd64", Checksum: "aa"}
	published := &aquag2.Registry{Assets: []*generate.Asset{amd64}}
	results, err := c.tryEnvironments(t.Context(), discardLogger(), &Input{Verify: true}, "a/b", "v1.1.0", published,
		[]*aquag2.PendingEnvironment{{OS: "darwin", Arch: "arm64", From: "v1.0.0"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := firstEntry(results["darwin/arm64"])
	if got == nil || got.URL != amd64.URL || !got.Rosetta2 || got.Arch != "arm64" {
		t.Fatalf("darwin/arm64: %+v", results["darwin/arm64"])
	}
	// The order of generating the version comes with it, and puts the entry emulate made
	// after every generated one, where generating the version with it there would have.
	file := entriesOf("darwin/amd64", "linux/amd64", "windows/amd64")
	added := insertEntry(file, got, results["darwin/arm64"].order)
	if keys := assetKeys(added); !cmp.Equal(keys, []string{"darwin/amd64", "linux/amd64", "windows/amd64", "darwin/arm64+emulated"}) {
		t.Errorf("added: %v", keys)
	}
}
