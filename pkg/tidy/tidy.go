// Package tidy takes out of a package definition what a release can be read for.
//
// A definition is written once, by the conversion or by a person, and read by every
// generation after that. What it should say is the part a release can't answer -- which
// assets are the command, which of its files is the executable, who signs it -- because
// everything else is read off the release each time and a definition repeating it is a
// copy that can go out of date without anybody touching it.
//
// The definitions written before that was true still say the rest, so this takes it out.
package tidy

import (
	"fmt"
	"slices"
	"strings"

	"github.com/aquaproj/aqua/v2/pkg/asset"
	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/parser"
	"go.yaml.in/yaml/v4"
)

const (
	// replacementsKey is the field that says how a release writes a platform.
	replacementsKey = "replacements"
	// checksumKey is the field that says where the checksum file is and how it is signed.
	checksumKey = "checksum"
	// overridesKey is the field that says what an environment does differently.
	overridesKey = "overrides"
	// typeKey is the field that says where a package comes from.
	typeKey = "type"
	// typeGitHubRelease is the type whose assets are what the spellings are read off.
	typeGitHubRelease = "github_release"
)

// selectorKeys are what an override says about which environment it is for.
var selectorKeys = map[string]struct{}{ //nolint:gochecknoglobals
	"goos":   {},
	"goarch": {},
	"envs":   {},
}

// variantsKey is the field that says which build of an environment an override is for.
//
// For a package released on GitHub it is a selector too: a glibc and a musl build are told
// apart by their names, and the entry for each is generated from the name whatever the
// definition says. An override naming nothing but the variant, as claude-code's linux/glibc
// one does, says nothing. For a package downloaded by a URL it is what makes the variant's
// entry generated at all.
const variantsKey = "variants"

// variantAssetKeys are the fields of a variant's override that say which asset it is.
var variantAssetKeys = []string{"asset", "url", "format"} //nolint:gochecknoglobals

// Removed is what a tidying took out of a definition.
type Removed struct {
	// Spellings are the replacements that went, as "<platform>: <spelling>".
	Spellings []string
	// Checksums is how many checksum blocks went or were cut down to their signing
	// settings, in a definition some version of which is a GitHub release.
	Checksums int
	// SigningKept is how many of Checksums were cut down rather than taken out: to the
	// signing settings, or to the one saying the signature is checked.
	SigningKept int
	// UnreadChecksums is how many checksum blocks went from a definition none of whose
	// versions is a GitHub release.
	UnreadChecksums int
	// Overrides is how many overrides went for saying nothing.
	Overrides int
	// VariantAssets is how many variants' assets went for saying their libc in the name.
	VariantAssets int
}

// Any reports whether anything went.
func (r *Removed) Any() bool {
	return len(r.Spellings) > 0 || r.Checksums > 0 || r.UnreadChecksums > 0 || r.Overrides > 0 || r.VariantAssets > 0
}

// Definition takes out of a definition what it doesn't have to say: the spellings the
// parser works out for itself, the checksum settings nothing reads, and an override left
// saying nothing but which environment it is for. It says what went.
//
// The file is edited as a syntax tree rather than read into a definition and written back
// out. A package's definition is a file a maintainer edits: the comment saying
// why a filter is there is the most valuable line in it, and re-rendering would drop it
// while claiming to have tidied up.
//
// Every replacements block is reached, wherever it is: the definition's own, each
// version_override's, and each override's within them. A block left with nothing goes
// altogether rather than staying as an empty map.
//
// A definition served as a template is left as it is. aqua reads it as written, with no
// release to work the spellings out from and no generator to find the checksum file, so
// what looks redundant elsewhere is what installs it.
func Definition(content string) (string, *Removed, error) {
	file, err := parser.ParseBytes([]byte(content), parser.ParseComments)
	if err != nil {
		return "", nil, fmt.Errorf("parse a package definition as YAML: %w", err)
	}
	removed := &Removed{}
	if servedAsTemplate(content) {
		return content, removed, nil
	}
	if len(file.Docs) == 0 {
		return content, removed, nil
	}
	// The checksum settings a version reads are tidied first, each as a whole by what is
	// read of it, and what is inside any checksum settings is left out of the rest: the
	// spellings a checksum file's name is built with aren't the package's, nor is a
	// pattern's checksum field a block of its own.
	//
	// Whether the spellings go is decided on the file as it was, as it always has been.
	github := releasedOnGitHub(mappings(file.Docs[0].Body))
	read, tidied, err := tidyChecksums(file.Docs[0].Body, removed)
	if err != nil {
		return "", nil, err
	}
	nodes := withoutChecksumSettings(file.Docs[0].Body)
	for _, mapping := range nodes {
		tidyFields(mapping, github, read, tidied, removed)
	}
	// After the fields rather than with them, because an override saying nothing is what
	// taking the last field out of one leaves behind.
	for _, mapping := range nodes {
		removed.Overrides += dropEmptyOverrides(mapping, github)
	}
	if !removed.Any() {
		return content, removed, nil
	}
	// Exactly one newline at the end, whether or not the rendering kept the one the
	// file had.
	out := strings.TrimSuffix(file.String(), "\n") + "\n"
	// The pull request merges itself, so a definition the edit left unreadable fails
	// here rather than on the default branch.
	var check any
	if err := yaml.Unmarshal([]byte(out), &check); err != nil {
		return "", nil, fmt.Errorf("the tidied definition isn't YAML: %w", err)
	}
	return out, removed, nil
}

