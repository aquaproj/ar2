// Package state stores ar2's state in a container registry (GHCR).
//
// The state doesn't belong in the aqua-registry-g2 repository: it changes on every
// run and would add a commit each time. GHCR is used the same way
// aqua-registry-updater uses it, as a small object store keyed by a tag.
package state

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// FileName is the name of the state file inside the OCI artifact.
const FileName = "state.json"

// Tag is the tag the state artifact is pushed to.
const Tag = "latest"

// State is ar2's state.
//
// It holds only what is safe to cache. Which versions have been generated is not
// here: that is read from aqua-registry-g2 itself, because a version only counts
// once its pull request is merged, and a record of "already generated" would stop a
// version whose CI failed from ever being retried.
type State struct {
	// SchemaVersion allows the format to change without breaking an older ar2 that
	// reads the state.
	SchemaVersion string `json:"schema_version"`
	// UpdatedAt is when the state was last written.
	UpdatedAt time.Time `json:"updated_at"`
	// Packages is keyed by package name.
	Packages map[string]*Package `json:"packages"`
	// Renamed maps a name the registry has stopped holding to the one it holds now.
	//
	// A repository that is renamed makes the registry's name for the package the wrong
	// one, and the package is moved: its branch is carried over and the catalogue is
	// brought to the new name. What is left is aqua-registry, which still lists the old
	// name until its own updater notices, and a run reading that would add the package
	// back under the name it was just moved off.
	//
	// It is also what stops the same rename being done twice: the sweep asks about the
	// repository a package records, so once that is the new one GitHub says nothing has
	// changed.
	Renamed map[string]string `json:"renamed,omitempty"`
	// Pending indexes the versions published without environments whose assets weren't
	// there yet, by package and version, so that a run finds what to try again without
	// reading every file: see Waiting. What each version waits for is read from the file
	// on the default branch, which is what says it.
	//
	// It is not omitempty. Nil is a state that never had it -- one written before it
	// existed, or built from scratch after the state was lost -- and the run rebuilds it
	// from the pull requests that recorded the versions; an empty index is one that holds
	// nothing.
	Pending map[string]map[string]*Waiting `json:"pending"`
}

// Waiting is what a run knows of a version that waits for environments.
type Waiting struct {
	// Until is the record's until. A version stays in the index after it, until a run has
	// told a person about what didn't come.
	Until time.Time `json:"until"`
	// LastTry is when a run last tried the environments again. Zero is never, which a
	// version not on the default branch yet is.
	LastTry time.Time `json:"last_try,omitzero"`
	// Failed are the environments, as os/arch with their variants, whose asset of a type
	// other than github_release was there and failed a check of its integrity on the last
	// try. A server can serve an upload halfway through, so a first failure is taken for
	// the asset not being there yet, and a second one for what it says.
	Failed map[string]bool `json:"failed,omitempty"`
	// Stopped are the environments, as the file's pending says them, that a pull request
	// stopped waiting for because their asset failed a check of its integrity, recorded once
	// that pull request was open. One the version still waits for when it is tried again is
	// one whose pull request was closed without merging: a person kept it, and it isn't
	// stopped again. It goes with the version when the version is generated again.
	Stopped map[string]bool `json:"stopped,omitempty"`
}

// New creates an empty state.
func New() *State {
	return &State{
		SchemaVersion: SchemaVersion,
		Packages:      map[string]*Package{},
	}
}

// Wait indexes a version that waits for environments until the time. A version generated
// again starts over.
//
// A state without an index indexes nothing: it is rebuilt from the pull requests, which find
// this version too, and an index started here would read as one that needs no rebuilding.
func (s *State) Wait(pkgName, version string, until time.Time) {
	if s.Pending == nil {
		return
	}
	if s.Pending[pkgName] == nil {
		s.Pending[pkgName] = map[string]*Waiting{}
	}
	s.Pending[pkgName][version] = &Waiting{Until: until}
}

// Forget takes a version out of the index.
func (s *State) Forget(pkgName, version string) {
	versions, ok := s.Pending[pkgName]
	if !ok {
		return
	}
	delete(versions, version)
	if len(versions) == 0 {
		delete(s.Pending, pkgName)
	}
}

// Rename records that a package is held under another name now, and moves what is known
// about it.
//
// The turn count comes along, so a renamed package neither loses its place in the order
// nor jumps to the front of it: it is the same package and has had the same turns.
func (s *State) Rename(from, to string) {
	pkg, ok := s.Packages[from]
	if !ok {
		return
	}
	delete(s.Packages, from)
	if owner, name, ok := splitRepo(to); ok {
		pkg.RepoOwner, pkg.RepoName = owner, name
	}
	s.Packages[to] = pkg
	if versions, ok := s.Pending[from]; ok {
		delete(s.Pending, from)
		s.Pending[to] = versions
	}
	if s.Renamed == nil {
		s.Renamed = map[string]string{}
	}
	s.Renamed[from] = to
	// A name that was renamed to this one now answers to the newest one, so that a
	// package renamed twice doesn't leave the oldest name pointing at a name the
	// registry has stopped holding.
	for old, current := range s.Renamed {
		if current == from {
			s.Renamed[old] = to
		}
	}
}

