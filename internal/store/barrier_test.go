package store

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/storetest"
)

// The write barrier's census. Every function of the store, the HTTP API and
// the FTP server that changes disk directly — the write census's calls, plus
// the removals, folder creations and property changes a cut must also hold
// back — does so inside a change, or is a helper whose every call site is
// checked instead, or is one of the exceptions listed here with its reason.
// No writable() call remains outside barrier.go: begin() replaced it.
//
// A change is a function literal passed to one of changeEntries, called on
// an expression whose type the census can read: a receiver, a parameter, a
// begin() result or a struct field. A method of the same name on another
// type is not a change. Store.ChangeContent, the entry of the other
// packages, is matched by its name, which no other function may have.

// barrierWrites are the calls the barrier's census looks for, beside the
// write census's own (writeCalls).
var barrierWrites = map[string]bool{
	"Remove": true, "RemoveAll": true, "Mkdir": true, "MkdirAll": true,
	"provenance.Record": true, "provenance.Purge": true,
	// opens closed folders and files for a while
	"WalkUnlocked": true, "ChangeIn": true, "CheckRemove": true, "UnlockEntry": true,
	// the viewer layout moves a site's files and writes its wrapper
	"viewer.Apply": true, "viewer.Remove": true,
}

// changeEntries run their function literal as a change: Type.method.
var changeEntries = map[string]string{
	"op.change":                "the store's own change",
	"op.changeIf":              "the store's own change",
	"Store.endPendingDatabase": "runs its function inside the op's change",
	"fileGuard.commit":         "a change on a live site (liveGuard); node-local staging below tmp/ for a replacement (stagedGuard)",
	"siteFS.change":            "Store.ChangeContent, with the request's site lock lent when it holds one",
	"quotaFs.change":           "Guard.Change = Store.ChangeContent; without a guard only in the quota unit tests (FTPAuth always sets one)",
	"quotaFs.makeFolder":       "Guard.MakeFolder = Store.MakeFolder, a ChangeContent under the site lock; without a guard only in the quota unit tests",
}

// changeContent is the store's entry for the other packages' changes.
const changeContent = "ChangeContent"

// barrierHelpers write, and are called only from inside a change (or from
// another helper, or an exception): the census checks their call sites.
// They are the store's.
var barrierHelpers = map[string]string{
	"writeMeta":           "meta.json, written by every op that changes a site's settings",
	"writeStats":          "stats.json, under the stats lock",
	"makeLink":            "an index link",
	"makeJunction":        "the index link on Windows without the symlink right, made by makeLink",
	"checkClear":          "opens closed folders of a content root, and of what a database's swap set aside, to look into them, under the site lock",
	"clearContentDir":     "empties a content root, under the site lock",
	"changeIn":            "opens a read-only folder for one change in it, under the site lock",
	"removeUnlocked":      "removes a tree below a site's folder, for clearContentDir and the site's delete",
	"removeSite":          "a site's delete, for deleteChecked, inside its change",
	"removeBesideMeta":    "part of removeSite",
	"removeMetaAndFolder": "part of removeSite",
	"whatKeeps":           "part of removeSite: opens closed folders to look, and closes them again",
	"purgeSpecials":       "removes links, pipes and sockets from a site's files, for PurgeSpecials, SweepSpecials and PurgeRestored",
	"evictReports":        "removes the oldest reports, inside AddReport's change",
	// a restored database's swap
	"writeSwapNote":         "a note beside the folder a database's swap sets aside, inside the swap's change",
	"settleDatabaseSwap":    "puts right what an interrupted swap left, under the site lock",
	"moveDatabase":          "a rename of SwapDatabaseFolder and settleDatabaseSwap, in their change",
	"prepareRebuilt":        "changes the rebuilt folder below db-restore/, node-local, before it goes in",
	"dropAll":               "removes files of the rebuilt folder below db-restore/, node-local",
	"copySmall":             "copies a file into the rebuilt folder below db-restore/, node-local",
	"expectDatabases":       "names a restore's dumps in the settings beside the old ones and removes what waited before, inside the replacement's change",
	"dateDumps":             "the time of a restore's dumps below tmp/, node-local",
	"takeDumps":             "moves a restore's dumps below db-restore/, node-local, and names only them, inside the replacement's change",
	"setRestoring":          "meta.json's names of the dumps that wait, under the site lock",
	"dropRestoring":         "takes names out of them, under the site lock",
	"removePendingDatabase": "removes a site's dump below db-restore/, node-local",
	"reachFolder":           "opens a database's folder for its owner while it is rebuilt, under the site lock",
	"closeFolders":          "closes it again, under the site lock",
	"renameBeside":          "a rename within one folder of a site's files, the change of a guarded write, a staged one or a rename",
	"moveEntry":             "a rename to another folder of a site's files, RenameChecked's change",
	"dropWaitingDatabases":  "removes what waits below db-restore/, node-local, inside the commit's change",
	"removeDumps":           "removes dumps below db-restore/, node-local",
	// a volume as a whole
	"replaceVolume":   "puts a prepared database folder in the place of a project's, under the site lock",
	"settleVolume":    "ends what an earlier replaceVolume left to do",
	"setAside":        "moves what stood at the volume's place to this node's copies, for replaceVolume",
	"putInPlace":      "moves the prepared folder there, for replaceVolume",
	"reserveVolume":   "puts an empty file there, under the site lock",
	"reserve":         "the same for replaceVolume and reserveVolume; removes an empty folder there",
	"makeEmpty":       "makes that file, for these",
	"removeEmpty":     "removes it, for these",
	"moveVolume":      "one rename between a site's files and this node's copies, for these and TakeVolumeAt",
	"swapVolume":      "one swap between the two, for these",
	"openVolumeFiles": "makes a site's missing folder of files, or opens a closed one, for these",
	"checkCopy":       "looks at the prepared folder, with checkDatabase, for replaceVolume",
	"checkDatabase":   "opens a database's closed folder for a look",
}

