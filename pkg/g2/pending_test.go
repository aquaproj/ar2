package g2_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/google/go-cmp/cmp"
	gogithub "github.com/google/go-github/v93/github"
)

// The descriptions come from the pull requests opened since the time, every one still open, and
// the ones merged since, each once.
func TestClient_PendingDescriptions(t *testing.T) {
	t.Parallel()
	pr := func(number int) map[string]any {
		return map[string]any{"number": number, "body": "body " + strconv.Itoa(number)}
	}
	answers := map[string][]any{
		"created:>=2026-12-08":          {pr(3), pr(1)},
		"is:open":                       {pr(1), pr(2)},
		"is:merged merged:>=2026-12-08": {pr(4)},
	}
	var mu sync.Mutex
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		mu.Lock()
		queries = append(queries, q)
		mu.Unlock()
		for qualifier, items := range answers {
			if strings.Contains(q, " is:pr "+qualifier+" in:body ") {
				if err := json.NewEncoder(w).Encode(map[string]any{"total_count": len(items), "items": items}); err != nil {
					t.Error(err)
				}
				return
			}
		}
		w.WriteHeader(http.StatusUnprocessableEntity)
	}))
	t.Cleanup(srv.Close)
	gh, err := gogithub.NewClient(gogithub.WithURLs(new(srv.URL+"/"), nil))
	if err != nil {
		t.Fatal(err)
	}
	client := g2.New(gh, nil, "aquaproj", "aqua-registry-g2", "")
	got, err := client.PendingDescriptions(t.Context(), time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"body 1", "body 2", "body 3", "body 4"}, got); diff != "" {
		t.Errorf("(-want +got):\n%s", diff)
	}
	if len(queries) != 3 || !slices.ContainsFunc(queries, func(q string) bool {
		return strings.HasPrefix(q, "repo:aquaproj/aqua-registry-g2 ") && strings.Contains(q, `"`+g2.PendingPhrase+`"`)
	}) {
		t.Errorf("queries: %q", queries)
	}
}
