//go:build ee

package dbreplica

import (
	"os"
	"path"
	"strings"
	"time"
)

// HeldFolder is one database folder of a site that is not completely in the
// site's files here.
type HeldFolder struct {
	Folder string
	Reason Reason    // ReasonTakingOver, ReasonUnreadable, or one of NoCopyHere
	Since  time.Time // from the record, so that a restart does not begin it again; zero when it says none
}

// Held names the folders of a site whose database is not completely in the
// site's files here, sorted: every one with a record, except where the record
// says that the files are complete and in use. A replica that can be taken over
// is there; one that its record only names is no copy. A record that cannot be
// read counts, as ReasonUnreadable; its Since is when its file was last written.
//
// An error means that nobody knows, and never that nothing is held.
func Held(dataDir, site string) ([]HeldFolder, error) {
	root, err := open(dataDir, site)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	names, err := folders(root, path.Join(Dir, site), ValidFolder)
	if err != nil {
		return nil, err
	}
	var out []HeldFolder
	for _, folder := range names {
		r, ok, err := load(root, site, folder)
		switch {
		case err != nil:
			out = append(out, HeldFolder{Folder: folder, Reason: ReasonUnreadable, Since: writtenAt(root, recordPath(site, folder))})
		case ok && r.Use == UseReplica:
			reason := ReasonTakingOver
			if there, err := isFolder(root, path.Join(Dir, site, folder, r.Data)); err != nil {
				return nil, err
			} else if !there {
				reason = ReasonNoCopy
			}
			out = append(out, HeldFolder{Folder: folder, Reason: reason, Since: r.Since})
		case ok && !r.Files:
			out = append(out, HeldFolder{Folder: folder, Reason: NoCopyHere(r.Reason), Since: r.Since})
		}
	}
	return out, nil
}

// NoCopyHere is why a database is not complete in the site's files, from its
// record: what whoever has to decide about its copies must know, or else only that
// this node has none.
func NoCopyHere(why Reason) Reason {
	if why == ReasonOlderVersion || why == ReasonInterrupted {
		return why
	}
	return ReasonNoCopy
}

// isFolder reports whether rel is a folder.
func isFolder(root *os.Root, rel string) (is bool, err error) {
	there, err := present(root, rel, func() error {
		fi, err := root.Lstat(rel)
		is = err == nil && fi.IsDir()
		return err
	})
	return there && is, err
}

// writtenAt is when rel was last written, zero when that cannot be told.
func writtenAt(root *os.Root, rel string) time.Time {
	fi, err := root.Lstat(rel)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

// databasePaths is where the server of an image keeps its data in the
// container. It is the catalogue's DataPaths, to which this package has no
// access; a test there holds the two together. PostgreSQL keeps its data one
// level deeper, or, when the service sets PGDATA, where its images kept it
// before version 18: without PGDATA a project that mounts a folder there is
// refused.
var databasePaths = map[string][]string{
	"mysql-8.4":          {"/var/lib/mysql"},
	"alpine-postgres-18": {"/var/lib/postgresql/18/docker", "/var/lib/postgresql/data"},
}

// databaseMarks are files that a server of an image has in its data folder from
// its first start on.
var databaseMarks = map[string][]string{
	"mysql-8.4":          {"ibdata1", databaseFile},
	"alpine-postgres-18": {"PG_VERSION"},
}

// HasDatabase reports whether folder, a slash path below root, has the data of a
// database server as a project may have mounted it: in itself, or as deep in it as
// the image has it below the mount. It follows no link below folder.
func HasDatabase(root *os.Root, folder string) (bool, error) {
	for image, paths := range databasePaths {
		for _, p := range paths {
			for target := p; target != "/"; target = path.Dir(target) {
				dir, ok, err := folderBelow(root, folder, strings.TrimPrefix(p[len(target):], "/"))
				if err != nil {
					return false, err
				} else if !ok {
					continue
				}
				for _, mark := range databaseMarks[image] {
					if is, err := isFile(root, path.Join(dir, mark)); is || err != nil {
						return is, err
					}
				}
			}
		}
	}
	return false, nil
}

// folderBelow is the folder sub in dir, "" for dir itself, and whether it and
// every one on the way is a folder.
func folderBelow(root *os.Root, dir, sub string) (string, bool, error) {
	if sub == "" {
		return dir, true, nil
	}
	for name := range strings.SplitSeq(sub, "/") {
		dir = path.Join(dir, name)
		if is, err := isFolder(root, dir); !is || err != nil {
			return "", false, err
		}
	}
	return dir, true, nil
}

// isFile reports whether rel is a regular file that is not empty.
func isFile(root *os.Root, rel string) (is bool, err error) {
	there, err := present(root, rel, func() error {
		fi, err := root.Lstat(rel)
		is = err == nil && fi.Mode().IsRegular() && fi.Size() > 0
		return err
	})
	return there && is, err
}

// DataFolder is the root folder of a site that holds the database of a
// service, from what meta.json says of the service: the image's name in the
// catalogue, and its volumes as "db:/var/lib/mysql", with or without ":ro".
// ok is false for an image without a database, and for a service whose database
// lies in no folder of the site. That includes a PostgreSQL whose PGDATA names
// a place of its own: meta.json does not have a service's environment.
func DataFolder(image string, volumes []string) (folder string, ok bool) {
	longest := ""
	for _, v := range volumes {
		name, target, _ := strings.Cut(strings.TrimPrefix(v, "./"), ":")
		target, _, _ = strings.Cut(target, ":")
		if target == "" || len(target) <= len(longest) || !ValidFolder(name) {
			continue
		}
		for _, p := range databasePaths[image] {
			if p == target || strings.HasPrefix(p, target+"/") {
				folder, longest = name, target
			}
		}
	}
	return folder, longest != ""
}