// barrierExceptions write outside any change, each for its reason. A key is
// file:function:call, the file prefixed with its package outside the store.
var barrierExceptions = map[string]string{
	// temps the unit names hide (units.IsTemp) and tmp/, which is node-local
	"files.go:createTemp:OpenFile":                         "the temp file of a guarded write; the rename is the change",
	"files.go:createTemp:Remove":                           "what lies at the guarded write's temp name, which units.IsTemp hides: a killed write's leftover, or something a container put there",
	"files.go:writeFileIn:MkdirAll":                        "the target's folders, made before the upload streams: a change there would make the whole stream wait for the freeze",
	"files.go:writeFileIn:Remove":                          "removes the guarded write's own temp file",
	"files.go:writeFileIn:changeIn":                        "opens a read-only folder for these three and closes it again before the site lock is released: a change there would make the whole stream wait for the freeze",
	"staged.go:Store.OpenStaged:OpenFile":                  "the temp file of a staged write below tmp/, node-local; the commit is the change",
	"staged.go:StagedFile.Truncate:Truncate":               "the staged write's own temp file below tmp/, node-local",
	"staged.go:StagedFile.discard:Remove":                  "the staged write's own temp file below tmp/, node-local",
	"staged.go:Store.commitStagedLocked:Remove":            "the staged write's own temp file below tmp/, node-local",
	"replace.go:Store.beginStaged:MkdirAll":                "tmp/, node-local staging",
	"replace.go:Store.beginStaged:RemoveAll":               "tmp/, node-local staging",
	"replace.go:Replacement.Symlink:Symlink":               "into the staging folder below tmp/, node-local",
	"replace.go:Replacement.Symlink:MkdirAll":              "into the staging folder below tmp/, node-local",
	"replace.go:Replacement.Mkdir:MkdirAll":                "into the staging folder below tmp/, node-local",
	"replace.go:Replacement.SetMode:Chmod":                 "into the staging folder below tmp/, node-local",
	"replace.go:Replacement.Abort:RemoveAll":               "the staging folder below tmp/, node-local",
	"replace.go:Replacement.finish:RemoveAll":              "the staging folder below tmp/, node-local, once the commit moved what it keeps",
	"replace.go:removeCommitLeftovers:RemoveAll":           "a killed commit's leftovers (.replace-*), which units.IsTemp hides; the caller holds the site's one-replace claim",
	"replace.go:Replacement.SaveDump:OpenFile":             "into that folder below tmp/, node-local",
	"databases.go:Store.pruneLeftDumps:RemoveAll":          "what a backup that ended left behind: node-local",
	"databases.go:recordRestored:setRestoring":             "the names of a restore's dumps, written by a restore while no server runs on the folder: sitebin restore behind the CLI's gate, the agent into the tree it swaps in",
	"databases.go:Store.PruneFollowerDumps:removeUnlocked": "a follower's own dumps of a site that runs no containers, or is gone: node-local",
	"databases.go:Store.PruneFollowerDumps:removeDumps":    "a follower's own dumps that nothing needs: node-local",
	"databases.go:Store.PruneDatabaseDumps:removeUnlocked": "the waiting dumps of a site that is gone: node-local",
	"staged.go:Store.OpenStaged:MkdirAll":                  "tmp/, node-local staging",
	"staged.go:Store.SweepTmp:RemoveAll":                   "crashed uploads' temp files and staging folders below tmp/, node-local",
	"moving.go:Store.moving:MkdirAll":                      "tmp/, node-local",
	"moving.go:Store.moving:WriteFile":                     "the note below tmp/ that a site's files are being moved, node-local",
	"moving.go:Store.moving:Remove":                        "that note, once they are",
	"moving.go:Store.FinishMoves:Remove":                   "that note, once the files are where the settings say",
	// not a store op
	"backupmark.go:WriteBackupMark:CreateTemp": "the backup's note: the backup command writes it, behind the CLI's gate, and observes its unit itself",
	"backupmark.go:WriteBackupMark:Chmod":      "the backup's note's own temp file",
	"backupmark.go:WriteBackupMark:Rename":     "the backup's note: the backup command writes it, behind the CLI's gate, and observes its unit itself",
	"backupmark.go:WriteBackupMark:Remove":     "the backup's note's own temp file",
	"cluster.go:WriteClusterRestored:OpenFile": "the node's restore marker below cluster/, written by a restore while no server runs on the folder: sitebin restore behind the CLI's gate, the agent into the tree it swaps in",
	"cluster.go:WriteClusterRestored:Remove":   "an entry at the restore marker's name that is no regular file (a link), removed so that the marker is never written through it",
	"cluster.go:WriteClusterRestored:Chmod":    "the restore marker's mode, written over in place: an earlier marker keeps owner-only",
	"container.go:PurgeRestored:purgeSpecials": "links and special files in a site a restore wrote, while no server runs on the folder: sitebin restore behind the CLI's gate, the agent into the tree it swaps in",
	"store.go:New:MkdirAll":                    "the store's folders, made when a writer's store opens, before any op",
	"follower.go:Store.openContent:MkdirAll":   "a writer's missing content folder, made by the open every surface reads through; empty, and made again wherever it is missing",
	// a store's op that needs one calls it inside a change
	"volumes.go:takeVolumeAt:openVolumeFiles":    volumeAt,
	"volumes.go:takeVolumeAt:checkDatabase":      volumeAt,
	"volumes.go:takeVolumeAt:moveVolume":         volumeAt,
	"volumes.go:CheckVolumeCopy:openVolumeFiles": volumeLook,
	"volumes.go:CheckVolumeCopy:checkCopy":       volumeLook,
	"volumes.go:ReserveVolumeAt:reserveVolume":   volumeAt,
	"volumes.go:ReleaseVolumeAt:openVolumeFiles": volumeAt,
	"volumes.go:ReleaseVolumeAt:Remove":          volumeAt,

	// the HTTP API: store ops of the same names, and what is not the tree
	"httpapi/sites.go:API.createSiteWith:Create":         "store.Create: a store op",
	"httpapi/receive.go:API.newReceivingFile:MkdirAll":   "tmp/, where a request body arrives, node-local",
	"httpapi/receive.go:API.newReceivingFile:CreateTemp": "a request body on its way in, under tmp/, node-local; handed to the store",
	"httpapi/receive.go:API.newReceivingFile:Remove":     "takes the arriving body's name away under tmp/",
	"httpapi/receive.go:receivingFile.end:Remove":        "removes the arrived body under tmp/",
	"httpapi/apex.go:API.securityTxt:Truncate":           "time.Time.Truncate, not a file",
	"httpapi/backups.go:API.restoreBackup:Mkdir":         "Replacement.Mkdir: into the staging folder below tmp/, node-local; the commit is the change",
	"httpapi/backups.go:API.restoreBackup:Symlink":       "Replacement.Symlink: into the staging folder below tmp/, node-local; the commit is the change",

	// the FTP server: the confinement layer under quotaFs, which reaches it
	// only through quotaFs.change, Guard.Stage and Guard.Rename
	"ftp/quota.go:quotaFs.Create:OpenFile":     "goes through quotaFs.OpenFile",
	"ftp/quota.go:quotaFs.OpenFile:OpenFile":   "reads, and the guard-less fallback of the quota unit tests; FTPAuth always sets the guard, whose Stage is the store's staged write",
	"ftp/quota.go:quotaFs.Rename:Rename":       "Guard.Rename (Store.RenameChecked), and the guard-less fallback of the quota unit tests",
	"ftp/rootfs.go:rootFs.Create:OpenFile":     "the confinement layer under quotaFs, reached only through it",
	"ftp/rootfs.go:rootFs.Open:OpenFile":       "read-only",
	"ftp/rootfs.go:rootFs.OpenFile:OpenFile":   "the confinement layer under quotaFs, reached only through it",
	"ftp/rootfs.go:rootFs.Rename:Rename":       "the confinement layer under quotaFs, reached only through it",
	"ftp/rootfs.go:rootFs.Mkdir:Mkdir":         "the confinement layer under quotaFs, reached only through it",
	"ftp/rootfs.go:rootFs.MkdirAll:MkdirAll":   "the confinement layer under quotaFs, reached only through it",
	"ftp/rootfs.go:rootFs.Remove:Remove":       "the confinement layer under quotaFs, reached only through it",
	"ftp/rootfs.go:rootFs.RemoveAll:RemoveAll": "the confinement layer under quotaFs, reached only through it",
	"ftp/rootfs.go:rootFs.Chmod:Chmod":         "the confinement layer under quotaFs, reached only through it",
	"ftp/rootfs.go:rootFs.Chown:Chown":         "the confinement layer under quotaFs, reached only through it",
	"ftp/rootfs.go:rootFs.Chtimes:Chtimes":     "the confinement layer under quotaFs, reached only through it",
}

