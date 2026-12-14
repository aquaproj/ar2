package state

// Progress is how far the registry has got, as the state sees it.
//
// What the repository holds is the registry; this is what the order knows about getting
// there, which nothing else can answer. Counting branches says how many packages have
// anything at all, and says nothing about the ones still waiting for a turn or the ones
// whose history hasn't been walked.
type Progress struct {
	// Packages is how many packages the state holds, other than templates. Ignored packages
	// are counted: the configuration leaves them out of a run, not out of the state.
	Packages int
	// CaughtUp is how many hold every version: the newest ones their last sweep saw
	// upstream, and their whole history as their last walk read it. Holding the newest
	// alone says nothing about the rest: supabase/cli held 5 of its 673 releases and was
	// counted here.
	CaughtUp int
	// Untouched is how many no run has reached yet.
	Untouched int
	// Lap is the lap the order is on: the fewest turns a package in it has had, which is
	// where Front says a new package joins. A package the configuration ignores is
	// outside the order, and its count says nothing about the lap.
	Lap int
	// Waiting is how many are still on that lap, so a run reaches them before anything
	// gets another turn.
	Waiting int
	// Unwalked is how many have never had their whole history walked. A sweep sees the
	// newest versions, so a release dated in the past is only found by walking.
	Unwalked int
	// Renamed is how many names the registry has stopped holding, each pointing at the
	// one it holds now.
	Renamed int
	// Templates is how many packages are served as templates. They have no versions to
	// generate, so they are in none of the counts above.
	Templates int
}

// count adds one package to the counts. A package served as a template is counted apart:
// it has nothing to generate.
func (p *Progress) count(pkg *Package) {
	if pkg == nil {
		return
	}
	if pkg.Template {
		p.Templates++
		return
	}
	p.Packages++
	if pkg.CaughtUp && pkg.HistoryHeld {
		p.CaughtUp++
	}
	if pkg.Round == 0 {
		p.Untouched++
	}
	if pkg.LastDeepCheck.IsZero() {
		p.Unwalked++
	}
}

// Progress reports how far the registry has got.
func (s *State) Progress() *Progress {
	p := &Progress{
		Renamed: len(s.Renamed),
		Lap:     s.Front(),
	}
	for _, pkg := range s.Packages {
		p.count(pkg)
	}
	for _, pkg := range s.Packages {
		if pkg != nil && !pkg.Template && pkg.Round == p.Lap {
			p.Waiting++
		}
	}
	return p
}
