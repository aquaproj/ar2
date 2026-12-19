package run

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	aquaasset "github.com/aquaproj/aqua/v2/pkg/asset"
	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/aquaproj/ar2/pkg/verify"
)

// pendingFor is how long the environments a new version was published without are waited
// for, counted from when the version was generated: the release's other builds are usually
// uploaded within hours, and a version that is still missing one after this long is told to
// a person. It is also how recent a release has to be for its missing environments to be
// waited for at all: an older release whose builds aren't there has stopped uploading them.
const pendingFor = 72 * time.Hour

// nativeGrace is how long before a version's until an arm64 environment of macOS or Windows
// stops waiting for its native build and takes the amd64 one through emulation instead. aqua
// gives up on an environment at the until, and a lock file entry of one it gave up on is only
// written again by "aqua lock update --force": the entry has to be there before then, and a day
// is what the pull request adding it is given to merge.
const nativeGrace = 24 * time.Hour

// nativeBy is when the version stops waiting for the native builds of the arm64 environments
// of macOS and Windows: nativeGrace before its until. False when the until can't be read.
func nativeBy(p *aquag2.Pending) (time.Time, bool) {
	if p == nil {
		return time.Time{}, false
	}
	until, err := time.Parse(time.RFC3339, p.Until)
	if err != nil {
		return time.Time{}, false
	}
	return until.Add(-nativeGrace), true
}

// waitsForNative says whether an environment waited for with the entry it had before waits
// for a native build: an arm64 environment of macOS or Windows, whose entry before was built
// for it. One of these the release has only the amd64 build for runs that build through
// emulation, and published that way it would stay that way: replacing a published entry breaks
// every lock file that has it. So it waits for its own build, and takes the amd64 one at
// nativeBy.
func waitsForNative(before *generate.Asset) bool {
	return before != nil && before.Arch == "arm64" && (before.OS == "darwin" || before.OS == "windows") && !isEmulated(before)
}

// selectedEmulation is the environments generating the version gave the amd64 build through
// emulation because the release's asset list has no arm64 build for them, by assetKey. Only a
// version picked from a release's asset list says that: the emulation of a definition's
// template is the definition's, and the amd64 build that stands in for a 32-bit ARM one is
// given while the entries are completed, after this.
func selectedEmulation(g *generate.Generated) map[string]bool {
	if !g.FromRelease {
		return nil
	}
	out := map[string]bool{}
	for _, a := range g.Registry.Assets {
		if isEmulated(a) {
			out[assetKey(a)] = true
		}
	}
	return out
}

// waitingEnv is an environment a version is published without and waits for, with the entry
// it had in the newest version that had one: what comes for it is compared with that entry.
type waitingEnv struct {
	env   *aquag2.PendingEnvironment
	entry *generate.Asset
}

// key is the environment as assetKey says it.
func (w *waitingEnv) key() string {
	return pendingKey(w.env)
}

// pendingKey is a pending environment as assetKey says an entry's.
func pendingKey(env *aquag2.PendingEnvironment) string {
	return assetKey(&generate.Asset{OS: env.OS, Arch: env.Arch, Variants: env.Variants})
}

// comparison is the version a generated one is compared with.
type comparison struct {
	// tag is that version.
	tag string
	reg *aquag2.Registry
	// waiting are the environments that version waits for and is still waiting for at
	// now, each with the entry it had before. They count as covered: a package whose
	// builds always come late -- aws/aws-cli -- waits for them again rather than being
	// left for review every release.
	waiting []*waitingEnv
	// record says whether an environment the version lacks because its asset isn't there
	// yet is waited for. See waitable.
	record  bool
	now     time.Time
	pkgName string
}

