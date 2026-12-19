package run

import (
	"context"
	"fmt"
	"net/http"
	"time"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	"github.com/aquaproj/ar2/pkg/cli/identities"
	"github.com/aquaproj/ar2/pkg/cli/statefile"
	"github.com/aquaproj/ar2/pkg/cli/token"
	indexctrl "github.com/aquaproj/ar2/pkg/controller/index"
	renamectrl "github.com/aquaproj/ar2/pkg/controller/rename"
	ctrl "github.com/aquaproj/ar2/pkg/controller/run"
	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/github"
	"github.com/aquaproj/ar2/pkg/httpclient"
	"github.com/aquaproj/ar2/pkg/registry"
	"github.com/aquaproj/ar2/pkg/sign"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/aquaproj/ar2/pkg/verify"
	gogithub "github.com/google/go-github/v93/github"
	"github.com/suzuki-shunsuke/slog-util/slogutil"
)

// loop works through aqua-registry in the order the state gives, trying up to --limit
// package versions.
func loop(ctx context.Context, logger *slogutil.Logger, gh *gogithub.Client, httpClient *http.Client, args *Args) error {
	if args.SkipPR && args.OutputDir == "" {
		return errOutputDirRequired
	}
	s, err := statefile.Read(ctx, logger, args.Flags(), args.StateFile)
	if err != nil {
		return err //nolint:wrapcheck // the error already names what it failed to read
	}

	logger.Info("downloading the aqua-registry definitions", "ref", args.RegistryRef)
	pkgInfos, err := registry.FetchAqua(ctx, gh, args.RegistryRef)
	if err != nil {
		return fmt.Errorf("get the aqua-registry definitions: %w", err)
	}

	c, err := controller(ctx, logger, gh, httpClient, args)
	if err != nil {
		return err
	}

	if err := syncState(ctx, logger, c, args, s, pkgInfos); err != nil {
		return err
	}

	logger.Info("generating registry.json", "limit", args.Limit, "output_dir", args.OutputDir)
	generated, err := c.Run(ctx, logger.Logger, &ctrl.Input{
		Packages:    args.Packages,
		Limit:       args.Limit,
		Until:       until(args.TimeBudget),
		OutputDir:   args.OutputDir,
		SkipPR:      args.SkipPR,
		Verify:      args.Verify,
		State:       s,
		PkgInfos:    pkgInfos,
		RegistryRef: args.RegistryRef,
		BaseBranch:  args.BaseBranch,
		AR2Version:  args.Version,
	})
	if err != nil {
		return fmt.Errorf("generate registry.json: %w", err)
	}
	logger.Info("generated registry.json", "num_of_versions", generated)

	// The run wrote down what each package turned out to hold. Without this the
	// next run would sweep the registry and find every package looking as though it
	// had never been looked at.
	if !args.SkipPR {
		if err := statefile.Write(ctx, logger, args.Flags(), args.StateFile, s); err != nil {
			return err //nolint:wrapcheck // the error already names what it failed to write
		}
	}
	return nil
}