const volumeAt = "a database's folder, moved, or its place kept or released, on a node that does not serve yet, or by the command line"

const volumeLook = "opens a closed folder for a look and closes it again, under the site lock on a node that serves"

// barrierApplier: the replication applier is the follower's only writer and
// is not a store op.
const barrierApplierFile = "apply.go"

// barrierPackages are the folders the census reads, by the prefix their
// exception keys carry.
var barrierPackages = map[string]string{"": ".", "httpapi/": "../httpapi", "ftp/": "../ftp"}

func callName(c *ast.CallExpr) (name, qualified string) {
	switch fun := c.Fun.(type) {
	case *ast.SelectorExpr:
		name = fun.Sel.Name
		if id, ok := fun.X.(*ast.Ident); ok {
			qualified = id.Name + "." + name
		}
	case *ast.Ident:
		name = fun.Name
	}
	return name, qualified
}

// typeName is the name a type expression names, without a pointer: "op",
// "fileGuard", "os.Root". Anything else is "".
func typeName(e ast.Expr) string {
	if s, ok := e.(*ast.StarExpr); ok {
		e = s.X
	}
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		if id, ok := t.X.(*ast.Ident); ok {
			return id.Name + "." + t.Sel.Name
		}
	}
	return ""
}

// structFields are a package's struct fields' types: "liveGuard.o" -> "op".
func structFields(files []*ast.File) map[string]string {
	fields := map[string]string{}
	for _, af := range files {
		for _, d := range af.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, sp := range gd.Specs {
				ts := sp.(*ast.TypeSpec)
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					continue
				}
				for _, f := range st.Fields.List {
					for _, n := range f.Names {
						fields[ts.Name.Name+"."+n.Name] = typeName(f.Type)
					}
				}
			}
		}
	}
	return fields
}

// varTypes are the types of a function's receiver, its parameters and its
// begin() results, by name.
func varTypes(fd *ast.FuncDecl) map[string]string {
	vars := map[string]string{}
	add := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			for _, n := range f.Names {
				vars[n.Name] = typeName(f.Type)
			}
		}
	}
	add(fd.Recv)
	add(fd.Type.Params)
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Rhs) != 1 || len(as.Lhs) == 0 {
			return true
		}
		if c, ok := as.Rhs[0].(*ast.CallExpr); ok {
			if name, _ := callName(c); name == "begin" {
				if id, ok := as.Lhs[0].(*ast.Ident); ok {
					vars[id.Name] = "op"
				}
			}
		}
		return true
	})
	return vars
}

// exprType is the type of an identifier or a field the census can read.
func exprType(e ast.Expr, vars, fields map[string]string) string {
	switch x := e.(type) {
	case *ast.Ident:
		return vars[x.Name]
	case *ast.SelectorExpr:
		if t := exprType(x.X, vars, fields); t != "" {
			return fields[t+"."+x.Sel.Name]
		}
	}
	return ""
}

