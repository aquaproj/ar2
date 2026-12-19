package g2

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strings"

	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	gogithub "github.com/google/go-github/v93/github"
)

// Client reads and writes aqua-registry-g2.
type Client struct {
	gh    *gogithub.Client
	owner string
	repo  string
	// prGH commits to the head branches and opens the pull requests. It is separate
	// because a pull request opened or updated with GITHUB_TOKEN gets its workflow
	// runs in an approval-required state, so nothing would check one until a person
	// pressed a button and auto-merge would never fire.
	//
	// The token behind it is a GitHub App installation token, which doesn't carry
	// that restriction. Its app is a bypass actor for nothing: it opens pull
	// requests and that is all, so the checks still decide what merges. When it
	// isn't configured the ordinary client is used, which is what a local run does.
	prGH *gogithub.Client
	// treesDir is a checkout of the registry's default branch whose trees git reads in place
	// of the API's: see ReadTreesFrom. Empty is the API.
	treesDir string
	// version is the ar2 that is running. Every pull request it opens is labelled with
	// it, so that the ones an older ar2 made can be found together.
	version string
	// ids is the id each package is kept under. Every package addressed here is resolved
	// through it: its directory is named after the id, and the definition in it is the
	// only thing that says which package it is.
	ids *Identities
}

// New creates a Client. prGH may be nil, and an empty version labels nothing.
func New(gh, prGH *gogithub.Client, owner, repo, version string) *Client {
	if prGH == nil {
		prGH = gh
	}
	return &Client{gh: gh, prGH: prGH, owner: owner, repo: repo, version: version}
}

// UseIdentities tells the client which id each package is kept under.
//
// Read once, before anything is read or written, because every package this addresses is
// in a directory named after its id. A client that was never told holds no package as far
// as the readers are concerned, and refuses to mint an id rather than inventing one.
func (c *Client) UseIdentities(ids *Identities) {
	c.ids = ids
}

// Dir is the directory holding the package, and false when the registry holds none.
func (c *Client) Dir(pkgName string) (string, bool) {
	return c.ids.Dir(pkgName)
}

// HeadBranch is the branch a pull request for the package is opened from, and false when
// the registry holds no such package.
func (c *Client) HeadBranch(pkgName string) (string, bool) {
	return c.ids.HeadBranch(pkgName)
}

// VersionHeadBranch is the branch a pull request for one version alone is opened from.
func (c *Client) VersionHeadBranch(pkgName, version string) (string, bool) {
	return c.ids.VersionHeadBranch(pkgName, version)
}

// ReviewHeadBranch is the branch the pull request of the package's versions left for review
// is opened from.
func (c *Client) ReviewHeadBranch(pkgName string) (string, bool) {
	return c.ids.ReviewHeadBranch(pkgName)
}

// PendingHeadBranch is the branch the pull request adding the environments a published
// version was waiting for is opened from.
func (c *Client) PendingHeadBranch(pkgName, version string) (string, bool) {
	return c.ids.PendingHeadBranch(pkgName, version)
}

// WaitingHeadBranch is the branch the pull request of the package's versions waiting for a
// definition is opened from.
func (c *Client) WaitingHeadBranch(pkgName string) (string, bool) {
	return c.ids.WaitingHeadBranch(pkgName)
}

// RemoveBranch is the branch the pull request that stops serving the package is opened from.
func (c *Client) RemoveBranch(pkgName string) (string, bool) {
	return c.ids.RemoveBranch(pkgName)
}

// IsVersionHeadBranch reports whether the branch is one of the package's version branches.
func (c *Client) IsVersionHeadBranch(pkgName, branch string) bool {
	return c.ids.IsVersionHeadBranch(pkgName, branch)
}

// Versions returns the versions of the package whose registry.json the registry holds.
//
// The repository is asked rather than a local record of what has been generated,
// because what matters is whether a version is merged, not whether it was once
// produced. A pull request that fails CI is never merged, and a record of "already
// generated" would stop it from ever being retried — exactly for the packages that
// need attention. Asking the repository makes a run idempotent instead.
//
// The Git Data API rather than the Contents API, which stops at 1,000 entries in a
// directory and says so only by returning fewer: a package with more versions than that
// would have looked as though the ones it didn't return were missing, and been generated
// again on every run.
func (c *Client) Versions(ctx context.Context, logger *slog.Logger, pkgName string) (map[string]struct{}, error) {
	return c.VersionsOnRef(ctx, logger, DefaultBranch, pkgName)
}

