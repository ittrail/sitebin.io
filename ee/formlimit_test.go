//go:build ee

package ee

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

// Every account form is bounded before it is parsed: a body larger than any
// real form is not read to its end, signed in or not.
func TestAccountFormsAreBounded(t *testing.T) {
	p, _, mux := setupAccounts(t)
	acc, err := p.local.Signup("a@example.com", "password123", "")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for pat := range p.PublicRoutes() {
		path, ok := strings.CutPrefix(pat, "POST ")
		if !ok || p.boundsItsBody(pat) {
			continue
		}
		checked++
		path = strings.NewReplacer("{id}", "abcdefghijklmnopqrstuvwxyz", "{ref}", "x", "{gid}", "x", "{zone}", "example.com", "{name}", "x").Replace(path)
		for _, signedIn := range []bool{false, true} {
			body := &countingReader{left: 4 << 20}
			r := httptest.NewRequest("POST", path, io.MultiReader(
				strings.NewReader("--b\r\nContent-Disposition: form-data; name=\"f\"; filename=\"f\"\r\n\r\n"), body))
			r.Header.Set("Content-Type", "multipart/form-data; boundary=b")
			if signedIn {
				r.AddCookie(p.sessions.Cookie(acc.ID, acc.TokenVersion))
			}
			if w := serve(mux, r); w.Code >= 500 {
				t.Errorf("%s (signed in %v) = %d", pat, signedIn, w.Code)
			}
			if body.read > 2*accountFormLimit {
				t.Errorf("%s (signed in %v) read %d bytes of a form", pat, signedIn, body.read)
			}
		}
	}
	if checked < 20 {
		t.Fatalf("only %d forms checked", checked)
	}
}

// countingReader yields left zero bytes and counts what was taken.
type countingReader struct{ left, read int }

func (c *countingReader) Read(b []byte) (int, error) {
	if c.left == 0 {
		return 0, io.EOF
	}
	n := min(len(b), c.left)
	clear(b[:n])
	c.left -= n
	c.read += n
	return n, nil
}
