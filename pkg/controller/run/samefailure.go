package run

import (
	"errors"

	aquaresolve "github.com/aquaproj/aqua/v2/pkg/resolve"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/state"
)

// reasonNoSupportedEnv is the reason recorded for a definition that resolves to no
// environment for the version (aqua's resolve.ErrNoSupportedEnv). It is ar2's own words
// rather than the error's, so that a change to aqua's wording changes neither what is
// recorded nor how recorded failures are read: see readsRelease.
const reasonNoSupportedEnv = "the package supports no environment"

// sameFailureReason says whether the error is one the same release fails with every time
// under the same definition, aqua and ar2, and if so the reason to record.
//
//   - the release has assets and none of them is for any environment
//   - every environment's asset was refused, which a transient failure never is: one stops
//     the version before it gets that far
//   - the definition resolves to no environment for the version, which doesn't read the
//     release at all
//
// Anything else -- a signature that doesn't verify, a server having a bad minute, a
// template that doesn't render -- is tried again on every turn, as it was.
func sameFailureReason(err error) (string, bool) {
	if err == nil || transient(err) {
		return "", false
	}
	switch {
	case generate.NoAsset(err):
		return "the release has no asset for any environment", true
	case errors.Is(err, errPublishedNothing):
		return errPublishedNothing.Error(), true
	case errors.Is(err, aquaresolve.ErrNoSupportedEnv):
		return reasonNoSupportedEnv, true
	}
	return "", false
}

// readsRelease says whether the reason is about what the release holds, as opposed to what
// the definition resolves to. A run that doesn't wait for a release's assets to settle --
// one naming its packages -- may read a release halfway through its upload and doesn't
// record such a reason.
func readsRelease(reason string) bool {
	return reason != reasonNoSupportedEnv
}

// build is what a recorded failure is held to besides the definition: the ar2 that ran and
// the aqua it was built with.
func build(ar2 string) string {
	return ar2 + "@" + selectorVersion()
}

// sameFailureUnder says whether the version failed the same way under the definition, aqua
// and ar2 as they are now, which makes it settled.
func sameFailureUnder(pkg *state.Package, def *definition, ar2, version string) bool {
	f, ok := pkg.SameFailures[version]
	return ok && f.Definition == def.fingerprint() && f.Aqua == selectorVersion() && f.AR2 == ar2
}

// recordSameFailure records a version that failed in a way it fails every time, under what
// it failed under.
func recordSameFailure(pkg *state.Package, def *definition, ar2, version, reason string) {
	if pkg.SameFailures == nil {
		pkg.SameFailures = map[string]*state.SameFailure{}
	}
	pkg.SameFailures[version] = &state.SameFailure{
		Reason:     reason,
		Definition: def.fingerprint(),
		Aqua:       selectorVersion(),
		AR2:        ar2,
	}
}

// forgetSameFailure drops a version's record, once it generated.
func forgetSameFailure(pkg *state.Package, version string) {
	delete(pkg.SameFailures, version)
	if len(pkg.SameFailures) == 0 {
		pkg.SameFailures = nil
	}
}

// sameFailuresStale says whether the package has recorded failures its history hasn't been
// walked for under the ar2 and aqua running now. Such a package's history is walked on its
// next turn, which is what tries them again: one holding everything else would otherwise
// be passed over until its weekly look.
//
// The package's last walk is compared as well as the records, so a record the walk can't
// try -- its tag deleted, or the turn out of tries before reaching it -- doesn't make every
// turn a walk; and the records are, so one a turn for what the sweep found has just made
// under this ar2 and aqua doesn't make the next turn one.
func sameFailuresStale(pkg *state.Package, ar2 string) bool {
	if pkg.SameFailuresRetried == build(ar2) {
		return false
	}
	aqua := selectorVersion()
	for _, f := range pkg.SameFailures {
		if f.AR2 != ar2 || f.Aqua != aqua {
			return true
		}
	}
	return false
}

// retriedSameFailures records, at the end of a turn that walked the history, the ar2 and
// aqua it walked under, and drops the records nothing will try again: the versions settled
// for another reason -- the registry holds them, the definition now says they have no
// asset -- and, when the walk read to the end, the ones it didn't find.
func retriedSameFailures(pkg *state.Package, ar2 string, versions []string, end bool, settledOtherwise func(string) bool) {
	read := make(map[string]struct{}, len(versions))
	for _, v := range versions {
		read[v] = struct{}{}
	}
	for v := range pkg.SameFailures {
		_, found := read[v]
		if settledOtherwise(v) || end && !found {
			delete(pkg.SameFailures, v)
		}
	}
	if len(pkg.SameFailures) == 0 {
		pkg.SameFailures = nil
		pkg.SameFailuresRetried = ""
		return
	}
	pkg.SameFailuresRetried = build(ar2)
}