// Front is the fewest turns anything in the order has had: the packages waiting for
// this lap's turn.
//
// It is where a package the registry has just gained joins. Starting from none instead
// would put it ahead of the whole registry until it caught up -- a turn in every run for
// as long as that took, which is what counting turns is there to stop -- and starting
// from the most would cost it a lap for no reason but having arrived late. A package
// nothing has been generated for is the last thing to hold back, and it still takes one
// turn a lap like everything else.
//
// The counts in the order are never more than one apart, so this is a choice between this
// lap and the next. In a registry that is caught up there is no difference at all: a run
// reaches every package, so every count is the same.
//
// Only the order's counts are read. A package the registry's configuration ignores is
// left out of the order before a run forms it, so its count stays where it was while the
// rest goes on, and it stays in the state. Read as the fewest turns of everything, the
// front was the count of the package ignored longest: 0 for one ignored since before its
// first turn, which put every new package there, and the run then moved it to the back as
// one that had been out of the order.
func (s *State) Front() int {
	most := math.MinInt
	for _, pkg := range s.Packages {
		if pkg != nil {
			most = max(most, pkg.Round)
		}
	}
	if most == math.MinInt {
		// An empty state, which is what the first run works from.
		return 0
	}
	front := most
	for _, pkg := range s.Packages {
		if pkg != nil && most-pkg.Round <= 1 {
			front = min(front, pkg.Round)
		}
	}
	return front
}