// releasedOnGitHub reports whether every type the definition names is a GitHub release.
//
// Every type, because a version_override can name another one: a package that was
// published somewhere else before it had releases says so there, and the replacements that
// era needs are the ones in it.
func releasedOnGitHub(nodes []*ast.MappingNode) bool {
	found := false
	for _, mapping := range nodes {
		value := mappingValue(mapping, typeKey)
		if value == nil {
			continue
		}
		scalar, ok := value.Value.(ast.ScalarNode)
		if !ok {
			return false
		}
		if fmt.Sprint(scalar.GetValue()) != typeGitHubRelease {
			return false
		}
		found = true
	}
	return found
}

// tidyFields takes out of one mapping the fields it doesn't have to say, and counts them in
// removed. tidied are the mappings whose checksum settings tidyChecksums has already
// tidied, and read whether a version reads them.
//
// The spellings are read off the asset names, so they are the parser's to work out only
// where there are asset names: a package the registry downloads by a URL puts the platform
// into that URL through the replacements, and nothing else in the definition says what it
// should be. Taking them out of one leaves a URL asking for darwin/amd64 where the release
// publishes darwin/x64.
func tidyFields(mapping *ast.MappingNode, github, read bool, tidied map[*ast.MappingNode]struct{}, removed *Removed) {
	if github {
		removed.Spellings = append(removed.Spellings, trim(mapping)...)
		if dropVariantAsset(mapping) {
			removed.VariantAssets++
		}
	}
	if _, ok := tidied[mapping]; ok {
		return
	}
	if !dropChecksum(mapping) {
		return
	}
	if read {
		removed.Checksums++
	} else {
		removed.UnreadChecksums++
	}
}

// dropChecksum takes the checksum settings out of the mapping, and says whether there were
// any.
//
// It is for the settings nothing reads: those of an override of one environment, which
// generating a version never applies, and every one of a definition no version of which is
// a GitHub release, which is never read for a checksum file. The settings a version reads
// are tidyChecksums'.
func dropChecksum(mapping *ast.MappingNode) bool {
	value := mappingValue(mapping, checksumKey)
	if value == nil {
		return false
	}
	mapping.Values = without(mapping.Values, value)
	return true
}

// dropVariantAsset takes out of a variant's override the asset it names, when the name says
// the libc the build is for, and says whether it did.
//
// The generator reads a release's glibc and musl builds off their names, so
// claude-{{.OS}}-{{.Arch}}-musl.{{.Format}} says nothing the asset list doesn't. An asset
// whose name doesn't say its libc stays: nothing but the override says which build it is.
func dropVariantAsset(mapping *ast.MappingNode) bool {
	if mappingValue(mapping, variantsKey) == nil {
		return false
	}
	value := mappingValue(mapping, "asset")
	if value == nil || asset.LibcOf("linux", scalar(value.Value)) == "" {
		return false
	}
	for _, key := range variantAssetKeys {
		if v := mappingValue(mapping, key); v != nil {
			mapping.Values = without(mapping.Values, v)
		}
	}
	return true
}

