package verify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	"github.com/aquaproj/ar2/pkg/generate"
)

// ChecksumAlgorithm is the algorithm of every checksum ar2 records.
const ChecksumAlgorithm = "sha256"

// Fill completes a registry.json.
//
// Every asset that needs a checksum and doesn't have one is downloaded and hashed.
// When extract is set, each asset is also extracted and its files are checked
// against the archive; the result says whether the outcome can be merged without
// review.
//
// Extracting is optional because it costs a download per asset even when the release
// reports digests, which is what makes a backfill bandwidth-bound. Hashing is not
// optional: a registry.json without a checksum would defeat the lock file.
func (v *Verifier) Fill(ctx context.Context, logger *slog.Logger, pkgName, version string, reg *generate.Registry, extract bool) (bool, []string, error) {
	filled, err := v.Complete(ctx, logger, pkgName, version, reg, extract)
	if err != nil {
		return false, nil, err
	}
	return filled.NeedsReview, filled.Unresolved, nil
}

// Filled is what completing a registry.json came to.
type Filled struct {
	// NeedsReview says the file can't be merged without somebody looking at it.
	NeedsReview bool
	// Unresolved names the environments whose entry points at a file the archive doesn't
	// hold, as "<os>/<arch>: <file>, <file>". They are also in Excluded; this is the
	// wording a pull request waiting for a definition is opened with.
	Unresolved []string
	// Excluded are the environments left out of the file, with the entry each had and
	// why it went. The file no longer says anything about them, so this is the only
	// record of what was tried.
	Excluded []*Excluded
	// Offered is how many environments the file is left offering. Zero is a version
	// there is nothing to publish for, and then the entries are left as they were
	// generated: what becomes of such a version is the caller's, and what it has to
	// work with is what was tried.
	Offered int

	// arm32 are the arm64 entries of macOS and Windows whose executables turned out to be
	// built for 32-bit ARM. Those machines run the amd64 build, so emulate gives each the
	// amd64 entry instead of leaving the environment out.
	arm32 []*generate.Asset
}

// Excluded is one environment the registry doesn't offer this version for.
type Excluded struct {
	// Asset is the entry as it was resolved, which is what makes the exclusion
	// checkable: it is what 'ar2 test' takes.
	Asset *generate.Asset
	// Reason is what happened, in a line.
	Reason string
	// Absent is the release having nothing for the environment: a GitHub release's asset
	// is a 404, or what it has for the arch is a build for another. No definition gives the
	// environment back, so there is nothing for a person to do about it.
	Absent bool
	// Unavailable is the asset not being there now: the server refused it with a 4xx other
	// than 429, or the release's list of assets has nothing for the environment. A release
	// uploads some builds after others, so it may be there later, which a build for another
	// arch or an archive without the file the definition names won't.
	Unavailable bool
}

// Environment is the environment the entry was for.
func (e *Excluded) Environment() string {
	if e.Asset == nil {
		return ""
	}
	return e.Asset.OS + "/" + e.Asset.Arch
}

// Complete is Fill, saying also which environments it left out.
//
// An environment the release doesn't publish, or publishes something the definition can't
// be read against, is left out rather than taking the version with it: the environments
// that do work get the version, and what was left out is reported so that it doesn't
// quietly stay that way. A file that offers nothing at all is not a file, so a version
// with every environment excluded is the caller's to refuse.
func (v *Verifier) Complete(ctx context.Context, logger *slog.Logger, pkgName, version string, reg *generate.Registry, extract bool) (*Filled, error) {
	filled := &Filled{}
	kept := make([]*generate.Asset, 0, len(reg.Assets))
	for _, asset := range reg.Assets {
		keep, err := v.fill(ctx, logger, pkgName, version, asset, extract, filled)
		if err != nil {
			return nil, err
		}
		if keep {
			kept = append(kept, asset)
		}
	}
	kept = filled.emulate(logger, kept)
	filled.Offered = len(kept)
	if len(kept) > 0 {
		reg.Assets = kept
	}
	return filled, nil
}

