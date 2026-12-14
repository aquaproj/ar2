// Package run implements the 'ar2 run' command.
package run

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	aquag2 "github.com/aquaproj/aqua/v2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/cli/flag"
	"github.com/aquaproj/ar2/pkg/cli/identities"
	"github.com/aquaproj/ar2/pkg/cli/token"
	"github.com/aquaproj/ar2/pkg/g2"
	"github.com/aquaproj/ar2/pkg/generate"
	"github.com/aquaproj/ar2/pkg/httpclient"
	"github.com/aquaproj/ar2/pkg/migrate"
	"github.com/aquaproj/ar2/pkg/registry"
	"github.com/aquaproj/ar2/pkg/state"
	"github.com/aquaproj/ar2/pkg/verify"
	gogithub "github.com/google/go-github/v93/github"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/suzuki-shunsuke/slog-util/slogutil"
	"golang.org/x/oauth2"
)

// Args holds the flag and argument values of the run command.
type Args struct {
	*flag.GlobalFlags

	// Target is a positional "<package name>@<version>", which is generated on its own
	// without touching the repository.
	Target string
	// Packages are positional package names, which the run works through instead of
	// the order.
	Packages    []string
	SkipPR      bool
	Output      string
	RegistryRef string
	Verify      bool
	Limit       int
	TimeBudget  time.Duration
	OutputDir   string
	StateFile   string
	G2Owner     string
	G2Repo      string
	BaseBranch  string
	Registry    string
	Repository  string
	Username    string
}

// Flags returns the settings locating the state in the container registry.
func (a *Args) Flags() *state.Flags {
	return &state.Flags{
		Registry:   a.Registry,
		Repository: a.Repository,
		Username:   a.Username,
	}
}

// defaultLimit bounds one run. Generating the whole registry in one invocation is
// not possible, so a run takes a slice of the work.
//
// 300 is what saturates the API rate limit without exceeding it. A version costs
// about 3.1 API calls, and a scheduled workflow runs 5 to 6 times an hour, so 300 a
// run is around 5,100 calls an hour against a limit of 5,000. A run takes about nine
// minutes at that size.
const defaultLimit = 300

// defaultTimeBudget is how long a run goes on starting work. It is less than the time the
// workflow gives the job, so that the run gets to save what it did: a run stopped from
// outside saves nothing, and the next one starts where it started.
const defaultTimeBudget = 20 * time.Minute

