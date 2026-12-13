package run

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/verify"
)

// version is one generated registry.json waiting to be committed.
type version struct {
	Version     string
	Registry    *generate.Registry
	NeedsReview bool
	// LostSigning names what this version can no longer be verified with that the
	// version before it could, as "<environment>: <kind>", followed by the environments of the
	// entries it was held to when they aren't its own, as lostSigning says.
	LostSigning []string
	// LostEnvironments names the environments the version before it covered and this
	// one doesn't.
	LostEnvironments []string
	// GainedEnvironments names the platforms, as os/arch, this version covers and the
	// version before it didn't.
	GainedEnvironments []string
	// StrangerEnvironments are the gained platforms whose asset is named unlike the
	// assets of the platforms the version already covered: another program of the
	// release, as likely as not. They are what leaves a gained platform for review.
	StrangerEnvironments []string
	// Unresolved names the environments whose entry points at a file the archive doesn't
	// hold. Such a version goes to a pull request of its own: what it says can't be true,
	// so it can't merge, and in the pull request with the rest it would stop the versions
	// that were right from merging either.
	Unresolved []string
	// Excluded are the environments this version isn't offered for, with the entry each
	// had and why it went. The file says nothing about them, so they are reported as an
	// issue: see reportExcluded.
	Excluded []*verify.Excluded
	// Waiting are the environments the version is published without for now and waits for,
	// which a newer version generated in the same run is compared with as covered.
	Waiting []*waitingEnv
	// unlisted says that an environment the file says nothing about is one the release has
	// no asset for: the assets were picked from the release's list, and the definition
	// names no supported_envs that would leave an environment out on purpose.
	unlisted func(goos, goarch string) bool
	// fromRelease says the entries were picked from the release's asset list, which is what
	// the environments waiting for a native build are waited for in. See waitsForNative.
	fromRelease bool
	// selectedEmulated are the environments generating the version gave the amd64 build
	// through emulation because the release has no arm64 build for them. See
	// selectedEmulation.
	selectedEmulated map[string]bool
}

// openPullRequest commits one version and opens a pull request for it.
//
// One pull request per version, so that a version that has to be looked at keeps no other
// from merging, and a version can be generated again on its own. None of them writes the
// package's versions.json: two would conflict on it, and it is brought up to date after they
// merge.
func (c *Controller) openPullRequest(ctx context.Context, logger *slog.Logger, def *definition, pkgName string, v *version, replaces bool) error {
	versions := []*version{v}
	base, err := c.g2.PackageBase(ctx, pkgName)
	if err != nil {
		return fmt.Errorf("take the package over: %w", err)
	}

	contents, err := c.filesToCommit(logger, def, pkgName, versions)
	if err != nil {
		return err
	}
	needsReview := contents.needsReview

	head, ok := c.g2.VersionHeadBranch(pkgName, v.Version)
	if !ok {
		return fmt.Errorf("%w: %s", errNoBranch, pkgName)
	}
	title := prTitle(pkgName, versions)
	if err := c.g2.CommitVersions(ctx, pkgName, head, base, title, contents.files); err != nil {
		return fmt.Errorf("commit registry.json: %w", err)
	}

	pr, err := c.g2.CreatePullRequestFrom(ctx, logger, head, g2.DefaultBranch, title,
		prBody(pkgName, versions, contents.unconverted, needsReview, releasesOf(def.config)))
	if err != nil {
		return err //nolint:wrapcheck
	}
	if err := c.addToSummary(pkgName, versions); err != nil {
		logger.Warn("failed to write the job summary", "error", err.Error())
	}
	logger.Info("opened a pull request",
		"package", pkgName, "version", v.Version, "number", pr.GetNumber(), "needs_review", needsReview)

	if replaces {
		logger.Warn("the pull request replaces a published file, so it is left for a person to merge",
			"number", pr.GetNumber())
		c.g2.Label(ctx, logger, pr.GetNumber(), g2.ReplacesPublishedLabel)
		return nil
	}
	if needsReview {
		// Something the version says is in doubt, and merging it without anyone
		// looking is what the checks exist to prevent.
		logger.Warn("leaving the pull request for review", "number", pr.GetNumber())
		c.g2.Label(ctx, logger, pr.GetNumber(), g2.NeedsReviewLabel)
		return nil
	}
	if err := c.autoMerger().EnableAutoMerge(ctx, pr.GetNodeID()); err != nil {
		// The pull request is the work; auto-merge is how it lands without anyone
		// clicking. Failing the package here would leave the pull request open and
		// uncounted, so the next package would get one too and the run would never
		// reach its limit. It is reported and the pull request waits for a human.
		logger.Warn("failed to enable auto-merge; the pull request stays open",
			"number", pr.GetNumber(), "error", err.Error())
	}
	return nil
}

