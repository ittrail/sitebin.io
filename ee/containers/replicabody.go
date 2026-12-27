//go:build ee

package containers

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/dbexec"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// A replica has a container of its own on a follower, and before that another
// one makes its empty data folder. Both run the image, the settings and the
// config files of the service whose data they replicate, held by the same
// limits; everything else of the project stays away from them.

// Labels of a replica's containers and network. They do not have labelManaged,
// so applying or removing a project never touches them. They have labelNode,
// labelSite and labelService too.
const (
	labelReplica = "io.sitebin.replica"
	labelFolder  = "io.sitebin.folder"
	// labelReplicaConfig is a hash of what the replica's container was made
	// from: with another one it is made again.
	labelReplicaConfig = "io.sitebin.replica-config"
)

const (
	// replicaHost is a replica's hostname. Docker answers for hostnames as it
	// does for aliases, in the network whose name sorts first, so with the
	// service's name the replica could be taken for the primary.
	replicaHost = "sitebin-replica"
	// emptyFolder are the options of the empty folder a container gets in the
	// place of one that is not on this node.
	emptyFolder = "ro,nosuid,nodev,noexec,size=4k,mode=0555"
)

// replicaName is the name of a replica's container and of its network. No
// service has a name with "_" in it, so none has a container of this name.
func replicaName(site, service, node string) string {
	return containerName(site, service) + "_replica-" + node[:min(len(node), 8)]
}

// replicaInitName is the name of the container that makes its data folder.
func replicaInitName(site, service, node string) string {
	return replicaName(site, service, node) + "_init"
}

// noReplicaError says that a service, as it is set up, can have no replica.
type noReplicaError struct {
	Reason dbreplica.Reason
	detail string
}

func (e *noReplicaError) Error() string { return "no replica: " + e.detail }

// replicaBody is the container of the replica rec describes. It starts mysqld
// and nothing else: on a folder without a database it fails, and does not
// make a new one. It never starts by itself, or nobody could see how it ended.
func (m *ReplicaManager) replicaBody(site string, sv Service, rec dbreplica.Record, lim ext.ContainerLimits) (CreateBody, error) {
	b, logOff, err := m.serverBody(site, sv, rec.Folder, rec.Data, lim)
	if err != nil {
		return CreateBody{}, err
	}
	b.Cmd = append(b.Cmd, dbreplica.ReplicaFlags(m.cfg.Node, logOff)...)
	b.HostConfig.NetworkMode = replicaName(site, sv.Name, m.cfg.Node)
	j, err := json.Marshal(b)
	if err != nil {
		return CreateBody{}, err
	}
	sum := sha256.Sum256(j)
	b.Labels[labelReplicaConfig] = hex.EncodeToString(sum[:])
	return b, nil
}

// initBody is the container that makes an empty database in the folder data,
// which only an end with 0 makes usable. It has the service's settings,
// because some of them can never be changed afterwards, and no network.
func (m *ReplicaManager) initBody(site string, sv Service, data string, lim ext.ContainerLimits) (CreateBody, error) {
	b, logOff, err := m.serverBody(site, sv, "", data, lim)
	if err != nil {
		return CreateBody{}, err
	}
	b.Cmd = append(b.Cmd, dbreplica.PrimaryFlags(m.cfg.Node, logOff)...)
	b.Cmd = append(b.Cmd, dbreplica.TimeZoneFlag, "--initialize-insecure")
	b.HostConfig.NetworkMode = "none"
	return b, nil
}

