package verify

import (
	"fmt"
	"testing"

	"github.com/aquaproj/ar2/pkg/generate"
)

// A release signed by someone other than who signs the package, or whose signer can't be
// read, is in doubt as a whole. A file naming the signer that didn't download is the moment's.
func TestSignerErrors(t *testing.T) {
	t.Parallel()
	foreign := fmt.Errorf("generate: %w", &generate.ForeignSignerError{Reason: "r"})
	if !Tampered(foreign) || Transient(foreign) {
		t.Error("a foreign signer isn't tampering")
	}
	unreadable := fmt.Errorf("x: %w", generate.ErrUnreadableSigner)
	if !Tampered(unreadable) || Transient(unreadable) {
		t.Error("an unreadable signer isn't tampering")
	}
	download := fmt.Errorf("x: %w", &generate.DownloadError{StatusCode: 403, Status: "403 Forbidden"})
	if Tampered(download) || !Transient(download) {
		t.Error("a file that didn't download isn't the moment's")
	}
}
