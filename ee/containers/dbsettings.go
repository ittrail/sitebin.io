//go:build ee

package containers

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/dbexec"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// How a cluster's writer starts the databases of its projects: the ones that
// can have a replica on a follower get the settings a replica needs, at the
// end of the command their owner wrote.
//
// None of it may keep a database from starting. Whatever goes wrong here
// leaves the container as its owner wrote it, and the database without a
// replica.

// DatabaseConfig is how the databases of the projects are started. The zero
// value changes nothing about any.
type DatabaseConfig struct {
	// On is set on a cluster node with database replicas turned on, and
	// never on a single instance.
	On bool
	// Secret is the instance secret: the password a replica signs in with
	// comes from it.
	Secret []byte
	// OpenStreams, unless it is nil, is called before each start of a
	// database: the followers may reach it again, also when a stop that
	// refused them did not come to its end.
	OpenStreams func(site, service string)
}

const (
	mysqlPort = 3306
	mysqlData = "/var/lib/mysql"
	// askTimeout bounds a question to a server, and all of ReplicationReady's
	// together. askMax is how long an answer may be.
	askTimeout = 15 * time.Second
	askMax     = 1 << 20
	// loopRestarts is how often the Engine has started a server again before
	// it counts as one that does not come up. It is the settings only soon
	// after the project's start (refusedWithin): a server ends within seconds
	// over an option or an init file. After refusalLasts it is tried again.
	loopRestarts  = 3
	refusedWithin = 30 * time.Minute
	refusalLasts  = 7 * 24 * time.Hour
	// recheckAfter is how long an answer about a database's tables counts
	// while its server runs.
	recheckAfter = 24 * time.Hour
)

// databaseEntrypoint starts mysqld as its image does, but as a new server each
// time: the server's id is in auto.cnf. Then a replica finds out when the
// database went on from an older copy of its data.
var databaseEntrypoint = []string{"sh", "-c", `rm -f /var/lib/mysql/auto.cnf && exec docker-entrypoint.sh "$@"`, "sh"}

// settingsOn reports whether databases get the settings here. Without the
// secret anybody could compute the password a replica signs in with.
func (m *Manager) settingsOn() bool {
	return m.cfg.Node != "" && m.cfg.Databases.On && len(m.cfg.Databases.Secret) > 0
}

// ---- which databases can have a replica ----

// candidate is a project's database: Folder is the site's root folder with its
// data ("" when it is in none), Port where MySQL listens.
type candidate struct {
	Service, Folder string
	Port            int
}

// ReplicaDatabase is a database of a compose file. Reason is why it cannot
// have a replica, "" when it can.
type ReplicaDatabase struct {
	candidate
	Reason dbreplica.Reason
}

// ReplicaDatabases are the databases of a compose file. An error means that it
// does not parse, never that it could not be read.
func ReplicaDatabases(compose []byte) ([]ReplicaDatabase, error) {
	spec, err := Parse(compose)
	if err != nil {
		return nil, err
	}
	var out []ReplicaDatabase
	for _, sv := range spec.Services {
		if c, reason, ok := candidateOf(spec, sv); ok {
			out = append(out, ReplicaDatabase{c, reason})
		}
	}
	return out, nil
}

// candidateOf says whether a service of spec is a database, and what in the
// compose file keeps it from having a replica ("" for nothing). Such a
// database is started as its owner wrote it.
func candidateOf(spec *Spec, sv Service) (c candidate, reason dbreplica.Reason, isDatabase bool) {
	d, inFolder := databaseOf(sv)
	if d.kind == "" {
		return candidate{}, "", false
	}
	c = candidate{Service: sv.Name}
	if inFolder {
		c.Folder = d.vol.Folder
	}
	if d.kind != dbexec.MySQL {
		return c, dbreplica.ReasonPostgres, true
	}
	c.Port = mysqlPort
	for _, e := range sv.Env {
		if v, ok := strings.CutPrefix(e, "MYSQL_TCP_PORT="); ok {
			c.Port = portOr(v, c.Port)
		}
	}
	command := commandOf(sv)
	options, whole := serverOptions(command)
	for _, o := range options {
		if o.name == "port" {
			c.Port = portOr(o.value, c.Port)
		}
	}

	within := func(p, dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }
	ours := path.Dir(dbreplica.InitFile)
	if !inFolder || d.vol.Target != d.dir {
		return c, dbreplica.ReasonNoVolume, true
	}
	for _, v := range sv.Volumes {
		switch {
		case v.Target != d.dir && within(v.Target, d.dir):
			return c, dbreplica.ReasonNoVolume, true // a part of it lies elsewhere
		case within(v.Target, ours) || within(ours, v.Target):
			return c, dbreplica.ReasonMountInTheWay, true
		}
	}
	for _, o := range spec.Services {
		if o.Name != sv.Name && slices.ContainsFunc(o.Volumes, func(v Volume) bool { return v.Folder == c.Folder }) {
			return c, dbreplica.ReasonSharedVolume, true
		}
	}
	if !whole || command[0] != "mysqld" && !strings.HasPrefix(command[0], "-") {
		return c, dbreplica.ReasonWrapper, true
	}
	for _, o := range options {
		if reason := o.obstacle(); reason != "" {
			return c, reason, true
		}
	}
	// A replication has two ends, and the source says nothing of it. The
	// settings would stop it there, too.
	if slices.ContainsFunc(spec.Services, replicates) {
		return c, dbreplica.ReasonOwnReplication, true
	}
	return c, "", true
}

// replicates reports whether the command of a service says that its owner
// replicates the MySQL in it.
func replicates(sv Service) bool {
	if sv.Image.Database != dbexec.MySQL {
		return false
	}
	options, _ := serverOptions(commandOf(sv))
	return slices.ContainsFunc(options, func(o serverOption) bool { return o.obstacle() == dbreplica.ReasonOwnReplication })
}

// commandOf is what a service's container runs.
func commandOf(sv Service) []string {
	if len(sv.Command) > 0 {
		return sv.Command
	}
	return sv.Image.Cmd
}

func portOr(s string, or int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && n > 0 && n < 1<<16 {
		return n
	}
	return or
}

// ownersOptions are the options in a command that a replica cannot live with,
// or that say that the owner replicates the database, which the settings would
// stop: every database of a node has the same server_id. A family is every
// option that begins so.
var ownersOptions = []struct {
	name   string
	family bool
	reason dbreplica.Reason
}{
	{"init-file", false, dbreplica.ReasonOwnInitFile},
	{"datadir", false, dbreplica.ReasonOwnDatadir},
	{"binlog-do-db", false, dbreplica.ReasonFilteredLog},
	{"binlog-ignore-db", false, dbreplica.ReasonFilteredLog},
	{"replicate-", true, dbreplica.ReasonFilteredLog},
	{"server-id", true, dbreplica.ReasonOwnReplication},
	{"relay-log", true, dbreplica.ReasonOwnReplication},
	{"report-host", false, dbreplica.ReasonOwnReplication},
	{"group-replication", true, dbreplica.ReasonOwnReplication},
}

// serverOption is an option of a mysqld command by the name mysqld knows it
// under: without its dashes, "_" as "-", and without the words that may stand
// before it.
type serverOption struct {
	name, value string
	off         bool // --skip-name or --disable-name
}

// is reports whether mysqld may take the option for the one called name: the
// beginning of a name is enough for it, as long as no other begins so.
func (o serverOption) is(name string) bool {
	return o.name != "" && strings.HasPrefix(name, o.name)
}

// obstacle is the reason of ownersOptions for an option, "" for none.
func (o serverOption) obstacle() dbreplica.Reason {
	for _, t := range ownersOptions {
		if o.is(t.name) || t.family && strings.HasPrefix(o.name, t.name) {
			return t.reason
		}
	}
	return ""
}