func TestEveryWriterUsesAnOp(t *testing.T) {
	var offenders []string
	found := map[string]bool{}   // exception keys seen
	helpers := map[string]bool{} // helper declarations seen
	entries := map[string]bool{} // change entries declared
	var changeContentDecls []string
	for prefix, dir := range barrierPackages {
		names, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(names) == 0 {
			t.Fatalf("no sources in %s: %v", dir, err)
		}
		type source struct {
			name string
			af   *ast.File
		}
		var sources []source
		var files []*ast.File
		for _, f := range names {
			base := filepath.Base(f)
			if strings.HasSuffix(base, "_test.go") || (prefix == "" && base == barrierApplierFile) {
				continue
			}
			af, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			sources = append(sources, source{base, af})
			files = append(files, af)
		}
		fields := structFields(files)
		for _, src := range sources {
			f := prefix + src.name
			for _, d := range src.af.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				fn := fd.Name.Name
				if fd.Recv != nil {
					if rt := typeName(fd.Recv.List[0].Type); rt != "" {
						fn = rt + "." + fn
						if _, ok := changeEntries[fn]; ok {
							entries[fn] = true
						}
					}
				}
				if fd.Name.Name == changeContent {
					changeContentDecls = append(changeContentDecls, f+":"+fn)
				}
				_, isHelper := barrierHelpers[fd.Name.Name]
				isHelper = isHelper && prefix == ""
				if isHelper {
					helpers[fd.Name.Name] = true
				}
				vars := varTypes(fd)
				var walk func(n ast.Node, inChange bool)
				walk = func(n ast.Node, inChange bool) {
					ast.Inspect(n, func(m ast.Node) bool {
						c, ok := m.(*ast.CallExpr)
						if !ok {
							return true
						}
						name, qualified := callName(c)
						if name == "writable" && f != "barrier.go" {
							offenders = append(offenders, fmt.Sprintf("%s:%s calls writable(): use begin()", f, fn))
						}
						if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
							_, entry := changeEntries[exprType(sel.X, vars, fields)+"."+name]
							if entry || name == changeContent {
								walk(c.Fun, inChange)
								for _, a := range c.Args {
									if fl, ok := a.(*ast.FuncLit); ok {
										walk(fl.Body, true)
									} else {
										walk(a, inChange)
									}
								}
								return false
							}
						}
						_, helperCall := barrierHelpers[name]
						helperCall = helperCall && prefix == ""
						write := writeCalls[name] || barrierWrites[name] || barrierWrites[qualified] || helperCall
						if !write || inChange || isHelper {
							return true
						}
						call := name
						if barrierWrites[qualified] {
							call = qualified
						}
						key := fmt.Sprintf("%s:%s:%s", f, fn, call)
						if _, ok := barrierExceptions[key]; ok {
							found[key] = true
							return true
						}
						offenders = append(offenders, key+" changes disk outside a change")
						return true
					})
				}
				walk(fd.Body, false)
			}
		}
	}
	sort.Strings(offenders)
	for _, o := range offenders {
		t.Error(o)
	}
	for k := range barrierExceptions {
		if !found[k] {
			t.Errorf("the barrier's census lists an exception that is gone: %s", k)
		}
	}
	for k := range barrierHelpers {
		if !helpers[k] {
			t.Errorf("the barrier's census lists a helper that is gone: %s", k)
		}
	}
	for k := range changeEntries {
		if !entries[k] && k != "fileGuard.commit" { // an interface method: no declaration of its own
			t.Errorf("the barrier's census lists a change entry that is gone: %s", k)
		}
	}
	if want := []string{"store.go:Store.ChangeContent"}; !slices.Equal(changeContentDecls, want) {
		t.Errorf("%s must be the store's alone, the name the census matches: declared at %v", changeContent, changeContentDecls)
	}
}

// opLink and opUnlink make and remove an index link as an op, for a test
// that sets up an index by hand.
func opLink(s *Store, rel, viewID string) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	return o.link(rel, viewID)
}

func opUnlink(s *Store, rel string) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	return o.unlink(rel)
}

// shortDrain makes SetFollower's drain wait d for the test.
func shortDrain(t *testing.T, d time.Duration) {
	t.Helper()
	old := followerDrainMax
	followerDrainMax = d
	t.Cleanup(func() { followerDrainMax = old })
}

// waitFor fails the test unless ch delivers within the bound.
func waitFor[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(20 * time.Second):
		t.Fatalf("%s: not within 20 s", what)
		var zero T
		return zero
	}
}

// TestBarrierCutsAtTheFreeze: a SaveFile whose body would stream for 15 s is
// in flight (the test holds its body open with a pipe). SetFollower(true)
// returns after the drain bound with the upload still in flight; the upload
// then answers ErrFollower at its rename, leaves neither the file nor its
// temp, and nothing is marked after SetFollower returned.
func TestBarrierCutsAtTheFreeze(t *testing.T) {
	shortDrain(t, 150*time.Millisecond)
	s, r := observed(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	pr, pw := io.Pipe()
	defer pw.Close()
	saved := make(chan error, 1)
	go func() { saved <- s.SaveFile(site, "big.bin", pr) }()
	// The write returns once SaveFile read it: the upload streams.
	if _, err := pw.Write([]byte("first part of a long upload")); err != nil {
		t.Fatal(err)
	}
	frozen := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		s.SetFollower(true)
		frozen <- time.Since(start)
	}()
	took := waitFor(t, "SetFollower", frozen)
	if took < followerDrainMax {
		t.Errorf("SetFollower returned after %v, before the drain bound %v, with an upload in flight", took, followerDrainMax)
	}
	select {
	case err := <-saved:
		t.Fatalf("the upload ended before its body did: %v", err)
	default:
	}
	r.take()
	if _, err := pw.Write([]byte(" and the rest")); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	if err := waitFor(t, "the upload", saved); !errors.Is(err, ErrFollower) {
		t.Fatalf("the upload after the freeze: want ErrFollower, got %v", err)
	}
	for _, name := range []string{"big.bin", "big.bin.sbtmp"} {
		if _, err := os.Lstat(filepath.Join(site.ContentDir(), name)); !os.IsNotExist(err) {
			t.Errorf("%s is left after the refused upload: %v", name, err)
		}
	}
	if got := r.take(); len(got) != 0 {
		t.Errorf("marks after SetFollower returned: %v", got)
	}
}