// view is what the version compared with is taken to cover: its entries, and for each
// environment it waits for, the entry that environment had before, under the environment's
// own variants. With current, an entry generated before the libc variants were read off the
// asset names is read as the generation of today would write it: see currentForm.
func (cmp *comparison) view(current bool) *aquag2.Registry {
	if len(cmp.waiting) == 0 && !current {
		return cmp.reg
	}
	view := *cmp.reg
	view.Assets = make([]*generate.Asset, 0, len(cmp.reg.Assets)+len(cmp.waiting))
	for _, a := range cmp.reg.Assets {
		if current {
			a = currentForm(a)
		}
		view.Assets = append(view.Assets, a)
	}
	for _, w := range cmp.waiting {
		view.Assets = append(view.Assets, w.covering())
	}
	return &view
}

// signingView is what the version compared with is verified with: its entries as they are,
// and the entries the environments it waits for had before, as long as one is under the
// environment's own key. An environment waited for as libc=musl from an entry that named no
// variant isn't: put in under its own key, the old musl build would stand in for the entry
// the version has for the platform, and which signing a version is compared with is the
// version's own.
func (cmp *comparison) signingView() *aquag2.Registry {
	view := *cmp.reg
	view.Assets = slices.Clone(cmp.reg.Assets)
	for _, w := range cmp.waiting {
		if assetKey(w.entry) == w.key() {
			view.Assets = append(view.Assets, w.entry)
		}
	}
	return &view
}

// covering is the entry the environment had before, under the environment's own variants:
// the entry of a version generated before the libc variants were read off the asset names,
// waited for as libc=musl, names no variant itself.
func (w *waitingEnv) covering() *generate.Asset {
	if assetKey(w.entry) == w.key() {
		return w.entry
	}
	a := *w.entry
	a.Variants = maps.Clone(w.env.Variants)
	return &a
}

// currentForm is the entry as generating it from the release's asset list today would write
// it. A Linux entry generated before the libc variants were read off the asset names
// gave even a musl build no variant -- cachix/secretspec's v0.21.1 has
// secretspec-aarch64-unknown-linux-musl.tar.xz for linux/arm64 that way -- and compared as
// it is, a newer version's libc=glibc entry would count as covering it: a musl machine would
// be left with no build it can run. So it is read as the libc=musl entry it is, the way aqua
// reads the asset name.
func currentForm(a *generate.Asset) *generate.Asset {
	if a.OS != "linux" || len(a.Variants) != 0 || a.Asset == "" ||
		aquaasset.LibcOf(a.OS, a.Asset) != aquaasset.LibcMusl {
		return a
	}
	c := *a
	c.Variants = map[string]string{"libc": aquaasset.LibcMusl}
	return &c
}

// sources is where each environment the view covers came from, for the version that waits
// for it to say. With current, the entries are read as view reads them.
func (cmp *comparison) sources(current bool) map[string]*waitingEnv {
	out := make(map[string]*waitingEnv, len(cmp.reg.Assets)+len(cmp.waiting))
	for _, a := range cmp.reg.Assets {
		read := a
		if current {
			read = currentForm(a)
		}
		out[assetKey(read)] = &waitingEnv{
			env: &aquag2.PendingEnvironment{
				OS: a.OS, Arch: a.Arch, Variants: maps.Clone(read.Variants),
				From: cmp.tag, Commands: commandsOf(a, cmp.pkgName),
			},
			entry: a,
		}
	}
	for _, w := range cmp.waiting {
		// Carried over as it is: the entry it is compared with is still the one the
		// environment last had.
		out[w.key()] = w
	}
	return out
}

// commandsOf is the names of the commands an entry installs. An entry naming no file
// installs the command named after the package, the way aqua reads it.
func commandsOf(a *generate.Asset, pkgName string) []string {
	if len(a.Files) == 0 {
		return []string{path.Base(pkgName)}
	}
	out := make([]string, 0, len(a.Files))
	for _, f := range a.Files {
		out = append(out, f.Name)
	}
	return out
}

// split takes, out of the environments the version lost, the ones it waits for: what isn't
// there yet rather than what is there and doesn't work. The rest stay lost, which leaves the
// version for review as before.
func (cmp *comparison) split(lost []string, v *version) ([]*waitingEnv, []string) {
	sources := cmp.sources(v.fromRelease)
	var waiting []*waitingEnv
	var rest []string
	for _, key := range lost {
		w, ok := sources[key]
		if !ok || !waitable(v, key) {
			rest = append(rest, key)
			continue
		}
		waiting = append(waiting, w)
	}
	return waiting, rest
}

