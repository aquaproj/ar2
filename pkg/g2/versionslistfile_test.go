package g2_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/google/go-cmp/cmp"
)

// A list behind its directory starts from what it says, reads only the versions it lacks,
// and drops the ones gone.
func TestClient_VersionsListFile_behind(t *testing.T) {
	t.Parallel()
	listPath := testDir + "/versions.json"
	git := &fakeGit{
		versionsTrees: map[string]string{"main": "now"},
		versionLists: map[string][]string{
			"before": {"v1.0.0", "v0.9.0"},
			"now":    {"v1.0.0", "v2.0.0"},
		},
		// v1.0.0's file is the one the list was made from.
		blobs: map[string]string{"before:v1.0.0": "blob-a", "now:v1.0.0": "blob-a", "now:v2.0.0": "blob-b"},
		files: map[string]string{
			// v1.0.0 is listed with a digest the file wouldn't hash to, so a list that
			// read it again would say otherwise.
			"main:" + listPath: `{"source":"before","versions":[` +
				`{"version":"v1.0.0","digest":"sha256:listed"},` +
				`{"version":"v0.9.0","digest":"sha256:gone"}]}`,
		},
		blobContents: map[string]string{"blob-b": `{"published_at":"2026-10-01T00:00:00Z","assets":[]}`},
	}
	file, _, err := newTestClient(t, git).VersionsListFile(context.Background(), slog.New(slog.DiscardHandler), "main", testID)
	if err != nil {
		t.Fatal(err)
	}
	if file == nil || file.Path != listPath || file.Deleted {
		t.Fatalf("the file is %+v", file)
	}
	got := listed(t, file.Content, "now")
	if got["v1.0.0"] != " sha256:listed" {
		t.Errorf("v1.0.0 was read again: %q", got["v1.0.0"])
	}
	delete(got, "v1.0.0")
	if diff := cmp.Diff([]string{"v2.0.0"}, slices.Sorted(maps.Keys(got))); diff != "" {
		t.Errorf("the versions listed besides v1.0.0 (-want +got):\n%s", diff)
	}
	if !strings.HasPrefix(got["v2.0.0"], "2026-10-01T00:00:00Z ") {
		t.Errorf("v2.0.0 wasn't read from its file: %q", got["v2.0.0"])
	}
}

// A list made from the directory it is beside says nothing new.
func TestClient_VersionsListFile_upToDate(t *testing.T) {
	t.Parallel()
	git := &fakeGit{
		versionsTrees: map[string]string{"main": "now"},
		files:         map[string]string{"main:" + testDir + "/versions.json": `{"source":"now","versions":[]}`},
	}
	file, _, err := newTestClient(t, git).VersionsListFile(context.Background(), slog.New(slog.DiscardHandler), "main", testID)
	if err != nil {
		t.Fatal(err)
	}
	if file != nil {
		t.Errorf("a list in step changes: %+v", file)
	}
}

// A package with no versions left loses its list.
func TestClient_VersionsListFile_noVersions(t *testing.T) {
	t.Parallel()
	git := &fakeGit{
		files: map[string]string{"main:" + testDir + "/versions.json": `{"source":"before","versions":[]}`},
	}
	file, _, err := newTestClient(t, git).VersionsListFile(context.Background(), slog.New(slog.DiscardHandler), "main", testID)
	if err != nil {
		t.Fatal(err)
	}
	if file == nil || !file.Deleted {
		t.Errorf("the list stays: %+v", file)
	}
}