// TestBarrierCutsAStreamingFileAtTheFreeze: once the freeze has begun, a
// SaveFile still streaming ends at its next chunk, while its body has not
// ended: refused, its temp file gone, nothing marked, and the site lock (a
// switchover's target waits for the site's manifest under it) free again.
// One that ends within the drain is saved and marked as before.
func TestBarrierCutsAStreamingFileAtTheFreeze(t *testing.T) {
	shortDrain(t, 150*time.Millisecond)
	s, r := observed(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	pr, pw := io.Pipe()
	defer pw.Close()
	saved := make(chan error, 1)
	go func() { saved <- s.SaveFile(site, "big.bin", pr) }()
	if _, err := pw.Write([]byte("first part")); err != nil {
		t.Fatal(err)
	}
	r.take()
	s.SetFollower(true)
	// The next chunk is read, and the write stops before it is written; the
	// body goes on.
	if _, err := pw.Write([]byte(" next chunk")); err != nil {
		t.Fatal(err)
	}
	if err := waitFor(t, "the cut", saved); !errors.Is(err, ErrFollower) {
		t.Fatalf("the streaming write after the freeze: want ErrFollower, got %v", err)
	}
	for _, name := range []string{"big.bin", "big.bin.sbtmp"} {
		if _, err := os.Lstat(filepath.Join(site.ContentDir(), name)); !os.IsNotExist(err) {
			t.Errorf("%s is left after the cut: %v", name, err)
		}
	}
	read := make(chan error, 1)
	go func() {
		_, err := s.ReadUnit(SiteUnit(site.ViewID), func() error { return nil })
		read <- err
	}()
	if err := waitFor(t, "the site lock", read); err != nil {
		t.Fatal(err)
	}
	if got := r.take(); len(got) != 0 {
		t.Errorf("marks after the freeze: %v", got)
	}

	// A file that ends while the barrier drains is saved, and marked.
	s.SetFollower(false)
	shortDrain(t, 5*time.Second)
	pr2, pw2 := io.Pipe()
	go func() { saved <- s.SaveFile(site, "small.bin", pr2) }()
	if _, err := pw2.Write([]byte("small")); err != nil {
		t.Fatal(err)
	}
	r.take()
	frozen := make(chan struct{})
	go func() { s.SetFollower(true); close(frozen) }()
	time.Sleep(100 * time.Millisecond)
	if _, err := pw2.Write([]byte(" file")); err != nil {
		t.Fatal(err)
	}
	pw2.Close()
	if err := waitFor(t, "the small file", saved); err != nil {
		t.Fatalf("a file that ended within the drain: %v", err)
	}
	waitFor(t, "SetFollower", frozen)
	if b, err := os.ReadFile(filepath.Join(site.ContentDir(), "small.bin")); err != nil || string(b) != "small file" {
		t.Errorf("small.bin = %q, %v", b, err)
	}
	if got := r.take(); !slices.Contains(got, SiteUnit(site.ViewID)) {
		t.Errorf("marks %v, want the site's", got)
	}
}

// TestSetFollowerWaitsForShortOps: an Update holding the site lock when
// SetFollower(true) is called finishes, and marks, before SetFollower
// returns.
func TestSetFollowerWaitsForShortOps(t *testing.T) {
	s, r := observed(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	r.take()
	inside, release := make(chan struct{}), make(chan struct{})
	updated := make(chan error, 1)
	go func() {
		updated <- s.Update(site, func(m *Meta) error {
			close(inside)
			<-release
			m.Name = "finished"
			return nil
		})
	}()
	waitFor(t, "the Update", inside)
	draining := make(chan struct{})
	onFollowerDrain = func() { close(draining) }
	t.Cleanup(func() { onFollowerDrain = nil })
	frozen := make(chan []string, 1)
	go func() {
		s.SetFollower(true)
		frozen <- r.take()
	}()
	waitFor(t, "SetFollower's drain", draining)
	close(release)
	marks := waitFor(t, "SetFollower", frozen)
	if !contains(marks, SiteUnit(site.ViewID)) {
		t.Errorf("the Update's mark was not made before SetFollower returned: %v", marks)
	}
	if err := waitFor(t, "the Update's result", updated); err != nil {
		t.Fatalf("the Update in flight: %v", err)
	}
	got, err := s.ByViewID(site.ViewID)
	if err != nil || got.Meta.Name != "finished" {
		t.Fatalf("the Update in flight did not land: %v %q", err, got.Meta.Name)
	}
}

// TestRefusedWriteMarksNothing: in follower mode, these writes change
// nothing and mark nothing; RecordViews returns nothing and leaves the
// stats file as it was.
func TestRefusedWriteMarksNothing(t *testing.T) {
	s, r := observed(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveFile(site, "index.html", strings.NewReader("hi")); err != nil {
		t.Fatal(err)
	}
	s.RecordView(site)
	s.SetFollower(true)
	r.take()
	before := storetest.Take(t, s.Root(), storetest.Options{})
	stats, err := os.ReadFile(statsPath(site.dir))
	if err != nil {
		t.Fatal(err)
	}
	for name, fn := range map[string]func() error{
		"Update":    func() error { return s.Update(site, func(m *Meta) error { m.Name = "x"; return nil }) },
		"SaveFile":  func() error { return s.SaveFile(site, "new.txt", strings.NewReader("x")) },
		"Delete":    func() error { return s.Delete(site) },
		"AddDomain": func() error { return s.AddDomain(site, "refused.example.org") },
	} {
		if err := fn(); !errors.Is(err, ErrFollower) {
			t.Errorf("%s in follower mode: want ErrFollower, got %v", name, err)
		}
	}
	s.RecordViews(site, 5)
	if diff := storetest.Diff(before, storetest.Take(t, s.Root(), storetest.Options{})); len(diff) != 0 {
		t.Errorf("refused writes changed the tree:\n%s", strings.Join(diff, "\n"))
	}
	if after, _ := os.ReadFile(statsPath(site.dir)); string(after) != string(stats) {
		t.Errorf("RecordViews changed stats.json: %s -> %s", stats, after)
	}
	if got := r.take(); len(got) != 0 {
		t.Errorf("refused writes marked %v", got)
	}
}

// TestBarrierNeverClosesOnASingleInstance: without SetFollower, 10 000
// writes from several goroutines are all made.
func TestBarrierNeverClosesOnASingleInstance(t *testing.T) {
	s := newTestStore(t)
	const sites, per = 4, 2500
	var all []*Site
	for i := 0; i < sites; i++ {
		site, _, err := s.Create()
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, site)
	}
	var wg sync.WaitGroup
	var refused atomic.Int64
	for _, site := range all {
		wg.Add(1)
		go func(site *Site) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				if i%10 == 0 {
					if err := s.Update(site, func(m *Meta) error { m.Name = fmt.Sprint(i); return nil }); err != nil {
						refused.Add(1)
					}
					continue
				}
				s.RecordViews(site, 1)
			}
		}(site)
	}
	wg.Wait()
	if n := refused.Load(); n != 0 {
		t.Fatalf("%d writes refused on a single instance", n)
	}
	for _, site := range all {
		if v := s.Stats(site).Views; v != per*9/10 {
			t.Errorf("site %s counted %d views, want %d", site.ViewID, v, per*9/10)
		}
	}
	if s.bar.closing.Load() || s.bar.freezing.Load() || s.bar.inflight.Load() != 0 || s.bar.active.Load() != 0 {
		t.Errorf("the barrier is not open and idle: closing %v freezing %v inflight %d active %d",
			s.bar.closing.Load(), s.bar.freezing.Load(), s.bar.inflight.Load(), s.bar.active.Load())
	}
}