// serverBody is what the two containers share, for the copy data of the
// database in folder, or in whichever the service mounts with "". Its command
// has the service's own settings only, and logOff says that they switch the
// binary log off.
//
// The compose file and the files it names come from another node and from the
// site's owner. So each piece is checked here again: the image is one of this
// node's catalogue (Parse), the command starts mysqld, no mount leads out of
// the data directory or covers what is Sitebin's.
func (m *ReplicaManager) serverBody(site string, sv Service, folder, data string, lim ext.ContainerLimits) (b CreateBody, logOff bool, err error) {
	img := sv.Image
	fail := func(err error) (CreateBody, bool, error) {
		return CreateBody{}, false, fmt.Errorf("service %s: %w", sv.Name, err)
	}
	switch {
	case !dbreplica.ValidSite(site) || !dbreplica.ValidService(sv.Name):
		return CreateBody{}, false, fmt.Errorf("%q and %q name no site's service", site, sv.Name)
	case img.Database == dbexec.Postgres:
		return fail(&noReplicaError{dbreplica.ReasonPostgres, "it runs PostgreSQL"})
	case img.Database != dbexec.MySQL:
		return fail(errors.New("it runs no database"))
	case lim.MemoryMB <= 0 || lim.CPUs <= 0 || lim.Pids <= 0:
		return fail(errors.New("its limits are not known")) // 0 would be none
	}
	args, logOff, err := serverSettings(sv)
	if err != nil {
		return fail(err)
	}
	mounts, tmpfs, err := m.serverMounts(site, sv, folder, data)
	if err != nil {
		return fail(err)
	}
	if err := writesElsewhere(sv, args); err != nil {
		return fail(err)
	}
	b = CreateBody{
		Image:    img.Ref(),
		Hostname: replicaHost,
		// The primary's, and never the image's own: a promotion moves the
		// folder to where the primary's is, and Linux lets only its owner.
		User:       fmt.Sprintf("%d:%d", m.uid, m.gid),
		Entrypoint: []string{"/usr/sbin/mysqld"},
		Cmd:        args,
		WorkingDir: workingDir(sv),
		Labels: map[string]string{
			labelReplica: "true", labelNode: m.cfg.Node, labelSite: site,
			labelService: sv.Name, labelFolder: dataVolume(sv).Folder,
		},
		HostConfig: hostConfig(lim, m.cfg.Runtime, mounts, tmpfs),
	}
	b.HostConfig.RestartPolicy = RestartPolicy{Name: "no"}
	return b, logOff, nil
}

// dataVolume is the volume a database service has its data in, or none.
func dataVolume(sv Service) Volume {
	i := slices.IndexFunc(sv.Volumes, func(v Volume) bool { return v.Target == sv.Image.DataDir })
	if i < 0 {
		return Volume{}
	}
	return sv.Volumes[i]
}

// serverMounts are the mounts and the scratch folders: the replica's own data,
// the service's other folders read-only from this node's copy of the site, and
// the account's file.
func (m *ReplicaManager) serverMounts(site string, sv Service, folder, data string) ([]Mount, map[string]string, error) {
	own := dataVolume(sv).Folder
	switch {
	case own == "":
		return nil, nil, &noReplicaError{dbreplica.ReasonNoVolume, "its data is in no folder"}
	case folder != "" && folder != own:
		return nil, nil, fmt.Errorf("its data is in the folder %s and the replica is of %s", own, folder)
	}
	rel := dbreplica.DataPath(site, own, data)
	beside := path.Join(dbreplica.Dir, site, own)
	if path.Dir(rel) != beside || !strings.HasPrefix(data, "d-") {
		return nil, nil, fmt.Errorf("%q names no replica's data", data)
	}
	if here, err := m.folderHere(beside, data); err != nil || !here {
		return nil, nil, fmt.Errorf("the replica's data folder %s cannot be used: %w", data, cmp.Or(err, error(fs.ErrNotExist)))
	}
	mount := m.mountPoint()
	mounts := []Mount{mount.mountFor(rel, sv.Image.DataDir, false)}
	tmpfs := maps.Clone(sv.Image.Tmpfs)
	for _, v := range sv.Volumes {
		if v.Target == sv.Image.DataDir {
			continue
		}
		at := inImage(v.Target)
		if _, scratch := sv.Image.Tmpfs[at]; scratch {
			continue // the server has to write there, and only the primary may write to the project's folder
		}
		for _, p := range append([]string{sv.Image.DataDir, path.Dir(dbreplica.InitFile), path.Dir(replicaSocket)}, programFolders...) {
			if within(at, p) || within(p, at) {
				return nil, nil, &noReplicaError{dbreplica.ReasonMountInTheWay, fmt.Sprintf("its mount at %s is in the way of %s", v.Target, p)}
			}
		}
		files := path.Join("sites", site, "files")
		switch here, err := m.folderHere(files, v.Folder); {
		case err != nil:
			return nil, nil, fmt.Errorf("volume %s: %w", v.Folder, err)
		case here:
			mounts = append(mounts, mount.mountFor(path.Join(files, v.Folder), v.Target, true))
		default:
			// The writer makes a folder that is missing. A follower must not,
			// and its copy has no folder without a file in it.
			tmpfs[v.Target] = emptyFolder
		}
	}
	if err := m.writeAccount(site, own); err != nil {
		return nil, nil, fmt.Errorf("the replica's account: %w", err)
	}
	return append(mounts, mount.mountFor(path.Join(beside, dbreplica.AccountFolder), path.Dir(dbreplica.InitFile), true)), tmpfs, nil
}

