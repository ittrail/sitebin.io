package store

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The write-path census. Every call that can create, overwrite or move a
// file in the packages that handle site content is listed here with the
// reason it is allowed. A new one fails this test until someone has decided
// whether it writes site content — and if it does, routed it through the
// abuse guard (writeFileIn, a Replacement, a StagedFile or RenameChecked;
// see guard.go) and added a row to TestEveryWriteSurfaceIsScanned in
// internal/httpapi. A row whose call is gone fails too, so the list stays
// true.
//
// Removals are not writes and are not counted here. The one that touches a
// site folder outside files/ is classified all the same:
//   - gitwrite.go:Store.DeleteGitRepo:RemoveAll — the site's repository
//     (sites/<id>/git/), not served content; under the site lock, refused on
//     a locked site, after the running push stopped.
var writeCensus = map[string]string{
	// the guarded paths themselves
	"internal/store/files.go:createTemp:OpenFile":                    "the temp file of every guarded write",
	"internal/store/files.go:writeFileIn:renameBeside":               "the rename after the verdict is settled",
	"internal/store/staged.go:Store.OpenStaged:OpenFile":             "the temp file of a staged (WebDAV, FTP) write, below tmp/",
	"internal/store/staged.go:Store.commitStagedLocked:Rename":       "the rename after the verdict is settled",
	"internal/store/replace.go:Replacement.commit:commitRename":      "moves staged files whose verdict it settled first",
	"internal/store/staged.go:Store.RenameChecked:moveEntry":         "the rename after the verdict is settled",
	"internal/store/staged.go:renameBeside:Rename":                   "the rename of both",
	"internal/store/staged.go:moveEntry:renameBeside":                "RenameChecked's rename within a folder",
	"internal/store/staged.go:moveEntry:Rename":                      "RenameChecked's rename to another folder",
	"internal/store/replace.go:Replacement.commitMerge:commitRename": "moves an atomic upload's staging directory into the site folder, after commitMerge settled its verdict",
	"internal/store/replace.go:Replacement.commitMerge:Rename":       "moves each staged file of an atomic upload into place in the content's os.Root, after the verdict",
	"internal/store/container.go:Store.SetAsideLinks:Rename":         "takes a link at the top of a site's files out of the runtime's way, under one of Sitebin's own names",
	"internal/store/replace.go:Replacement.Symlink:Symlink":          "a link a container site's restore keeps inside its tree: no bytes to scan, never followed out",
	"internal/httpapi/backups.go:API.restoreBackup:Symlink":          "Replacement.Symlink above, from a container site's restore",
	// surfaces that reach site content only through the guarded paths
	"internal/ftp/quota.go:quotaFs.Create:OpenFile":   "goes through quotaFs.OpenFile",
	"internal/ftp/quota.go:quotaFs.OpenFile:OpenFile": "reads, and the guard-less fallback of the quota unit tests; FTPAuth always sets the guard",
	"internal/ftp/quota.go:quotaFs.Rename:Rename":     "Guard.Rename, and the guard-less fallback of the quota unit tests",
	"internal/ftp/rootfs.go:rootFs.Create:OpenFile":   "the confinement layer under quotaFs, reached only through it",
	"internal/ftp/rootfs.go:rootFs.Open:OpenFile":     "read-only",
	"internal/ftp/rootfs.go:rootFs.OpenFile:OpenFile": "the confinement layer under quotaFs, reached only through it",
	"internal/ftp/rootfs.go:rootFs.Rename:Rename":     "the confinement layer under quotaFs, reached only through it",
	// a mode, an owner or a time: no bytes to scan
	"internal/ftp/quota.go:quotaFs.Chmod:Chmod":                   noBytes,
	"internal/ftp/quota.go:quotaFs.Chown:Chown":                   noBytes,
	"internal/ftp/quota.go:quotaFs.Chtimes:Chtimes":               noBytes,
	"internal/ftp/rootfs.go:rootFs.Chmod:Chmod":                   noBytes,
	"internal/ftp/rootfs.go:rootFs.Chown:Chown":                   noBytes,
	"internal/ftp/rootfs.go:rootFs.Chtimes:Chtimes":               noBytes,
	"internal/httpapi/backups.go:API.keepTimes:Chtimes":           noBytes,
	"internal/store/replace.go:Replacement.SetMode:Chmod":         noBytes,
	"internal/store/ownfolder.go:Store.ReopenContent:Chmod":       noBytes,
	"internal/store/backupmark.go:WriteBackupMark:Chmod":          "the last backup's note, in the data folder's root",
	"internal/store/staged.go:StagedFile.Truncate:Truncate":       "the staged write's own temp file, scanned when it is committed",
	"internal/httpapi/apex.go:API.securityTxt:Truncate":           "time.Time.Truncate, not a file",
	"internal/httpapi/receive.go:API.newReceivingFile:CreateTemp": "a request body on its way in, under tmp/, handed to the store",
	// not site content
	"internal/httpapi/sites.go:API.createSiteWith:Create":         "store.Create: a new, empty site",
	"internal/store/links_other.go:makeLink:Symlink":              "an index link",
	"internal/store/links_windows.go:makeLink:Symlink":            "an index link",
	"internal/store/meta.go:writeMeta:WriteFile":                  "meta.json",
	"internal/store/meta.go:writeMeta:Rename":                     "meta.json",
	"internal/store/reports.go:Store.AddReport:WriteFile":         "an abuse report",
	"internal/store/stats.go:Store.writeStats:WriteFile":          "stats.json",
	"internal/store/stats.go:Store.writeStats:Rename":             "stats.json",
	"internal/store/store.go:Store.SetTrusted:OpenFile":           "Sitebin's own empty trust marker",
	"internal/store/store.go:op.setSPAMarker:OpenFile":            "Sitebin's own empty SPA marker",
	"internal/store/zones.go:op.writeZone:WriteFile":              "an account zone record",
	"internal/store/zones.go:op.writeZone:Rename":                 "an account zone record",
	"internal/store/backupmark.go:WriteBackupMark:CreateTemp":     "the last backup's note, in the data folder's root",
	"internal/store/backupmark.go:WriteBackupMark:Rename":         "the last backup's note, in the data folder's root",
	"internal/store/cluster.go:WriteClusterRestored:OpenFile":     "the node's restore marker below cluster/",
	"internal/store/cluster.go:WriteClusterRestored:Chmod":        "the node's restore marker below cluster/, kept owner-only",
	"internal/viewer/viewer.go:Apply:RenameUnlocked":              "a mode switch moving files into _raw/ under their own names; scanned when written",
	"internal/viewer/viewer.go:Remove:RenameUnlocked":             "a mode switch moving files out of _raw/ under their own names; scanned when written",
	"internal/store/databases.go:writeSwapNote:WriteFile":         "a note beside the folder a database's swap sets aside",
	"internal/store/databases.go:Store.SwapDatabaseFolder:Rename": databaseWrite,
	"internal/store/databases.go:moveDatabase:Rename":             databaseWrite,
	"internal/store/databases.go:Store.takeDumps:Rename":          "a restore's dumps below db-restore/, never served",
	"internal/store/databases.go:dateDumps:Chtimes":               "the time of a restore's dumps below tmp/, no content",
	"internal/store/replace.go:Replacement.SaveDump:OpenFile":     "a restore's dump below tmp/, never served",
	"internal/store/databases.go:copySmall:OpenFile":              databaseWrite,
	"internal/store/databases.go:prepareRebuilt:Chmod":            "the mode of the rebuilt folder below db-restore/, never served",
	"internal/store/moving.go:Store.moving:WriteFile":             "the empty note below tmp/ that a site's files are being moved",
	"internal/viewer/viewer.go:writePage:WriteFile":               "the viewer's own wrapper page, below tmp/",
	"internal/viewer/viewer.go:writePage:Rename":                  "that page's rename into place",
	"internal/store/databases.go:Store.SetAsideDatabase:Rename":   "a restore's dump below db-restore/, never served",
	"internal/store/volumes.go:volume.moveVolume:RenameUnlocked":  "a container site's database folder, between its files and this node's copies of it: what a container writes is never held",
	"internal/store/volumes.go:volume.swapVolume:SwapUnlocked":    "the same folder, which changes places with Sitebin's own empty file",
	"internal/store/volumes.go:volume.makeEmpty:OpenFile":         "Sitebin's own empty file at a database folder's place",
	// the replication applier, the only writer on a cluster follower
	"internal/store/apply.go:Staged.File:OpenFile":         applierWrite,
	"internal/store/apply.go:Staged.Adopt:applyRename":     applierWrite,
	"internal/store/apply.go:Staged.Adopt:OpenFile":        applierWrite,
	"internal/store/apply.go:Staged.writeTemp:OpenFile":    applierWrite,
	"internal/store/apply.go:Staged.writePlan:applyRename": applierWrite,
	"internal/store/apply.go:Staged.writeMeta:applyRename": applierWrite,
	"internal/store/apply.go:Staged.place:applyRename":     applierWrite,
	"internal/store/apply.go:Staged.place:Symlink":         applierWrite,
	"internal/store/apply.go:Staged.createTrust:OpenFile":  applierWrite,
	"internal/store/apply.go:syncFile:OpenFile":            applierWrite,
	"internal/store/apply.go:Applier.ensureParents:Chmod":  applierWrite,
	"internal/store/apply.go:Applier.removeTree:Chmod":     applierWrite,
	"internal/store/apply.go:Staged.createTrust:Chmod":     applierWrite,
	"internal/store/apply.go:Staged.createTrust:Chtimes":   applierWrite,
	"internal/store/apply.go:Staged.place:Chmod":           applierWrite,
	"internal/store/apply.go:Staged.place:Chtimes":         applierWrite,
	"internal/store/apply.go:Staged.run:Chmod":             applierWrite,
	"internal/store/apply.go:Staged.widen:Chmod":           applierWrite,
	"internal/store/apply.go:Staged.writeMeta:Chmod":       applierWrite,
	"internal/store/apply.go:Staged.writeMeta:Chtimes":     applierWrite,
}

