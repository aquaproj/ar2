package tidy_test

import (
	"strings"
	"testing"

	"github.com/aquaproj/ar2/pkg/tidy"
)

// A signer flag with no value after it says nothing, and goes, as the generator reads it.
func TestDefinition_signerFlagWithoutValue(t *testing.T) {
	t.Parallel()
	in := "type: github_release\nrepo_owner: a\nrepo_name: b\nchecksum:\n  cosign:\n    opts:\n      - --insecure-ignore-sct\n      - --certificate-identity\n"
	got, _, err := tidy.Definition(in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "--certificate-identity") || !strings.Contains(got, "--insecure-ignore-sct") {
		t.Errorf("the definition is:\n%s", got)
	}
}