// splitRepo reads the owner and the repository out of a package name.
//
// A package name is usually the repository it comes from, and sometimes a command inside
// one: kubernetes/kubernetes/kubectl is the kubectl of kubernetes/kubernetes.
func splitRepo(pkgName string) (string, string, bool) {
	parts := strings.SplitN(pkgName, "/", 3) //nolint:mnd
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// Package is the state of a single package.
type Package struct {
	RepoOwner string `json:"repo_owner,omitempty"`
	RepoName  string `json:"repo_name,omitempty"`
	// Stars orders the work: packages with more stars are processed first.
	// It is not omitempty: a repository with 0 stars must stay distinguishable from
	// one whose star count could not be read, so that the latter can be retried.
	Stars int `json:"stars"`

	// Versions fingerprints the newest versions the last sweep saw upstream.
	//
	// It is what an ETag would have been, over the one thing a sweep cares about.
	// GitHub's own ETag for the release listing changes whenever an asset is
	// downloaded, because the listing carries the count, so it says "something
	// changed" for packages where nothing did — and does it most for the popular
	// ones, which is exactly backwards.
	Versions string `json:"versions,omitempty"`
	// CaughtUp says the registry held every version of that sweep.
	//
	// It is recorded from asking the registry, never from having opened a pull
	// request. A pull request that fails CI is never merged, and a package marked
	// done for work that didn't land would never be looked at again. Versions are
	// not removed from the registry, so what was true when it was written stays
	// true.
	CaughtUp bool `json:"caught_up,omitempty"`
	// Round counts the runs that have reached this package.
	//
	// A run works through the packages in order and stops when its budget is spent,
	// so the ones it never reached keep the lower count and come first next time.
	// Without it the order is the same every run, and a package that takes a share
	// and gets nowhere -- one whose asset can't be downloaded, say -- takes the same
	// share of every run and holds up everything behind it for as long as it is
	// broken.
	//
	// It counts turns rather than naming a round the whole registry is in, so that
	// nothing has to decide when a round ended: a package that has had fewer turns
	// than another is behind, and that is the whole rule. A package the registry has
	// just gained starts from the lap the order is on (see Front); starting from none
	// would put it ahead of everything until it caught up. Its history was never walked,
	// so it still comes first until its turn on this lap.
	Round int `json:"round,omitempty"`
	// LastDeepCheck is when the package's whole history was last walked. Zero means
	// never, which is what a package that hasn't been backfilled looks like.
	//
	// A sweep sees the newest versions, and anything published after the history is
	// complete appears among them. A release dated in the past doesn't, so the
	// history is walked again from time to time to find what the sweep structurally
	// cannot.
	LastDeepCheck time.Time `json:"last_deep_check,omitzero"`
	// HistoryHeld says the last walk of the history read it to its last page and found
	// nothing missing.
	//
	// CaughtUp is about the newest versions a sweep sees, and a package can hold every
	// one of them with most of its history missing: cli/cli held 32 of 213 releases and
	// was caught up. A package whose history isn't held is walked on every turn until it
	// is, rather than once a week, and a state written before this existed holds it for
	// no package, so every package is walked once more.
	HistoryHeld bool `json:"history_held,omitempty"`
	// Definition fingerprints the definition the package was last worked on with. A
	// definition that changes can make versions of its history versions of the package
	// that weren't -- a version_filter loosened, a version_prefix fixed -- so a change
	// is a reason to walk the history again.
	Definition string `json:"definition,omitempty"`
	// TransientFailures counts, by version, the runs in a row whose attempt at the version
	// failed for a reason that should pass on another try: a server error, a rate limit, a
	// connection that failed. Such a failure is retried rather than reported, which is right
	// for one bad minute and wrong for a version that never gets past it, and the count is
	// what tells the two apart. A version leaves it once an attempt fails for anything else
	// or doesn't fail.
	TransientFailures map[string]int `json:"transient_failures,omitempty"`
	// EmptyReleases are the versions whose release holds no asset at all, a while after it
	// was published. They are passed over the way a version the registry holds is, so a
	// project that stopped publishing builds and went on making releases doesn't spend a
	// turn of every run finding that out again.
	EmptyReleases []string `json:"empty_releases,omitempty"`
	// Prerelease says the package's definition asks for its prereleases. The sweep reads
	// it, since it decides which of a package's newest versions are new before the
	// definition is read; a run that reads the definition writes it here.
	Prerelease bool `json:"prerelease,omitempty"`
	// PutBack is how many laps the package waited the last time a download of it took too
	// long, doubling each time, and WaitUntil is the turn count it waits until. A
	// version generated sets PutBack back to zero.
	PutBack   int `json:"put_back,omitempty"`
	WaitUntil int `json:"wait_until,omitempty"`
	// Ties are the versions whose assets nothing told apart in any environment, each with
	// the fingerprint of the definition they tied under. Generated again from the same
	// definition they tie the same way, so they are passed over until it changes: a filter
	// added to it is what settles them.
	Ties map[string]string `json:"ties,omitempty"`
	// SameFailures are the versions whose attempt failed in a way the same release fails
	// every time under the same definition, aqua and ar2: no asset of the release is for
	// any environment, every environment's asset was refused, or the definition resolves
	// to no environment. They are passed over while all three are what they were, so a
	// version that will never generate doesn't take a turn's try on every run --
	// kdheepak/taskwarrior-tui's v0.26.10, deb and rpm alone, took its turn's only try on
	// every lap and kept every older version from being reached.
	SameFailures map[string]*SameFailure `json:"same_failures,omitempty"`
	// SameFailuresRetried is the ar2 and aqua the package's history was last walked
	// under, as "<ar2>@<aqua>". A package whose SameFailures were recorded under another
	// pair has its history walked on its next turn, which is when they are tried again:
	// a package holding everything else is otherwise passed over without anything
	// being asked about it.
	SameFailuresRetried string `json:"same_failures_retried,omitempty"`
	// Template says aqua-registry-g2 serves the package as a template, which its
	// definition declares: no version is generated for it, so a run leaves it out of
	// the order and nothing counts it as a package whose history is still to be walked.
	Template bool `json:"template,omitempty"`
}

// SameFailure is how a version's attempt failed, and what it failed under.
type SameFailure struct {
	// Reason is the failure, as the log and the run's summary said it.
	Reason string `json:"reason"`
	// Definition fingerprints the package's definition, Aqua is the version of the aqua
	// module ar2 was built with, and AR2 is the ar2 that ran. A change to any of them
	// can make the version generate, so the version is tried again.
	Definition string `json:"definition,omitempty"`
	Aqua       string `json:"aqua,omitempty"`
	AR2        string `json:"ar2,omitempty"`
}

// Fingerprint reduces a sweep's versions to something worth storing for every
// package in the registry.
//
// The versions themselves would be a few hundred kilobytes of state pushed on every
// run; what a sweep asks of them is only whether they are the same as last time.
func Fingerprint(versions []string) string {
	h := sha256.New()
	for _, v := range versions {
		h.Write([]byte(v))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SchemaVersion is the current schema version of the state.
const SchemaVersion = "0.1.0"

// Write writes the state to path.
func Write(path string, s *State) error {
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:mnd
			return fmt.Errorf("create a directory for the state file: %w", err)
		}
	}
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create a state file: %w", err)
	}
	defer f.Close()
	encoder := json.NewEncoder(f)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(s); err != nil {
		return fmt.Errorf("write the state as JSON: %w", err)
	}
	return nil
}

// Read reads a state.
func Read(r io.Reader) (*State, error) {
	s := &State{}
	if err := json.NewDecoder(r).Decode(s); err != nil {
		return nil, fmt.Errorf("read the state as JSON: %w", err)
	}
	if s.Packages == nil {
		s.Packages = map[string]*Package{}
	}
	return s, nil
}