// listed reads a list made from the source given, as "<published_at> <digest>" by version.
func listed(t *testing.T, content, source string) map[string]string {
	t.Helper()
	list, err := aquag2.ReadVersions(strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	if list.Source != source {
		t.Errorf("the list is made from %q", list.Source)
	}
	got := map[string]string{}
	for _, v := range list.Versions {
		got[v.Version] = v.PublishedAt + " " + v.Digest
	}
	return got
}

// rebuild makes the list of a package whose directory on main is "now", from a list made
// from "before", and returns what it says of each version and how many files it read.
func rebuild(t *testing.T, git *fakeGit) (map[string]string, int) {
	t.Helper()
	git.versionsTrees = map[string]string{"main": "now"}
	file, read, err := newTestClient(t, git).VersionsListFile(context.Background(), slog.New(slog.DiscardHandler), "main", testID)
	if err != nil {
		t.Fatal(err)
	}
	if file == nil || file.Deleted {
		t.Fatalf("the file is %+v", file)
	}
	return listed(t, file.Content, "now"), read
}

const (
	heldList = `{"source":"before","versions":[{"version":"v1.0.0","digest":"sha256:listed"}]}`
	newFile  = `{"published_at":"2026-10-01T00:00:00Z","assets":[]}`
)

// A listed version whose file was generated again is read again: the list would otherwise
// keep the digest of the file it replaced, and, naming the directory as it is now, never be
// read again.
//
// It is read from the directory the list will name, not from main: main has moved on to yet
// another file here, and an entry that isn't its blob's in the list's source could be kept
// wrongly once the file went back to that blob.
func TestClient_VersionsListFile_generatedAgain(t *testing.T) {
	t.Parallel()
	got, read := rebuild(t, &fakeGit{
		versionLists: map[string][]string{"before": {"v1.0.0"}, "now": {"v1.0.0"}},
		blobs:        map[string]string{"before:v1.0.0": "blob-a", "now:v1.0.0": "blob-c"},
		blobContents: map[string]string{"blob-c": newFile},
		files: map[string]string{
			"main:" + testDir + "/versions.json":                   heldList,
			"main:" + testDir + "/versions/v1.0.0/registry-1.json": `{"published_at":"2026-12-01T00:00:00Z","assets":[]}`,
		},
	})
	if want := "2026-10-01T00:00:00Z " + digestOf(newFile); got["v1.0.0"] != want {
		t.Errorf("v1.0.0 is %q, want %q", got["v1.0.0"], want)
	}
	if read != 1 {
		t.Errorf("read %d files, want 1", read)
	}
}

// When which file a listed version had can't be told, it is read again rather than kept: the
// directory the list names isn't there (GitHub's 404 for a sha that isn't one, and its 422 for
// one that names nothing), the list names none, or the listing gives no sha.
func TestClient_VersionsListFile_notKnownToBeTheSame(t *testing.T) {
	t.Parallel()
	files := map[string]string{"main:" + testDir + "/versions/v1.0.0/registry-1.json": newFile}
	withList := func(list string) map[string]string {
		out := map[string]string{"main:" + testDir + "/versions.json": list}
		maps.Copy(out, files)
		return out
	}
	tests := []struct {
		name string
		git  *fakeGit
	}{
		{"no such directory", &fakeGit{
			versionLists: map[string][]string{"now": {"v1.0.0"}},
			blobs:        map[string]string{"now:v1.0.0": "blob-a"},
			blobContents: map[string]string{"blob-a": newFile},
			treeErrors:   map[string]int{"before": http.StatusNotFound},
			files:        withList(heldList),
		}},
		{"no such object", &fakeGit{
			versionLists: map[string][]string{"now": {"v1.0.0"}},
			blobs:        map[string]string{"now:v1.0.0": "blob-a"},
			blobContents: map[string]string{"blob-a": newFile},
			treeErrors:   map[string]int{"before": http.StatusUnprocessableEntity},
			files:        withList(heldList),
		}},
		{"no source", &fakeGit{
			versionLists: map[string][]string{"now": {"v1.0.0"}},
			blobs:        map[string]string{"now:v1.0.0": "blob-a"},
			blobContents: map[string]string{"blob-a": newFile},
			files:        withList(`{"versions":[{"version":"v1.0.0","digest":"sha256:listed"}]}`),
		}},
		{"no sha", &fakeGit{
			versionLists: map[string][]string{"before": {"v1.0.0"}, "now": {"v1.0.0"}},
			files:        withList(heldList),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, read := rebuild(t, tt.git)
			if want := "2026-10-01T00:00:00Z " + digestOf(newFile); got["v1.0.0"] != want {
				t.Errorf("v1.0.0 is %q, want %q", got["v1.0.0"], want)
			}
			if read != 1 {
				t.Errorf("read %d files, want 1", read)
			}
		})
	}
}

// Anything else GitHub answers for the directory the list names stops the list, rather than
// making it again from every version or keeping what may be wrong.
func TestClient_VersionsListFile_sourceUnreadable(t *testing.T) {
	t.Parallel()
	git := &fakeGit{
		versionsTrees: map[string]string{"main": "now"},
		versionLists:  map[string][]string{"now": {"v1.0.0"}},
		treeErrors:    map[string]int{"before": http.StatusInternalServerError},
		files:         map[string]string{"main:" + testDir + "/versions.json": heldList},
	}
	if _, _, err := newTestClient(t, git).VersionsListFile(context.Background(), slog.New(slog.DiscardHandler), "main", testID); err == nil {
		t.Error("a list was made from a directory GitHub couldn't list")
	}
}

func digestOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(sum[:])
}
