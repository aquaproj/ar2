package run

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/sign"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/aquaproj/ar2/pkg/verify"
	"github.com/google/go-cmp/cmp"
	gogithub "github.com/google/go-github/v93/github"
)

// badAssetBody is what serveTampered serves as an asset whose signature doesn't verify.
const badAssetBody = "#!/bin/sh\necho tampered\n"

// badSignatures says a signature doesn't verify for an asset that downloads as badAssetBody,
// and holds for any other, standing in for minisign.
type badSignatures struct{}

func (badSignatures) Check(_ context.Context, _ *slog.Logger, _, _ string, _ *generate.Asset, path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read the asset: %w", err)
	}
	if string(b) == badAssetBody {
		return &sign.UnverifiedError{Kind: "minisign", Err: errors.New("signature verification failed")}
	}
	return nil
}

// serveTampered serves b for linux/arm64 with its signature, and nothing for any other
// environment.
func serveTampered(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/b-linux-arm64":
		_, _ = w.Write([]byte(badAssetBody))
	case "/b-linux-arm64.minisig":
		_, _ = w.Write([]byte("untrusted comment: signature\n"))
	default:
		http.NotFound(w, r)
	}
}

// An asset of a type other than a GitHub release's that fails the check of its signature when
// it is tried again is taken for one still uploading the first time, and the version goes on
// waiting for it. Failing again in a later run, after the state was saved and read back, it is
// no longer waited for: the pull request taking it out of the file merges itself, and an issue
// says why. The environment that is still not there goes on being waited for, and the state
// keeps the failure.
func TestRetryVersion_tamperedHTTP(t *testing.T) {
	t.Parallel()
	tr := newTamperedRetry(t)
	s := tr.stopWaiting(t)
	tr.stoppedAfterSecond(t)
	keepsFailure(t, s, genTime.Add(retryEvery))
}

// The state goes on holding the failure of an environment no longer waited for, and what a run
// does about it then depends on the pull request taking it out of the file. Open or merged, the
// file it is tried from doesn't wait for the environment, so its asset isn't fetched again. Closed
// without merging, the file still waits for it, and its asset is fetched and fails again, but a
// person kept it by closing the pull request: no pull request stops waiting for it again and the
// issue isn't told again, run after run.
func TestRetryVersion_afterTampered(t *testing.T) {
	t.Parallel()
	for _, pr := range []string{"open", "merged", "closed"} {
		t.Run(pr, func(t *testing.T) {
			t.Parallel()
			tr := newTamperedRetry(t)
			s := tr.stopWaiting(t)
			if w := s.Pending["a/b"]["v1.1.0"]; !cmp.Equal(w.Stopped, map[string]bool{"linux/arm64": true}) {
				t.Fatalf("stopped after the second run: %v", w.Stopped)
			}
			inFlight := tr.pullRequest(t, pr)
			third := genTime.Add(2 * retryEvery)
			retryAt(t, tr.c, s, third, inFlight)
			keepsFailure(t, s, third)
			if pr != "closed" {
				tr.leftAlone(t)
				return
			}
			for i := range 3 {
				s = savedAndRead(t, s)
				retryAt(t, tr.c, s, third.Add(time.Duration(i+1)*retryEvery), map[string]struct{}{})
			}
			tr.keptWaiting(t, 4)
		})
	}
}

// A pull request stopped waiting for the environment before ar2 recorded it, so the state says
// nothing of it: closed, it is stopped once more, the way it was before, and the pull request
// that does so is recorded, so that closing that one keeps it.
func TestRetryVersion_afterTamperedUnrecorded(t *testing.T) {
	t.Parallel()
	tr := newTamperedRetry(t)
	s := tr.stopWaiting(t)
	s.Pending["a/b"]["v1.1.0"].Stopped = nil
	inFlight := tr.pullRequest(t, "closed")
	third := genTime.Add(2 * retryEvery)
	retryAt(t, tr.c, s, third, inFlight)
	tr.stoppedAgain(t)
	tr.reg.committed = nil
	tr.fetched.Store(0)
	s = savedAndRead(t, s)
	retryAt(t, tr.c, s, third.Add(retryEvery), map[string]struct{}{})
	if n := tr.fetched.Load(); n != 1 {
		t.Errorf("the linux/arm64 asset was fetched %d times", n)
	}
	if tr.reg.committed != nil || tr.reg.created != 2 || len(tr.issues.comments[1]) != 1 {
		t.Errorf("committed %v, opened %d, comments %v", tr.reg.committed, tr.reg.created, tr.issues.comments)
	}
}

// tamperedRetry is a controller trying again a version of an http package whose asset for
// linux/arm64 fails the check of its signature, and what it did to the registry.
type tamperedRetry struct {
	c      *Controller
	reg    *fakeRegistry
	issues *fakeIssues
	merger *recordingAutoMerger
	// fetched counts the requests for the linux/arm64 asset.
	fetched atomic.Int32
}