// contents is everything a pull request carries.
type contents struct {
	files []*g2.File
	// config is the definition this pull request brings, and nil when the branch
	// already had one. It is what the catalogue entry is made of.
	config      *aquag2.Config
	needsReview bool
	// unconverted names the version_constraints of the package's definition that
	// couldn't be turned into boundaries.
	unconverted []string
}

// filesToCommit gathers everything the pull request carries, and reports whether any
// of it has to be looked at before merging.
func (c *Controller) filesToCommit(logger *slog.Logger, def *definition, pkgName string, versions []*version) (*contents, error) {
	out := &contents{files: make([]*g2.File, 0, len(versions)+1)}

	// A package whose definition the registry doesn't hold yet is one aqua-registry-g2
	// hasn't taken over. Converting it here means the move happens as a package is
	// worked on rather than as a migration of its own, and it arrives for review
	// beside the files generated from it.
	cfg, err := c.packageConfig(logger, def, pkgName, versions)
	if err != nil {
		return nil, err
	}
	if cfg != nil {
		out.files = append(out.files, cfg.file)
		out.config = cfg.config
		out.needsReview = out.needsReview || cfg.needsReview
		out.unconverted = cfg.unconverted
	}
	if !def.held && def.config == nil {
		// Nothing to convert, so the pull request carries versions and no definition.
		// It can't merge itself: without a definition the package isn't taken over, and
		// the next run would take it over again under a new id.
		logger.Warn("the package has no definition to commit; the pull request is left for review",
			"package", pkgName)
		out.needsReview = true
	}

	for _, v := range versions {
		content, err := marshal(v.Registry)
		if err != nil {
			return nil, err
		}
		out.files = append(out.files, &g2.File{
			Path:    aquag2.Path(v.Version),
			Content: content,
		})
		out.needsReview = out.needsReview || v.NeedsReview
	}
	return out, nil
}

// marshal renders registry.json the way it is stored. See generate.Marshal.
func marshal(reg *generate.Registry) (string, error) {
	b, err := generate.Marshal(reg)
	if err != nil {
		return "", err //nolint:wrapcheck // the error says what it couldn't marshal
	}
	return string(b), nil
}

// addToSummary records what was generated, indented, where a person can read it.
func (c *Controller) addToSummary(pkgName string, versions []*version) error {
	if c.summary == nil {
		return nil
	}
	m := make(map[string]any, len(versions))
	for _, v := range versions {
		m[v.Version] = v.Registry
	}
	return c.summary.Add(pkgName, m) //nolint:wrapcheck
}

// lostLines describes what each version stopped being verifiable with.
func lostLines(versions []*version) []string {
	var lines []string
	for _, v := range versions {
		for _, lost := range v.LostSigning {
			lines = append(lines, v.Version+" "+lost)
		}
	}
	return lines
}

// lostEnvironmentLines describes which environments each version stopped covering.
func lostEnvironmentLines(versions []*version) []string {
	var lines []string
	for _, v := range versions {
		for _, lost := range v.LostEnvironments {
			lines = append(lines, v.Version+" "+lost)
		}
	}
	return lines
}

// strangerEnvironmentLines describes the platforms each version gained with an asset
// named unlike its others.
func strangerEnvironmentLines(versions []*version) []string {
	var lines []string
	for _, v := range versions {
		for _, env := range v.StrangerEnvironments {
			lines = append(lines, v.Version+" "+env)
		}
	}
	return lines
}

// ordinaryGainedLines describes the rest of the platforms each version gained.
func ordinaryGainedLines(versions []*version) []string {
	var lines []string
	for _, v := range versions {
		for _, env := range v.GainedEnvironments {
			if !slices.Contains(v.StrangerEnvironments, env) {
				lines = append(lines, v.Version+" "+env)
			}
		}
	}
	return lines
}

func prTitle(pkgName string, versions []*version) string {
	if len(versions) == 1 {
		return fmt.Sprintf("feat(%s): add %s", pkgName, versions[0].Version)
	}
	return fmt.Sprintf("feat(%s): add %d versions", pkgName, len(versions))
}

