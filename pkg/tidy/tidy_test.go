package tidy_test

import (
	"os"
	"path/filepath"
	"testing"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	"github.com/aquaproj/ar2/pkg/tidy"
	"github.com/goccy/go-yaml"
	"github.com/google/go-cmp/cmp"
)

// definitionCase is one definition on disk, and what tidying it should make of it.
//
// The fixtures are files rather than strings in the table, so that what a definition looks
// like is what the test reads: a definition is a file on a package branch, and a fixture
// shortened to fit in a function stops being one.
type definitionCase struct {
	name          string
	fixture       string
	spellings     []string
	checksums     int
	signingKept   int
	unread        int
	overrides     int
	variantAssets int
}

func definitionCases() []definitionCase {
	return append(fieldCases(), checksumCases()...)
}

// checksumCases are the definitions whose checksum settings a version reads, some of them.
func checksumCases() []definitionCase {
	return []definitionCase{
		{
			// Generating a version reads whether to check the checksum file's signature,
			// how far to trust it and who signs it, which a person decided, so that stays
			// with the comment saying why. Where the file is and where the key is go, as
			// does what an override of one environment says, which no version reads.
			name:        "the checksum file's signing settings stay",
			fixture:     "signing",
			checksums:   4,
			signingKept: 2,
		},
		{
			// A version_override's checksum settings replace the definition's whole, so
			// one saying only where the file is was what kept its versions checking the
			// signature in the transparency log. It goes on saying that, and only that.
			name:        "an override shielding its versions from the definition's settings keeps shielding them",
			fixture:     "signing-shield",
			checksums:   2,
			signingKept: 2,
		},
		{
			// Its later versions are released, and are generated from the release like
			// any other: those inherit the definition's settings.
			name:        "a package of another type with released versions keeps its signing settings",
			fixture:     "signing-mixed",
			checksums:   2,
			signingKept: 1,
		},
		{
			// Settings written on one line are cut down on one line, since a block
			// inside a mapping written on one line isn't YAML. An empty checksum is
			// none at all, which an override inherits through like no key.
			name:        "checksum settings written on one line, or empty",
			fixture:     "signing-flow",
			checksums:   4,
			signingKept: 3,
		},
		{
			// No version is a release, so nothing ever reads a checksum file for it.
			name:    "a package none of whose versions is a release keeps no checksum settings",
			fixture: "signing-unread",
			unread:  1,
		},
	}
}

// fieldCases are the definitions whose fields other than the checksum settings go.
func fieldCases() []definitionCase {
	return []definitionCase{
		{
			name:      "a block of nothing but known spellings goes altogether",
			fixture:   "known",
			spellings: []string{"amd64: x86_64", "darwin: apple-darwin"},
		},
		{
			name:      "what the parser can't guess stays, and the rest goes",
			fixture:   "partial",
			spellings: []string{"amd64: x86_64"},
		},
		{
			// The override said nothing but which environment it was for once its
			// replacements went, so it went too.
			name:      "every block is reached, wherever the definition puts one",
			fixture:   "nested",
			spellings: []string{"arm64: aarch64", "windows: pc-windows-msvc"},
			overrides: 1,
		},
		{
			// aqua-registry verifies an asset against the checksum file. A generated
			// entry carries the digest of the asset, and has nowhere to say that the
			// file exists, so the definition was saying it to nobody.
			name:      "the checksum file goes, wherever the definition says it",
			fixture:   "checksum",
			checksums: 2,
		},
		{
			// What taking the last field out of an override leaves behind: it matches the
			// environment and then applies nothing to it.
			name:      "an override left saying only which environment it is for goes",
			fixture:   "empty-override",
			unread:    1,
			overrides: 1,
		},
		{
			// One naming a variant's asset whose name doesn't say its libc is the only thing
			// saying which build it is, and one with a later sibling the same environment
			// could match is the first match rather than nothing at all.
			name:    "the overrides that are doing something stay",
			fixture: "kept-override",
		},
		{
			// The musl build's name says musl, which is what the generator reads it by. Its
			// override, and the glibc one naming nothing but the variant, then say only
			// which build of linux they are for.
			name:          "a variant's asset whose name says its libc goes",
			fixture:       "variant-asset",
			overrides:     2,
			variantAssets: 1,
		},
	}
}

func TestDefinition(t *testing.T) {
	t.Parallel()
	for _, tt := range definitionCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := fixture(t, tt.fixture+".in.yaml")
			want := fixture(t, tt.fixture+".want.yaml")
			got, removed, err := tidy.Definition(in)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("the definition is wrong (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.spellings, removed.Spellings); diff != "" {
				t.Errorf("the spellings that went are wrong (-want +got):\n%s", diff)
			}
			if removed.Checksums != tt.checksums {
				t.Errorf("%d checksum blocks went, want %d", removed.Checksums, tt.checksums)
			}
			if removed.SigningKept != tt.signingKept {
				t.Errorf("%d checksum blocks were cut down, want %d", removed.SigningKept, tt.signingKept)
			}
			if removed.UnreadChecksums != tt.unread {
				t.Errorf("%d checksum blocks nothing reads went, want %d", removed.UnreadChecksums, tt.unread)
			}
			if removed.Overrides != tt.overrides {
				t.Errorf("%d overrides went, want %d", removed.Overrides, tt.overrides)
			}
			if removed.VariantAssets != tt.variantAssets {
				t.Errorf("%d variants' assets went, want %d", removed.VariantAssets, tt.variantAssets)
			}
		})
	}
}

