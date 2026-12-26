package run

import (
	"testing"

	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
)

// A release signed by someone other than who signs the package is in doubt as a whole, so
// every environment waited for failed the check, as a GitHub release's asset.
func TestEveryTampered(t *testing.T) {
	t.Parallel()
	got := everyTampered([]*aquag2.PendingEnvironment{
		{OS: "linux", Arch: "amd64"}, {OS: "darwin", Arch: "arm64"},
	}, generateForeign())
	if len(got) != 2 {
		t.Fatalf("tried %d environments", len(got))
	}
	for key, r := range got {
		if r.tampered == "" || !r.githubRelease {
			t.Errorf("%s: %+v", key, r)
		}
	}
}

func generateForeign() error {
	return &generate.ForeignSignerError{Reason: "the run belonged to attacker/fork, not a/b"}
}