func prBody(pkgName string, versions []*version, unconverted []string, needsReview bool, rel releases) string {
	var b strings.Builder
	b.WriteString("Generated by ar2.\n\n")
	for _, v := range versions {
		fmt.Fprintf(&b, "- %s", rel.link(v.Version))
		if v.NeedsReview {
			b.WriteString(" (needs review)")
		}
		b.WriteString("\n")
	}
	writeLost(&b, lostLines(versions),
		"These versions can be verified with less than the version before them:",
		"A release that stops carrying its signatures is what an attacker publishing one would "+
			"look like from here, so this has to be looked at before it merges.")
	writeLost(&b, lostEnvironmentLines(versions),
		"These versions cover fewer environments than the version before them:",
		"The asset names are read from the release rather than from a template, so an asset renamed "+
			"to a spelling the parser doesn't know produces no entry for that environment at all. The "+
			"definition is where the answer goes, as a replacement naming the spelling. A release that "+
			"stopped building for the environment is the other reason, and then there is nothing to fix.")
	writeLost(&b, strangerEnvironmentLines(versions),
		"These versions cover platforms the version before them didn't, with an asset named unlike the others:",
		"The asset names are read from the release, so an asset placed on a platform it wasn't on before "+
			"may be another program of the release rather than a build of this one. What comes before the "+
			"os, arch and version in its name differs from every other asset of the version, which is how "+
			"another program looks. If it is one, all_assets_filter is where it is left out.")
	writeLost(&b, ordinaryGainedLines(versions),
		"These versions cover platforms the version before them didn't:",
		"Each of these assets is named like the version's other assets, so it is taken as a build the "+
			"release started publishing, which needs nothing.")
	writePending(&b, pkgName, versions)
	writeUnconverted(&b, unconverted)
	writeWaiting(&b, unconverted, needsReview)
	return b.String()
}

// writeLost says which versions lost something, and what losing it means. Nothing is
// written when nothing was lost.
func writeLost(b *strings.Builder, lost []string, heading, meaning string) {
	if len(lost) == 0 {
		return
	}
	b.WriteString("\n" + heading + "\n\n")
	for _, line := range lost {
		b.WriteString("- " + line + "\n")
	}
	b.WriteString("\n" + meaning + "\n")
}

// writeUnconverted says which version_constraints were carried over as they were.
func writeUnconverted(b *strings.Builder, unconverted []string) {
	if len(unconverted) == 0 {
		return
	}
	b.WriteString("\nThese version_constraints of the definition couldn't be turned into boundaries, " +
		"so the overrides are carried over in the order aqua-registry had them:\n\n")
	for _, constraint := range unconverted {
		b.WriteString("- `" + constraint + "`\n")
	}
	b.WriteString("\nThe conversion reverses the overrides and gives each one the lower bound of the " +
		"range it covers, which it can't do for a constraint that names versions rather than a range. " +
		"Keeping the original order resolves the same way; it is here to be read rather than because " +
		"anything is wrong.\n")
}

// writeWaiting says that auto-merge is off, and where to find out why when the body
// doesn't already say.
func writeWaiting(b *strings.Builder, unconverted []string, needsReview bool) {
	if !needsReview {
		return
	}
	b.WriteString("\nAuto-merge is off. What it is waiting on is above")
	if len(unconverted) == 0 {
		b.WriteString(", or in the run's log: the archive may not have been checkable at all")
	}
	b.WriteString(".\n")
}

