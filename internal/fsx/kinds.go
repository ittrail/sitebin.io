package fsx

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
)

// telling are errors whose text is a fixed one, so that it names no file.
var telling = []error{
	ErrTooDeep, ErrTooMany, ErrNotDir, ErrNotRegular, ErrChanged, fs.ErrPermission, fs.ErrNotExist, fs.ErrExist, fs.ErrClosed, fs.ErrInvalid,
	errors.ErrUnsupported, context.Canceled, context.DeadlineExceeded,
}

// Kinds says what kinds of errors err is made of, and how often each is in it:
// "unlinkat: permission denied (3), openat: file name too long". It names no
// file or folder. It is for the server's log, where the names of a customer's
// files have no place: they would outlive the files. fixed are more errors
// whose own text names none; that of any other is left out.
func Kinds(err error, fixed ...error) string {
	n := map[string]int{}
	var kinds []string
	eachKind(err, "", append(fixed, telling...), func(k string) {
		if n[k]++; n[k] == 1 {
			kinds = append(kinds, k)
		}
	})
	for i, k := range kinds {
		if n[k] > 1 {
			kinds[i] = fmt.Sprintf("%s (%d)", k, n[k])
		}
	}
	return strings.Join(kinds, ", ")
}

// eachKind calls add for each error at the bottom of err, with the operation
// op that met it. The text of what wraps it is left out: it may name a file.
func eachKind(err error, op string, telling []error, add func(string)) {
	switch e := err.(type) {
	case nil:
		return
	case *fs.PathError:
		eachKind(e.Err, e.Op+": ", telling, add)
		return
	case *os.LinkError:
		eachKind(e.Err, e.Op+": ", telling, add)
		return
	case *os.SyscallError:
		eachKind(e.Err, e.Syscall+": ", telling, add)
		return
	case syscall.Errno:
		add(op + e.Error())
		return
	case interface{ Unwrap() []error }:
		for _, x := range e.Unwrap() {
			eachKind(x, op, telling, add)
		}
		return
	case interface{ Unwrap() error }:
		if x := e.Unwrap(); x != nil {
			eachKind(x, op, telling, add)
			return
		}
	}
	for _, x := range telling {
		if err == x {
			add(op + err.Error())
			return
		}
	}
	add(op + "another error")
}
