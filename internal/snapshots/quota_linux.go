package snapshots

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/ittrail/sitebin.io/internal/fsx"
)

// The kernel's quotactl for projects.
const (
	prjQuota    = 2
	qGetQuota   = 0x800007 // Q_GETQUOTA
	qSetQuota   = 0x800008 // Q_SETQUOTA
	qXGetStatV  = 0x5808   // Q_XGETQSTATV
	qifLimits   = 1 | 4    // QIF_BLIMITS | QIF_ILIMITS
	pdqEnforced = 1 << 5   // FS_QUOTA_PDQ_ENFD
	quotaBlock  = 1024     // the unit of a limit in bytes
)

// ifDqblk is struct if_dqblk.
type ifDqblk struct {
	bhard, bsoft, space, ihard, isoft, inodes, btime, itime uint64
	valid                                                   uint32
	_                                                       uint32
}

func quotactl(f *os.File, cmd uint32, id uint32, addr unsafe.Pointer) error {
	_, _, e := unix.Syscall6(unix.SYS_QUOTACTL_FD, f.Fd(), uintptr(cmd<<8|prjQuota), uintptr(id), uintptr(addr), 0, 0)
	if e != 0 {
		return e
	}
	return nil
}

// quotaKept reports whether the file system of f refuses writes past a
// project's limit: it may count and not refuse (no prjquota among its mount
// options).
func quotaKept(f *os.File) bool {
	var st [64]uint64 // struct fs_quota_statv, with room to spare
	b := (*[4]byte)(unsafe.Pointer(&st))
	b[0] = 1 // FS_QSTATV_VERSION1
	if quotactl(f, qXGetStatV, 0, unsafe.Pointer(&st)) != nil {
		return false
	}
	return *(*uint16)(unsafe.Pointer(&b[2]))&pdqEnforced != 0
}

// allNames is how many names one call goes through where the limit is not one
// of entries.
const allNames = 2_000_000

// filesOf opens the site's files folder.
func filesOf(data *os.Root, view string) (*os.Root, *os.File, error) {
	name := path.Join("sites", view, "files")
	// The instance's user owns the folder above: a link there would lead the
	// agent, which is root, to another site.
	if fi, err := data.Lstat(name); err != nil {
		return nil, nil, err
	} else if !fi.IsDir() {
		return nil, nil, fmt.Errorf("%s is not a folder", name)
	}
	files, err := data.OpenRoot(name)
	if err != nil {
		return nil, nil, err
	}
	f, err := files.Open(".")
	if err != nil {
		files.Close()
		return nil, nil, err
	}
	return files, f, nil
}

// inodeOf is the inode number of the open folder f, the id of its project: no
// other folder has it as long as this one is there, so there is nothing to
// remember. 0: a file system whose numbers do not fit.
func inodeOf(f *os.File) uint32 {
	fi, err := f.Stat()
	if err != nil {
		return 0
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Ino > math.MaxUint32 {
		return 0
	}
	return uint32(st.Ino)
}

// setQuota makes the site's files a project of their own and sets its limit;
// one of 0 and 0 only takes an earlier one away.
func setQuota(ctx context.Context, dataDir, view string, q quotaRequest) error {
	data, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer data.Close()
	files, f, err := filesOf(data, view)
	if err != nil {
		return err
	}
	defer files.Close()
	defer f.Close()
	if !quotaKept(f) {
		return ErrNoQuota
	}
	limited := q.Bytes > 0 || q.Entries > 0
	id := inodeOf(f)
	if id == 0 {
		return ErrNoQuota
	}
	if !limited {
		if has, inherit := fsx.Project(f); has != id || !inherit {
			return nil
		}
	} else if err := fsx.JoinProject(f, id); err != nil {
		return err
	}
	// The limit before the files: it holds for all that is made from now on,
	// whatever the rest of the tree is like.
	d := ifDqblk{bhard: uint64(q.Bytes+quotaBlock-1) / quotaBlock, ihard: uint64(q.Entries), valid: qifLimits}
	if err := quotactl(f, qSetQuota, id, unsafe.Pointer(&d)); err != nil {
		return fmt.Errorf("set the limit of project %d: %w", id, err)
	}
	if !limited || !q.All {
		return nil
	}
	names := allNames
	if q.Entries > 0 {
		names = int(min(2*q.Entries, math.MaxInt32))
	}
	err = fsx.SetProject(ctx, files, ".", id, names)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fsx.ErrTooDeep), errors.Is(err, fsx.ErrTooMany):
		return ErrQuotaPart
	}
	return fmt.Errorf("the limit is set, but does not count all files: %s", fsx.Kinds(err))
}

// limitedSites are the sites whose files have a limit.
func limitedSites(ctx context.Context, dataDir string) ([]string, error) {
	data, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, err
	}
	defer data.Close()
	top, err := data.Open("sites")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer top.Close()
	if !quotaKept(top) {
		return nil, ErrNoQuota
	}
	views, err := top.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, view := range views {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !ValidViewID(view) {
			continue
		}
		files, f, err := filesOf(data, view)
		if err != nil {
			continue // gone, or no site's folder
		}
		id, inherit := fsx.Project(f)
		if inherit && id != 0 && id == inodeOf(f) {
			var d ifDqblk
			if quotactl(f, qGetQuota, id, unsafe.Pointer(&d)) == nil && (d.bhard != 0 || d.ihard != 0) {
				out = append(out, view)
			}
		}
		f.Close()
		files.Close()
	}
	return out, nil
}
