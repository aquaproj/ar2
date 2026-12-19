package g2_test

import (
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/google/go-cmp/cmp"
	gogithub "github.com/google/go-github/v93/github"
)

// renameServer is the part of GitHub a rename goes through: the default branch holding the
// package's definition, and the package's branch with or without a pull request open on it.
type renameServer struct {
	t  *testing.T
	mu sync.Mutex
	// definition is the package's definition on the default branch.
	definition string
	// open is the pull request open on the package's branch, or nil.
	open map[string]any
	// writes are what was done to the repository, in order.
	writes []string
}

func (s *renameServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/repos/aquaproj/aqua-registry-g2/")
	route := r.Method + " " + path
	switch {
	case strings.HasPrefix(route, "GET "):
		s.read(w, r, route)
	case route == "POST git/trees":
		s.writes = append(s.writes, route)
		writeJSON(w, map[string]string{"sha": "tree1"})
	case route == "POST git/commits":
		s.writes = append(s.writes, route)
		writeJSON(w, map[string]string{"sha": "commit1"})
	case route == "POST pulls":
		s.writes = append(s.writes, route)
		writeJSON(w, map[string]any{"number": 9, "node_id": "PR_9"})
	default:
		s.writes = append(s.writes, route)
		writeJSON(w, map[string]any{})
	}
}

func (s *renameServer) read(w http.ResponseWriter, r *http.Request, route string) {
	switch {
	case route == "GET git/ref/heads/main":
		writeJSON(w, map[string]any{"object": map[string]string{"sha": "parent"}})
	case strings.HasPrefix(route, "GET git/ref/heads/"):
		if s.open == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{"object": map[string]string{"sha": "old"}})
	case route == "GET contents/"+testDir+"/"+g2.ConfigFileName:
		writeJSON(w, map[string]string{
			"type": "file", "encoding": "base64",
			"content": base64.StdEncoding.EncodeToString([]byte(s.definition)),
		})
	case route == "GET pulls":
		if want := "aquaproj:ar2_" + testID; r.URL.Query().Get("head") != want {
			s.t.Errorf("pull requests were listed for %q, want %q", r.URL.Query().Get("head"), want)
		}
		if s.open == nil {
			writeJSON(w, []any{})
			return
		}
		writeJSON(w, []any{s.open})
	case strings.HasPrefix(route, "GET git/commits/"):
		writeJSON(w, map[string]any{"tree": map[string]string{"sha": "tree-of-parent"}})
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func newRenameClient(t *testing.T, s *renameServer) *g2.Client {
	t.Helper()
	s.t = t
	s.definition = definition(t, "old/tool")
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	gh, err := gogithub.NewClient(gogithub.WithURLs(new(srv.URL+"/"), nil))
	if err != nil {
		t.Fatal(err)
	}
	c := g2.New(gh, gh, "aquaproj", "aqua-registry-g2", "")
	c.UseIdentities(g2.NewIdentities(slog.New(slog.DiscardHandler), map[string]string{
		testID: s.definition,
	}, nil))
	return c
}

func TestClient_RenamePackage(t *testing.T) {
	t.Parallel()
	for _, d := range []struct {
		name string
		// open is the pull request open on the package's branch, or nil.
		open    map[string]any
		wantPR  int
		wantErr bool
		want    []string
	}{
		{
			// Nothing is open: the branch is made and the pull request opened.
			name:   "no pull request is open",
			wantPR: 9,
			want:   []string{"POST git/trees", "POST git/commits", "POST git/refs", "POST pulls"},
		},
		{
			// The rename's own pull request from an earlier try is brought up to date and
			// returned, rather than another being opened and refused as already there.
			name: "the rename's pull request is open",
			open: map[string]any{
				"number": 5, "node_id": "PR_5",
				"title": "fix(old/tool): rename the package to new/tool",
			},
			wantPR: 5,
			want:   []string{"POST git/trees", "POST git/commits", "PATCH git/refs/heads/ar2_" + testID},
		},
		{
			// Somebody else's pull request is open on the branch: the rename leaves it
			// alone rather than replacing its work.
			name: "another pull request is open",
			open: map[string]any{
				"number": 4, "node_id": "PR_4",
				"title": "fix(old/tool): regenerate v1.0.0",
			},
			wantErr: true,
		},
	} {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			s := &renameServer{open: d.open}
			c := newRenameClient(t, s)
			cfg, pr, err := c.RenamePackage(t.Context(), slog.New(slog.DiscardHandler), "old/tool", "new/tool")
			if d.wantErr {
				if err == nil {
					t.Fatal("want an error")
				}
				if len(s.writes) != 0 {
					t.Errorf("the repository was written to: %v", s.writes)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg == nil {
				t.Error("no definition was returned")
			}
			if pr.GetNumber() != d.wantPR {
				t.Errorf("returned pull request #%d, want #%d", pr.GetNumber(), d.wantPR)
			}
			if diff := cmp.Diff(d.want, s.writes); diff != "" {
				t.Errorf("what was written (-want +got):\n%s", diff)
			}
		})
	}
}