// withoutChecksumSettings is every mapping node in the document but those inside checksum
// settings, which tidyChecksums has already tidied as a whole.
func withoutChecksumSettings(node ast.Node) []*ast.MappingNode {
	var out []*ast.MappingNode
	switch t := node.(type) {
	case *ast.MappingNode:
		out = append(out, t)
		for _, value := range t.Values {
			if key, ok := value.Key.(*ast.StringNode); ok && key.Value == checksumKey {
				continue
			}
			out = append(out, withoutChecksumSettings(value.Value)...)
		}
	case *ast.MappingValueNode:
		if key, ok := t.Key.(*ast.StringNode); ok && key.Value == checksumKey {
			return nil
		}
		out = append(out, withoutChecksumSettings(t.Value)...)
	case *ast.SequenceNode:
		for _, value := range t.Values {
			out = append(out, withoutChecksumSettings(value)...)
		}
	}
	return out
}

// mappings is every mapping node in the document, so that a replacements block is found
// wherever a definition puts one.
func mappings(node ast.Node) []*ast.MappingNode {
	var out []*ast.MappingNode
	switch t := node.(type) {
	case *ast.MappingNode:
		out = append(out, t)
		for _, value := range t.Values {
			out = append(out, mappings(value.Value)...)
		}
	case *ast.MappingValueNode:
		out = append(out, mappings(t.Value)...)
	case *ast.SequenceNode:
		for _, value := range t.Values {
			out = append(out, mappings(value)...)
		}
	}
	return out
}

// trim takes the known spellings out of the mapping's replacements, and the replacements
// out of the mapping when nothing is left. It returns what went, as "<platform>: <spelling>".
func trim(mapping *ast.MappingNode) []string {
	value := mappingValue(mapping, replacementsKey)
	if value == nil {
		return nil
	}
	replacements, ok := value.Value.(*ast.MappingNode)
	if !ok {
		// A single replacement parses as one mapping value rather than a mapping, and
		// what it says is the same thing.
		single, ok := value.Value.(*ast.MappingValueNode)
		if !ok {
			return nil
		}
		replacements = &ast.MappingNode{Values: []*ast.MappingValueNode{single}}
	}

	var removed []string
	kept := make([]*ast.MappingValueNode, 0, len(replacements.Values))
	for _, entry := range replacements.Values {
		platform, spelling := pair(entry)
		if platform == "" || !asset.KnowsSpelling(platform, spelling) {
			kept = append(kept, entry)
			continue
		}
		removed = append(removed, platform+": "+spelling)
	}
	if len(removed) == 0 {
		return nil
	}
	if len(kept) == 0 {
		mapping.Values = without(mapping.Values, value)
		return removed
	}
	replacements.Values = kept
	value.Value = replacements
	return removed
}

// dropEmptyOverrides takes out the overrides that say nothing but which environment they
// are for, and returns how many went.
//
// One is what taking a field out of an override leaves behind: "- goos: windows" and
// nothing else, which matches Windows and then applies nothing to it. A reader has to work
// out that it does nothing, which is worse than its not being there.
//
// An override with a later sibling that the same environment could match stays, because
// the first match is the one applied: taking it out would hand that environment to the
// sibling. version_overrides are left alone altogether -- an entry with nothing but its
// constraint says that those versions take the definition as it is, which is what stops an
// older era below it from answering for them.
func dropEmptyOverrides(mapping *ast.MappingNode, variantsSelect bool) int {
	value := mappingValue(mapping, overridesKey)
	if value == nil {
		return 0
	}
	seq, ok := value.Value.(*ast.SequenceNode)
	if !ok {
		return 0
	}
	// From the last, so that what an override is compared with is the siblings that stay.
	removed := 0
	var kept []ast.Node
	for _, entry := range slices.Backward(seq.Values) {
		if saysOnlyWhere(entry, variantsSelect) && !matchedLater(entry, kept) {
			removed++
			continue
		}
		kept = append([]ast.Node{entry}, kept...)
	}
	if removed == 0 {
		return 0
	}
	if len(kept) == 0 {
		mapping.Values = without(mapping.Values, value)
		return removed
	}
	seq.Values = kept
	return removed
}

