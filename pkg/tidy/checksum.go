package tidy

import (
	"fmt"
	"reflect"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	"github.com/aquaproj/ar2/pkg/migrate"
	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/parser"
)

const (
	// versionOverridesKey is the field that says what a range of versions does differently.
	versionOverridesKey = "version_overrides"
	// cosignKey is the field of the checksum settings that says how its signature is checked.
	cosignKey = "cosign"
	// enabledKey is the field of those that turns the check off.
	enabledKey = "enabled"
	// optsKey is the field of those that says how far to trust the signature.
	optsKey = "opts"
)

// tidyChecksums cuts the checksum settings of the definition and of its version_overrides
// down to what generating a version reads of them, when generating some version reads them
// at all. It says whether it does, and returns the mappings it tidied, which the rest of
// the tidying leaves alone. What it changed is counted in removed.
//
// The definition's own come first, because whether they keep anything decides what a
// version_override's must keep: see migrate.OverrideChecksumSigning. The rest -- those of
// the overrides of one environment, and all of a definition no version reads them for --
// go whole, as before.
func tidyChecksums(body ast.Node, removed *Removed) (bool, map[*ast.MappingNode]struct{}, error) {
	root, ok := body.(*ast.MappingNode)
	if !ok {
		return false, nil, nil
	}
	overrides := versionOverrides(root)
	if !readsSigning(root, overrides) {
		return false, nil, nil
	}
	tidied := map[*ast.MappingNode]struct{}{root: {}}
	count := func(mapping *ast.MappingNode, changed bool) {
		if !changed {
			return
		}
		removed.Checksums++
		if mappingValue(mapping, checksumKey) != nil {
			removed.SigningKept++
		}
	}
	rootKept, changed, err := keepSigning(root, nil)
	if err != nil {
		return true, nil, err
	}
	count(root, changed)
	for _, mapping := range overrides {
		_, changed, err := keepSigning(mapping, &rootKept)
		if err != nil {
			return true, nil, err
		}
		count(mapping, changed)
		tidied[mapping] = struct{}{}
	}
	return true, tidied, nil
}

// readsSigning reports whether generating some version of the definition reads its checksum
// signing settings: whether the definition, or any of its version_overrides, is a GitHub
// release.
//
// Only a GitHub release is read for a checksum file, and only the definition and its
// version_overrides say which type a version is. The type inside checksum or cosign says
// where those files are, not what the package is, so it isn't looked at: the type of every
// mapping is what decides whether the spellings go, a different question.
func readsSigning(root *ast.MappingNode, overrides []*ast.MappingNode) bool {
	for _, mapping := range append([]*ast.MappingNode{root}, overrides...) {
		if value := mappingValue(mapping, typeKey); value != nil && scalar(value.Value) == typeGitHubRelease {
			return true
		}
	}
	return false
}

// versionOverrides is the definition's version_overrides that are mappings of several keys.
// An entry of one key says nothing but its constraint, and has no checksum settings.
func versionOverrides(root *ast.MappingNode) []*ast.MappingNode {
	value := mappingValue(root, versionOverridesKey)
	if value == nil {
		return nil
	}
	seq, ok := value.Value.(*ast.SequenceNode)
	if !ok {
		return nil
	}
	var out []*ast.MappingNode
	for _, entry := range seq.Values {
		if mapping, ok := entry.(*ast.MappingNode); ok {
			out = append(out, mapping)
		}
	}
	return out
}

// keepSigning takes out of the mapping's checksum settings everything but what generating a
// version reads, and says whether signing settings are left and whether anything changed.
//
// What stays is decided on the settings as read, by the same rule the conversion uses, so
// that the two can't disagree; the file is then cut down to that in place, so that the
// comment saying why a check is off stays beside it. parentKeeps is nil for the definition's
// own settings, and for a version_override whether the definition's own kept some: see
// migrate.OverrideChecksumSigning.
func keepSigning(mapping *ast.MappingNode, parentKeeps *bool) (bool, bool, error) {
	value := mappingValue(mapping, checksumKey)
	if value == nil {
		return false, false, nil
	}
	if _, ok := value.Value.(*ast.NullNode); ok {
		// aqua reads an empty checksum as none at all, which in a version_override
		// inherits the definition's like no key does, so the key says nothing.
		mapping.Values = without(mapping.Values, value)
		return false, true, nil
	}
	got, err := readChecksum(value)
	if err != nil {
		return false, false, err
	}
	want := signingOf(got, parentKeeps)
	if want == nil {
		mapping.Values = without(mapping.Values, value)
		return false, true, nil
	}
	kept := migrate.ChecksumSigning(want) != nil
	if reflect.DeepEqual(got, want) {
		return kept, false, nil
	}
	if kept {
		pruneChecksum(value, want)
	} else if err := replaceWithCheck(value, mapping.IsFlowStyle); err != nil {
		return false, false, err
	}
	// The cutting down works on the file as written, which can say things in more ways
	// than it anticipates. What it left is read back, so that a way it didn't expect
	// fails here rather than in a pull request that merges itself.
	left, err := readChecksum(value)
	if err != nil {
		return false, false, err
	}
	if !reflect.DeepEqual(left, want) {
		return false, false, fmt.Errorf("cut the checksum settings down to %+v, but they say %+v", want, left)
	}
	return kept, true, nil
}