// fixture reads one of the definitions beside the test.
func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A spelling the parser can't read is the only thing that makes such an asset belong to a
// platform, so nothing is taken out of a definition that says only those.
func TestDefinition_keepsWhatItCantGuess(t *testing.T) {
	t.Parallel()
	in := "type: github_release\nreplacements:\n  linux: ubuntu\n"
	got, removed, err := tidy.Definition(in)
	if err != nil {
		t.Fatal(err)
	}
	if got != in {
		t.Errorf("the definition changed:\n%s", got)
	}
	if removed.Any() {
		t.Errorf("took out %v", removed)
	}
}

// The file is edited rather than rewritten, because the comment saying why a filter is
// there is the most valuable line in a definition and tidying up mustn't eat it.
func TestReplacements_keepsComments(t *testing.T) {
	t.Parallel()
	in := `type: github_release
# The release carries the desktop application as well.
all_assets_filter: Asset matches "^goose-"
replacements:
  amd64: x86_64
files:
  - name: goose
`
	want := `type: github_release
# The release carries the desktop application as well.
all_assets_filter: Asset matches "^goose-"
files:
  - name: goose
`
	got, removed, err := tidy.Definition(in)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("the definition is wrong (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"amd64: x86_64"}, removed.Spellings); diff != "" {
		t.Errorf("what went is wrong (-want +got):\n%s", diff)
	}
}

// A package the registry downloads by a URL puts the platform into that URL through the
// replacements. Nothing else in the definition says what it should be, and the asset names
// the spellings are otherwise read off don't exist, so they stay.
//
// microsoft/vscode/code is the one this was found on: its replacements were taken out, and
// the URL then asked update.code.visualstudio.com for cli-darwin-amd64, which is a 404
// where cli-darwin-x64 is the download.
func TestDefinition_keepsTheSpellingsAUrlNeeds(t *testing.T) {
	t.Parallel()
	in := "type: http\nurl: https://example.com/{{.OS}}-{{.Arch}}\nreplacements:\n  amd64: x64\n"
	got, removed, err := tidy.Definition(in)
	if err != nil {
		t.Fatal(err)
	}
	if got != in {
		t.Errorf("the definition changed:\n%s", got)
	}
	if len(removed.Spellings) != 0 {
		t.Errorf("the spellings that went are %v", removed.Spellings)
	}
}

// A version_override can name another type, and the replacements that era needs are the
// ones in it. So a definition that is a release now and wasn't before keeps them.
func TestDefinition_keepsThemWhenAnEraIsntARelease(t *testing.T) {
	t.Parallel()
	in := `type: github_release
version_overrides:
  - version_constraint: semver("< 1.0.0")
    type: http
    url: https://example.com/{{.OS}}-{{.Arch}}
    replacements:
      amd64: x64
`
	got, _, err := tidy.Definition(in)
	if err != nil {
		t.Fatal(err)
	}
	if got != in {
		t.Errorf("the definition changed:\n%s", got)
	}
}

// A definition that says no type at all says nothing about where the spellings come from,
// so they stay.
func TestDefinition_keepsThemWithoutAType(t *testing.T) {
	t.Parallel()
	in := "repo_owner: astral-sh\nrepo_name: uv\nreplacements:\n  amd64: x86_64\n"
	got, _, err := tidy.Definition(in)
	if err != nil {
		t.Fatal(err)
	}
	if got != in {
		t.Errorf("the definition changed:\n%s", got)
	}
}

// A definition served as a template is installed as written, so nothing in it is redundant.
func TestDefinition_template(t *testing.T) {
	t.Parallel()
	in := `type: github_release
repo_owner: example
repo_name: cli
asset: cli_{{.OS}}_{{.Arch}}.tar.gz
replacements:
  amd64: x86_64
checksum:
  type: github_release
  asset: checksums.txt
  algorithm: sha256
template:
  reason: every asset is too large to verify in time
  skip_test: too large
`
	got, removed, err := tidy.Definition(in)
	if err != nil {
		t.Fatal(err)
	}
	if got != in || removed.Any() {
		t.Errorf("a template's definition changed:\n%s", got)
	}
}

// A tidied definition has nothing left to tidy, so a second run opens no pull request: in
// particular, the checksum settings it cut down are what it would cut them down to.
func TestDefinition_twice(t *testing.T) {
	t.Parallel()
	for _, tt := range definitionCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			want := fixture(t, tt.fixture+".want.yaml")
			got, removed, err := tidy.Definition(want)
			if err != nil {
				t.Fatal(err)
			}
			if removed.Any() {
				t.Errorf("a second run took something out: %+v", removed)
			}
			if got != want {
				t.Errorf("a second run changed the definition (-want +got):\n%s", cmp.Diff(want, got))
			}
		})
	}
}

// The checksum settings a version_override is left with are read as what they say: the
// signature is checked, for the checksum file rather than for the asset. A node put in at
// the wrong column would parse as well, as the override's own cosign.
func TestDefinition_shieldReadsBack(t *testing.T) {
	t.Parallel()
	got, _, err := tidy.Definition(fixture(t, "signing-shield.in.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var def aquaregistry.PackageInfo
	if err := yaml.Unmarshal([]byte(got), &def); err != nil {
		t.Fatal(err)
	}
	vo := def.VersionOverrides[1]
	if vo.Cosign != nil {
		t.Errorf("the override signs its asset: %+v", vo.Cosign)
	}
	if vo.Checksum == nil || vo.Checksum.Cosign == nil || vo.Checksum.Cosign.Enabled == nil || !*vo.Checksum.Cosign.Enabled {
		t.Errorf("the override's checksum settings don't say the signature is checked: %+v", vo.Checksum)
	}
	if vo.Format != "tar.gz" {
		t.Errorf("the override's format is %q", vo.Format)
	}
}
