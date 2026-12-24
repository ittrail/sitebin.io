package fsx

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Kinds counts what went wrong and names no file, whoever's text it is in.
func TestKindsNamesNoFile(t *testing.T) {
	const name = "Example case/letter.pdf"
	denied := func(op string) error { return &fs.PathError{Op: op, Path: name, Err: syscall.EACCES} }
	for want, err := range map[string]error{
		"": nil,
		"unlinkat: " + syscall.EACCES.Error() + " (2), openat: " + syscall.EACCES.Error(): errors.Join(
			denied("unlinkat"), fmt.Errorf("remove %s: %w", name, denied("openat")), denied("unlinkat")),
		"rename: " + syscall.ENOSPC.Error():   &os.LinkError{Op: "rename", Old: name, New: name, Err: syscall.ENOSPC},
		ErrTooDeep.Error():                    fmt.Errorf("%w: %s", ErrTooDeep, name),
		"remove: " + fs.ErrPermission.Error(): &fs.PathError{Op: "remove", Path: name, Err: fs.ErrPermission},
		"another error":                       errors.New(name),
		"open: another error, another error": fmt.Errorf("%s: %w, %w", name,
			&fs.PathError{Op: "open", Path: name, Err: errors.New(name)}, errors.New(name)),
	} {
		got := Kinds(err)
		if strings.Contains(got, "xample") || strings.Contains(got, "letter") {
			t.Errorf("Kinds(%v) = %q names the file", err, got)
		}
		if got != want {
			t.Errorf("Kinds(%v) = %q, want %q", err, got, want)
		}
	}
	fixed := errors.New("a text of the caller's")
	if got := Kinds(fmt.Errorf("%w: %s", fixed, name), fixed); got != fixed.Error() {
		t.Errorf("Kinds of an error the caller knows = %q", got)
	}
	_, err := os.Open(filepath.Join(t.TempDir(), "letter.pdf"))
	if got := Kinds(err); !strings.HasPrefix(got, "open: ") || strings.Contains(got, "letter") {
		t.Errorf("Kinds of what os says = %q", got)
	}
}
