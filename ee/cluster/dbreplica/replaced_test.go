//go:build ee

package dbreplica

import (
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// putAccount writes a replica's init file with this password, as the replica
// manager does.
func putAccount(t *testing.T, dir, text string) {
	t.Helper()
	p := filepath.Join(dir, Dir, siteA, "db", AccountFolder)
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, path.Base(InitFile)), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A replica's server knows the password of its last start. After a new secret of
// the instance that is one that nobody can compute any more.
func TestReplacedPasswordsAreKeptUntilTheyAreDropped(t *testing.T) {
	dir := newNode(t)
	var pw []string
	for _, secret := range []string{"one", "two", "three", "four", "five", "six"} {
		pw = append(pw, Password([]byte(secret), siteA, "db"))
	}
	is := func(when, today string, want ...string) {
		t.Helper()
		if got, err := EarlierPasswords(dir, siteA, "db", today); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %d passwords, %v; want %d", when, len(got), err, len(want))
		}
	}
	keep := func(was string) {
		t.Helper()
		if err := KeepPassword(dir, siteA, "db", was); err != nil {
			t.Fatal(err)
		}
	}
	is("without a file", pw[0])
	putAccount(t, dir, AccountSQL(pw[0]))
	is("one secret", pw[0])
	is("a new secret, and nobody has written the init file again", pw[1], pw[0])
	keep(pw[0])
	putAccount(t, dir, AccountSQL(pw[1]))
	is("the init file is replaced", pw[1], pw[0])
	keep(pw[0])
	is("a second time", pw[1], pw[0])
	keep(pw[1])
	putAccount(t, dir, AccountSQL(pw[2])[:60]) // cut by a crash
	is("another secret, before the server was asked", pw[2], pw[1], pw[0])

	file := filepath.Join(dir, Dir, siteA, "db", AccountFolder, replacedName)
	if fi, err := os.Stat(file); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o400 {
		t.Errorf("the file with them: %v, %v", fi, err)
	}
	for _, p := range pw[2:] {
		keep(p)
	}
	is("more than anybody needs", "", pw[5], pw[4], pw[3], pw[2])
	for range 2 {
		if err := DropPasswords(dir, siteA, "db"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(file); !os.IsNotExist(err) {
			t.Errorf("the file is there: %v", err)
		}
	}
	for what, text := range map[string]string{"a customer's password": "secret", "none": ""} {
		if err := KeepPassword(dir, siteA, "db", text); err == nil || text != "" && strings.Contains(err.Error(), text) {
			t.Errorf("%s was kept: %v", what, err)
		}
	}

	// They go with the record, as nobody asks the server after that.
	if _, err := Save(dir, siteA, Record{Folder: "db", Service: "db", State: None, Reason: ReasonNoCopy}); err != nil {
		t.Fatal(err)
	}
	keep(pw[0])
	if err := RemoveRecord(dir, siteA, "db"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Errorf("the file outlives the record: %v", err)
	}
}

// The folder of the account is Sitebin's own, and no copy that nobody knows.
func TestTheAccountsFolderIsNoUnknownCopy(t *testing.T) {
	dir := newNode(t)
	putAccount(t, dir, AccountSQL(Password([]byte("one"), siteA, "db")))
	if err := os.Mkdir(filepath.Join(dir, Dir, siteA, "db", "mine"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := ListUnknown(dir, siteA); err != nil || !slices.Equal(got, []string{"db/mine"}) {
		t.Errorf("ListUnknown = %q, %v", got, err)
	}
}
