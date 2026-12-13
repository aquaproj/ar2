package run

import (
	"context"
	"log/slog"
	"path"
	"slices"
	"sort"
	"strings"
	"unicode"

	aquaasset "github.com/aquaproj/aqua/v2/pkg/asset"
	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	goversion "github.com/hashicorp/go-version"
)

// signingKinds names each way an asset can be verified, in the order they are
// reported. The names are the fields they are written as, so a warning and the file
// it is about say the same thing.
var signingKinds = []struct { //nolint:gochecknoglobals
	name string
	has  func(*generate.Asset) bool
}{
	{"cosign", func(a *generate.Asset) bool { return a.Cosign.GetEnabled() }},
	{"github_artifact_attestations", func(a *generate.Asset) bool { return a.GitHubArtifactAttestations.GetEnabled() }},
	{"minisign", func(a *generate.Asset) bool { return a.Minisign.GetEnabled() }},
	{"packslip", func(a *generate.Asset) bool { return a.Packslip.GetEnabled() }},
	{"slsa_provenance", func(a *generate.Asset) bool { return a.SLSAProvenance.GetEnabled() }},
}

// assetKey identifies the entry a version's asset is compared against: the same
// environment in another version.
//
// Variants are part of it because a package can have more than one build for an
// os and arch, and a musl build losing its signature is not something a glibc one
// still having its own makes up for.
func assetKey(a *generate.Asset) string {
	if len(a.Variants) == 0 {
		return a.OS + "/" + a.Arch
	}
	keys := make([]string, 0, len(a.Variants))
	for k := range a.Variants {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(a.OS + "/" + a.Arch)
	for _, k := range keys {
		b.WriteString("/" + k + "=" + a.Variants[k])
	}
	return b.String()
}

// lostSigning returns what the newer version can no longer be verified with,
// as "<environment>: <kind>" for each one, followed by the environments it was held to
// when they aren't its own: see lostAcrossSplit.
//
// A release that stops carrying its signatures is what an attacker publishing one
// looks like from here: the assets are still named the same and still hash to
// something, and nothing else about the generated file would look wrong. It is also
// what a mistake in converting a definition looks like — the boundary bug that
// silently cost tfcmt v4.14.0 its attestations would have shown up here.
//
// Gaining a signature, or an environment the older version didn't have, is not a
// loss. Neither is a signature being configured differently: what matters is whether
// the asset can still be verified at all.
//
// An entry is held to the entries the people it serves used before. That is the entry of its
// own environment, and without one, the entries of its platform across a split into variants:
// a release that starts publishing a glibc and a musl build has each held to the entry that
// named no variant, which every machine of the platform used, and one that goes back to a
// single build has it held to every variant the version before had and this one doesn't. An
// environment that only changed variants has nothing to be held to, as a new one doesn't.
// Signing is what a release that wants to go unexamined would drop, and splitting its build
// in two, or merging it into one, would otherwise be all it took.
func lostSigning(older, newer *aquag2.Registry) []string {
	before := make(map[string]*generate.Asset, len(older.Assets))
	for _, a := range older.Assets {
		before[assetKey(a)] = a
	}
	now := make(map[string]struct{}, len(newer.Assets))
	for _, a := range newer.Assets {
		now[assetKey(a)] = struct{}{}
	}

	var lost []string
	for _, a := range newer.Assets {
		if old, ok := before[assetKey(a)]; ok {
			lost = append(lost, lostSigningOf(old, a)...)
			continue
		}
		lost = append(lost, lostAcrossSplit(a, platformEntries(older, a, now))...)
	}
	return lost
}

// platformEntries is what an entry that has no entry of its own environment in the version
// before is held to, as lostSigning says: the entry of the platform that named no variant for
// an entry that names some, and the entries of the platform that name some, but whose
// environment the newer version doesn't have, for an entry that names none.
func platformEntries(older *aquag2.Registry, a *generate.Asset, now map[string]struct{}) []*generate.Asset {
	var out []*generate.Asset
	for _, b := range older.Assets {
		if b.OS != a.OS || b.Arch != a.Arch {
			continue
		}
		if len(a.Variants) != 0 {
			if len(b.Variants) == 0 {
				out = append(out, b)
			}
			continue
		}
		if _, ok := now[assetKey(b)]; len(b.Variants) != 0 && !ok {
			out = append(out, b)
		}
	}
	return out
}

// lostAcrossSplit is what the entry can no longer be verified with that one of the entries it
// is held to could, as lostSigning says it, followed by the environments of the entries that
// could: "linux/amd64: cosign (linux/amd64/libc=glibc, linux/amd64/libc=musl in the version
// before)". The environment the entry was held to is said because it isn't the entry's own.
func lostAcrossSplit(a *generate.Asset, before []*generate.Asset) []string {
	var lost []string
	for _, kind := range signingKinds {
		if kind.has(a) {
			continue
		}
		var from []string
		for _, b := range before {
			if kind.has(b) {
				from = append(from, assetKey(b))
			}
		}
		if len(from) == 0 {
			continue
		}
		sort.Strings(from)
		lost = append(lost, assetKey(a)+": "+kind.name+" ("+strings.Join(from, ", ")+" in the version before)")
	}
	return lost
}

// lostSigningOf is what the entry can no longer be verified with that the one before it could,
// as lostSigning says it. The two are compared whatever their environments: an entry a
// variant-less one split into, glibc and musl, is held to it all the same.
func lostSigningOf(before, after *generate.Asset) []string {
	var lost []string
	for _, kind := range signingKinds {
		if kind.has(before) && !kind.has(after) {
			lost = append(lost, assetKey(after)+": "+kind.name)
		}
	}
	return lost
}

// lostEnvironments returns the environments the newer version doesn't cover and the
// older one did.
//
// Which is what an asset the release renamed looks like. The names of the assets are
// read from the release rather than from a template, so a spelling the parser doesn't
// know -- luau-lang/luau calling its Linux build luau-ubuntu.zip -- produces no entry
// for that environment at all rather than a wrong one. Nothing else about the generated
// file would look wrong: what it says is true, it just stops saying anything about
// Linux, and whoever installs the package there is told the package doesn't support it.
//
// The definition is where the answer goes, as a replacement naming the spelling, and
// that is a person's job: a spelling nobody has seen before can't be derived from the
// release that uses it.
//
// Gaining an environment is not a loss, and neither is a package that never had one.
//
// An entry that named no variant was the platform's, and an entry of the platform for any
// variant still covers it. astral-sh/uv's 0.13.0 has one entry for linux/amd64, the musl
// build, generated before the libc variants were read off the names; 0.13.1 has one for
// glibc and one for musl, and read entry by entry it had lost linux/amd64.
func lostEnvironments(older, newer *aquag2.Registry) []string {
	now := map[string]struct{}{}
	for _, a := range newer.Assets {
		now[assetKey(a)] = struct{}{}
		now[a.OS+"/"+a.Arch] = struct{}{}
	}
	var lost []string
	for _, a := range older.Assets {
		if _, ok := now[assetKey(a)]; !ok {
			lost = append(lost, assetKey(a))
		}
	}
	sort.Strings(lost)
	return lost
}

// gainedEnvironments returns the platforms, as os/arch, the newer version covers and the
// older one didn't.
//
// Gaining one is not a loss, but it is a change somebody should see before it merges: the
// asset names are read from the release, and an asset that is placed in an environment it
// wasn't in before is as likely to be another program the release started publishing as a
// build of the package. A libc variant of a platform the older version already covered is
// not a new platform.
func gainedEnvironments(older, newer *aquag2.Registry) []string {
	before := make(map[string]struct{}, len(older.Assets))
	for _, a := range older.Assets {
		before[a.OS+"/"+a.Arch] = struct{}{}
	}
	seen := map[string]struct{}{}
	var gained []string
	for _, a := range newer.Assets {
		env := a.OS + "/" + a.Arch
		if _, ok := before[env]; ok {
			continue
		}
		if _, ok := seen[env]; ok {
			continue
		}
		seen[env] = struct{}{}
		gained = append(gained, env)
	}
	sort.Strings(gained)
	return gained
}

// checkSigning marks the versions that can be verified with less than the one
// before them, so that they are left for review instead of merging themselves.
//
// The versions come newest first, and baseline is the newest version the repository
// already holds. Without one — a package nothing has been generated for yet — the
// oldest version in this run stands in, which is enough to catch a newest release
// that dropped what the ones before it had.
func checkSigning(logger *slog.Logger, pkgName string, versions []*version, baseline *aquag2.Registry) {
	if baseline == nil {
		if len(versions) < 2 { //nolint:mnd // one version and nothing to compare it against
			return
		}
		baseline = versions[len(versions)-1].Registry
		versions = versions[:len(versions)-1]
	}
	for _, v := range versions {
		compareWith(logger, pkgName, v, baseline)
	}
}

// compareWith marks the version for review when it can be verified with less than the
// version before it, covers fewer environments, or covers a platform that one didn't with
// an asset named unlike the rest. A platform gained with an asset named like the rest is
// recorded, to be said in the pull request, and merges.
func compareWith(logger *slog.Logger, pkgName string, v *version, before *aquag2.Registry) {
	compareAgainst(logger, pkgName, v, &comparison{reg: before, pkgName: pkgName})
}

// compareAgainst is compareWith against what the version before covers, the environments it waits
// for included. An environment the version lacks because its asset isn't there yet is waited
// for rather than left for review, when the comparison says to record it.
//
// An arm64 environment of macOS or Windows that had its own build before and is given the amd64
// build through emulation only because the release has no arm64 one yet goes without that
// entry, and is waited for like any environment whose asset isn't there yet: see
// waitsForNative. It goes before anything is compared, so that the entry it no longer has
// neither leaves the version for review nor is waited for twice.
func compareAgainst(logger *slog.Logger, pkgName string, v *version, cmp *comparison) {
	// Which environments the version is taken to cover is read the way generating it reads
	// a release's asset list, which is what writes the libc variants: see currentForm.
	before := cmp.view(v.fromRelease)
	if cmp.record {
		withoutEmulation(logger, pkgName, v, before)
	}
	if lost := lostSigning(cmp.signingView(), v.Registry); len(lost) > 0 {
		logger.Warn("this version can be verified with less than the one before it",
			"package", pkgName, "version", v.Version, "lost", strings.Join(lost, ", "))
		v.NeedsReview = true
		v.LostSigning = lost
	}
	lost := lostEnvironments(before, v.Registry)
	if cmp.record && len(lost) > 0 {
		var waiting []*waitingEnv
		waiting, lost = cmp.split(lost, v)
		if len(waiting) > 0 {
			v.wait(waiting, cmp.now)
			logger.Info("this version is published without environments whose assets aren't there yet, and waits for them",
				"package", pkgName, "version", v.Version, "until", v.Registry.Pending.Until,
				"environments", strings.Join(waitingKeys(waiting), ", "))
		}
	}
	if len(lost) > 0 {
		logger.Warn("this version covers fewer environments than the one before it",
			"package", pkgName, "version", v.Version, "lost", strings.Join(lost, ", "))
		v.NeedsReview = true
		v.LostEnvironments = lost
	}
	if gained := gainedEnvironments(before, v.Registry); len(gained) > 0 {
		logger.Info("this version covers platforms the one before it didn't",
			"package", pkgName, "version", v.Version, "gained", strings.Join(gained, ", "))
		v.GainedEnvironments = gained
		if strangers := strangerEnvironments(v.Registry, v.Version, gained); len(strangers) > 0 {
			logger.Warn("a platform this version gained is given an asset named unlike the others",
				"package", pkgName, "version", v.Version, "platforms", strings.Join(strangers, ", "))
			v.NeedsReview = true
			v.StrangerEnvironments = strangers
		}
	}
}

// withoutEmulation takes out of the version the entries that run the amd64 build through
// emulation for an environment that had a build of its own in the version before, and whose
// arm64 build the release doesn't have yet. waitable has to say the environment is one to wait
// for, or it would be lost rather than waited for: a definition whose supported_envs leave it
// out keeps the entry.
func withoutEmulation(logger *slog.Logger, pkgName string, v *version, before *aquag2.Registry) {
	for _, b := range before.Assets {
		key := assetKey(b)
		if !waitsForNative(b) || !v.selectedEmulated[key] || !waitable(v, key) {
			continue
		}
		n := len(v.Registry.Assets)
		v.Registry.Assets = slices.DeleteFunc(v.Registry.Assets, func(a *generate.Asset) bool {
			return assetKey(a) == key && isEmulated(a)
		})
		if len(v.Registry.Assets) < n {
			logger.Info("the release has no arm64 build yet for an environment that had one, so its build is waited for rather than emulated",
				"package", pkgName, "version", v.Version, "environment", key)
		}
	}
}

// waitingKeys is the environments waited for, as assetKey says them.
func waitingKeys(waiting []*waitingEnv) []string {
	out := make([]string, len(waiting))
	for i, w := range waiting {
		out[i] = w.key()
	}
	return out
}

// strangerEnvironments returns the gained platforms whose asset is named unlike every
// asset of the platforms the version already covered.
//
// A platform a version gains is almost always a build the release started publishing,
// and that merges as it is: of 206 pull requests left for review for nothing else, not
// one had a wrong entry for the platform it gained. What the review was there for is the
// other reason a platform can come: the asset names are read from the release, and
// another program of the same release is placed wherever its name says.
// DeNA/unity-meta-check's gh-action-yaml-gen-darwin-amd64 was given to gh-action, whose
// builds are gh-action-linux-amd64, and greymd/teip's Windows installer,
// teip_installer-<version>-x86_64-pc-windows-msvc.exe, to teip.
//
// Another program is told apart by its name: what comes before the os, arch and version
// is the program's name, and it differs. That is what is compared, so a platform whose
// asset is named like the rest merges itself and one that isn't is left for review.
func strangerEnvironments(reg *aquag2.Registry, version string, gained []string) []string {
	isGained := make(map[string]struct{}, len(gained))
	for _, env := range gained {
		isGained[env] = struct{}{}
	}
	known := map[string]struct{}{}
	for _, a := range reg.Assets {
		if _, ok := isGained[a.OS+"/"+a.Arch]; ok {
			continue
		}
		if stem := assetStem(a, version); stem != "" {
			known[stem] = struct{}{}
		}
	}
	seen := map[string]struct{}{}
	var strangers []string
	for _, a := range reg.Assets {
		env := a.OS + "/" + a.Arch
		if _, ok := isGained[env]; !ok {
			continue
		}
		if _, ok := seen[env]; ok {
			continue
		}
		if _, ok := known[assetStem(a, version)]; ok {
			continue
		}
		seen[env] = struct{}{}
		strangers = append(strangers, env)
	}
	sort.Strings(strangers)
	return strangers
}

// assetStem is the part of an asset's name before the os, arch, version or format: the
// name of the program, as far as the name says. It is lowercased and has the separator
// before the first of them taken off, so dysk_3.8.2.zip and dysk-v3.8.2-x86_64-pc-windows-gnu.zip
// are both dysk. A name with none of them is all stem: alexellis/arkade's Linux build is
// arkade. It is "" for an entry that names no asset.
func assetStem(a *generate.Asset, version string) string {
	name := a.Asset
	if name == "" && a.URL != "" {
		name = path.Base(a.URL)
	}
	if name == "" {
		return ""
	}
	tmpl := aquaasset.ParseAssetName(name, version).Template
	if i := strings.Index(tmpl, "{{"); i >= 0 {
		tmpl = tmpl[:i]
	}
	return strings.ToLower(strings.TrimRight(tmpl, "-_."))
}

// before is the version a generated version is compared with: the nearest older one the
// registry holds or this run generated, or "" when there is none.
//
// The newest the registry holds is that for a new release, which is what the comparison
// is for: a release that renamed an asset or stopped signing. A version older than it is
// one a run fills the history in with, and compared with the newest it had lost what
// the package gained later: volta-cli/volta's 1.0.8 had no linux/arm64 build, which came
// after it. Compared with the version before it, it lost nothing. Versions this run
// generated count, so that a history filled in newest first is compared step by step.
//
// Older is by version number where the tags are versions, and by the order the releases
// came in otherwise. The order of the releases is when they were published, and a project
// that maintains several lines releases them interleaved: coder/coder published v2.29.30
// right after v2.34.22, so v2.29.30 was compared with v2.34.22 and reported as having lost
// the build provenance that line has and the 2.29 line never had. The version before
// v2.29.30 is v2.29.29.
func before(tag string, versions []string, existing map[string]struct{}, generated map[string]*version) string {
	known := func(v string) bool {
		_, held := existing[v]
		_, made := generated[v]
		return held || made
	}
	if older, ok := beforeByNumber(tag, versions, known); ok {
		return older
	}
	i := slices.Index(versions, tag)
	if i < 0 {
		return ""
	}
	for _, older := range versions[i+1:] {
		if known(older) {
			return older
		}
	}
	return ""
}

// beforeByNumber is the highest version below tag among those known, comparing only the
// tags that read as versions with the same prefix -- v for v1.2.3, faber-v for
// faber-v1.6.0. It says false when tag doesn't read as a version, and the order of the
// releases decides instead.
func beforeByNumber(tag string, versions []string, known func(string) bool) (string, bool) {
	prefix, number := splitVersion(tag)
	if number == nil {
		return "", false
	}
	best := ""
	var bestNumber *goversion.Version
	for _, v := range versions {
		if v == tag || !known(v) {
			continue
		}
		p, n := splitVersion(v)
		if n == nil || p != prefix || !n.LessThan(number) {
			continue
		}
		if bestNumber == nil || n.GreaterThan(bestNumber) {
			best, bestNumber = v, n
		}
	}
	return best, true
}

// splitVersion splits a tag into what comes before its first digit and the version that
// follows, or returns a nil version for a tag the rest of which isn't one.
func splitVersion(tag string) (string, *goversion.Version) {
	i := strings.IndexFunc(tag, unicode.IsDigit)
	if i < 0 {
		return "", nil
	}
	n, err := goversion.NewSemver(tag[i:])
	if err != nil {
		return "", nil
	}
	return tag[:i], n
}

// signingBaseline reads the registry.json this run's versions are compared against,
// and reports whether the comparison can be made at all.
//
// A version that couldn't be read is not the same as a package that has none. The
// check exists to catch a release that quietly stopped being verifiable, so when it
// can't run, the versions go out for review rather than merging unexamined.
func (c *Controller) signingBaseline(ctx context.Context, logger *slog.Logger, pkgName, version string) (*aquag2.Registry, bool) {
	if version == "" {
		return nil, true
	}
	reg, err := c.g2.Version(ctx, pkgName, version)
	if err != nil {
		logger.Warn("failed to read the version to compare the signing against",
			"package", pkgName, "version", version, "error", err.Error())
		return nil, false
	}
	return reg, true
}
