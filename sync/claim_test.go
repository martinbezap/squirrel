package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
)

func TestClaimingALinkThatLeadsNowhereSaysSo(t *testing.T) {
	s := openStoreWithName(t, filepath.Join(t.TempDir(), "index.db"), "hub")
	link := filepath.Join(t.TempDir(), "photos")
	if err := os.Symlink(filepath.Join(t.TempDir(), "unmounted"), link); err != nil {
		t.Fatal(err)
	}

	err := ClaimRestoreFolders(t.Context(), s, []*config.Volume{{Name: "photos", Path: link}}, "nas")

	if err == nil || !strings.Contains(err.Error(), "a link leads nowhere") {
		t.Errorf("claim = %v, want the link named", err)
	}
}