// serverOptions reads the options of a command, whose first word may be the
// server's name. Its value is the word after an option without "=", whether
// the option takes one or not. whole is false when a "--" ends them: mysqld
// would not take what is added after it for options.
func serverOptions(command []string) (options []serverOption, whole bool) {
	for i, a := range command {
		if a == "--" {
			return options, false
		}
		next := ""
		if i+1 < len(command) {
			next = command[i+1]
		}
		switch {
		case strings.HasPrefix(a, "--"):
			name, value, ok := strings.Cut(strings.TrimLeft(a, "-"), "=")
			if !ok {
				value = next
			}
			o := serverOption{name: strings.ReplaceAll(strings.ToLower(name), "_", "-"), value: value}
			for word := true; word; {
				word = false
				for _, w := range []string{"loose-", "skip-", "disable-", "enable-", "maximum-"} {
					if rest, ok := strings.CutPrefix(o.name, w); ok {
						o.name, word = rest, true
						o.off = o.off || w == "skip-" || w == "disable-"
					}
				}
			}
			options = append(options, o)
		case strings.HasPrefix(a, "-"):
			options = append(options, shortOptions(a[1:], next)...)
		}
	}
	return options, true
}

// shortOptions reads the letters after a single dash, as far as they matter
// here: -h is the data folder, -P the port. A letter without a value may have
// the next one after it.
func shortOptions(letters, next string) []serverOption {
	letters = strings.TrimLeft(letters, "?aIsvV")
	if letters == "" {
		return nil
	}
	value := letters[1:]
	if value == "" {
		value = next
	}
	switch letters[0] {
	case 'h':
		return []serverOption{{name: "datadir", value: value}}
	case 'P':
		return []serverOption{{name: "port", value: value}}
	}
	return nil
}

// logSwitchedOff reports whether a command switches the binary log off, which
// is on without a word about it. The last of two options counts.
func logSwitchedOff(command []string) bool {
	off := false
	options, _ := serverOptions(command)
	for _, o := range options {
		if o.name == "log-bin" {
			off = o.off
		}
	}
	return off
}

// ---- starting one ----

// startOnNode starts one of the project's services. start makes the container
// from the body it is given, and calls its second argument right before the
// container starts. A database that can have a replica is started with the
// settings for one. state is what will be recorded of the service: it has the
// reason a database is started without them, from before and then from now.
func (m *Manager) startOnNode(ctx context.Context, id string, spec *Spec, sv Service, mount dataMount, body CreateBody, state *ext.ContainerService, start func(body CreateBody, before func()) error) error {
	c, with, ok := m.databaseBody(id, spec, sv, mount, body, state)
	if c.Folder == "" {
		return start(body, func() {})
	}
	if ok {
		err := start(with, func() {})
		// The Engine may not find the folder that Sitebin adds, for instance
		// when the node's own files lie on a volume the data directory is not
		// on. Any other error is not about the settings: the project is tried
		// again with them.
		if err == nil || !strings.Contains(err.Error(), path.Join(dbreplica.DatabasesDir, id)) {
			return err
		}
		if err := m.dropSettings(ctx, id, sv, err); err != nil {
			return err
		}
	}
	return start(body, func() { m.startsWithout(id, c) })
}

// databaseBody prepares a start of one of the project's services on a cluster
// node, and answers the container with the settings for a replica. ok is false
// when it starts from body as it is, and c is empty when it is no MySQL with a
// folder. It leaves body alone.
//
// Every database with a folder is noted as started (dbreplica.SetStarted),
// before there is a container.
func (m *Manager) databaseBody(id string, spec *Spec, sv Service, mount dataMount, body CreateBody, state *ext.ContainerService) (c candidate, with CreateBody, ok bool) {
	if m.cfg.Node == "" {
		return c, body, false
	}
	c, reason, isDatabase := candidateOf(spec, sv)
	if !isDatabase {
		return candidate{}, body, false
	}
	if open := m.cfg.Databases.OpenStreams; open != nil {
		open(id, sv.Name)
	}
	if c.Folder == "" {
		return candidate{}, body, false
	}
	failed := func(what string, err error) {
		slog.Error("containers: "+what, "site", id, "service", sv.Name, "err", err)
	}
	ranHere, err := dbreplica.Started(m.dataDir, id, c.Folder)
	ranHere = ranHere || err != nil
	// Without the note an empty folder holds the site back on a new writer,
	// which is no reason not to start here.
	if err := dbreplica.SetStarted(m.dataDir, id, c.Folder); err != nil {
		failed("note that a database is started", err)
	}
	if reason == dbreplica.ReasonPostgres {
		return candidate{}, body, false
	}
	if reason != "" || !m.settingsOn() {
		return c, body, false
	}
	reason, err = m.noted(id, sv, c)
	if err == nil && reason == "" {
		reason, err = m.adoptReason(id, sv, c, dbreplica.Reason(state.NoReplica), ranHere)
	}
	if err == nil {
		state.NoReplica = string(reason)
	}
	if err == nil && reason == "" && m.unnoted(id, c.Folder) {
		// A replica may only follow it once the history has begun again,
		// which nobody would know to do.
		err = m.noteGap(id, c, "")
	}
	if err == nil && reason == "" {
		err = m.dropOthersEvents(id, c)
	}
	if err == nil && reason == "" {
		with, err = m.addSettings(id, sv, c, mount, body)
	}
	if err != nil {
		failed("a database starts without the settings for a replica", err)
	}
	return c, with, err == nil && reason == ""
}

// startsWithout is called right before a MySQL database starts without the
// settings.
func (m *Manager) startsWithout(id string, c candidate) {
	_ = m.noteGap(id, c, "") // it is logged, and remembered
	m.eventsStayOff(id, c)
	if err := dbreplica.RemoveAccount(m.dataDir, id, c.Folder); err != nil {
		slog.Error("containers: remove the file of the account for a replica", "site", id, "service", c.Service, "err", err)
	}
}

// dropSettings clears the way for a second start of a database's container,
// without the settings, after the one with them could not be made. It returns
// cause with what is in the way of it, which is also that ctx ended.
func (m *Manager) dropSettings(ctx context.Context, id string, sv Service, cause error) error {
	in, found, err := m.databaseContainer(ctx, id, sv.Name)
	if err == nil && found {
		err = m.eng.ContainerRemove(ctx, in.ID)
	}
	if err != nil {
		return errors.Join(cause, err)
	}
	slog.Error("containers: the container of a database cannot be started with the settings for a replica; it is tried without them", "site", id, "service", sv.Name, "err", cause)
	return nil
}

// addSettings is body with the settings. mysqld takes the last of two options,
// and one of its command line over every file, so they go to the end.
func (m *Manager) addSettings(id string, sv Service, c candidate, mount dataMount, body CreateBody) (CreateBody, error) {
	dir, err := dbreplica.WriteAccount(m.dataDir, id, c.Folder, dbreplica.Password(m.cfg.Databases.Secret, id, c.Folder))
	if err != nil {
		return CreateBody{}, err
	}
	body.Entrypoint = databaseEntrypoint
	body.Cmd = slices.Concat(body.Cmd, m.replicaFlags(sv))
	// The folder and not the file, which can then be replaced while the
	// container runs.
	body.HostConfig.Mounts = slices.Concat(body.HostConfig.Mounts, []Mount{mount.mountFor(dir, path.Dir(dbreplica.InitFile), true)})
	return body, nil
}

func (m *Manager) replicaFlags(sv Service) []string {
	return dbreplica.PrimaryFlags(m.cfg.Node, logSwitchedOff(commandOf(sv)))
}