// programFolders are where the image has its programs and what they load. The
// server and its client have to be the image's: the client gets the password.
var programFolders = []string{
	"/bin", "/sbin", "/lib", "/lib64", "/usr/bin", "/usr/sbin", "/usr/lib", "/usr/lib64",
	"/usr/local/bin", "/usr/local/sbin", "/usr/local/lib", "/usr/local/lib64",
}

// inImage is the clean path p with the image's own link followed: /run is
// where its /var/run leads.
func inImage(p string) string {
	if p = path.Clean(p); within(p, "/run") {
		return "/var" + p
	}
	return p
}

// within reports whether the clean path p is dir or below it.
func within(p, dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

// folderHere reports whether name, in the folder dir of the data directory, is
// a folder. What is there and is none is an error, a link above all: the
// Engine would follow it, as root, on the host.
func (m *ReplicaManager) folderHere(dir, name string) (bool, error) {
	root, err := os.OpenRoot(filepath.Join(m.cfg.DataDir, filepath.FromSlash(dir)))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer root.Close()
	fi, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	case !fi.IsDir() || fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0:
		return false, fmt.Errorf("%s is no folder", name)
	}
	return true, nil
}

// writeAccount puts the init file of a replica's containers beside its data.
// Its folder is what they mount, so the file has the name they look for.
//
// The file is only read when a server starts, and Sitebin alone starts one: so
// it is made again in its place, and one that a crash cut is found by its text
// before the next start. The server that runs meanwhile still has the password
// that is replaced, so that is kept until it has the new one (askReplica).
func (m *ReplicaManager) writeAccount(site, folder string) error {
	if len(m.secret) == 0 {
		return errors.New("the instance's secret is not known")
	}
	root, err := os.OpenRoot(m.cfg.DataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	// Not cluster/node, which this node has only while it is in a cluster.
	dir := dbreplica.Dir
	for _, seg := range []string{"", site, folder, dbreplica.AccountFolder} {
		dir = path.Join(dir, seg)
		if err := root.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	file := path.Join(dir, path.Base(dbreplica.InitFile))
	password := dbreplica.Password(m.secret, site, folder)
	want := dbreplica.AccountSQL(password)
	if fi, err := root.Lstat(file); err == nil && fi.Mode().IsRegular() {
		b, err := root.ReadFile(file)
		if err == nil && string(b) == want && fi.Mode().Perm()&0o377 == 0 {
			return nil
		}
		if was := dbreplica.PasswordOf(b); was != "" && was != password {
			if err := dbreplica.KeepPassword(m.cfg.DataDir, site, folder, was); err != nil {
				return err
			}
		}
	}
	if err := root.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := root.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400)
	if err != nil {
		return err
	}
	_, err = f.WriteString(want)
	return errors.Join(err, f.Close())
}

// What follows reads a service's command as mysqld does. The code that gives a
// primary its settings reads one too: once both are here, that reader takes the
// place of mysqldOption, mysqldValue and otherMode, so that a replica and its
// primary never disagree about a command.

// otherModes are the options with which mysqld does not serve a database: it
// makes one, prints something and ends with 0, or goes to the background.
var otherModes = []string{"initialize", "initialize-insecure", "help", "version", "validate-config", "daemonize"}

// serverSettings are the arguments a service's command gives mysqld, and
// whether they switch the binary log off. A command that starts something else
// gets no replica: neither does it get the settings a primary needs.
func serverSettings(sv Service) (args []string, logOff bool, err error) {
	no := func(why string) ([]string, bool, error) {
		return nil, false, &noReplicaError{dbreplica.ReasonWrapper, "its command " + why}
	}
	args = sv.Command
	if len(args) == 0 {
		args = sv.Image.Cmd
	}
	if len(args) > 0 && args[0] == "mysqld" {
		args = args[1:]
	} else if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return no("does not start mysqld directly")
	}
	for _, a := range args {
		switch name := mysqldOption(a); {
		case a == "--":
			return no("ends its options, and Sitebin's come after them")
		case otherMode(a, name):
			return no("does not start a server")
		case name == "skip-log-bin" || name == "disable-log-bin":
			logOff = true
		case name == "log-bin":
			logOff = false
		}
	}
	return slices.Clone(args), logOff, nil
}

// mysqldOption is the name of the long option in a, as mysqld reads it: _ is
// -, loose- only says that it may be unknown, and enable- that it is on. ""
// for anything else.
func mysqldOption(a string) string {
	name, ok := strings.CutPrefix(a, "--")
	if !ok {
		return ""
	}
	name, _, _ = strings.Cut(name, "=")
	name = strings.TrimPrefix(strings.ReplaceAll(name, "_", "-"), "loose-")
	return strings.TrimPrefix(name, "enable-")
}