// VersionsOnRef returns the versions of the package a ref holds a registry.json for.
//
// Which for the default branch is what the registry holds, and for the head branch of a
// pull request is what that pull request would add. The second is what a regeneration of
// something not yet merged works from: the versions are on the branch and nowhere else.
func (c *Client) VersionsOnRef(ctx context.Context, logger *slog.Logger, ref, pkgName string) (map[string]struct{}, error) {
	dir, ok := c.Dir(pkgName)
	if !ok {
		// A package the registry doesn't hold yet. There is nothing to skip.
		return map[string]struct{}{}, nil
	}
	return c.versionsIn(ctx, logger, ref, dir)
}

// versionsIn returns the versions a package directory on a ref holds a registry.json for.
func (c *Client) versionsIn(ctx context.Context, logger *slog.Logger, ref, dir string) (map[string]struct{}, error) {
	blobs, err := c.versionBlobs(ctx, logger, ref+":"+dir+"/"+aquag2.VersionDir)
	if errors.Is(err, errNoTree) {
		// No versions directory, which is a package carrying nothing but a definition.
		return map[string]struct{}{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get the versions directory of %s on %s: %w", dir, ref, err)
	}
	out := make(map[string]struct{}, len(blobs))
	for version := range blobs {
		out[version] = struct{}{}
	}
	return out, nil
}

// versionBlobs returns the versions a versions directory holds a registry.json for, each with
// the sha of that file's blob. tree names the directory: "<ref>:<path>", or the directory's
// own sha.
//
// The blob sha is what says whether a version's file is the same in two directories without
// reading either file, which is how a list of versions tells the entries it can keep from the
// ones whose file was generated again.
//
// The Git Data API rather than the Contents API, which stops at 1,000 entries in a directory
// and says so only by returning fewer. Read recursively, because a version is the directory
// holding the generated file rather than any directory under versions/. See versionOf.
func (c *Client) versionBlobs(ctx context.Context, logger *slog.Logger, tree string) (map[string]string, error) {
	listing, resp, err := c.gh.Git.GetTree(ctx, c.owner, c.repo, tree, true)
	if err != nil {
		if resp != nil {
			switch resp.StatusCode {
			case http.StatusNotFound:
				return nil, errNoTree
			case http.StatusUnprocessableEntity:
				// What GitHub answers for a sha that names no object, rather than 404.
				return nil, errNoObject
			}
		}
		return nil, err //nolint:wrapcheck // the callers say which directory
	}
	if listing.GetTruncated() {
		// The limit is 100,000 entries, so reaching it means something other than a
		// package's version history. A partial list would quietly leave versions out.
		return nil, fmt.Errorf("%w: %s", errTreeTruncated, tree)
	}
	logger.Debug("listed the versions of a package", "tree", tree, "num_of_entries", len(listing.Entries))
	out := make(map[string]string, len(listing.Entries))
	for _, entry := range listing.Entries {
		version, ok := versionOf(entry)
		if !ok {
			continue
		}
		out[version] = entry.GetSHA()
	}
	return out, nil
}

// versionsTree is the sha of a package's versions directory on a ref, and empty when it
// holds none.
//
// It is what says whether anything about a package's versions has changed: the directory's
// own sha moves when a version is added, taken out or generated again, and not when
// anything else does.
func (c *Client) versionsTree(ctx context.Context, ref, dir string) (string, error) {
	tree, resp, err := c.gh.Git.GetTree(ctx, c.owner, c.repo, ref+":"+dir+"/"+aquag2.VersionDir, false)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return "", nil
		}
		return "", fmt.Errorf("get the versions directory of %s on %s: %w", dir, ref, err)
	}
	return tree.GetSHA(), nil
}

// versionOf reads the version whose registry.json a tree entry is, and reports false for
// an entry that is not one.
//
// A version's name is escaped into one path segment, so it is the directory holding the
// generated file. Before it was escaped, a version with a slash in it became two
// directories, and calling every directory a version made "kustomize" a version of
// kustomize: what was reported as already generated was a version that doesn't exist,
// while the one that does looked missing.
func versionOf(entry *gogithub.TreeEntry) (string, bool) {
	if entry.GetType() != blobType {
		return "", false
	}
	dir, file := path.Split(entry.GetPath())
	if file != aquag2.FileName {
		return "", false
	}
	return aquag2.DecodeVersion(strings.TrimSuffix(dir, "/"))
}

// errNoTree is a directory that isn't there: GitHub's 404.
var errNoTree = errors.New("the directory isn't there")

// errNoObject is a sha GitHub knows no commit or tree by: its 422.
var errNoObject = errors.New("no commit or tree has the sha")

// errTreeTruncated is what a listing GitHub wouldn't give whole gets.
var errTreeTruncated = errors.New("the versions directory has more entries than GitHub returns")