// noted is why a database that could have a replica is started without the
// settings for it all the same, as this node found out before; "" when it is
// not.
func (m *Manager) noted(id string, sv Service, c candidate) (dbreplica.Reason, error) {
	word, there, err := dbreplica.ReadNote(m.dataDir, id, c.Folder, dbreplica.NoteNoReplica)
	if err != nil {
		return "", err
	}
	if there {
		if word == "" {
			return dbreplica.ReasonNotInnoDB, nil
		}
		return dbreplica.Reason(word), nil
	}
	refused, _, err := dbreplica.ReadNote(m.dataDir, id, c.Folder, dbreplica.NoteRefused)
	digest, when, _ := strings.Cut(refused, " ")
	if at, bad := time.Parse(time.RFC3339, when); bad == nil && digest == m.settingsDigest(sv) && m.now().Sub(at) < refusalLasts {
		return dbreplica.ReasonSettingsRefused, err
	}
	return "", err
}

// adoptReason makes the word of the project's record on why a database has no
// replica this node's own: another node found it out while it was the writer. A
// refusal is taken over once, by a node that has not run the database (ranHere)
// yet: on one that has, it has ended or was taken back.
func (m *Manager) adoptReason(id string, sv Service, c candidate, recorded dbreplica.Reason, ranHere bool) (dbreplica.Reason, error) {
	switch {
	case recorded == "", recorded == dbreplica.ReasonSettingsRefused && ranHere:
		return "", nil
	case recorded == dbreplica.ReasonSettingsRefused:
		return recorded, m.noteRefusal(id, sv, c)
	}
	return recorded, dbreplica.SetNote(m.dataDir, id, c.Folder, dbreplica.NoteNoReplica, string(recorded))
}

// noteRefusal notes that a server did not come up with the settings (noted).
func (m *Manager) noteRefusal(id string, sv Service, c candidate) error {
	return dbreplica.SetNote(m.dataDir, id, c.Folder, dbreplica.NoteRefused, m.settingsDigest(sv)+" "+m.now().UTC().Format(time.RFC3339))
}

// keepReasons has services say why their databases have no replica, as the
// project's record does. A refusal is the word on the file the project ran with.
func keepReasons(services []ext.ContainerService, cs ext.ContainerSite) {
	for i, s := range services {
		for _, was := range cs.Observed.Services {
			if folder := databaseFolder(s); folder == "" || folder != databaseFolder(was) ||
				was.NoReplica == string(dbreplica.ReasonSettingsRefused) && !ranBefore(cs) {
				continue
			}
			services[i].NoReplica = was.NoReplica
		}
	}
}