// waitable says whether an environment the version doesn't cover is one to wait for: the
// release has no asset for it, or the server refused the asset. That is what may change once
// the release has uploaded everything.
//
// What is there and doesn't work isn't: a build for another arch, an archive lacking a file
// the definition names, assets that tie. Neither is an environment the definition leaves out
// for the version, through supported_envs, or one nothing says anything about because the
// entries weren't picked from a release's asset list: an http package's URLs come from the
// definition, and nothing but a refused download says its asset isn't there.
func waitable(v *version, key string) bool {
	env := platformOf(key)
	unavailable := false
	for _, e := range v.Excluded {
		if e.Environment() != env {
			continue
		}
		if !e.Unavailable {
			return false
		}
		unavailable = true
	}
	if unavailable {
		return true
	}
	goos, goarch, _ := strings.Cut(env, "/")
	return v.unlisted != nil && v.unlisted(goos, goarch)
}

// platformOf is the os/arch of an environment as assetKey says it.
func platformOf(key string) string {
	parts := strings.SplitN(key, "/", 3) //nolint:mnd // os, arch and the variants
	if len(parts) < 2 {                  //nolint:mnd
		return key
	}
	return parts[0] + "/" + parts[1]
}

// wait records in the version's file the environments it waits for, until pendingFor from
// now, and takes them out of what the issue about environments left out says: nobody is told
// about an environment before it has had the time to come.
func (v *version) wait(waiting []*waitingEnv, now time.Time) {
	if len(waiting) == 0 {
		return
	}
	sort.Slice(waiting, func(i, j int) bool { return waiting[i].key() < waiting[j].key() })
	envs := make([]*aquag2.PendingEnvironment, 0, len(waiting))
	platforms := make(map[string]struct{}, len(waiting))
	for _, w := range waiting {
		envs = append(envs, w.env)
		platforms[platformOf(w.key())] = struct{}{}
	}
	v.Registry.Pending = &aquag2.Pending{
		Until:        now.Add(pendingFor).UTC().Format(time.RFC3339),
		Environments: envs,
	}
	v.Waiting = waiting
	v.Excluded = slices.DeleteFunc(v.Excluded, func(e *verify.Excluded) bool {
		_, ok := platforms[e.Environment()]
		return ok && e.Unavailable
	})
}

// newRelease says whether the version is a new release, whose missing environments are waited
// for. A release whose time of publishing is known is new for pendingFor after it. One that
// is a tag says nothing about when, so it is new when it comes after every version the
// registry holds of its line; filling in the history isn't, and an asset renamed in an old
// release never turns up however long it is waited for.
func newRelease(v *version, versions []string, existing map[string]struct{}, now time.Time) bool {
	if v.Registry.PublishedAt != "" {
		published, err := time.Parse(time.RFC3339, v.Registry.PublishedAt)
		if err != nil {
			return false
		}
		return now.Sub(published) <= pendingFor
	}
	return newerThanHeld(v.Version, versions, existing)
}

// newerThanHeld says whether the tag comes after every version the registry holds of its line,
// ordered the way the version a generated one is compared with is chosen: see before.
//
// A line is a major version. A project that maintains several releases them side by side, and a
// patch of an older line is as new as one of the newest: nodejs/node's v26.15.1 came while
// prereleases of v27.0.0 were held, and its musl builds, which unofficial-builds.nodejs.org uploads
// late, were never waited for. Neither were those of an LTS patch, v24.x, below v26. A tag whose
// major the registry holds nothing of is compared with every version of its prefix, so that
// filling in an old line isn't new. Lines kept by minor version -- golang/go's go1.26 and
// go1.27 -- aren't told apart.
func newerThanHeld(tag string, versions []string, existing map[string]struct{}) bool {
	if newer, compared := newerByNumber(tag, existing); compared {
		return newer
	}
	i := slices.Index(versions, tag)
	if i < 0 {
		return false
	}
	for _, newer := range versions[:i] {
		if _, ok := existing[newer]; ok {
			return false
		}
	}
	return true
}

