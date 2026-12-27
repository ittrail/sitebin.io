//go:build ee

package dbreplica

import (
	"fmt"
	"os"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Dir holds this node's records and replicas, one folder per site and in it
// one per database folder. Like everything below cluster/node it is never
// replicated and in no backup.
const Dir = nodeDir + "/replicas"

const (
	// nodeDir is there while this folder is a cluster's node. Nothing here
	// makes it: whoever still writes after the node left must fail.
	nodeDir    = "cluster/node"
	recordName = "state.json"
	// offName is the operator's switch for one site. It lies beside the
	// folders of the site's databases; a project's folder may be called "off",
	// but none begins with a dot.
	offName = ".off"
	// nowhere is DataPath's answer to a bad name: below Dir, and never the
	// place of a site.
	nowhere = Dir + "/.invalid/data"
)

var (
	siteRe    = regexp.MustCompile(`^[a-z2-7]{26}$`)
	serviceRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	dataRe    = regexp.MustCompile(`^d-[0-9a-f]{8}$`)
	copyRe    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,63}$`)
	uuidRe    = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
)

// ValidSite reports whether s is a site id.
func ValidSite(s string) bool { return siteRe.MatchString(s) }

// ValidService reports whether s can be the name of a project's service.
func ValidService(s string) bool { return serviceRe.MatchString(s) }

// ValidFolder reports whether name can be a folder in the root of a site's
// files that a service mounts. It is store.ValidVolumeFolder's rule, which this package does not
// import; a test holds the two together. It also refuses a name that is not
// UTF-8: a record could not keep it, and no compose file can name one.
func ValidFolder(name string) bool {
	if name == "" || len(name) > 255 || !utf8.ValidString(name) {
		return false
	}
	if name[0] == '.' || strings.ContainsAny(name, `/\`) || len(name) > 1 && name[1] == ':' {
		return false
	}
	if strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return false
	}
	switch strings.ToLower(name) {
	case "_sitebin", "_raw", "meta.json":
		return false
	}
	return true
}

// DataPath is the slash path, relative to the data directory, of one copy of
// a database: data is a record's Data, or the name of another copy beside it,
// which is 1 to 64 letters, digits and hyphens and begins with no hyphen.
//
// With any other name, or a bad site or folder, the answer is a path that
// belongs to no site, so nobody's data is touched by mistake. It is the same
// path for all of them and it is not an error by itself: a removal finds
// nothing there, and whoever makes it has a folder that no record leads to.
// Check a name that comes from elsewhere before.
func DataPath(site, folder, data string) string {
	if !ValidSite(site) || !ValidFolder(folder) || !copyRe.MatchString(data) {
		return nowhere
	}
	return path.Join(Dir, site, folder, data)
}

func recordPath(site, folder string) string { return path.Join(Dir, site, folder, recordName) }

// open checks the names and opens the data directory. Every read, write and
// removal goes through the root it returns, so no link leads out of the data
// directory, also for a command that runs as root. A data directory that is
// not there is an error: it says nothing about replicas.
func open(dataDir, site string, folder ...string) (*os.Root, error) {
	if !ValidSite(site) {
		return nil, fmt.Errorf("dbreplica: %q is not a site id", site)
	}
	for _, f := range folder {
		if !ValidFolder(f) {
			return nil, fmt.Errorf("dbreplica: %q is not a folder name", f)
		}
	}
	return os.OpenRoot(dataDir)
}