// settingsDigest stands for what a server is started with. A server that
// refused the settings is asked again once this is another one, and after a
// while: what it refused may lie in a file its owner mounts, or in the memory
// it had.
func (m *Manager) settingsDigest(sv Service) string {
	b, _ := json.Marshal([]any{sv.Image.Ref(), commandOf(sv), sv.Volumes, m.replicaFlags(sv)})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// hasSettings reports whether a container was created with the settings.
func hasSettings(in Inspect) bool {
	return slices.Equal(in.Config.Entrypoint, databaseEntrypoint) && slices.Contains(in.Config.Cmd, "--init-file="+dbreplica.InitFile)
}

// ---- whether a history has a gap ----

// What a database writes without the settings is in no replica's history, and
// a replica from before would go on behind it without a word. So the history
// begins again after that (beginHistory). That it has to is noted on the node
// (dbreplica.NoteWithoutSettings), and that it has not is in the project's
// recorded state (ext.ContainerService.Unbroken): the state goes with the data
// to another node, and a version of Sitebin that does not know the word takes
// it away. Whoever finds neither takes it for a gap.
//
// The word comes from the server alone, once it said that it logs everything
// (checkHistory). The settings are no proof: a file of the owner's can switch
// the log off all the same, or filter it.

// noteGap notes that a database's history has a gap, or may have one. unless is
// "", or the start of its container (startOf) whose server may still say that
// there is none (takeBackGap): that takes the place of no other note. What
// cannot be noted is remembered, for as long as this process runs, and no
// server can take it back.
func (m *Manager) noteGap(id string, c candidate, unless string) error {
	if m.unnoted(id, c.Folder) {
		unless = ""
	}
	word, there, err := dbreplica.ReadNote(m.dataDir, id, c.Folder, dbreplica.NoteWithoutSettings)
	if err == nil && (!there || word != "" && unless == "") {
		err = dbreplica.SetNote(m.dataDir, id, c.Folder, dbreplica.NoteWithoutSettings, unless)
	}
	if err != nil {
		slog.Error("containers: note that a database ran without the settings for a replica", "site", id, "service", c.Service, "err", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.siteDatabases(id).unnoted[c.Folder] = true
	} else if d := m.databases[id]; d != nil {
		delete(d.unnoted, c.Folder)
	}
	return err
}

// startOf is a start of a container in noteGap's note.
func startOf(started time.Time) string { return started.UTC().Format(time.RFC3339Nano) }

// takeBackGap takes back a gap that was noted for the silence of a server alone,
// once that same start of it has said that it logs everything.
func (m *Manager) takeBackGap(id string, c candidate, started time.Time) error {
	word, _, err := dbreplica.ReadNote(m.dataDir, id, c.Folder, dbreplica.NoteWithoutSettings)
	if err != nil || word != startOf(started) {
		return err
	}
	return dbreplica.ClearNote(m.dataDir, id, c.Folder, dbreplica.NoteWithoutSettings)
}

// unnoted reports whether noteGap could not write the note.
func (m *Manager) unnoted(id, folder string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.databases[id] != nil && m.databases[id].unnoted[folder]
}

// hasGap reports whether a database's history has a gap that this node knows
// of, or cannot tell.
func (m *Manager) hasGap(id, folder string) bool {
	_, there, err := dbreplica.ReadNote(m.dataDir, id, folder, dbreplica.NoteWithoutSettings)
	return there || err != nil || m.unnoted(id, folder)
}

// findGaps notes each database whose history nobody vouches for, although its
// project ran before or its data is there. It is called before the state it
// reads is replaced, and the containers. An error is the Engine's, and says
// nothing about a history.
func (m *Manager) findGaps(ctx context.Context, cs ext.ContainerSite, spec *Spec) error {
	if !m.settingsOn() {
		return nil
	}
	for _, sv := range spec.Services {
		c, reason, isDatabase := candidateOf(spec, sv)
		if !isDatabase || reason != "" {
			continue
		}
		gap := !cs.Observed.AppliedAt.IsZero() || holdsAnything(siteFiles(m.dataDir, cs.ViewID), c.Folder)
		if i := slices.IndexFunc(cs.Observed.Services, func(s ext.ContainerService) bool {
			return s.Unbroken && databaseFolder(s) == c.Folder
		}); i >= 0 {
			// Neither the note nor a state may have found room on the disk
			// when it was started without the settings. Its container shows it.
			var err error
			if gap, err = m.runsWithout(ctx, cs.ViewID, cs.Observed.Services[i].Name, c.Service); err != nil {
				return err
			}
		}
		if gap {
			_ = m.noteGap(cs.ViewID, c, "") // databaseBody tries again
		}
	}
	return nil
}

// runsWithout reports whether one of a site's services has a container without
// the settings.
func (m *Manager) runsWithout(ctx context.Context, id string, services ...string) (bool, error) {
	slices.Sort(services)
	for _, service := range slices.Compact(services) {
		in, found, err := m.databaseContainer(ctx, id, service)
		if err != nil {
			return false, err
		}
		if found && !hasSettings(in) {
			return true, nil
		}
	}
	return false, nil
}

// afterFailure is what is recorded of a project's services once a start of it
// failed: before is what was recorded, tried what would have been, and did what
// the start did. The word for a history stays with a database whose container
// it did not start: nobody has asked the server of any other.
func (m *Manager) afterFailure(id string, before, tried []ext.ContainerService, did attempt) []ext.ContainerService {
	vouched, started := map[string]bool{}, map[string]bool{}
	for _, s := range before {
		vouched[databaseFolder(s)] = s.Unbroken || vouched[databaseFolder(s)]
	}
	for _, s := range tried {
		if slices.Contains(did.ran, s.Name) && s.Name != did.refused {
			started[databaseFolder(s)] = true
		}
	}
	out := withRan(before, tried, did.ran)
	for i, s := range out {
		folder := databaseFolder(s)
		out[i].Unbroken = folder != "" && vouched[folder] && !started[folder] && !m.hasGap(id, folder)
	}
	return out
}

// databaseFolder is the folder with the data of a recorded MySQL service.
func databaseFolder(s ext.ContainerService) string {
	for _, v := range s.Volumes {
		if folder, ok := strings.CutSuffix(v, ":"+mysqlData); ok {
			return folder
		}
	}
	return ""
}

// holdsAnything reports whether a folder of a site is there and not empty, or
// cannot be read.
func holdsAnything(files, folder string) bool {
	root, err := os.OpenRoot(files)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	defer root.Close()
	f, err := root.Open(folder)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	_, err = f.ReadDir(1)
	return !errors.Is(err, io.EOF)
}

// checkHistory is what a running database says of its history. answer is why a
// replica could not follow it (settingsOf), ReasonRestartNeeded for one that
// was started without the settings, and err what came instead of an answer. A
// server that logs less than everything has a gap from now on. One that logs
// everything has none, unless one is noted: no container has the settings
// before that is done, and the note goes once the history has begun again. Any
// other answer is no such word.
//
// A server that does not say keeps what it has for a while: it may be at its
// recovery. But the file that switches its log off can keep it from the address
// it is asked at, too, while the app goes on writing. So refusedWithin after
// silent, the start of its container that its silence began with, it may have a
// gap, until that same start of it speaks. One that does not run writes nothing.
func (m *Manager) checkHistory(cs ext.ContainerSite, c candidate, silent time.Time, answer dbreplica.Reason, err error) {
	id := cs.ViewID
	if said := clientError(0); errors.As(err, &said) {
		answer = dbreplica.ReasonNoConnection
	} else if err != nil {
		return // it is the Engine's
	}
	switch answer {
	case dbreplica.ReasonStopped:
		return
	case dbreplica.ReasonNoConnection:
		if m.now().Sub(silent) < refusedWithin {
			return
		}
		_ = m.noteGap(id, c, startOf(silent)) // it is logged, and remembered
	case dbreplica.ReasonRestartNeeded, dbreplica.ReasonNoBinaryLog, dbreplica.ReasonSettingsOverridden, dbreplica.ReasonFilteredLog:
		_ = m.noteGap(id, c, "")
	}
	unbroken := answer == "" && !m.hasGap(id, c.Folder)
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.siteDatabases(id); !d.over {
		d.unbroken[c.Service] = finding[bool]{cs.Observed.AppliedAt, unbroken}
	}
}

// finding is what was found of a database since its project's start.
type finding[T any] struct {
	since time.Time
	is    T
}

// upToDate is the recorded services of a project that runs, with what was found
// of its databases since. The API says that it starts before apply does: until
// then the containers are those that were asked.
func (m *Manager) upToDate(id string, obs ext.ContainerState) []ext.ContainerService {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.databases[id]
	if d == nil || !runs(obs) {
		return obs.Services
	}
	out := slices.Clone(obs.Services)
	for i, s := range out {
		if f, ok := d.unbroken[s.Name]; ok && f.since.Equal(obs.AppliedAt) {
			out[i].Unbroken = f.is
		}
		if f, ok := d.noReplica[s.Name]; ok && f.since.Equal(obs.AppliedAt) {
			out[i].NoReplica = string(f.is)
		}
	}
	return out
}

// toRecord is a project's state as it is recorded: without the word for the
// history of a database that has a gap noted here, or the next writer would not
// know of it.
//
// Once it says that the project does not run, or starts anew, the record alone
// counts: what was found before is in it, and a restore or another node may
// change it. So nothing that was found of the containers before counts from
// then on, however late it comes.
func (m *Manager) toRecord(id string, st ext.ContainerState) ext.ContainerState {
	st.Services = slices.Clone(st.Services)
	for i, s := range st.Services {
		st.Services[i].Unbroken = s.Unbroken && !m.hasGap(id, databaseFolder(s))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.databases[id]; d != nil {
		if d.over = st.Status != store.ContainerRunning; d.over {
			clear(d.unbroken)
			clear(d.noReplica)
		}
	}
	return st
}

// siteGone is what a site that is no longer there leaves behind on this node.
func (m *Manager) siteGone(ctx context.Context, id string) {
	m.forget(id)
	m.teardownLogged(ctx, id)
	if m.cfg.Node == "" {
		return
	}
	m.mu.Lock()
	delete(m.databases, id)
	m.mu.Unlock()
	if err := dbreplica.RemoveDatabases(m.dataDir, id); err != nil {
		slog.Error("containers: remove what was kept for the databases of a site that is gone", "site", id, "err", err)
	}
}

// ---- asking a running one ----

// DatabaseSource is a running database that a replica can follow.
type DatabaseSource struct {
	Addr    string // address and port on the project's network
	Server  string // the server's UUID, another one at each start
	Version string
	Started time.Time // its container's last start
}

// siteDatabases is what this process knows of a project's databases.
type siteDatabases struct {
	services map[string]*watched
	unnoted  map[string]bool // the folders whose gap could not be noted
	// By service: that its history has no gap, and why it has no replica. over
	// is that the project does not run, so that nothing is found (toRecord).
	unbroken  map[string]finding[bool]
	noReplica map[string]finding[dbreplica.Reason]
	over      bool
	// notes are the words for the project's owner, once every one of its
	// databases was looked at since the start at appliedAt.
	notes     []string
	appliedAt time.Time
}

// watched is what is known of a database since its container started. Its
// lock, which is held while the server is asked, guards all of it.
type watched struct {
	lock      siteMutex
	container string
	started   time.Time

	asked  bool // src and reason are the server's answer
	src    DatabaseSource
	reason dbreplica.Reason
	// outdated: the instance secret was replaced since the start, so the server
	// knows the account with the password of before. That is no word about its
	// history: the project is started again, and the server then says it.
	outdated bool

	checked time.Time // when it was last asked about its tables
	last    look      // what that look found
	saved   []string  // the variables it does not load
	running bool      // an earlier look found it running

	// Of the container, across its restarts:
	up     bool      // its server took the settings: it answered, or ran from one look to the next
	seen   bool      // an earlier look got no answer
	silent time.Time // the first start without an answer since the last one
}

// siteDatabases is what is known of a site's databases, under mu.
func (m *Manager) siteDatabases(id string) *siteDatabases {
	d := m.databases[id]
	if d == nil {
		d = &siteDatabases{services: map[string]*watched{}, unnoted: map[string]bool{},
			unbroken: map[string]finding[bool]{}, noReplica: map[string]finding[dbreplica.Reason]{}}
		if m.databases == nil {
			m.databases = map[string]*siteDatabases{}
		}
		m.databases[id] = d
	}
	return d
}

func (m *Manager) watched(id, service string) *watched {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.siteDatabases(id)
	w := d.services[service]
	if w == nil {
		w = &watched{lock: make(siteMutex, 1)}
		d.services[service] = w
	}
	return w
}

// of forgets what is not true of the container's current start.
func (w *watched) of(in Inspect) {
	if w.container != in.ID {
		*w = watched{lock: w.lock, container: in.ID, started: in.State.StartedAt}
	}
	if !w.started.Equal(in.State.StartedAt) {
		*w = watched{lock: w.lock, container: in.ID, started: in.State.StartedAt, up: w.up, seen: w.seen, silent: w.silent}
	}
}

// silentSince is the start of the container that its server's silence began
// with: a server may have ended, and started again, without ever answering.
func (w *watched) silentSince() time.Time {
	if w.silent.IsZero() {
		return w.started
	}
	return w.silent
}

// ReplicationReady asks a running database whether a replica can follow it:
// whether its server took the settings, and whether it has TLS and its data
// where they belong. reason says why not. src is the database behind the
// container that carries the labels of the site and the service, never what a
// name leads to: another project's service may answer to the same one.
//
// An error means that nobody knows now, which it takes no longer than
// askTimeout to say. The server's answer is kept until its container starts
// again.
func (m *Manager) ReplicationReady(ctx context.Context, site, service string) (src DatabaseSource, reason dbreplica.Reason, err error) {
	if !m.settingsOn() {
		return src, dbreplica.ReasonWriterOff, nil
	}
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	cs, err := m.sites.ContainerSite(site)
	if err != nil {
		return src, "", err
	}
	if !wanted(cs) || !runs(cs.Observed) || cs.ComposeErr != "" {
		return src, dbreplica.ReasonStopped, nil
	}
	spec, err := Parse(cs.Compose)
	if err != nil {
		return src, dbreplica.ReasonStopped, nil // the project ends at its next tick
	}
	i := slices.IndexFunc(spec.Services, func(s Service) bool { return s.Name == service })
	if i < 0 {
		return src, dbreplica.ReasonStopped, nil
	}
	sv := spec.Services[i]
	c, reason, isDatabase := candidateOf(spec, sv)
	if !isDatabase {
		return src, "", errors.New("the service is no database")
	}
	if reason == "" {
		reason, err = m.noted(site, sv, c)
	}
	if err != nil || reason != "" {
		return src, reason, err
	}

	w := m.watched(site, service)
	if err := w.lock.lockCtx(ctx); err != nil {
		return src, "", err
	}
	defer w.lock.Unlock()
	in, found, err := m.databaseContainer(ctx, site, service)
	switch {
	case err != nil:
		return src, "", err
	case !found || !in.State.Running:
		return src, dbreplica.ReasonStopped, nil
	case !hasSettings(in):
		return src, dbreplica.ReasonRestartNeeded, nil
	}
	network, err := m.siteNetName(ctx, site, networkName(site))
	if err != nil {
		return src, "", err
	}
	ip := in.NetworkSettings.Networks[network].IPAddress
	if ip == "" {
		return src, dbreplica.ReasonStopped, nil // it is about to start or to end
	}
	w.of(in)
	reason, err = m.settingsOf(ctx, w, in.ID, site, c)
	if err == nil && reason == "" {
		reason, err = m.beginHistory(ctx, in.ID, site, c)
	}
	if !w.outdated {
		m.checkHistory(cs, c, w.silentSince(), reason, err)
	}
	if err != nil || reason != "" {
		return src, reason, err
	}
	src = w.src
	src.Addr, src.Started = net.JoinHostPort(ip, strconv.Itoa(c.Port)), w.started
	return src, "", nil
}

// databaseContainer is the container of a site's service, this node's.
func (m *Manager) databaseContainer(ctx context.Context, id, service string) (in Inspect, found bool, err error) {
	list, err := m.eng.ContainerList(ctx, labelManaged+"=true", labelSite+"="+id, labelService+"="+service)
	if err != nil {
		return in, false, err
	}
	for _, c := range list {
		if c.Labels[labelSite] != id || c.Labels[labelService] != service || !m.own(c.Labels) {
			continue
		}
		in, err := m.eng.ContainerInspect(ctx, c.ID)
		if errors.Is(err, errNotFound) {
			continue
		}
		return in, err == nil, err
	}
	return in, false, nil
}

// settingsQuery answers one row, and a second one with the log's filters when
// there is a log.
const settingsQuery = "SELECT @@server_uuid, @@version, @@log_bin, @@gtid_mode, @@binlog_format, @@sync_binlog, " +
	"@@innodb_flush_log_at_trx_commit, @@datadir, @@port, @@tls_version, @@skip_networking; SHOW BINARY LOG STATUS;"

// settingsOf is why no replica can follow a server with the settings, "" when
// one can. It asks once in each of its container's starts: the server read its
// files then. The caller holds w's lock.
func (m *Manager) settingsOf(ctx context.Context, w *watched, container, id string, c candidate) (dbreplica.Reason, error) {
	if !w.asked {
		src, reason, err := m.askSettings(ctx, container, id, c)
		if err != nil || unreachable(reason) {
			// One that does not run is not silent: its start may be long ago.
			if said := clientError(0); w.silent.IsZero() && (reason == dbreplica.ReasonNoConnection || errors.As(err, &said)) {
				w.silent = w.started
			}
			return reason, err // it may be another one the next time
		}
		w.asked, w.up, w.src, w.reason, w.silent = true, true, src, reason, time.Time{}
		if reason == dbreplica.ReasonNoAccount {
			is, err := dbreplica.AccountIs(m.dataDir, id, c.Folder, dbreplica.Password(m.cfg.Databases.Secret, id, c.Folder))
			w.outdated = err == nil && !is
		}
	}
	if w.reason == "" {
		return "", m.takeBackGap(id, c, w.started)
	}
	return w.reason, nil
}

// askSettings reads the server's settings. A reason that is unreachable is no
// answer of the server's.
func (m *Manager) askSettings(ctx context.Context, container, id string, c candidate) (DatabaseSource, dbreplica.Reason, error) {
	rows, err := m.ask(ctx, container, id, c, settingsQuery)
	if err != nil {
		if reason := reasonOf(err); reason != "" {
			return DatabaseSource{}, reason, nil
		}
		return DatabaseSource{}, "", err
	}
	src, reason, err := readSettings(rows, c)
	if err != nil || reason != "" {
		return DatabaseSource{}, reason, err
	}
	return src, "", nil
}

var (
	serverUUID    = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	serverVersion = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+~_-]{0,63}$`)
	errNoAnswer   = errors.New("the database's answer is not one")
)

// readSettings says what settingsQuery's answer comes to: first whether the log
// has everything (checkHistory), then what else is in a replica's way.
func readSettings(rows [][]string, c candidate) (src DatabaseSource, reason dbreplica.Reason, err error) {
	if len(rows) == 0 || len(rows[0]) != 11 {
		return src, "", errNoAnswer
	}
	r := rows[0]
	src = DatabaseSource{Server: strings.ToLower(r[0]), Version: r[1]}
	if !serverUUID.MatchString(src.Server) || !serverVersion.MatchString(src.Version) {
		return DatabaseSource{}, "", errNoAnswer
	}
	switch {
	case r[2] != "1":
		return src, dbreplica.ReasonNoBinaryLog, nil
	case r[3] != "ON", r[4] != "ROW", r[5] != "1", r[6] != "1", r[8] != strconv.Itoa(c.Port), r[10] != "0":
		return src, dbreplica.ReasonSettingsOverridden, nil
	case len(rows) < 2 || len(rows[1]) < 4:
		return DatabaseSource{}, "", errNoAnswer
	case rows[1][2] != "" || rows[1][3] != "":
		return src, dbreplica.ReasonFilteredLog, nil
	case path.Clean(r[7]) != mysqlData:
		return src, dbreplica.ReasonOwnDatadir, nil
	case r[9] == "" || r[9] == "NULL":
		return src, dbreplica.ReasonTLSOff, nil
	}
	return src, "", nil
}

// readersQuery counts who reads the log, except for Sitebin, and answers a row
// for each server this one replicates from.
const readersQuery = "SELECT COUNT(*) FROM information_schema.processlist WHERE command LIKE 'Binlog Dump%' AND user<>'" +
	dbreplica.User + "'; SHOW REPLICA STATUS;"

// beginHistory begins a database's history of transactions again, once, when
// it ran without the settings in between: what it wrote then is in no replica
// and has no number that one could miss. A replica from before it finds out
// that the history is another one, and is made again. It does not while an
// owner's reader or source would lose its place with it: that is the reason
// it answers.
func (m *Manager) beginHistory(ctx context.Context, container, id string, c candidate) (dbreplica.Reason, error) {
	if m.unnoted(id, c.Folder) {
		if err := m.noteGap(id, c, ""); err != nil {
			return "", err
		}
	}
	_, without, err := dbreplica.ReadNote(m.dataDir, id, c.Folder, dbreplica.NoteWithoutSettings)
	if err != nil || !without {
		return "", err
	}
	readers, own, err := m.askCount(ctx, container, id, c, readersQuery)
	if err != nil {
		return "", err
	}
	if readers > 0 || own {
		return dbreplica.ReasonOwnReplication, nil
	}
	// Nothing ends a client in there with the wait for it. A reset that is
	// still waiting for a lock then must not come after a replica has begun to
	// follow.
	if _, err := m.ask(ctx, container, id, c, "SET SESSION lock_wait_timeout=5; RESET BINARY LOGS AND GTIDS;"); err != nil {
		return "", err
	}
	slog.Info("containers: a database ran without the settings for a replica; its binary logs begin again", "site", id, "service", c.Service)
	return "", dbreplica.ClearNote(m.dataDir, id, c.Folder, dbreplica.NoteWithoutSettings)
}

// askScript signs in as dbreplica.User. The password and the statements come
// on its input, one line each: neither shows in a list of processes.
const askScript = `IFS= read -r MYSQL_PWD && IFS= read -r q && export MYSQL_PWD || exit 97
printf '%s\n' "$q" | mysql --no-defaults --batch --skip-column-names --connect-timeout=5 --user=` + dbreplica.User + ` "$@"`

// ask runs one line of statements on the database in a container and answers
// its rows. It goes over TCP, since the place of the socket is the owner's
// choice. What comes back is the word of whatever runs in there, and so are
// the numbers of a clientError; none of the client's text is in an error.
func (m *Manager) ask(ctx context.Context, container, id string, c candidate, statements string) ([][]string, error) {
	eng, ok := m.eng.(dbexec.Engine)
	if !ok {
		return nil, errors.New("the container engine runs no commands")
	}
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	stdout, stderr := &bounded{max: askMax}, &bounded{max: askMax}
	exit, err := eng.Exec(ctx, container, dbexec.Cmd{
		Argv: []string{"sh", "-c", askScript, "sh",
			"--protocol=TCP", "--host=127.0.0.1", "--port=" + strconv.Itoa(c.Port), "--ssl-mode=REQUIRED"},
		Stdin:  []byte(dbreplica.Password(m.cfg.Databases.Secret, id, c.Folder) + "\n" + statements + "\n"),
		Stdout: stdout, Stderr: stderr,
	})
	if err != nil {
		return nil, err
	}
	if exit != 0 {
		if n := clientErrorNumber.FindSubmatch(stderr.Bytes()); n != nil {
			code, _ := strconv.Atoi(string(n[1]))
			return nil, clientError(code)
		}
		return nil, fmt.Errorf("the database's client ended with %d", exit)
	}
	var rows [][]string
	for l := range strings.Lines(stdout.String()) {
		rows = append(rows, strings.Split(strings.TrimSuffix(l, "\n"), "\t"))
	}
	return rows, nil
}

// bounded keeps up to max bytes and refuses more.
type bounded struct {
	bytes.Buffer
	max int
}

func (b *bounded) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.max {
		return 0, errors.New("the database's answer is too long")
	}
	return b.Buffer.Write(p)
}

var clientErrorNumber = regexp.MustCompile(`(?m)^ERROR (\d{4,5})\b`)

// clientError is the number of the error a database's client ended with.
type clientError int

func (e clientError) Error() string {
	return fmt.Sprintf("the database's client reported error %d", int(e))
}

// reasonOf is what an error of ask says about the database; "" when it says
// nothing.
func reasonOf(err error) dbreplica.Reason {
	if errors.Is(err, dbexec.ErrNotRunning) {
		return dbreplica.ReasonStopped
	}
	var e clientError
	if !errors.As(err, &e) {
		return ""
	}
	switch e {
	case 1045, 1130, 1820, 1862, 3118:
		return dbreplica.ReasonNoAccount
	case 1184:
		// The owner's init_connect runs at each login that has no right to
		// leave it out, and ends one that it fails for.
		return dbreplica.ReasonInitConnect
	case 2026, 2061:
		return dbreplica.ReasonTLSOff
	case 1040, 1053, 2002, 2003, 2005, 2006, 2013, 2055:
		return dbreplica.ReasonNoConnection
	}
	return ""
}

// unreachable reports whether a reason of reasonOf means that no server
// answered: it may the next time.
func unreachable(r dbreplica.Reason) bool {
	return r == dbreplica.ReasonStopped || r == dbreplica.ReasonNoConnection
}

// ---- looking after the running ones ----

// dropGone removes what this node keeps for sites that are gone. all are the
// container sites there are; one of the others may have left container mode, or
// be one that could not be read.
func (m *Manager) dropGone(ctx context.Context, all []ext.ContainerSite) {
	if m.cfg.Node == "" {
		return
	}
	kept, err := dbreplica.DatabaseSites(m.dataDir)
	if err != nil {
		slog.Error("containers: list what is kept for databases", "err", err)
		return
	}
	there := map[string]bool{}
	for _, cs := range all {
		there[cs.ViewID] = true
	}
	for _, id := range kept {
		if there[id] {
			continue
		}
		l := m.siteLock(id)
		if !l.tryLock() {
			continue // the next scan comes back to it
		}
		if _, err := m.sites.ContainerSite(id); errors.Is(err, ext.ErrSiteGone) {
			m.siteGone(ctx, id)
		}
		l.Unlock()
	}
}

// watchDatabases looks at the databases of a cluster's writer, one after the
// other and beside the scan: a server can take its time to answer. One look at
// all of them runs at a time.
func (m *Manager) watchDatabases(ctx context.Context, all []ext.ContainerSite) {
	if m.cfg.Node == "" || len(m.cfg.Databases.Secret) == 0 {
		return
	}
	m.mu.Lock()
	running := m.watching
	m.watching = true
	m.mu.Unlock()
	if running {
		return
	}
	go func() {
		defer func() {
			m.mu.Lock()
			m.watching = false
			m.mu.Unlock()
		}()
		for _, cs := range all {
			if ctx.Err() != nil || m.halted() {
				return
			}
			m.checkDatabases(ctx, cs.ViewID)
		}
	}()
}

// look is what a look at a database found.
type look struct {
	sv   Service
	c    candidate
	mute bool // it has no account to ask it with
	with bool // its container has the settings

	known bool // notes are the words for its owner
	notes []string

	asked    bool // obstacle is what in the database keeps it from having a replica, "" for nothing
	obstacle dbreplica.Reason

	up      bool // its server took the settings
	refused bool // its server does not come up
	// its server has the account of an earlier instance secret
	outdated bool
	settled  bool // it answered since its container started, or nobody waits for it
}

// checkDatabases looks at a running project's databases, keeps what it finds
// for the project's next start, and has it started again at once when they run
// with settings they must not have.
func (m *Manager) checkDatabases(ctx context.Context, id string) {
	cs, err := m.sites.ContainerSite(id)
	if err != nil || !wanted(cs) || cs.Observed.Status != store.ContainerRunning || cs.ComposeErr != "" {
		return
	}
	spec, err := Parse(cs.Compose)
	if err != nil {
		return
	}
	if !m.settingsOn() {
		m.checkTakenOver(ctx, cs, spec)
		return
	}
	var looks []look
	var notes []string
	candidates, known, asked := false, true, true
	for _, sv := range spec.Services {
		c, reason, isDatabase := candidateOf(spec, sv)
		if !isDatabase || c.Folder == "" || reason == dbreplica.ReasonPostgres {
			continue
		}
		m.compareKept(ctx, cs, c)
		if m.eventsOff(ctx, cs, c) {
			notes = append(notes, string(dbreplica.NoteEventsOff))
			candidates = true // for its sake the notes are the project's
		}
		if reason != "" {
			if in, found, err := m.databaseContainer(ctx, id, sv.Name); err == nil && found && !hasSettings(in) {
				m.checkHistory(cs, c, in.State.StartedAt, dbreplica.ReasonRestartNeeded, nil)
			}
			looks = append(looks, look{sv: sv, c: c, mute: true, settled: true})
			continue
		}
		l := m.checkDatabase(ctx, cs, sv, c)
		looks, notes = append(looks, l), append(notes, l.notes...)
		candidates, known, asked = true, known && l.known, asked && l.asked
	}

	// A replication has two ends, and only one of them says so.
	own := slices.ContainsFunc(looks, func(l look) bool { return l.obstacle == dbreplica.ReasonOwnReplication })
	again, noted := "", true
	for _, l := range looks {
		if l.outdated {
			again = cmp.Or(again, "the instance secret was replaced since a database started, whose replicas sign in with a password of it")
		}
		atOnce, err := m.noteLook(cs, l, own, asked)
		if err != nil {
			slog.Error("containers: note what keeps a database from having a replica", "site", id, "service", l.c.Service, "err", err)
			noted = false
		}
		if atOnce {
			again = "a database must not run with the settings for a replica"
		}
	}
	// Once it is noted, or the next start would have them again. And not while
	// another database may be in its recovery, which the start would stop.
	silent := slices.ContainsFunc(looks, func(l look) bool { return !l.settled }) &&
		m.now().Sub(cs.Observed.AppliedAt) < refusedWithin
	if again != "" && noted && !silent {
		m.startAgain(cs, again)
	}

	if !candidates || !known {
		return
	}
	// In the order the owner reads them.
	slices.SortFunc(notes, func(a, b string) int { return slices.Index(ownerNotes, a) - slices.Index(ownerNotes, b) })
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.databases[id]; d != nil {
		d.notes, d.appliedAt = slices.Compact(notes), cs.Observed.AppliedAt
	}
}

// checkTakenOver is checkDatabases on a node that gives no database the settings.
// It may have taken one over all the same: the owner hears of events that stay
// off, and the copies that are kept of it are compared with it. All other words
// are about the settings.
func (m *Manager) checkTakenOver(ctx context.Context, cs ext.ContainerSite, spec *Spec) {
	off, was := false, slices.Contains(cs.Observed.Notes, string(dbreplica.NoteEventsOff))
	for _, sv := range spec.Services {
		c, reason, isDatabase := candidateOf(spec, sv)
		if !isDatabase || c.Folder == "" || reason == dbreplica.ReasonPostgres {
			continue
		}
		m.compareKept(ctx, cs, c)
		off = m.eventsOff(ctx, cs, c) || off
	}
	if !off && !was {
		return
	}
	var notes []string
	if off {
		notes = []string{string(dbreplica.NoteEventsOff)}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.siteDatabases(cs.ViewID)
	d.notes, d.appliedAt = notes, cs.Observed.AppliedAt
}

// noteLook keeps what a look found for the database's next start. own says
// that its owner replicates a database of the project, and asked that every
// one of them could say so. atOnce reports that the database runs with settings
// it must not have, so that its project has to start again now: a server that
// does not come up with them, or one end of its owner's replication.
//
// A log that is off, a filter or a folder from a file of the owner's keeps no
// database from the settings: with them the server says so (ReplicationReady),
// and once the file is mended it says that, too. What it wrote meanwhile is a
// gap in its history, which is noted for itself (checkHistory).
func (m *Manager) noteLook(cs ext.ContainerSite, l look, own, asked bool) (atOnce bool, err error) {
	id := cs.ViewID
	set := func(n dbreplica.Note, text string) error {
		return dbreplica.SetNote(m.dataDir, id, l.c.Folder, n, text)
	}
	takeAway := func(n dbreplica.Note) error { return dbreplica.ClearNote(m.dataDir, id, l.c.Folder, n) }
	reason, err := m.noted(id, l.sv, l.c)
	switch {
	case err != nil:
	case l.with && l.refused && reason != dbreplica.ReasonSettingsRefused:
		slog.Warn("containers: a database does not come up with the settings for a replica", "site", id, "service", l.c.Service)
		err = m.noteRefusal(id, l.sv, l.c)
	case l.with && l.up, !l.with && l.refused:
		// It came up with them after all, or does not without them either:
		// they were not the cause.
		err = takeAway(dbreplica.NoteRefused)
	}
	if err != nil {
		return false, err
	}

	obstacle := l.obstacle
	if own {
		obstacle = dbreplica.ReasonOwnReplication
	}
	word, there, err := dbreplica.ReadNote(m.dataDir, id, l.c.Folder, dbreplica.NoteNoReplica)
	switch {
	case err != nil:
		return false, err
	case !own && (!l.asked || !asked && word == string(dbreplica.ReasonOwnReplication)):
		// Nobody could look: what was noted stands.
	case obstacle != "" && word != string(obstacle):
		slog.Info("containers: a database cannot have a replica; its next start is without the settings for one", "site", id, "service", l.c.Service, "reason", obstacle.Text())
		err = set(dbreplica.NoteNoReplica, string(obstacle))
	case obstacle == "" && there:
		err = takeAway(dbreplica.NoteNoReplica)
	}
	if err != nil {
		return false, err
	}
	if reason, err = m.noted(id, l.sv, l.c); err != nil {
		return false, err
	}
	if !l.mute || reason != "" {
		m.mu.Lock()
		if d := m.siteDatabases(id); !d.over {
			d.noReplica[l.c.Service] = finding[dbreplica.Reason]{cs.Observed.AppliedAt, reason}
		}
		m.mu.Unlock()
	}
	return l.with && (reason == dbreplica.ReasonOwnReplication || reason == dbreplica.ReasonSettingsRefused && l.refused), nil
}

// startAgain has a project started again whose databases must not run on as they
// were started, and says why. The manager's loop does it, as it does any other
// start. While somebody else is at work on the project, the next look comes back
// to it.
func (m *Manager) startAgain(was ext.ContainerSite, why string) {
	id := was.ViewID
	l := m.siteLock(id)
	if !l.tryLock() {
		return
	}
	defer l.Unlock()
	cs, err := m.sites.ContainerSite(id)
	if err != nil || m.halted() || !wanted(cs) || cs.Observed.Status != store.ContainerRunning ||
		!cs.Observed.AppliedAt.Equal(was.Observed.AppliedAt) || composeHash(cs) != composeHash(was) {
		return // it was started again meanwhile, or will be
	}
	slog.Warn("containers: a project is started again for its databases", "site", id, "owner", cs.Owner, "why", why)
	cs.Observed.AppliedHash = ""
	m.report(id, cs.Observed)
	m.Kick(id)
}

// The words for a project's owner about its databases (ContainerState.Notes).
const noteSavedVariables = "persisted-settings"

var ownerNotes = []string{noteSavedVariables, string(dbreplica.ReasonOwnReplication), string(dbreplica.ReasonNotInnoDB),
	string(dbreplica.ReasonNoAccount), string(dbreplica.ReasonInitConnect), string(dbreplica.NoteEventsOff)}

// databaseNotes are the words for the project's owner. known is false until
// all of its databases were looked at since the project's last start: until
// then nobody can say that a word is out of date.
func (m *Manager) databaseNotes(cs ext.ContainerSite) (notes []string, known bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.databases[cs.ViewID]
	if d == nil || d.appliedAt.IsZero() || !d.appliedAt.Equal(cs.Observed.AppliedAt) {
		return nil, false
	}
	return slices.Clone(d.notes), true
}

// checkDatabase looks at one database. It asks its server once after each
// start, and about its tables once a day.
func (m *Manager) checkDatabase(ctx context.Context, cs ext.ContainerSite, sv Service, c candidate) (l look) {
	id := cs.ViewID
	l = look{sv: sv, c: c}
	w := m.watched(id, c.Service)
	if w.lock.lockCtx(ctx) != nil {
		return l
	}
	defer w.lock.Unlock()
	in, found, err := m.databaseContainer(ctx, id, c.Service)
	if err != nil || !found {
		return l
	}
	w.of(in)
	l.with = hasSettings(in)
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	answer := dbreplica.ReasonRestartNeeded
	if l.with {
		answer, err = m.settingsOf(ctx, w, in.ID, id, c)
	}
	if !w.outdated {
		m.checkHistory(cs, c, w.silentSince(), answer, err)
	}
	defer func() {
		l.up, l.outdated = l.with && w.up, l.with && w.outdated
		l.settled = l.settled || l.refused || w.asked || !w.checked.IsZero()
	}()
	// Docker calls a container running, too, while it waits to start it again.
	if in.State.Status == "running" {
		w.up = w.up || w.running
		w.running = true
	}
	if !w.checked.IsZero() && m.now().Sub(w.checked) < recheckAfter {
		return w.last
	}
	reason, err := m.noted(id, sv, c)
	if err != nil {
		slog.Error("containers: read what is noted about a database", "site", id, "service", c.Service, "err", err)
		return l
	}
	if !l.with && reason == "" {
		l.known, l.asked, l.settled = true, true, true // it gets the settings at its next start
		return l
	}
	obstacle, refusal := dbreplica.Reason(""), answer
	if !unreachable(answer) {
		obstacle, err = m.askObstacle(ctx, in.ID, id, c)
		refusal = reasonOf(err)
	}
	if unreachable(refusal) || err != nil && refusal == "" {
		soon := m.now().Sub(cs.Observed.AppliedAt) < refusedWithin || l.with && reason == dbreplica.ReasonSettingsRefused
		l.refused = w.seen && !w.up && in.RestartCount >= loopRestarts && soon
		w.seen = true
		return l
	}
	w.up, l.known = true, true
	// A database that was made anew while it ran without the settings does not
	// have the account, and gets it with them. Nothing is known against it.
	l.asked, l.obstacle = err == nil || !l.with && refusal == dbreplica.ReasonNoAccount, obstacle
	if l.with {
		names := savedVariables(siteFiles(m.dataDir, id), c.Folder)
		if len(names) > 0 {
			l.notes = append(l.notes, noteSavedVariables)
			if !slices.Equal(names, w.saved) {
				slog.Warn("containers: a database does not load the variables saved in it with SET PERSIST; a setting belongs into the service's command or a file in /etc/mysql/conf.d",
					"site", id, "service", c.Service, "variables", strings.Join(names, " "))
			}
		}
		w.saved = names
		if refusal == dbreplica.ReasonNoAccount && !w.outdated || refusal == dbreplica.ReasonInitConnect {
			l.notes = append(l.notes, string(refusal))
		}
	}
	for _, r := range []dbreplica.Reason{dbreplica.ReasonOwnReplication, dbreplica.ReasonNotInnoDB} {
		if obstacle == r || !l.asked && reason == r {
			l.notes = append(l.notes, string(r))
		}
	}
	w.checked, w.last = m.now(), l
	return l
}

// obstacleQuery counts the tables a replica could not have, and answers a row
// for each server this one replicates from.
const obstacleQuery = "SELECT COUNT(*) FROM information_schema.tables WHERE table_type='BASE TABLE' AND engine<>'InnoDB' " +
	"AND table_schema NOT IN ('mysql','sys','information_schema','performance_schema'); SHOW REPLICA STATUS;"

// askObstacle is what in the database keeps it from having a replica, "" for
// nothing.
func (m *Manager) askObstacle(ctx context.Context, container, id string, c candidate) (dbreplica.Reason, error) {
	tables, own, err := m.askCount(ctx, container, id, c, obstacleQuery)
	switch {
	case err != nil:
		return "", err
	case own:
		return dbreplica.ReasonOwnReplication, nil
	case tables > 0:
		return dbreplica.ReasonNotInnoDB, nil
	}
	return "", nil
}

// askCount asks a query that counts something and then shows the servers this
// one replicates from. own reports one that is the owner's.
func (m *Manager) askCount(ctx context.Context, container, id string, c candidate, query string) (n uint64, own bool, err error) {
	rows, err := m.ask(ctx, container, id, c, query)
	if err != nil {
		return 0, false, err
	}
	if len(rows) == 0 || len(rows[0]) != 1 {
		return 0, false, errNoAnswer
	}
	if n, err = strconv.ParseUint(rows[0][0], 10, 64); err != nil {
		return 0, false, errNoAnswer
	}
	// The third column is the account it signs in with there. A database
	// that was a replica of Sitebin's before may still name that.
	own = slices.ContainsFunc(rows[1:], func(r []string) bool { return len(r) > 2 && r[2] != "" && r[2] != dbreplica.User })
	return n, own, nil
}

// savedVariables are the names of the variables saved with SET PERSIST in the
// data folder of a database: files is the site's files/. The customer's server
// writes that file, so nothing but names of variables is taken from it.
func savedVariables(files, folder string) []string {
	root, err := os.OpenRoot(files)
	if err != nil {
		return nil
	}
	defer root.Close()
	f, _, err := fsx.OpenRegular(root, folder+"/mysqld-auto.cnf")
	if err != nil {
		return nil
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, askMax))
	if err != nil {
		return nil
	}
	var groups map[string]json.RawMessage
	if json.Unmarshal(b, &groups) != nil {
		return nil
	}
	var names []string
	var collect func(raw json.RawMessage)
	collect = func(raw json.RawMessage) {
		var vars map[string]json.RawMessage
		if json.Unmarshal(raw, &vars) != nil {
			return
		}
		for name, v := range vars {
			if name == "mysql_server_static_options" { // a group in the group, in 8.0
				collect(v)
			} else if variableName.MatchString(name) {
				names = append(names, name)
			}
		}
	}
	for name, raw := range groups {
		if strings.HasPrefix(name, "mysql_") {
			collect(raw)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	return names[:min(len(names), maxSavedNames)]
}

var variableName = regexp.MustCompile(`^[a-z][a-z0-9_.]{0,63}$`)

// maxSavedNames bounds a line of the log.
const maxSavedNames = 50
