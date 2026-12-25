package httpapi

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/mcp"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A folder whose permissions are not Sitebin's to set is a refusal, not an
// internal error, and only the operator can help.
func TestAFolderThatCannotBeChangedIsARefusal(t *testing.T) {
	e := newEnv(t, nil)
	err := fmt.Errorf("zip entry %q: %w", "ro/x", fmt.Errorf("%w: ro", store.ErrReadOnly))
	w := httptest.NewRecorder()
	storeError(w, err)
	if b := w.Body.String(); w.Code != 403 || !strings.Contains(b, "cannot be changed: ro. ") || !strings.Contains(b, "operator") {
		t.Errorf("the API answers %d %s", w.Code, b)
	}
	if s := (mcpOps{a: e.api}).mcpError(err).Error(); !strings.Contains(s, "cannot be changed: ro") || !strings.Contains(s, "operator") {
		t.Errorf("an agent reads %q", s)
	}

	// Without the read permission the folder has no name.
	w = httptest.NewRecorder()
	respondErr(w, errorFor(err, actor{writeOnly: true}))
	if got := errorText(t, w); w.Code != 403 || got != msgFolderReadOnly || strings.Contains(got, ": ro") {
		t.Errorf("a write-only caller is told %d %s", w.Code, got)
	}
	var d *mcp.DetailError
	if !errors.As((mcpOps{a: e.api}).mcpError(err), &d) || d.Brief != msgFolderReadOnly {
		t.Errorf("a write-only agent reads %+v", d)
	}
}
