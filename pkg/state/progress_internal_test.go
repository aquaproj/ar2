package state

import (
	"testing"
	"time"
)

// The lap is the fewest turns anything has had, and what is waiting for it is what a run
// reaches before anything gets another turn.
func TestState_Progress(t *testing.T) {
	t.Parallel()
	s := New()
	s.Packages["a"] = &Package{Round: 4, CaughtUp: true, HistoryHeld: true, LastDeepCheck: time.Now()}
	s.Packages["b"] = &Package{Round: 3}
	s.Packages["c"] = &Package{Round: 3, CaughtUp: true}
	s.Renamed = map[string]string{"old": "a"}

	p := s.Progress()
	if p.Packages != 3 {
		t.Errorf("packages %d", p.Packages)
	}
	// c holds the newest versions, but not its history.
	if p.CaughtUp != 1 {
		t.Errorf("caught up %d", p.CaughtUp)
	}
	if p.Lap != 3 {
		t.Errorf("lap %d", p.Lap)
	}
	if p.Waiting != 2 {
		t.Errorf("waiting %d", p.Waiting)
	}
	if p.Untouched != 0 {
		t.Errorf("untouched %d", p.Untouched)
	}
	if p.Unwalked != 2 {
		t.Errorf("unwalked %d", p.Unwalked)
	}
	if p.Renamed != 1 {
		t.Errorf("renamed %d", p.Renamed)
	}
}

// An empty state is what the first run works from, and its lap is zero rather than the
// largest number there is.
func TestState_Progress_empty(t *testing.T) {
	t.Parallel()
	p := New().Progress()
	if p.Lap != 0 || p.Packages != 0 || p.Waiting != 0 {
		t.Errorf("got %+v", p)
	}
}

// A package served as a template has nothing to generate, so it is counted apart and in
// none of the other counts.
func TestState_Progress_template(t *testing.T) {
	t.Parallel()
	s := New()
	s.Packages["a"] = &Package{Round: 4, CaughtUp: true, LastDeepCheck: time.Now()}
	s.Packages["t"] = &Package{Template: true}
	p := s.Progress()
	if p.Packages != 1 || p.Templates != 1 {
		t.Errorf("packages %d, templates %d", p.Packages, p.Templates)
	}
	if p.Unwalked != 0 || p.Untouched != 0 {
		t.Errorf("unwalked %d, untouched %d", p.Unwalked, p.Untouched)
	}
	if p.Lap != 4 || p.Waiting != 1 {
		t.Errorf("lap %d, waiting %d", p.Lap, p.Waiting)
	}
}

// A package the configuration ignores keeps the count it had when it was left out, and
// that count isn't the lap: the order's counts are never more than one apart, and the
// lap is the lower of them.
func TestState_Progress_ignored(t *testing.T) {
	t.Parallel()
	s := New()
	s.Packages["a"] = &Package{Round: 475}
	s.Packages["b"] = &Package{Round: 474}
	s.Packages["c"] = &Package{Round: 474}
	s.Packages["ignored-early"] = &Package{}
	s.Packages["ignored-late"] = &Package{Round: 468}
	p := s.Progress()
	if p.Lap != 474 || p.Waiting != 2 {
		t.Errorf("lap %d, waiting %d", p.Lap, p.Waiting)
	}
}