// fill completes one entry, and says whether the file keeps it.
//
// What loses an entry is the release: an environment it publishes nothing for, or
// publishes something the definition can't be read against. What stops the version is
// either a server having a bad minute, which the next run tries again, or an asset that
// isn't what the release says it is, which a person has to look at before anything of the
// release is offered. Refused, Transient and Tampered tell them apart.
func (v *Verifier) fill(ctx context.Context, logger *slog.Logger, pkgName, version string, asset *generate.Asset, extract bool, filled *Filled) (bool, error) {
	if !fetches(asset) {
		// The entry builds the package rather than fetching one, so there is no
		// artifact: nothing to open, nothing to hash, and nothing for a person to
		// look at. Trying was reported as a failure to check the files, which left
		// every version of a cargo package waiting for a review that had nothing
		// to decide.
		logger.Debug("the entry builds the package rather than fetching it",
			"os", asset.OS, "arch", asset.Arch, "type", asset.Type)
		return true, nil
	}
	if extract {
		keep, done, err := v.check(ctx, logger, pkgName, version, asset, filled)
		if err != nil || done {
			return keep, err
		}
	}
	// A checksum is not optional the way extracting is: an entry without one
	// would be installed unverified, which is what the lock file exists to stop.
	if err := v.fillChecksum(ctx, logger, version, asset); err != nil {
		if !Refused(err) {
			return false, err
		}
		// The release has no such asset. One environment it doesn't publish is not a
		// reason for the ones it does to go without the version.
		logger.Warn("the release has nothing for this environment, so the file won't offer it",
			"os", asset.OS, "arch", asset.Arch, "error", err.Error())
		filled.refused(asset, err.Error())
		return false, nil
	}
	return true, nil
}

// check opens the asset and reads its files, or, for a format this machine can't open, checks
// only its signatures. It says whether the file keeps the entry and whether anything is left
// to do for it.
func (v *Verifier) check(ctx context.Context, logger *slog.Logger, pkgName, version string, asset *generate.Asset, filled *Filled) (bool, bool, error) {
	if Extractable(asset.Format) {
		return v.extracted(ctx, logger, pkgName, version, asset, filled)
	}
	// Nothing is wrong with the package; this machine has no tool to open the format. The
	// checksum is still recorded, so the entry is complete apart from its files having
	// gone unchecked.
	logger.Warn("can't open this format here, so its files go unchecked",
		"os", asset.OS, "arch", asset.Arch, "format", asset.Format)
	return v.signedOnly(ctx, logger, pkgName, version, asset, filled)
}

// extracted opens the asset and reads its files, and says whether the file keeps the entry
// and whether anything is left to do for it.
//
// What it meets is the release's answer about an environment, which is recorded, or
// something that stops the version: see stops.
func (v *Verifier) extracted(ctx context.Context, logger *slog.Logger, pkgName, version string, asset *generate.Asset, filled *Filled) (bool, bool, error) {
	review, missing, holds, err := v.fillByExtracting(ctx, logger, pkgName, version, asset)
	if stops(err) {
		return false, true, err
	}
	switch {
	case len(missing) > 0:
		// The entry names a file the archive doesn't hold anywhere, so what it says
		// about this environment can't be true. What the archive holds instead goes
		// with it: it is the one thing that says what the definition should have said.
		reason := describe(asset, missing, holds)
		filled.Unresolved = append(filled.Unresolved, reason)
		filled.exclude(asset, reason)
		return false, true, nil
	case err != nil && (Refused(err) || errWrongArch(err)):
		// What the release has for the arch is a build for another -- 32-bit ARM for
		// arm64, arm64 alone for amd64 -- which is the release having nothing for the
		// environment as much as a 404 is.
		filled.nothingFor(logger, asset, err)
		return false, true, nil
	case err != nil:
		// The entry isn't mergeable as it stands, but it is most of the way
		// there: the checksum may already be recorded and the asset name came
		// from the release. Throwing it away would mean generating it again from
		// nothing, so it goes out for review and whoever picks it up starts from
		// the pull request rather than from scratch.
		logger.Warn("failed to check the files against the archive",
			"os", asset.OS, "arch", asset.Arch, "error", err.Error())
		filled.NeedsReview = true
		return true, false, nil
	default:
		filled.NeedsReview = filled.NeedsReview || review
		// Extracting recorded the checksum, so there is nothing else for this entry.
		return true, true, nil
	}
}

// stops reports whether an error stops the version rather than being recorded against the
// entry: a moment that may answer differently next run, which a pull request would only
// freeze, or an asset that isn't what the release says it is.
func stops(err error) bool {
	return err != nil && (Transient(err) || Tampered(err))
}

