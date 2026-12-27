//go:build ee

package dbreplica

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// A replica's server learns its password from its init file, and that only at a
// start. After a new secret of the instance it still has the one before, which
// nobody can compute any more, and it may be a while until it can be started
// again: a start throws away what it received and has not applied yet. A node
// that becomes the writer meanwhile has to sign in to that server all the same.
// So a password that is replaced is kept beside the init file until the server
// has answered with the new one.

const (
	// AccountFolder lies beside the copies of a database and has the init file of
	// their containers, named as in InitFile, and replacedName.
	AccountFolder = "account"
	// replacedName has the replaced passwords, the last one first, one per line.
	replacedName = "replaced"
	// replacedMost bounds them: that many new secrets without one answer of the
	// server in between.
	replacedMost = 4
)

var (
	passwordRe = regexp.MustCompile(`^Sb1-[A-Za-z0-9_-]{28}$`)
	accountRe  = regexp.MustCompile(` BY '(Sb1-[A-Za-z0-9_-]{28})'`)
)

// PasswordOf is the password that an init file sets, or "".
func PasswordOf(initFile []byte) string {
	if m := accountRe.FindSubmatch(initFile); m != nil {
		return string(m[1])
	}
	return ""
}

func accountPath(site, folder, name string) string {
	return path.Join(Dir, site, folder, AccountFolder, name)
}

// KeepPassword keeps a password that a new one is about to take the place of.
func KeepPassword(dataDir, site, folder, was string) error {
	if !passwordRe.MatchString(was) {
		return errors.New("dbreplica: this is no password of a replica's account")
	}
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	list, err := replaced(root, site, folder)
	if err != nil {
		return err
	}
	list = append([]string{was}, slices.DeleteFunc(list, func(p string) bool { return p == was })...)
	mode := os.FileMode(0o400)
	if runtime.GOOS == "windows" {
		mode = 0o600 // there a file that is read-only cannot be replaced
	}
	_, err = writeDurableAs(root, accountPath(site, folder, replacedName), []byte(strings.Join(list[:min(len(list), replacedMost)], "\n")+"\n"), mode)
	return err
}

// EarlierPasswords are the passwords besides today's that the server of a
// replica may still have, the last one first. With an error they are what could
// be read.
func EarlierPasswords(dataDir, site, folder, today string) ([]string, error) {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	b, _, err := readFile(root, accountPath(site, folder, path.Base(InitFile)))
	list, lerr := replaced(root, site, folder)
	list = append([]string{PasswordOf(b)}, list...)
	var out []string
	for _, p := range list {
		if p != "" && p != today && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, errors.Join(err, lerr)
}

// DropPasswords forgets the replaced ones. After a power loss they may be there
// again, which does no harm.
func DropPasswords(dataDir, site, folder string) error {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	return dropPasswords(root, site, folder)
}

func dropPasswords(root *os.Root, site, folder string) error {
	if err := root.Remove(accountPath(site, folder, replacedName)); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func replaced(root *os.Root, site, folder string) ([]string, error) {
	b, _, err := readFile(root, accountPath(site, folder, replacedName))
	var out []string
	for line := range strings.Lines(string(b)) {
		if p := strings.TrimSpace(line); passwordRe.MatchString(p) {
			out = append(out, p)
		}
	}
	return out, err
}
