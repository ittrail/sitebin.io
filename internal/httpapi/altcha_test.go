package httpapi

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/web"
)

// The widget takes its language from the page: <html lang="de"> is German,
// an unknown language English, and a site's own strings win for their own
// language. The served script runs in Node on stand-ins for a page.
func TestCaptchaSpeaksThePagesLanguage(t *testing.T) {
	e, _ := formsEnv(t, nil)
	e.api.webFS = web.Assets
	site, _ := activeForm(t, e, store.Form{})
	w := get(t, e, viewHost(site), "/_sitebin/altcha.js", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Ich bin kein Roboter") {
		t.Fatalf("altcha.js = %d, without the German strings", w.Code)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is not installed; the script's behaviour is not checked")
	}
	script := filepath.Join(t.TempDir(), "altcha.mjs")
	if err := os.WriteFile(script, w.Body.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, filepath.Join("testdata", "altcha-language.mjs"), script).CombinedOutput()
	if err != nil || !bytes.HasSuffix(bytes.TrimSpace(out), []byte("ok")) {
		t.Fatalf("%v\n%s", err, out)
	}
}