func newTamperedRetry(t *testing.T) *tamperedRetry {
	t.Helper()
	tr := &tamperedRetry{issues: &fakeIssues{}, merger: &recordingAutoMerger{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/b-linux-arm64" {
			tr.fetched.Add(1)
		}
		serveTampered(w, r)
	}))
	t.Cleanup(srv.Close)
	sig := srv.URL + "/b-{{.OS}}-{{.Arch}}.minisig"
	file := waitingFor(t, srv.URL)
	reg := &fakeRegistry{
		files: map[string]string{"main:" + g2.PackageDir(fakeID) + "/" + file.path: file.raw},
		config: &aquag2.Config{PackageInfo: &aquaregistry.PackageInfo{
			Type:     aquaregistry.PkgInfoTypeHTTP,
			URL:      srv.URL + "/b-{{.OS}}-{{.Arch}}",
			Format:   "raw",
			Files:    []*aquaregistry.File{{Name: "b"}},
			Minisign: &aquaregistry.Minisign{Type: "http", URL: &sig, PublicKey: "a public key badSignatures never reads"},
		}},
	}
	tr.reg = reg
	tr.c = New(ghClient(t), srv.Client(), generate.New(nil, srv.Client()), reg, failingAutoMerger{}, verify.New(srv.Client(), badSignatures{}), nil)
	tr.c.UseIssues(tr.issues, nil, "aquaproj", "aqua-registry-g2")
	tr.c.UseAutoMerger(tr.merger)
	return tr
}

// stopWaiting runs twice, an hour apart, with the state saved and read back in between, which
// stops the version waiting for linux/arm64. It returns the state as the next run reads it.
func (tr *tamperedRetry) stopWaiting(t *testing.T) *state.State {
	t.Helper()
	s := indexedState()
	s.Wait("a/b", "v1.1.0", genTime.Add(24*time.Hour))
	retryOnce(t, tr.c, s, genTime)
	tr.waitsAfterFirst(t, s.Pending["a/b"]["v1.1.0"])
	s = savedAndRead(t, s)
	retryOnce(t, tr.c, s, genTime.Add(retryEvery))
	return savedAndRead(t, s)
}

// pullRequest makes the pull request the second run opened open, merged or closed without
// merging, and returns the branches open. The issue the second run opened is open whichever
// it is. What the third run commits is counted from nothing.
func (tr *tamperedRetry) pullRequest(t *testing.T, how string) map[string]struct{} {
	t.Helper()
	committed := tr.reg.committed[0]
	path := g2.PackageDir(fakeID) + "/" + committed.Path
	branch := g2.PendingHeadBranchName(fakeID, "v1.1.0")
	tr.issues.open = []*gogithub.Issue{{Number: new(1), Title: new(excludedTitle("a/b"))}}
	tr.reg.committed = nil
	tr.fetched.Store(0)
	inFlight := map[string]struct{}{}
	switch how {
	case "open":
		tr.reg.files[branch+":"+path] = committed.Content
		inFlight[branch] = struct{}{}
	case "merged":
		tr.reg.files["main:"+path] = committed.Content
	case "closed":
	default:
		t.Fatalf("unknown pull request state %q", how)
	}
	return inFlight
}

// keepsFailure checks the state holds the failure of linux/arm64 alone, tried last at now.
func keepsFailure(t *testing.T, s *state.State, now time.Time) {
	t.Helper()
	w := s.Pending["a/b"]["v1.1.0"]
	if w == nil {
		t.Fatal("the version is no longer indexed")
	}
	if !cmp.Equal(w.Failed, map[string]bool{"linux/arm64": true}) || !w.LastTry.Equal(now) {
		t.Errorf("state: %+v, want the failure of linux/arm64 tried last at %v", w, now)
	}
}

// leftAlone checks a run neither fetched the asset taken out nor did anything about it.
func (tr *tamperedRetry) leftAlone(t *testing.T) {
	t.Helper()
	if n := tr.fetched.Load(); n != 0 {
		t.Errorf("the linux/arm64 asset was fetched %d times", n)
	}
	if tr.reg.committed != nil || tr.reg.created != 1 || len(tr.issues.created) != 1 || len(tr.issues.comments) != 0 {
		t.Errorf("committed %v, opened %d, issues %d, comments %v",
			tr.reg.committed, tr.reg.created, len(tr.issues.created), tr.issues.comments)
	}
}

// keptWaiting checks the runs after the pull request was closed fetched the asset each time,
// and did nothing about it failing: no commit, no other pull request, nothing said on the issue.
func (tr *tamperedRetry) keptWaiting(t *testing.T, runs int32) {
	t.Helper()
	if n := tr.fetched.Load(); n != runs {
		t.Errorf("the linux/arm64 asset was fetched %d times, want %d", n, runs)
	}
	if tr.reg.committed != nil || tr.reg.created != 1 || len(tr.issues.created) != 1 || len(tr.issues.comments) != 0 {
		t.Errorf("committed %v, opened %d, issues %d, comments %v",
			tr.reg.committed, tr.reg.created, len(tr.issues.created), tr.issues.comments)
	}
}