// newerByNumber says whether the tag is a newer version than every version the registry holds of
// its major, or of its prefix when it holds none of that major: see newerThanHeld. It says false
// for compared when the tag doesn't read as a version or the registry holds no version of its
// prefix, and the order of the releases decides instead.
func newerByNumber(tag string, existing map[string]struct{}) (newer, compared bool) {
	prefix, number := splitVersion(tag)
	if number == nil {
		return false, false
	}
	major := number.Segments64()[0]
	comparedPrefix, comparedMajor := false, false
	newerThanPrefix, newerThanMajor := true, true
	for held := range existing {
		p, n := splitVersion(held)
		if n == nil || p != prefix {
			continue
		}
		older := n.LessThan(number)
		comparedPrefix = true
		newerThanPrefix = newerThanPrefix && older
		if n.Segments64()[0] == major {
			comparedMajor = true
			newerThanMajor = newerThanMajor && older
		}
	}
	if comparedMajor {
		return newerThanMajor, true
	}
	return newerThanPrefix, comparedPrefix
}

// heldComparison reads the version the registry holds that a generated one is compared with,
// and the entries of the environments it is still waiting for. It says false when any of
// that couldn't be read, which leaves the version for review as an unreadable version
// compared with does.
func (c *Controller) heldComparison(ctx context.Context, logger *slog.Logger, pkgName, tag string, now time.Time) (*comparison, bool) {
	reg, ok := c.signingBaseline(ctx, logger, pkgName, tag)
	if !ok {
		return nil, false
	}
	if reg == nil {
		// The version isn't there after all: compared with nothing, it is compared with an
		// empty file, which is what it was before.
		reg = &aquag2.Registry{}
	}
	cmp := &comparison{tag: tag, reg: reg, now: now, pkgName: pkgName}
	if !waitingAt(reg.Pending, now) {
		return cmp, true
	}
	entries := map[string]*aquag2.Registry{}
	for _, env := range reg.Pending.Environments {
		from, ok := entries[env.From]
		if !ok {
			r, readable := c.signingBaseline(ctx, logger, pkgName, env.From)
			if !readable {
				return nil, false
			}
			from = r
			entries[env.From] = r
		}
		entry := heldEntryFor(from, pendingKey(env))
		if entry == nil {
			logger.Warn("the version an environment is waited for from has no entry for it, so it counts as not covered",
				"package", pkgName, "version", tag, "from", env.From, "environment", pendingKey(env))
			continue
		}
		cmp.waiting = append(cmp.waiting, &waitingEnv{env: env, entry: entry})
	}
	return cmp, true
}

// waitingAt says whether the record is still waited for at the time: after its until it is
// left in the file and means nothing.
func waitingAt(p *aquag2.Pending, now time.Time) bool {
	if p == nil || len(p.Environments) == 0 {
		return false
	}
	until, err := time.Parse(time.RFC3339, p.Until)
	if err != nil {
		return false
	}
	return now.Before(until)
}

// entryFor is the file's entry for the environment, or nil.
func entryFor(reg *aquag2.Registry, key string) *generate.Asset {
	if reg == nil {
		return nil
	}
	for _, a := range reg.Assets {
		if assetKey(a) == key {
			return a
		}
	}
	return nil
}

// heldEntryFor is the entry the file had for an environment waited for from it: its entry for
// the environment, or, for one waited for as libc=musl, the musl build the file has under no
// variant, generated before the libc variants were read off the asset names. See currentForm.
func heldEntryFor(reg *aquag2.Registry, key string) *generate.Asset {
	if a := entryFor(reg, key); a != nil {
		return a
	}
	if reg == nil {
		return nil
	}
	for _, a := range reg.Assets {
		if assetKey(currentForm(a)) == key {
			return a
		}
	}
	return nil
}