// signedOnly checks the signatures an entry claims when its asset can't be opened here, and
// says whether the file keeps the entry and whether anything is left to do for it.
//
// Opening the asset is what this machine can't do, not reading it: a signature is over the
// bytes, so it is checked the same way. Skipping it with the files left the entry saying it
// is attested without what the attestation's certificate records -- lxc/incus's darwin/amd64
// .pkg was generated on Linux that way. The errors are treated the way extracted treats them.
func (v *Verifier) signedOnly(ctx context.Context, logger *slog.Logger, pkgName, version string, asset *generate.Asset, filled *Filled) (bool, bool, error) {
	if v.signatures == nil {
		return false, false, nil
	}
	checksum, err := v.VerifySignatures(ctx, logger, pkgName, version, asset)
	if err == nil {
		err = setChecksum(asset, checksum)
	}
	switch {
	case stops(err):
		return false, true, fmt.Errorf("check the signatures of the asset for %s/%s: %w", asset.OS, asset.Arch, err)
	case err != nil && Refused(err):
		logger.Warn("the release has nothing for this environment, so the file won't offer it",
			"os", asset.OS, "arch", asset.Arch, "error", err.Error())
		filled.refused(asset, err.Error())
		return false, true, nil
	case err != nil:
		logger.Warn("failed to check the signatures of an asset that can't be opened here",
			"os", asset.OS, "arch", asset.Arch, "error", err.Error())
		filled.NeedsReview = true
		return true, false, nil
	default:
		// The download recorded the checksum, so there is nothing else for this entry.
		return true, true, nil
	}
}

// EmulateFrom gives each arm64 entry whose build turned out to be 32-bit ARM the amd64 entry of
// its OS among others, and returns the entries that makes. It is emulate for an entry completed
// on its own, after the version: the amd64 entry it takes is one already checked and published.
func (f *Filled) EmulateFrom(logger *slog.Logger, others []*generate.Asset) []*generate.Asset {
	n := len(others)
	kept := f.emulate(logger, slices.Clone(others))
	f.arm32 = nil
	return kept[n:]
}

// nothingFor records an environment the release has nothing for: its asset refused, or a
// build for another arch.
func (f *Filled) nothingFor(logger *slog.Logger, asset *generate.Asset, err error) {
	if !errWrongArch(err) {
		f.refused(asset, err.Error())
	} else if f.wrongArch(asset, err) {
		// emulate may yet give the environment the amd64 build, and says which it came
		// to: saying here that the file won't offer it read as the environment going when
		// it didn't.
		return
	}
	logger.Warn("the release has nothing for this environment, so the file won't offer it",
		"os", asset.OS, "arch", asset.Arch, "error", err.Error())
}

// wrongArch records an environment whose build is for another arch, which the release has
// nothing for, and keeps a 32-bit ARM build of macOS or Windows for emulate. It says whether
// it kept it, in which case emulate decides what becomes of the environment.
func (f *Filled) wrongArch(asset *generate.Asset, err error) bool {
	f.absent(asset, err.Error())
	if errors.Is(err, errNotArm64) && emulates(asset.OS) {
		f.arm32 = append(f.arm32, asset)
		return true
	}
	return false
}

// emulates says whether an arm64 machine of the OS runs amd64 builds: macOS through
// Rosetta 2 and Windows through its emulation. Linux has neither.
func emulates(goos string) bool {
	return goos == "darwin" || goos == "windows"
}

// emulate gives each arm64 entry whose build turned out to be 32-bit ARM the amd64 entry of
// its OS, which the machine runs through emulation, and returns the entries the file keeps.
//
// Code-Hex/gqldoc v0.0.4 added Windows_arm.zip, a 32-bit ARM build, beside Windows_x86_64.zip.
// The asset's name reads as arm64, so windows/arm64 took it, and checkArm64 rightly turned it
// down -- Windows on arm64 hasn't run 32-bit ARM since 24H2 -- which left the environment
// out, although v0.0.3 had given it the x86_64 build through emulation. The amd64 entry has
// been checked by then, its executables built for amd64, so the arm64 entry is that entry
// marked as emulated, the way a definition declaring the emulation writes it. An OS with no
// amd64 entry kept leaves the environment out as before.
func (f *Filled) emulate(logger *slog.Logger, kept []*generate.Asset) []*generate.Asset {
	for _, arm := range f.arm32 {
		idx := slices.IndexFunc(kept, func(a *generate.Asset) bool { return a.OS == arm.OS && a.Arch == archAmd64 })
		if idx < 0 {
			logger.Warn("the release has nothing for this environment, so the file won't offer it",
				"os", arm.OS, "arch", arm.Arch, "error", errNotArm64.Error()+", and there is no amd64 build to emulate")
			continue
		}
		emulated := *kept[idx]
		emulated.Arch = archArm64
		emulated.Files = slices.Clone(emulated.Files)
		if arm.OS == "darwin" {
			emulated.Rosetta2 = true
		} else {
			emulated.WindowsARMEmulation = true
		}
		kept = append(kept, &emulated)
		f.Excluded = slices.DeleteFunc(f.Excluded, func(e *Excluded) bool { return e.Asset == arm })
		logger.Info("the arm64 build is 32-bit ARM, so the environment gets the amd64 build through emulation",
			"os", arm.OS, "arm_asset", arm.Asset, "asset", emulated.Asset)
	}
	return kept
}