// stoppedAgain checks one more failure stops the version waiting for linux/arm64 again, in a
// second pull request, and says why on the issue still open.
func (tr *tamperedRetry) stoppedAgain(t *testing.T) {
	t.Helper()
	if n := tr.fetched.Load(); n != 1 {
		t.Errorf("the linux/arm64 asset was fetched %d times", n)
	}
	if len(tr.reg.committed) != 1 || tr.reg.created != 2 || len(tr.merger.ids) != 2 {
		t.Fatalf("committed %d, opened %d, auto-merge %v", len(tr.reg.committed), tr.reg.created, tr.merger.ids)
	}
	stillWaitsForWindows(t, tr.reg.committed[0].Content)
	if len(tr.issues.created) != 1 || len(tr.issues.comments[1]) != 1 || !strings.Contains(tr.issues.comments[1][0],
		"`linux/arm64`: ar2 stopped waiting for it, because its asset failed a check of its integrity") {
		t.Errorf("issues %d, comments %v", len(tr.issues.created), tr.issues.comments)
	}
}

// waitsAfterFirst checks the first failure is recorded and nothing else is done about it.
func (tr *tamperedRetry) waitsAfterFirst(t *testing.T, w *state.Waiting) {
	t.Helper()
	if !cmp.Equal(w.Failed, map[string]bool{"linux/arm64": true}) || !w.LastTry.Equal(genTime) {
		t.Fatalf("after the first run: %+v", w)
	}
	if len(tr.reg.committed) != 0 || tr.reg.created != 0 || len(tr.issues.created) != 0 {
		t.Fatalf("the first failure was taken for what it says: committed %d, opened %d, issues %d",
			len(tr.reg.committed), tr.reg.created, len(tr.issues.created))
	}
}

// stoppedAfterSecond checks the second failure stops the version waiting for linux/arm64, in a
// pull request that merges itself and an issue saying why.
func (tr *tamperedRetry) stoppedAfterSecond(t *testing.T) {
	t.Helper()
	if len(tr.issues.created) != 1 || !strings.Contains(*tr.issues.created[0].Body,
		"`linux/arm64`: ar2 stopped waiting for it, because its asset failed a check of its integrity: verify the asset for linux/arm64: the asset can't be verified the way its entry says it can: minisign") {
		t.Fatalf("issues: %+v", tr.issues.created)
	}
	if len(tr.reg.committed) != 1 || tr.reg.created != 1 || len(tr.merger.ids) != 1 || len(tr.reg.labels) != 0 {
		t.Fatalf("committed %d, opened %d, auto-merge %v, labels %v", len(tr.reg.committed), tr.reg.created, tr.merger.ids, tr.reg.labels)
	}
	stillWaitsForWindows(t, tr.reg.committed[0].Content)
}

// stillWaitsForWindows checks the file waits for windows/amd64 alone and adds no entry.
func stillWaitsForWindows(t *testing.T, content string) {
	t.Helper()
	got := &aquag2.Registry{}
	if err := json.Unmarshal([]byte(content), got); err != nil {
		t.Fatal(err)
	}
	if got.Pending == nil || !cmp.Equal(pendingKeys(got.Pending.Environments), []string{"windows/amd64"}) {
		t.Errorf("waited for after the second run: %+v", got.Pending)
	}
	if keys := assetKeys(got.Assets); !cmp.Equal(keys, []string{"darwin/arm64"}) {
		t.Errorf("entries after the second run: %v", keys)
	}
}

// waitingFor is the file of a version published for darwin/arm64 that waits for linux/arm64
// and windows/amd64.
func waitingFor(t *testing.T, url string) *publishedFile {
	t.Helper()
	reg := &aquag2.Registry{
		Pending: &aquag2.Pending{Until: genTime.Add(24 * time.Hour).UTC().Format(time.RFC3339), Environments: []*aquag2.PendingEnvironment{
			{OS: "linux", Arch: "arm64", From: "v1.0.0", Commands: []string{"b"}},
			{OS: "windows", Arch: "amd64", From: "v1.0.0", Commands: []string{"b"}},
		}},
		Assets: []*generate.Asset{{OS: "darwin", Arch: "arm64", Type: "http", URL: url + "/b-darwin-arm64", Checksum: "aa"}},
	}
	raw, err := generate.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	return &publishedFile{path: aquag2.Path("v1.1.0"), raw: string(raw), reg: reg}
}

// retryOnce tries the version again as a run at now does, with no pull request open.
func retryOnce(t *testing.T, c *Controller, s *state.State, now time.Time) {
	t.Helper()
	retryAt(t, c, s, now, map[string]struct{}{})
}

// retryAt tries the version again as a run at now does, with the pull requests of the branches
// in inFlight open.
func retryAt(t *testing.T, c *Controller, s *state.State, now time.Time, inFlight map[string]struct{}) {
	t.Helper()
	r := &runState{logger: discardLogger(), input: &Input{State: s, Verify: true}, now: now, inFlight: inFlight}
	c.retryVersion(t.Context(), r, "a/b", "v1.1.0", s.Pending["a/b"]["v1.1.0"])
}

// savedAndRead is the state as the next run reads it.
func savedAndRead(t *testing.T, s *state.State) *state.State {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.json")
	if err := state.Write(path, s); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	read, err := state.Read(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return read
}