// openUnresolved opens the pull request of the versions that can't merge as they stand.
//
// One pull request for all of them, on the package's waiting branch: what they are waiting
// for is one thing said once in the definition -- the layout of an era of the release -- so
// fixing it fixes them together, and the work belongs in one place.
//
// It carries them as generated, wrong in the way the definition is wrong: the entry names a
// file the archive doesn't hold anywhere inside it. Left in the pull request with the rest of
// the run's versions they would keep those from merging; left out of the registry entirely
// they would be a line in a summary nobody reads.
//
// So they are a pull request, which is a place to work: the definition they need goes on the
// same branch, and they are generated again from there. Auto-merge is never turned on -- what
// they say can't be true yet.
func (c *Controller) openUnresolved(ctx context.Context, logger *slog.Logger, def *definition, pkgName string, versions []*version, inFlight map[string]struct{}) error {
	if len(versions) == 0 {
		return nil
	}
	if branch, ok := c.waiting(pkgName, inFlight); ok {
		// Committing would reset that branch, and what is on it may be the definition
		// somebody is in the middle of writing.
		logger.Info("the package already has versions waiting for a definition",
			"package", pkgName, "branch", branch)
		return nil
	}

	base, err := c.g2.PackageBase(ctx, pkgName)
	if err != nil {
		return fmt.Errorf("take the package over: %w", err)
	}
	branch, ok := c.g2.WaitingHeadBranch(pkgName)
	if !ok {
		return fmt.Errorf("%w: %s", errNoBranch, pkgName)
	}
	files, err := unresolvedFiles(def, versions)
	if err != nil {
		return err
	}

	title := unresolvedTitle(pkgName, versions)
	if err := c.g2.CommitVersions(ctx, pkgName, branch, base, title, files); err != nil {
		return fmt.Errorf("commit registry.json: %w", err)
	}
	pr, err := c.g2.CreatePullRequestFrom(ctx, logger, branch, g2.DefaultBranch, title,
		unresolvedBody(pkgName, versions, releasesOf(def.config)))
	if err != nil {
		return err //nolint:wrapcheck
	}
	c.g2.Label(ctx, logger, pr.GetNumber(), g2.NeedsDefinitionLabel)
	logger.Info("opened a pull request for the versions that need a definition",
		"package", pkgName, "num_of_versions", len(versions), "number", pr.GetNumber())
	return nil
}

// unresolvedFiles is what the pull request of the versions waiting for a definition commits.
func unresolvedFiles(def *definition, versions []*version) ([]*g2.File, error) {
	files := make([]*g2.File, 0, len(versions)+1)
	for _, v := range versions {
		content, err := marshal(v.Registry)
		if err != nil {
			return nil, err
		}
		files = append(files, &g2.File{Path: aquag2.Path(v.Version), Content: content})
	}
	if !def.held && def.config != nil {
		// A package the registry doesn't hold yet. The definition goes with the
		// versions, because it is what says which package the id is kept for: without
		// it the next run would read this pull request's id as nobody's and take the
		// package over a second time.
		content, err := marshalConfig(def.config)
		if err != nil {
			return nil, err
		}
		files = append(files, &g2.File{Path: g2.ConfigFileName, Content: content})
	}
	return files, nil
}

// waiting says the package already has versions waiting for a definition, and on which
// branch.
func (c *Controller) waiting(pkgName string, inFlight map[string]struct{}) (string, bool) {
	branch, ok := c.g2.WaitingHeadBranch(pkgName)
	if !ok {
		return "", false
	}
	if _, ok := inFlight[branch]; !ok {
		return "", false
	}
	return branch, true
}

func unresolvedTitle(pkgName string, versions []*version) string {
	if len(versions) == 1 {
		return fmt.Sprintf("feat(%s): add %s, which needs the definition to say more",
			pkgName, versions[0].Version)
	}
	return fmt.Sprintf("feat(%s): add %d versions that need the definition to say more",
		pkgName, len(versions))
}

// unresolvedBody says what the versions are waiting for.
func unresolvedBody(pkgName string, versions []*version, rel releases) string {
	var b strings.Builder
	b.WriteString("Generated by ar2, and waiting for the definition to say more.\n\n")
	b.WriteString("The archive holds no file of the name `files[].src` gives, anywhere inside it:\n\n")
	for _, v := range versions {
		for _, env := range v.Unresolved {
			b.WriteString("- " + rel.link(v.Version) + " " + env + "\n")
		}
	}
	b.WriteString("\nWhat that usually means is that the release changed its layout and the definition " +
		"describes one era of it. The versions of the other era need the definition to say so, which " +
		"nothing but a person can write.\n")
	b.WriteString("\nThey are here together, and without the versions the same run generated, so that " +
		"those could merge: one definition says what this whole era needs, and a version that can't " +
		"merge shouldn't stop one that can.\n")
	b.WriteString("\nWhat to do is to put the definition they need on this branch -- a " +
		"`version_overrides` entry with its own `files` -- and generate them again from there, which " +
		"is what makes the files below true.\n")
	b.WriteString("\nAuto-merge is off, and the checks fail until the files describe the release. " +
		"Closing this says the versions aren't worth a definition.\n")
	writePending(&b, pkgName, versions)
	return b.String()
}