// BenchmarkBarrier records what the barrier costs a write: an empty op with
// one change, alone and from every CPU at once.
func BenchmarkBarrier(b *testing.B) {
	s, err := New(b.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		b.Fatal(err)
	}
	nop := func() error { return nil }
	b.Run("op", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			o, err := s.begin()
			if err != nil {
				b.Fatal(err)
			}
			o.change(nop)
			o.done()
		}
	})
	b.Run("op-parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				o, err := s.begin()
				if err != nil {
					b.Error(err)
					return
				}
				o.change(nop)
				o.done()
			}
		})
	})
	site, _, err := s.Create()
	if err != nil {
		b.Fatal(err)
	}
	// Writes that are older than the barrier: their allocations compare
	// with a store without it (the op adds none).
	b.Run("WithLock", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			s.WithLock(site.ViewID, nop)
		}
	})
	b.Run("RecordView", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			s.RecordView(site)
		}
	})
	b.Run("SaveFile", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := s.SaveFile(site, "a.txt", strings.NewReader("hello")); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// TestSetFollowerCancelsPushes: a registered push is cancelled, and
// SetFollower(true) returns only after its end, whose mark is made by then.
// The end is held, once it let its waiters go, until SetFollower returned
// and the marks were read: a mark made after that point would be lost.
// BeginGitWrite then answers ErrFollower.
func TestSetFollowerCancelsPushes(t *testing.T) {
	s, r := observed(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	r.take()
	cancelled := make(chan struct{})
	var once sync.Once
	end, err := s.BeginGitWrite(site, func() { once.Do(func() { close(cancelled) }) })
	if err != nil {
		t.Fatal(err)
	}
	followed := make(chan struct{}) // SetFollower returned and the marks were read
	afterGitEnd = func() {
		select {
		case <-followed:
		case <-time.After(20 * time.Second):
		}
	}
	t.Cleanup(func() { afterGitEnd = nil })
	ended := make(chan struct{})
	go func() {
		<-cancelled // git dies of the cancel
		end()
		close(ended)
	}()
	marks := make(chan []string, 1)
	go func() {
		s.SetFollower(true)
		marks <- r.take()
		close(followed)
	}()
	got := waitFor(t, "SetFollower", marks)
	waitFor(t, "the push's end", ended)
	select {
	case <-cancelled:
	default:
		t.Fatal("the push was not cancelled")
	}
	if !slices.Contains(got, SiteGitUnit(site.ViewID)) {
		t.Errorf("when SetFollower returned, the push's end was not marked: marks %v", got)
	}
	if late := r.take(); len(late) != 0 {
		t.Errorf("marked after SetFollower returned: %v", late)
	}
	if _, err := s.BeginGitWrite(site, func() {}); !errors.Is(err, ErrFollower) {
		t.Errorf("BeginGitWrite in follower mode: want ErrFollower, got %v", err)
	}
}

// TestWriteCheckRefuses: a write check that answers an error refuses the
// next write with it, at begin and at change; nil passes.
func TestWriteCheckRefuses(t *testing.T) {
	s, r := observed(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	errGone := fmt.Errorf("%w: this node is no longer the writer", ErrFollower)
	var refuse atomic.Bool
	s.SetWriteCheck(func() error {
		if refuse.Load() {
			return errGone
		}
		return nil
	})
	if err := s.Update(site, func(m *Meta) error { m.Name = "one"; return nil }); err != nil {
		t.Fatalf("a passing check refused: %v", err)
	}
	refuse.Store(true)
	r.take()
	if err := s.Update(site, func(m *Meta) error { m.Name = "two"; return nil }); !errors.Is(err, errGone) {
		t.Errorf("at begin: want the check's error, got %v", err)
	}
	refuse.Store(false)
	// The check starts refusing between begin and the change.
	if err := s.Update(site, func(m *Meta) error { refuse.Store(true); m.Name = "three"; return nil }); !errors.Is(err, errGone) {
		t.Errorf("at change: want the check's error, got %v", err)
	}
	if got := r.take(); len(got) != 0 {
		t.Errorf("refused writes marked %v", got)
	}
	if got, _ := s.ByViewID(site.ViewID); got.Meta.Name != "one" {
		t.Errorf("a refused write landed: name %q", got.Meta.Name)
	}
	s.SetWriteCheck(nil)
	if err := s.Update(site, func(m *Meta) error { m.Name = "four"; return nil }); err != nil {
		t.Fatalf("with no check: %v", err)
	}
}

// TestPruneDanglingLinksMarks: two dangling links are pruned and their two
// index units marked. In follower mode the prune is ErrFollower and removes
// nothing.
func TestPruneDanglingLinksMarks(t *testing.T) {
	s, r := observed(t)
	var gone []*Site
	for i := 0; i < 2; i++ {
		site, _, err := s.Create()
		if err != nil {
			t.Fatal(err)
		}
		gone = append(gone, site)
	}
	if _, _, err := s.Create(); err != nil { // stays: its link is not dangling
		t.Fatal(err)
	}
	for _, site := range gone {
		if err := os.RemoveAll(site.dir); err != nil { // out of band: the links dangle
			t.Fatal(err)
		}
	}
	r.take()
	n, err := s.PruneDanglingLinks()
	if err != nil || n != 2 {
		t.Fatalf("PruneDanglingLinks: %d, %v; want 2, nil", n, err)
	}
	sameSet(t, "PruneDanglingLinks", r.take(), want(
		IndexUnit(editIndexName+"/"+gone[0].EditID), IndexUnit(editIndexName+"/"+gone[1].EditID)))
	for _, site := range gone {
		if linkExists(filepath.Join(s.editIndexDir(), site.EditID)) {
			t.Errorf("the dangling link of %s is still there", site.ViewID)
		}
	}

	third, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(third.dir); err != nil {
		t.Fatal(err)
	}
	s.SetFollower(true)
	r.take()
	if _, err := s.PruneDanglingLinks(); !errors.Is(err, ErrFollower) {
		t.Errorf("in follower mode: want ErrFollower, got %v", err)
	}
	if !linkExists(filepath.Join(s.editIndexDir(), third.EditID)) {
		t.Error("a follower pruned a link")
	}
	if got := r.take(); len(got) != 0 {
		t.Errorf("a refused prune marked %v", got)
	}
}

// TestFollowerAllSitesWithoutSitesFolder: a follower whose data folder has
// no sites/ yet lists no sites, without an error.
func TestFollowerAllSitesWithoutSitesFolder(t *testing.T) {
	s, err := NewFollower(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	sites, err := s.AllSites()
	if err != nil || len(sites) != 0 {
		t.Fatalf("AllSites on an empty follower: %v, %v", sites, err)
	}
}

// TestBorrowedLockMarksItsChange: a staged write whose caller holds the
// site lock through WithLock (WebDAV) is marked at the caller's release,
// also when the freeze began in between.
func TestBorrowedLockMarksItsChange(t *testing.T) {
	shortDrain(t, 50*time.Millisecond)
	s, r := observed(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	r.take()
	err = s.WithLock(site.ViewID, func() error {
		f, err := s.OpenStaged(site, "dav.txt", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644, true)
		if err != nil {
			return err
		}
		if _, err := f.Write([]byte("dav")); err != nil {
			return err
		}
		return f.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	sameSet(t, "a staged write under WithLock", r.take(), want(SiteUnit(site.ViewID)))

	// The freeze begins while the caller still holds the lock its staged
	// write borrowed: the mark comes at the release, before SetFollower
	// returns.
	draining := make(chan struct{})
	onFollowerDrain = func() { close(draining) }
	t.Cleanup(func() { onFollowerDrain = nil })
	frozen := make(chan []string, 1)
	err = s.WithLock(site.ViewID, func() error {
		f, err := s.OpenStaged(site, "dav2.txt", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644, true)
		if err != nil {
			return err
		}
		if _, err := f.Write([]byte("dav")); err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		go func() {
			s.SetFollower(true)
			frozen <- r.take()
		}()
		waitFor(t, "SetFollower's drain", draining)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sameSet(t, "a staged write under WithLock as the freeze began", waitFor(t, "SetFollower", frozen), want(SiteUnit(site.ViewID)))
}

// TestChangeContentIsCutByTheFreeze: a change made through ChangeContent is
// marked, with or without the caller's WithLock, and the mark of one made
// inside a WithLock that is still held as the freeze begins comes before
// SetFollower(true) returns. One tried once the freeze began, or after it,
// is refused with ErrFollower: fn does not run and nothing is marked.
func TestChangeContentIsCutByTheFreeze(t *testing.T) {
	shortDrain(t, 50*time.Millisecond)
	ran := errors.New("fn ran")
	mkdir := func(site *Site, name string) func() error {
		return func() error { return os.Mkdir(filepath.Join(site.ContentDir(), name), 0o755) }
	}

	t.Run("open", func(t *testing.T) {
		s, r := observed(t)
		site, _, err := s.Create()
		if err != nil {
			t.Fatal(err)
		}
		r.take()
		if err := s.ChangeContent(site, false, mkdir(site, "a")); err != nil {
			t.Fatal(err)
		}
		sameSet(t, "a change without the site lock", r.take(), want(SiteUnit(site.ViewID)))
		err = s.WithLock(site.ViewID, func() error {
			if err := s.ChangeContent(site, true, mkdir(site, "b")); err != nil {
				return err
			}
			if got := r.take(); len(got) != 0 {
				t.Errorf("a change under WithLock marked %v before the lock's release", got)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		sameSet(t, "a change under WithLock", r.take(), want(SiteUnit(site.ViewID)))
	})

	// The change runs inside a WithLock that is still held as the freeze
	// begins: it is marked at the release, before SetFollower returns.
	t.Run("held as the freeze begins", func(t *testing.T) {
		s, r := observed(t)
		site, _, err := s.Create()
		if err != nil {
			t.Fatal(err)
		}
		r.take()
		draining := make(chan struct{})
		onFollowerDrain = func() { close(draining) }
		t.Cleanup(func() { onFollowerDrain = nil })
		frozen := make(chan []string, 1)
		err = s.WithLock(site.ViewID, func() error {
			if err := s.ChangeContent(site, true, mkdir(site, "c")); err != nil {
				return err
			}
			go func() {
				s.SetFollower(true)
				frozen <- r.take()
			}()
			waitFor(t, "SetFollower's drain", draining)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		sameSet(t, "a change under WithLock as the freeze began", waitFor(t, "SetFollower", frozen), want(SiteUnit(site.ViewID)))
	})

	// The change is tried inside a WithLock that began before the freeze,
	// once the freeze began: refused, and fn does not run. (The WithLock's
	// own release still marks the site: SetFollower waits for it in the
	// drain, before the freeze, as for any write that took the lock.)
	t.Run("tried as the freeze runs", func(t *testing.T) {
		s, r := observed(t)
		site, _, err := s.Create()
		if err != nil {
			t.Fatal(err)
		}
		r.take()
		draining := make(chan struct{})
		onFollowerDrain = func() { close(draining) }
		t.Cleanup(func() { onFollowerDrain = nil })
		frozen := make(chan []string, 1)
		err = s.WithLock(site.ViewID, func() error {
			go func() {
				s.SetFollower(true)
				frozen <- r.take()
			}()
			waitFor(t, "SetFollower's drain", draining)
			for _, held := range []bool{true, false} {
				if err := s.ChangeContent(site, held, func() error { return ran }); !errors.Is(err, ErrFollower) {
					t.Errorf("ChangeContent(lockHeld %v) as the freeze runs: want ErrFollower, got %v", held, err)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, "SetFollower", frozen)
		if got := r.take(); len(got) != 0 {
			t.Errorf("marked after SetFollower returned: %v", got)
		}
	})

	t.Run("after the freeze", func(t *testing.T) {
		s, r := observed(t)
		site, _, err := s.Create()
		if err != nil {
			t.Fatal(err)
		}
		s.SetFollower(true)
		r.take()
		for _, held := range []bool{true, false} {
			if err := s.ChangeContent(site, held, func() error { return ran }); !errors.Is(err, ErrFollower) {
				t.Errorf("ChangeContent(lockHeld %v) after the freeze: want ErrFollower, got %v", held, err)
			}
		}
		if got := r.take(); len(got) != 0 {
			t.Errorf("a refused change marked %v", got)
		}
	})
}

// warnings collects the WARN records a test's code logs, and signals each.
type warnings struct {
	mu   sync.Mutex
	recs []slog.Record
	seen chan struct{}
}

func (w *warnings) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }
func (w *warnings) WithAttrs([]slog.Attr) slog.Handler           { return w }
func (w *warnings) WithGroup(string) slog.Handler                { return w }

func (w *warnings) Handle(_ context.Context, r slog.Record) error {
	w.mu.Lock()
	w.recs = append(w.recs, r.Clone())
	w.mu.Unlock()
	select {
	case w.seen <- struct{}{}:
	default:
	}
	return nil
}

// captureWarnings routes the default logger to a collector for the test.
func captureWarnings(t *testing.T) *warnings {
	t.Helper()
	w := &warnings{seen: make(chan struct{}, 1)}
	old := slog.Default()
	slog.SetDefault(slog.New(w))
	t.Cleanup(func() { slog.SetDefault(old) })
	return w
}

// TestFreezeWarnsWhenItWaits: a freeze that waits longer than
// freezeWarnAfter for the changes running says so once, with their count
// and no path, and still waits for them.
func TestFreezeWarnsWhenItWaits(t *testing.T) {
	old := freezeWarnAfter
	freezeWarnAfter = 20 * time.Millisecond
	t.Cleanup(func() { freezeWarnAfter = old })
	shortDrain(t, 20*time.Millisecond)
	s, r := observed(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	r.take()
	w := captureWarnings(t)
	const msg = "store: the freeze still waits for writes that changed the site to finish"
	frozen := make(chan []string, 1)
	err = s.WithLock(site.ViewID, func() error {
		// a change under the lock: the freeze waits for its release
		if err := s.ChangeContent(site, true, func() error {
			return os.Mkdir(filepath.Join(site.ContentDir(), "kept"), 0o755)
		}); err != nil {
			return err
		}
		go func() {
			s.SetFollower(true)
			frozen <- r.take()
		}()
		for {
			select {
			case <-w.seen:
			case <-time.After(20 * time.Second):
				t.Fatal("the freeze never said it waits")
			}
			w.mu.Lock()
			said := slices.ContainsFunc(w.recs, func(rec slog.Record) bool { return rec.Message == msg })
			w.mu.Unlock()
			if said {
				break
			}
		}
		select {
		case <-frozen:
			t.Fatal("SetFollower returned while a change still held the site lock")
		default:
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sameSet(t, "the change the freeze waited for", waitFor(t, "SetFollower", frozen), want(SiteUnit(site.ViewID)))
	w.mu.Lock()
	defer w.mu.Unlock()
	var said []slog.Record
	for _, rec := range w.recs {
		if rec.Message == msg {
			said = append(said, rec)
		}
	}
	if len(said) != 1 {
		t.Fatalf("the freeze said it waits %d times, want once", len(said))
	}
	attrs := map[string]string{}
	said[0].Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	if attrs["changes"] != "1" || attrs["waited"] != freezeWarnAfter.String() || len(attrs) != 2 {
		t.Errorf("the freeze's warning: %v, want the count of changes and the wait only", attrs)
	}
	for k, v := range attrs {
		if strings.Contains(v, site.ViewID) || strings.Contains(v, s.Root()) {
			t.Errorf("the freeze's warning names a path: %s=%s", k, v)
		}
	}
}

// TestUnmarkedReleaseAfterTheFreeze: a lock released with no change, by an
// op that began before the freeze, makes no mark once the freeze began.
func TestUnmarkedReleaseAfterTheFreeze(t *testing.T) {
	shortDrain(t, 50*time.Millisecond)
	s, r := observed(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	inside, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.Update(site, func(m *Meta) error {
			close(inside)
			<-release
			return errors.New("nothing to do")
		})
	}()
	waitFor(t, "the Update", inside)
	frozen := make(chan struct{})
	go func() { s.SetFollower(true); close(frozen) }()
	waitFor(t, "SetFollower", frozen)
	r.take()
	close(release)
	waitFor(t, "the Update", done)
	if got := r.take(); len(got) != 0 {
		t.Errorf("a release after the freeze marked %v", got)
	}
}
