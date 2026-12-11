package sign

import (
	"testing"

	aquaregistry "github.com/aquaproj/aqua/v2/pkg/config/registry"
	"github.com/aquaproj/ar2/pkg/generate"
)

func TestAttestedIn(t *testing.T) {
	t.Parallel()
	asset := func() *generate.Asset {
		a := &generate.Asset{}
		a.RepoOwner = "github"
		a.RepoName = "gh-actions-lock"
		return a
	}
	tests := []struct {
		name string
		gaa  *aquaregistry.GitHubArtifactAttestations
		want string
	}{
		{name: "no entry", gaa: nil, want: "github/gh-actions-lock"},
		{name: "entry without a repository", gaa: &aquaregistry.GitHubArtifactAttestations{}, want: "github/gh-actions-lock"},
		{name: "entry naming the former repository", gaa: &aquaregistry.GitHubArtifactAttestations{Repository: "github/gh-actions-pin"}, want: "github/gh-actions-pin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := attestedIn(asset(), tt.gaa); got != tt.want {
				t.Errorf("attestedIn() = %q, want %q", got, tt.want)
			}
		})
	}
}