const noBytes = "a mode, an owner or a time: no bytes, nothing to scan"

const databaseWrite = "a container site's database folder, rebuilt by the project's own image: what a container writes into the site's files is never held"

const applierWrite = "the replication applier: bytes the writer already scanned; confined to the data root, never through a link"

// writeCalls are the calls the census looks for: by method or package
// function name, and the store's own swappable renames.
var writeCalls = map[string]bool{
	"OpenFile": true, "Create": true, "WriteFile": true, "Rename": true,
	"Symlink": true, "Link": true, "CreateTemp": true, "commitRename": true,
	"applyRename": true, "Chmod": true, "Chown": true, "Chtimes": true,
	"Truncate": true, "RenameUnlocked": true, "SwapUnlocked": true,
	"renameBeside": true, "moveEntry": true,
}

func TestWritePathCensus(t *testing.T) {
	found := map[string]bool{}
	for _, pkg := range []string{"internal/store", "internal/httpapi", "internal/ftp", "internal/viewer"} {
		files, err := filepath.Glob(filepath.Join("..", "..", pkg, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no sources for %s: %v", pkg, err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			af, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			base := filepath.Base(f)
			for _, d := range af.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok {
					continue
				}
				fn := fd.Name.Name
				if fd.Recv != nil {
					rt := fd.Recv.List[0].Type
					if s, ok := rt.(*ast.StarExpr); ok {
						rt = s.X
					}
					if id, ok := rt.(*ast.Ident); ok {
						fn = id.Name + "." + fn
					}
				}
				ast.Inspect(fd, func(n ast.Node) bool {
					c, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					name := ""
					switch fun := c.Fun.(type) {
					case *ast.SelectorExpr:
						name = fun.Sel.Name
					case *ast.Ident:
						name = fun.Name
					}
					if writeCalls[name] {
						found[fmt.Sprintf("%s/%s:%s:%s", pkg, base, fn, name)] = true
					}
					return true
				})
			}
		}
	}
	var unknown, stale []string
	for k := range found {
		if _, ok := writeCensus[k]; !ok {
			unknown = append(unknown, k)
		}
	}
	for k := range writeCensus {
		if !found[k] {
			stale = append(stale, k)
		}
	}
	sort.Strings(unknown)
	sort.Strings(stale)
	for _, k := range unknown {
		t.Errorf("a new call that can write files: %s — if it writes site content, route it through the abuse guard (guard.go) and add it to TestEveryWriteSurfaceIsScanned; then list it here with why it is safe", k)
	}
	for _, k := range stale {
		t.Errorf("the census lists a call that is gone: %s", k)
	}
}