// pendingLines says which environments each version waits for, grouped by until.
func pendingLines(versions []*version) map[string][]string {
	out := map[string][]string{}
	for _, v := range versions {
		if v.Registry == nil || v.Registry.Pending == nil {
			continue
		}
		for _, env := range v.Registry.Pending.Environments {
			out[v.Registry.Pending.Until] = append(out[v.Registry.Pending.Until], v.Version+" "+pendingKey(env))
		}
	}
	return out
}

// writePending says which environments the versions are published without for now, and
// records it as a marker, for the state to be rebuilt from should it be lost: see
// pendingMarker.
func writePending(b *strings.Builder, pkgName string, versions []*version) {
	lines := pendingLines(versions)
	if len(lines) == 0 {
		return
	}
	deadlines := slices.Sorted(maps.Keys(lines))
	for _, until := range deadlines {
		writeLost(b, lines[until],
			"These environments "+g2.PendingPhrase+" "+until+":",
			"The release has no asset for them yet, or the server refused it. The versions are published "+
				"for the environments that are, and ar2 adds each of these in a pull request of its own once "+
				"its asset is there. One still missing at the time above is said in an issue.")
	}
	writeNativeWait(b, versions)
	if marker, err := pendingMarker(pkgName, versions); err == nil {
		b.WriteString("\n" + marker + "\n")
	}
}

// writeNativeWait says, of the environments waited for, which wait for a native build, and what
// they get if it doesn't come: see waitsForNative.
func writeNativeWait(b *strings.Builder, versions []*version) {
	var lines []string
	for _, v := range versions {
		if !v.fromRelease || v.Registry == nil {
			continue
		}
		by, ok := nativeBy(v.Registry.Pending)
		if !ok {
			continue
		}
		for _, w := range v.Waiting {
			if waitsForNative(w.entry) {
				lines = append(lines, v.Version+" "+w.key()+" until "+by.UTC().Format(time.RFC3339))
			}
		}
	}
	writeLost(b, lines, "These arm64 environments of macOS and Windows had a build of their own before, and wait for it:",
		"One whose arm64 build hasn't come by the time above gets the amd64 build, run through emulation "+
			"(Rosetta 2 on macOS, the emulation of Windows on Arm), in a pull request of its own.")
}

// pendingRecord is what a pull request's marker says about the versions that wait for
// environments.
type pendingRecord struct {
	Package string `json:"package"`
	// Versions is each version's until.
	Versions map[string]string `json:"versions"`
}

const pendingMarkerPrefix = "<!-- ar2-pending: "

var pendingMarkerPattern = regexp.MustCompile(`<!-- ar2-pending: (\{.*?\}) -->`)

// pendingMarker renders the versions that wait for environments as a comment the rendered
// description doesn't show.
func pendingMarker(pkgName string, versions []*version) (string, error) {
	r := &pendingRecord{Package: pkgName, Versions: map[string]string{}}
	for _, v := range versions {
		if v.Registry != nil && v.Registry.Pending != nil {
			r.Versions[v.Version] = v.Registry.Pending.Until
		}
	}
	b, err := json.Marshal(r)
	if err != nil {
		return "", fmt.Errorf("marshal the versions that wait: %w", err)
	}
	return pendingMarkerPrefix + string(b) + " -->", nil
}

// parsePendingMarkers reads every record a description holds, skipping one that can't be read.
func parsePendingMarkers(text string) []*pendingRecord {
	var out []*pendingRecord
	for _, m := range pendingMarkerPattern.FindAllStringSubmatch(text, -1) {
		r := &pendingRecord{}
		if err := json.Unmarshal([]byte(m[1]), r); err != nil || r.Package == "" {
			continue
		}
		out = append(out, r)
	}
	return out
}

// noteWaiting indexes the versions that wait for environments, for the runs that try them
// again.
func noteWaiting(s *state.State, pkgName string, versions []*version) {
	if s == nil {
		return
	}
	for _, v := range versions {
		if v.Registry == nil || v.Registry.Pending == nil {
			continue
		}
		until, err := time.Parse(time.RFC3339, v.Registry.Pending.Until)
		if err != nil {
			continue
		}
		s.Wait(pkgName, v.Version, until)
	}
}
