package statefile_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/aquaproj/ar2/pkg/cli/statefile"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/suzuki-shunsuke/slog-util/slogutil"
)

// The state says when it was written, every time it is: a run that adds no package still
// writes it, and a time that only moved when one was added said nothing about the last
// run.
func TestWrite_updatedAt(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")
	s := state.New()
	s.UpdatedAt = time.Date(2026, 9, 27, 0, 0, 0, 0, time.UTC)
	before := time.Now()
	if err := statefile.Write(t.Context(), slogutil.New(&slogutil.InputNew{}), &state.Flags{}, path, s); err != nil {
		t.Fatal(err)
	}
	got, err := statefile.Read(t.Context(), slogutil.New(&slogutil.InputNew{}), &state.Flags{}, path)
	if err != nil {
		t.Fatal(err)
	}
	if got.UpdatedAt.Before(before) {
		t.Errorf("updated_at %s, written after %s", got.UpdatedAt, before)
	}
}