// signingOf is what the checksum settings are cut down to: see keepSigning.
func signingOf(got *aquaregistry.Checksum, parentKeeps *bool) *aquaregistry.Checksum {
	if parentKeeps == nil {
		return migrate.ChecksumSigning(got)
	}
	return migrate.OverrideChecksumSigning(got, *parentKeeps)
}

// readChecksum reads the checksum settings the way aqua does.
func readChecksum(value *ast.MappingValueNode) (*aquaregistry.Checksum, error) {
	got := &aquaregistry.Checksum{}
	if err := yaml.NodeToValue(value.Value, got); err != nil {
		return nil, fmt.Errorf("read the checksum settings at line %d: %w", value.GetToken().Position.Line, err)
	}
	return got, nil
}

// pruneChecksum takes out of the checksum settings every field want doesn't have, and out
// of the options every one it doesn't list.
func pruneChecksum(value *ast.MappingValueNode, want *aquaregistry.Checksum) {
	cosign := keepOnly(value.Value, cosignKey)
	if cosign == nil {
		return
	}
	if want.Cosign.Enabled != nil {
		keepOnly(cosign.Value, enabledKey)
		return
	}
	opts := keepOnly(cosign.Value, optsKey)
	if opts == nil {
		return
	}
	if seq, ok := opts.Value.(*ast.SequenceNode); ok {
		keepSigningFlags(seq)
	}
}

// keepOnly takes every field but one out of a mapping, and returns that one. A mapping of
// one field has nothing else to take out.
func keepOnly(node ast.Node, key string) *ast.MappingValueNode {
	var found *ast.MappingValueNode
	for _, entry := range entries(node) {
		if name, ok := entry.Key.(*ast.StringNode); ok && name.Value == key {
			found = entry
		}
	}
	if mapping, ok := node.(*ast.MappingNode); ok && found != nil {
		mapping.Values = []*ast.MappingValueNode{found}
	}
	return found
}

// keepSigningFlags takes out of a sequence of options every one that isn't a signing flag, or
// the value of a signer flag.
//
// The comment above an option goes with it. goccy keeps the comment above the first one on
// the sequence itself and the others in a list beside the values, which it prints only
// while the two are as long as each other, so the list is cut down along with the values.
func keepSigningFlags(seq *ast.SequenceNode) {
	comments := len(seq.ValueHeadComments) == len(seq.Values)
	entries := len(seq.Entries) == len(seq.Values)
	var values []ast.Node
	var heads []*ast.CommentGroupNode
	var kept []*ast.SequenceEntryNode
	valueOf := false
	for i, value := range seq.Values {
		var keep bool
		keep, valueOf = keptOpt(seq.Values, i, valueOf)
		if !keep {
			if i == 0 {
				seq.Comment = nil
			}
			continue
		}
		values = append(values, value)
		if comments {
			heads = append(heads, seq.ValueHeadComments[i])
		}
		if entries {
			kept = append(kept, seq.Entries[i])
		}
	}
	seq.Values = values
	if comments {
		seq.ValueHeadComments = heads
	}
	if entries {
		seq.Entries = kept
	}
}

// keptOpt says whether the option at i stays, and whether the one after it is its value.
//
// A signer flag is followed by its value, which goes or stays with it. One with no value
// after it says nothing, and goes, as the generator reads it.
func keptOpt(values []ast.Node, i int, valueOf bool) (bool, bool) {
	if valueOf {
		return true, false
	}
	opt := scalar(values[i])
	if migrate.IsChecksumSignerFlag(opt) {
		hasValue := i+1 < len(values)
		return hasValue, hasValue
	}
	return migrate.IsChecksumSigningFlag(opt), false
}

// replaceWithCheck makes the checksum settings say that the signature is checked, and
// nothing else: see migrate.OverrideChecksumSigning.
//
// It is the one place a node is made rather than cut down. Within a mapping written on one
// line, or in place of settings written on one, it is written on one line too: a block there
// isn't YAML. Otherwise goccy prints a node at the columns of its tokens, so the new one is
// moved to where the old one's first field was, or under its key when it had none. A
// mapping's own token is its first colon rather than its first key, so the columns are the
// keys'.
func replaceWithCheck(value *ast.MappingValueNode, flowParent bool) error {
	old, flowValue := value.Value.(*ast.MappingNode)
	flow := flowParent || (flowValue && old.IsFlowStyle)
	text := cosignKey + ":\n  " + enabledKey + ": true\n"
	if flow {
		text = "{" + cosignKey + ": {" + enabledKey + ": true}}\n"
	}
	file, err := parser.ParseBytes([]byte(text), 0)
	if err != nil {
		return fmt.Errorf("parse the checksum settings that check the signature: %w", err)
	}
	node := file.Docs[0].Body
	if !flow {
		column := value.Key.GetToken().Position.Column + indent
		if old := entries(value.Value); len(old) > 0 {
			column = old[0].Key.GetToken().Position.Column
		}
		node.AddColumn(column - entries(node)[0].Key.GetToken().Position.Column)
	}
	value.Value = node
	return nil
}

// indent is how far a mapping's fields are indented under its key, when nothing in the
// file says.
const indent = 2