// New creates the 'ar2 run' command.
func New(logger *slogutil.Logger, gFlags *flag.GlobalFlags) *cobra.Command {
	args := &Args{
		GlobalFlags: gFlags,
	}
	cmd := &cobra.Command{
		Use:   "run [<package name>... | <package name>@<version>]",
		Short: "Generate registry.json from an upstream release",
		Long: `Generate registry.json from an upstream release.

The asset naming rule is not read from a registry. aqua gr infers it from the
release's own asset list, and the result is resolved for every supported
environment the same way aqua resolves it at install time.

Without an argument it works through aqua-registry: new releases first, then each
package's turn, fewest turns first, newest version first. What aqua-registry-g2 already
holds is skipped. The state records the turns, so the next run continues rather than
starting over. How the order works:
https://github.com/aquaproj/ar2/blob/main/docs/when-versions-are-generated.md

$ ar2 run --skip-pr --output-dir out

Named packages are worked through instead of the order, and generated and put to a
pull request as the order would. What differs: each one's history is walked, it may use
what is left of --limit, and a release whose assets just changed isn't left for later.
Name a package when something was fixed and it is the package that was waiting for it,
rather than wait the week the order may take to reach it.

$ ar2 run ko-build/ko
$ ar2 run ko-build/ko sigstore/cosign

A package aqua-registry doesn't have isn't in the order to be named: 'ar2 add' is
what puts one there.

One package and version is generated on its own, without touching the repository.
It is the form used while working on a package.

$ ar2 run cli/cli@v2.101.0 --skip-pr
$ ar2 run cli/cli@v2.101.0 --skip-pr --output registry.json

GitHub's API is asked with AR2_API_TOKEN when it is set, and otherwise with
GITHUB_TOKEN, or ghtkn when that isn't set either. The state is always read and
written with GITHUB_TOKEN, which is what reaches the container registry. A scheduled
run sets AR2_API_TOKEN to an installation token of the registry's app: the Actions
token's budget of a thousand requests an hour is the whole repository's.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, positional []string) error {
			// A version can only be asked for one package at a time, and asking for
			// one is what tells the two apart.
			if len(positional) == 1 && strings.Contains(positional[0], "@") {
				args.Target = positional[0]
			} else {
				args.Packages = positional
			}
			return action(cmd.Context(), logger, args)
		},
	}
	addFlags(cmd.Flags(), args)
	return cmd
}

// addFlags defines the command's flags.
func addFlags(fs *pflag.FlagSet, args *Args) {
	fs.BoolVar(&args.SkipPR, "skip-pr", false, "generate registry.json without creating a branch, a commit, or a pull request")
	fs.StringVar(&args.Output, "output", "", "write registry.json to this file instead of standard output")
	fs.StringVar(&args.RegistryRef, "registry-ref", "main", "the aqua-registry ref the package definition is read from")
	fs.BoolVar(&args.Verify, "verify", true, "download and extract every asset to check that files[].src matches the archive and to read which libc its executables need")
	fs.IntVar(&args.Limit, "limit", defaultLimit, "how many package versions to try in one run, whether or not they are generated")
	fs.DurationVar(&args.TimeBudget, "time-budget", defaultTimeBudget, "how long the run goes on starting work; zero for no limit")
	fs.StringVar(&args.OutputDir, "output-dir", "", "write registry.json files under this directory")
	fs.StringVar(&args.StateFile, "state", "", "read the state from this file instead of the container registry")
	fs.StringVar(&args.Registry, "registry", "ghcr.io", "the container registry the state is read from")
	fs.StringVar(&args.Repository, "repository", "", "the container registry repository (default $GITHUB_REPOSITORY)")
	fs.StringVar(&args.Username, "username", "", "the user the GitHub access token belongs to (default the owner of --repository)")
	fs.StringVar(&args.G2Owner, "g2-owner", "aquaproj", "the owner of the aqua-registry-g2 repository")
	fs.StringVar(&args.G2Repo, "g2-repo", "aqua-registry-g2", "the aqua-registry-g2 repository")
	fs.StringVar(&args.BaseBranch, "base-branch", "main", "the branch aqua-registry-g2's own configuration is read from")
}

func action(ctx context.Context, logger *slogutil.Logger, args *Args) error {
	if err := logger.SetLevel(args.LogLevel); err != nil {
		return fmt.Errorf("set log level: %w", err)
	}
	ts, err := token.API(logger.Logger)
	if err != nil {
		return err //nolint:wrapcheck // the error already says what failed
	}
	if ts == nil {
		return errTokenRequired
	}
	httpClient := oauth2.NewClient(ctx, ts)
	gh, err := gogithub.NewClient(gogithub.WithHTTPClient(httpClient))
	if err != nil {
		return fmt.Errorf("create a GitHub client: %w", err)
	}

	if args.Target == "" {
		return loop(ctx, logger, gh, httpClient, args)
	}
	// One package and version is generated without touching the repository: it is
	// the form used while working on a package, and a pull request for a single
	// version is what the loop makes anyway.
	if !args.SkipPR {
		return errSkipPRRequired
	}
	return single(ctx, logger, gh, httpClient, args)
}

// single generates registry.json for one package version.
func single(ctx context.Context, logger *slogutil.Logger, gh *gogithub.Client, httpClient *http.Client, args *Args) error {
	pkgName, version, found := strings.Cut(args.Target, "@")
	if !found {
		return errVersionRequired
	}

	base, err := baseDefinition(ctx, logger, gh, args.RegistryRef, pkgName)
	if err != nil {
		return err
	}

	cfg, err := definition(ctx, logger, gh, httpClient, args, pkgName, base)
	if err != nil {
		return err
	}

	// The signing material is read without the token, as a run reads it.
	generated, err := generate.New(gh.Repositories, httpclient.New(logger.Logger)).Generate(ctx, logger.Logger, &generate.Input{
		PkgName: pkgName,
		Version: version,
		Base:    base,
		Config:  cfg,
	})
	if err != nil {
		return fmt.Errorf("generate registry.json: %w", err)
	}
	reg := generated.Registry
	for _, l := range generated.Left {
		logger.Warn("the file leaves the environment out", "environment", l.Environment(), "reason", l.Reason)
	}

	// Assets without a digest are hashed whether or not --verify is set: a
	// registry.json missing a checksum would defeat the lock file.
	v, err := verifier(ctx, logger, args)
	if err != nil {
		return err
	}
	if err := complete(ctx, logger.Logger, v, pkgName, version, generated, args.Verify); err != nil {
		return err
	}
	return write(args.Output, reg)
}

// complete fills in the generated file and checks it against the release's signed checksum
// files, saying what a pull request would have to be left for review over.
func complete(ctx context.Context, logger *slog.Logger, v *verify.Verifier, pkgName, version string, generated *generate.Generated, extract bool) error {
	reg := generated.Registry
	needsReview, unresolved, err := v.Fill(ctx, logger, pkgName, version, reg, extract)
	if err != nil {
		return fmt.Errorf("complete registry.json: %w", err)
	}
	if extract {
		if err := v.CheckChecksumFiles(ctx, logger, pkgName, version, reg, generated.ChecksumFiles); err != nil {
			return err //nolint:wrapcheck // it names the checksum file and why
		}
	}
	for _, env := range unresolved {
		logger.Warn("the archive holds no file of the name the definition gives", "environment", env)
	}
	if needsReview {
		// The caller creating a pull request has to keep it out of auto-merge.
		logger.Warn("registry.json needs review: files couldn't be found or the archive couldn't be checked")
	}
	return nil
}

// definition returns the definition to generate from, which is the same one the
// registry would use: the registry's own when it has one, and aqua-registry's
// converted when it doesn't.
//
// Generating without it produces something the registry wouldn't. The filters are
// what decide which assets are considered at all -- all_assets_filter is how a
// release's rocm or jetpack build is kept from being taken for the ordinary one --
// and they live in the definition rather than in the release.
func definition(ctx context.Context, logger *slogutil.Logger, gh *gogithub.Client, httpClient *http.Client, args *Args, pkgName string, base *aquaregistry.PackageInfo) (*aquag2.Config, error) {
	g2Client := g2.New(gh, nil, args.G2Owner, args.G2Repo, args.Version)
	if _, _, err := identities.Read(ctx, logger.Logger, g2Client, httpClient, args.G2Owner, args.G2Repo); err != nil {
		return nil, err //nolint:wrapcheck
	}
	cfg, err := g2Client.Config(ctx, pkgName)
	if err != nil {
		return nil, fmt.Errorf("get the package definition: %w", err)
	}
	if cfg != nil && !g2.IsClaim(cfg) {
		return cfg, nil
	}
	if base == nil {
		// aqua-registry doesn't have the package either, so there is nothing to
		// generate from but the release.
		return nil, nil //nolint:nilnil
	}
	scaffold, err := registry.FetchScaffold(ctx, gh, args.RegistryRef, pkgName)
	if err != nil {
		return nil, fmt.Errorf("get the aqua gr configuration: %w", err)
	}
	converted, unconverted := migrate.Config(pkgName, base, scaffold)
	for _, constraint := range unconverted {
		logger.Warn("a version_constraint couldn't be turned into a boundary",
			"package", pkgName, "version_constraint", constraint)
	}
	return converted, nil
}

// baseDefinition returns aqua-registry's definition of the package.
// It supplies what a release can't express: files, libc variants, and the signing
// configuration. A package aqua-registry doesn't have yet is generated from the
// release alone.
func baseDefinition(ctx context.Context, logger *slogutil.Logger, gh *gogithub.Client, ref, pkgName string) (*aquaregistry.PackageInfo, error) {
	pkgInfos, err := registry.FetchAqua(ctx, gh, ref)
	if err != nil {
		return nil, fmt.Errorf("get the aqua-registry definitions: %w", err)
	}
	base, ok := pkgInfos[pkgName]
	if !ok {
		logger.Warn("aqua-registry has no definition of the package", "package", pkgName)
	}
	return base, nil
}

// write writes registry.json to path, or to standard output when path is empty.
func write(path string, reg *generate.Registry) error {
	out := os.Stdout
	if path != "" {
		f, err := os.Create(path)
		if err != nil {
			return fmt.Errorf("create the output file: %w", err)
		}
		defer f.Close()
		out = f
	}
	if err := json.NewEncoder(out).Encode(reg); err != nil {
		return fmt.Errorf("write registry.json: %w", err)
	}
	return nil
}