// controller assembles what a run works with.
func controller(ctx context.Context, logger *slogutil.Logger, gh *gogithub.Client, httpClient *http.Client, args *Args) (*ctrl.Controller, error) {
	reg, err := registryClient(gh, args)
	if err != nil {
		return nil, err
	}
	// The id each package is kept under, before anything is read or written: a package's
	// directory is named after its id, so nothing about the directory says which package
	// it holds.
	if _, _, err := identities.Read(ctx, logger.Logger, reg, httpClient, args.G2Owner, args.G2Repo); err != nil {
		return nil, err //nolint:wrapcheck
	}
	v, err := verifier(ctx, logger, args)
	if err != nil {
		return nil, err
	}
	// Auto-merge is turned on with the app that opened the pull request, where everything
	// read here is the repository's own token. The merge is a push onto the default
	// branch, and GitHub raises no workflow run for a push GITHUB_TOKEN made: what waits
	// on that push would never hear about it. Without the app, the repository's own token
	// does it, as it does the reading.
	prClient := token.HTTPClient(ctx, token.PREnv)
	autoMerger := github.NewClient(httpClient)
	if prClient != nil {
		autoMerger = github.NewClient(prClient)
	}
	// A run that writes nothing doesn't move a package either: the branch would be
	// carried over while the files that go with it were only printed.
	//
	// A rename a run found merges itself like everything else a run opens: the repository
	// answering to another name is what GitHub says, and nobody else is watching for it.
	// 'ar2 rename', which a person dispatches, leaves both pull requests to them.
	var renamer ctrl.Renamer
	if !args.SkipPR {
		renamer = renamectrl.New(reg, indexctrl.New(reg, autoMerger, args.BaseBranch, nil), autoMerger)
	}
	// What isn't GitHub's API -- a forge, a signature, a certificate a definition names --
	// is read without the token: it is GitHub's, and a host anywhere else has no business
	// being handed it. storage.googleapis.com refuses a request carrying one it can't read.
	c := ctrl.New(gh, httpclient.New(logger.Logger), generate.New(gh.Repositories, httpclient.New(logger.Logger)), reg,
		github.NewClient(httpClient), v, renamer)
	if prClient != nil {
		c.UseAutoMerger(autoMerger)
	}
	// An environment the registry can't offer is said as an issue on the registry itself,
	// which is where what reads them looks. The repository's own token opens it: an issue
	// is not a push, so nothing waits on an event for it.
	c.UseIssues(gh.Issues, gh.Search, args.G2Owner, args.G2Repo)
	return c, nil
}

// verifier builds what downloads an asset and decides whether the entry for it can
// be merged.
//
// Signatures are checked only when the archives are: both need the asset on disk,
// and a run that skips the download has nothing to check either against.
func verifier(ctx context.Context, logger *slogutil.Logger, args *Args) (*verify.Verifier, error) {
	if !args.Verify {
		return verify.New(httpclient.New(logger.Logger), nil), nil
	}
	signatures, err := sign.New(ctx, logger.Logger, httpclient.Plain())
	if err != nil {
		return nil, fmt.Errorf("prepare the signature verification: %w", err)
	}
	// Generating: an attestation the release doesn't have comes off the entry rather
	// than stopping its files from being checked.
	signatures.DropUnattested()
	return verify.New(httpclient.New(logger.Logger), signatures), nil
}

// syncState adds the packages aqua-registry has gained and stores the result.
//
// aqua-registry gains packages continuously, and one the state doesn't know about is
// never ordered and so never processed. Adding it here means it waits for the next
// run rather than for the next 'ar2 init'. It is stored before the run rather than
// after it, so that a run which fails partway doesn't have to find them again.
func syncState(ctx context.Context, logger *slogutil.Logger, c *ctrl.Controller, args *Args, s *state.State, pkgInfos map[string]*aquaregistry.PackageInfo) error {
	changed, err := c.SyncState(ctx, logger.Logger, s, pkgInfos)
	if err != nil {
		return fmt.Errorf("add the new packages to the state: %w", err)
	}
	if !changed {
		return nil
	}
	return statefile.Write(ctx, logger, args.Flags(), args.StateFile, s) //nolint:wrapcheck
}

// registryClient builds the client that reads and writes aqua-registry-g2.
//
// Two tokens go into it, because one of the things a run does is something the
// repository's own token can't: open a pull request whose checks start without a person
// approving them.
func registryClient(gh *gogithub.Client, args *Args) (*g2.Client, error) {
	prGH, err := token.Client(token.PREnv)
	if err != nil {
		return nil, err //nolint:wrapcheck // the error already names the token it is for
	}
	return g2.New(gh, prGH, args.G2Owner, args.G2Repo, args.Version), nil
}

// until is when a run with the budget stops starting work, or the zero time for none.
func until(budget time.Duration) time.Time {
	if budget <= 0 {
		return time.Time{}
	}
	return time.Now().Add(budget)
}