// saysOnlyWhere reports whether the override says which environment it is for and nothing
// more.
func saysOnlyWhere(node ast.Node, variantsSelect bool) bool {
	values := entries(node)
	if len(values) == 0 {
		return false
	}
	for _, value := range values {
		key, ok := value.Key.(*ast.StringNode)
		if !ok {
			return false
		}
		if key.Value == variantsKey && variantsSelect {
			continue
		}
		if _, ok := selectorKeys[key.Value]; !ok {
			return false
		}
	}
	return true
}

// matchedLater reports whether any of the overrides below this one could be reached by an
// environment it matches.
func matchedLater(node ast.Node, later []ast.Node) bool {
	for _, sibling := range later {
		if overlaps(node, sibling) {
			return true
		}
	}
	return false
}

// overlaps reports whether one environment could match both overrides.
//
// A later override's variants don't stop it: a machine carrying that variant matches the
// earlier override too, since that one asks for none. An envs list is a set of
// environments rather than a pair of fields, and whether two of them are disjoint isn't
// worth working out to save a line a person will read either way, so it counts as
// overlapping.
func overlaps(a, b ast.Node) bool {
	aOS, aArch, aEnvs := where(a)
	bOS, bArch, bEnvs := where(b)
	if aEnvs || bEnvs {
		return true
	}
	return sameOrEither(aOS, bOS) && sameOrEither(aArch, bArch)
}

// where is what the override says about which environment it is for, whatever else it says.
func where(node ast.Node) (string, string, bool) {
	var goos, goarch string
	var envs bool
	for _, value := range entries(node) {
		key, ok := value.Key.(*ast.StringNode)
		if !ok {
			continue
		}
		switch key.Value {
		case "goos":
			goos = scalar(value.Value)
		case "goarch":
			goarch = scalar(value.Value)
		case "envs":
			envs = true
		}
	}
	return goos, goarch, envs
}

// sameOrEither reports whether the two say the same thing, or one of them says nothing and
// so covers what the other says.
func sameOrEither(a, b string) bool {
	return a == "" || b == "" || a == b
}

// scalar is a node's value when it is a string, and nothing when it is anything else --
// which counts as saying nothing, so an override written in a way this can't read is left
// where it is.
func scalar(node ast.Node) string {
	if s, ok := node.(*ast.StringNode); ok {
		return s.Value
	}
	return ""
}

// entries is a mapping's values, for a node that may be a mapping of several keys or of
// one: a sequence entry with a single key parses as one mapping value rather than as a
// mapping.
func entries(node ast.Node) []*ast.MappingValueNode {
	switch t := node.(type) {
	case *ast.MappingNode:
		return t.Values
	case *ast.MappingValueNode:
		return []*ast.MappingValueNode{t}
	}
	return nil
}

// mappingValue is the mapping's entry under the key, or nothing.
func mappingValue(mapping *ast.MappingNode, key string) *ast.MappingValueNode {
	for _, value := range mapping.Values {
		if name, ok := value.Key.(*ast.StringNode); ok && name.Value == key {
			return value
		}
	}
	return nil
}

// pair reads one replacement, and nothing when it isn't two strings.
func pair(entry *ast.MappingValueNode) (string, string) {
	key, ok := entry.Key.(*ast.StringNode)
	if !ok {
		return "", ""
	}
	spelling, ok := entry.Value.(*ast.StringNode)
	if !ok {
		return "", ""
	}
	return strings.ToLower(key.Value), spelling.Value
}

// without is the mapping's values with one of them gone.
func without(values []*ast.MappingValueNode, value *ast.MappingValueNode) []*ast.MappingValueNode {
	out := make([]*ast.MappingValueNode, 0, len(values))
	for _, v := range values {
		if v != value {
			out = append(out, v)
		}
	}
	return out
}

// servedAsTemplate reports whether a definition declares its package served as a template.
func servedAsTemplate(content string) bool {
	var def struct {
		Template any `yaml:"template"`
	}
	if err := yaml.Unmarshal([]byte(content), &def); err != nil {
		return false
	}
	return def.Template != nil
}