// exclude records an environment the file won't offer.
func (f *Filled) exclude(asset *generate.Asset, reason string) {
	f.Excluded = append(f.Excluded, &Excluded{Asset: asset, Reason: reason})
}

// absent records an environment the release has nothing for: see Excluded.Absent.
func (f *Filled) absent(asset *generate.Asset, reason string) {
	f.Excluded = append(f.Excluded, &Excluded{Asset: asset, Reason: reason, Absent: true})
}

// refused records an environment whose asset the server refused.
//
// For a GitHub release that is the release not having it: the asset's name was read from
// the release. Any other type builds its URL from the definition's template, so a 404 may
// be the definition being wrong for the version -- tailscale, vault, and racket's
// downloads were -- and that is a person's to fix.
func (f *Filled) refused(asset *generate.Asset, reason string) {
	e := &Excluded{Asset: asset, Reason: reason, Absent: asset.Type == "github_release", Unavailable: true}
	f.Excluded = append(f.Excluded, e)
}

// fillByExtracting extracts the asset, resolves its files, and records the checksum. It
// reports whether what it resolved has to be looked at, and which files it couldn't resolve
// at all.
func (v *Verifier) fillByExtracting(ctx context.Context, logger *slog.Logger, pkgName, version string, asset *generate.Asset) (bool, []string, []string, error) {
	result, err := v.Verify(ctx, logger, pkgName, version, asset)
	if err != nil {
		return false, nil, nil, fmt.Errorf("verify the asset for %s/%s: %w", asset.OS, asset.Arch, err)
	}
	asset.Files = result.Files
	asset.LinkedLibc = result.LinkedLibc
	if err := setChecksum(asset, result.Checksum); err != nil {
		return false, nil, nil, err
	}
	if len(result.Unresolved) > 0 {
		logger.Warn("the archive holds no file of this name, anywhere",
			"os", asset.OS, "arch", asset.Arch,
			"unresolved", result.Unresolved, "archive_holds", result.Holds)
		return false, result.Unresolved, result.Holds, nil
	}
	if result.NeedsReview {
		logger.Warn("the files of this asset don't match the archive",
			"os", asset.OS, "arch", asset.Arch)
	}
	return result.NeedsReview, nil, nil, nil
}

// describe says what one environment couldn't resolve and what its archive holds instead.
func describe(asset *generate.Asset, missing, holds []string) string {
	out := asset.OS + "/" + asset.Arch + ": " + strings.Join(missing, ", ")
	if len(holds) == 0 {
		// An archive of nothing, which is a release that packaged nothing rather than one
		// whose layout moved.
		return out + " (the archive holds nothing)"
	}
	return out + " (the archive holds " + strings.Join(holds, ", ") + ")"
}

// fillChecksum downloads the asset only when its checksum is still missing.
func (v *Verifier) fillChecksum(ctx context.Context, logger *slog.Logger, version string, asset *generate.Asset) error {
	if asset.Checksum != "" || !fetches(asset) {
		return nil
	}
	logger.Debug("the release reports no digest; hashing the asset",
		"os", asset.OS, "arch", asset.Arch, "asset", asset.Asset)
	checksum, err := v.Checksum(ctx, logger, version, asset)
	if err != nil {
		return fmt.Errorf("hash the asset for %s/%s: %w", asset.OS, asset.Arch, err)
	}
	return setChecksum(asset, checksum)
}

// setChecksum records the checksum, or reports a digest that disagrees with the
// bytes. Disagreeing means the asset was replaced after it was published, which is
// the case a checksum exists to catch.
func setChecksum(asset *generate.Asset, checksum string) error {
	if asset.Checksum == "" {
		asset.Checksum = checksum
		asset.ChecksumAlgorithm = ChecksumAlgorithm
		return nil
	}
	if asset.Checksum != checksum {
		return fmt.Errorf("%w: the digest of %s doesn't match the downloaded asset", ErrTampered, asset.Asset)
	}
	return nil
}

// fetches reports whether the entry installs by downloading an artifact.
//
// go_install and cargo build from source through another tool, which does its own
// verification, so there is nothing for ar2 to open and nothing to hash. Every other type
// downloads something, and that something is what is checked.
func fetches(asset *generate.Asset) bool {
	switch asset.Type {
	case aquaregistry.PkgInfoTypeGoInstall, aquaregistry.PkgInfoTypeCargo:
		return false
	}
	return true
}
