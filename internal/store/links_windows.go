//go:build windows

package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// makeLink creates the index link at linkPath pointing to the site directory.
// Windows is a development and test platform only: creating a symlink needs
// elevation there, so when that fails the link is a directory junction, which
// resolves identically for every read path. Neither starts another program.
func makeLink(linkPath, relTarget, absTarget string) error {
	if err := os.Symlink(relTarget, linkPath); err == nil {
		return nil
	}
	return makeJunction(linkPath, absTarget)
}

// makeJunction creates a directory junction at linkPath pointing to absTarget,
// which need not exist yet: an empty folder that carries a mount-point
// reparse point, set on it directly. An entry already at linkPath is left as
// it is and is the error.
func makeJunction(linkPath, absTarget string) error {
	target, err := filepath.Abs(absTarget)
	if err != nil {
		return fmt.Errorf("junction %s: %w", linkPath, err)
	}
	data, err := mountPointData(target)
	if err != nil {
		return fmt.Errorf("junction %s: %w", linkPath, err)
	}
	if err := os.Mkdir(linkPath, 0o755); err != nil {
		return fmt.Errorf("junction: %w", err)
	}
	if err := setReparsePoint(linkPath, data); err != nil {
		os.Remove(linkPath)
		return fmt.Errorf("junction %s to %s: %w", linkPath, target, err)
	}
	return nil
}

// mountPointData is the reparse data of a junction to target, laid out as
// mklink /J writes it: the name Windows follows (\??\ and the path) and the
// name it shows (the path), each closed by a NUL.
func mountPointData(target string) ([]byte, error) {
	subst, err := windows.UTF16FromString(`\??\` + target)
	if err != nil {
		return nil, err
	}
	shown, err := windows.UTF16FromString(target)
	if err != nil {
		return nil, err
	}
	const header = 8 // tag, data length, reserved
	const names = 8  // offset and length of each name
	data := make([]byte, header+names+2*(len(subst)+len(shown)))
	if len(data) > 16*1024 {
		return nil, errors.New("the target path is too long for a junction")
	}
	le := binary.LittleEndian
	le.PutUint32(data[0:], windows.IO_REPARSE_TAG_MOUNT_POINT)
	le.PutUint16(data[4:], uint16(len(data)-header))
	le.PutUint16(data[8:], 0)
	le.PutUint16(data[10:], uint16(2*(len(subst)-1)))
	le.PutUint16(data[12:], uint16(2*len(subst)))
	le.PutUint16(data[14:], uint16(2*(len(shown)-1)))
	off := header + names
	for _, c := range append(subst, shown...) {
		le.PutUint16(data[off:], c)
		off += 2
	}
	return data, nil
}

// setReparsePoint puts the reparse data on the folder dir.
func setReparsePoint(dir string, data []byte) error {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	var n uint32
	return windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &data[0], uint32(len(data)), nil, 0, &n, nil)
}