// otherMode reports whether an argument, whose long option is name, is one of
// otherModes: mysqld also takes the beginning of an option's name, and letters
// for some, several in one argument.
func otherMode(a, name string) bool {
	if strings.HasPrefix(a, "--") {
		return slices.ContainsFunc(otherModes, func(o string) bool { return strings.HasPrefix(o, name) })
	}
	if !strings.HasPrefix(a, "-") {
		return false // the value of the option before
	}
	for _, c := range a[1:] {
		switch c {
		case 'I', '?', 'V', 'D':
			return true
		case 'v', 'a', 's': // no value follows, so the next one is an option too
		default:
			return false
		}
	}
	return false
}

// mysqldValue is the name of the option in args[i] and what it is set to: what
// follows "=", or else the next argument, whether the option takes one or not.
// Of those with a letter it knows -t.
func mysqldValue(args []string, i int) (name, value string) {
	next := ""
	if i+1 < len(args) {
		next = args[i+1]
	}
	if name := mysqldOption(args[i]); name != "" {
		if _, value, ok := strings.Cut(args[i], "="); ok {
			return name, value
		}
		return name, next
	}
	letters, ok := strings.CutPrefix(args[i], "-")
	if !ok {
		return "", ""
	}
	if value, ok = strings.CutPrefix(strings.TrimLeft(letters, "vas"), "t"); !ok {
		return "", ""
	}
	return "tmpdir", cmp.Or(value, next)
}

// writtenPaths are the options that name a folder, or a file, that mysqld
// writes to and ends without. The slow and the general query log are not among
// them: it only switches one off that it cannot open.
// seps separate several in one value.
var writtenPaths = []struct {
	option, seps  string
	file, scratch bool // scratch: nothing in it has to last
	sized         bool // a ":" and the file's size follow
}{
	{option: "tmpdir", seps: ":", scratch: true},
	{option: "innodb-tmpdir", scratch: true},
	{option: "log-bin", file: true},
	{option: "log-bin-index", file: true},
	{option: "log-error", file: true},
	{option: "pid-file", file: true},
	{option: "innodb-data-home-dir"},
	{option: "innodb-data-file-path", seps: ";", file: true, sized: true},
	{option: "innodb-temp-data-file-path", seps: ";", file: true, scratch: true, sized: true},
	{option: "innodb-directories", seps: ";"},
	{option: "innodb-doublewrite-dir"},
	{option: "innodb-log-group-home-dir"},
	{option: "innodb-temp-tablespaces-dir"},
	{option: "innodb-undo-directory"},
}

// writesElsewhere is an error for a command that has the server write into
// another folder of the project, which a replica only reads, or into one below
// the data folder, which a new one does not have. Option files can say the
// same; they are not read here, and such a server ends when it starts.
func writesElsewhere(sv Service, args []string) error {
	for i := range args {
		name, value := mysqldValue(args, i)
		if name == "" {
			continue
		}
		for _, o := range writtenPaths {
			if !strings.HasPrefix(o.option, name) { // the beginning of a name is enough for mysqld
				continue
			}
			for _, p := range strings.FieldsFunc(value, func(r rune) bool { return strings.ContainsRune(o.seps, r) }) {
				if o.sized {
					p, _, _ = strings.Cut(p, ":")
				}
				if !path.IsAbs(p) {
					p = path.Join(sv.Image.DataDir, p)
				}
				folder := inImage(p)
				if o.file {
					folder = path.Dir(folder)
				}
				if !replicaWrites(sv, folder, o.scratch) {
					return &noReplicaError{dbreplica.ReasonWritesElsewhere, fmt.Sprintf("its option %s leads to %s", o.option, p)}
				}
			}
		}
	}
	return nil
}

// replicaWrites reports whether the server of a replica of sv can write to a
// folder that the primary's can. For scratch the image's own folder in memory
// does, which a replica has even where the project mounts one.
func replicaWrites(sv Service, folder string, scratch bool) bool {
	if within(folder, sv.Image.DataDir) {
		return folder == sv.Image.DataDir
	}
	return !slices.ContainsFunc(sv.Volumes, func(v Volume) bool {
		at := inImage(v.Target)
		_, inMemory := sv.Image.Tmpfs[at]
		return within(folder, at) && !(scratch && inMemory && folder == at)
	})
}
