//go:build ee

package containers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/dbexec"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// How the databases of a project stop when another node becomes the writer.
// The new one starts from its replica, and may do so only when that has
// everything. So a database first takes no more writes, then its streams to
// the followers run out, and what is recorded of its stop is a digest of all
// the transactions it ever had: the checkpoint, which a replica compares with
// its own.

// DatabaseStreams is the cluster's relay between the databases here and their
// replicas on the followers. The zero value is a node without one.
type DatabaseStreams struct {
	// Close ends a service's streams for a use and refuses new ones, and
	// Drain refuses new replication streams and lets those there are run out:
	// wait returns nil once each ended by itself, and an error when one had to
	// be cut. That is one on which nothing moves for a while although something
	// is under way, or although the database ended it. As long as the database
	// says nothing, only wait's context ends a stream.
	Close func(site, service string, use dbreplica.StreamUse)
	Drain func(site, service string) (wait func(context.Context) error)
	// Connected reports whether a follower has a replication stream.
	Connected func(site, service string) bool
}

// follows reports whether a replica of the service's is connected.
func (s DatabaseStreams) follows(site, service string) bool {
	return s.Drain != nil && s.Close != nil && s.Connected != nil && s.Connected(site, service)
}

// Unproven is the checkpoint of a database that was stopped for a change of
// the writer without a proof for any replica: none was connected.
const Unproven = "unproven"

// Checkpoint is the digest of a set of transactions as MySQL prints it.
func Checkpoint(gtidSet string) string {
	entries := strings.Split(strings.ToLower(strings.Join(strings.Fields(gtidSet), "")), ",")
	entries = slices.DeleteFunc(entries, func(e string) bool { return e == "" })
	slices.Sort(entries)
	sum := sha256.Sum256([]byte(strings.Join(entries, ",")))
	return hex.EncodeToString(sum[:])
}

const (
	// databaseGrace is how long a database may take to stop. One that takes
	// longer ends the change of the writer, and goes on here.
	databaseGrace = 30 * time.Second
	// questionMax bounds one question to a database, and endOthersMax the wait
	// for the end of what its replicas still ask.
	questionMax  = 10 * time.Second
	endOthersMax = 10 * time.Second
	// readOnlyMax bounds readOnlySQL. A server that takes writes gets four locks
	// for it one after the other, two to become read-only and two more to
	// become super read-only, and waits up to 5 s for each. The rest is for
	// the client.
	readOnlyMax = 25 * time.Second
	// runOutMax is how long the streams may take to run out.
	runOutMax = 30 * time.Second
)

// lookAgain is the pause between two looks at a database that stops. A var so
// that the tests can shorten it.
var lookAgain = 200 * time.Millisecond

const (
	// readOnlySQL ends all writes. A transaction that is merely open does not
	// hold it up, and cannot commit any more; a statement that runs does. The
	// bound is the session's: a statement whose client was cut goes on waiting
	// in the server and would take effect later.
	readOnlySQL = "SET SESSION lock_wait_timeout=5; SET GLOBAL super_read_only=ON"
	// sessionsSQL are the sessions of the replicas, without its own. The
	// catalogue switches the performance schema off, whose tables are empty
	// then.
	sessionsSQL = "SELECT id, command, IFNULL(state,'') FROM information_schema.processlist WHERE user='" + dbreplica.User +
		"' AND id<>CONNECTION_ID()"
	historySQL = "SELECT @@GLOBAL.gtid_executed"

	// sentAll is in the state of a session that has nothing more to send:
	// "Source has sent all binlog to replica; …", or "Master has sent all
	// binlog to slave; …" where the owner sets terminology_use_previous.
	sentAll = " has sent all binlog to "

	errLockWait = 1205 // MySQL's number for a lock that it waited for in vain
)

// stopDatabases stops a project for a change of the writer so that its
// replicas can prove they have everything. It returns the checkpoint per
// service: the digest, or Unproven when no replica was connected. An error
// means: a replica was connected and could not be brought up to date.
//
// A database without a connected replica is Unproven and left to whoever removes
// the containers, and so is the whole project when it has no other: it stops as
// it would without any replicas, whatever the Engine says. After an error some
// of the project may be stopped or read-only, and only a new start of it ends
// that.
func (m *Manager) stopDatabases(ctx context.Context, cs ext.ContainerSite, spec *Spec) (map[string]string, error) {
	if spec == nil || !m.settingsOn() {
		return nil, nil
	}
	id := cs.ViewID
	points, databases := map[string]string{}, map[string]bool{}
	var stops []*databaseStop
	for _, sv := range spec.Services {
		c, _, isDatabase := candidateOf(spec, sv)
		if !isDatabase {
			continue
		}
		databases[sv.Name], points[sv.Name] = true, Unproven
		if !m.cfg.Streams.follows(id, sv.Name) {
			continue
		}
		in, found, err := m.databaseContainer(ctx, id, sv.Name)
		if err != nil {
			return nil, fmt.Errorf("the container of the database %s: %w", sv.Name, err)
		}
		if found && in.State.Running && hasSettings(in) {
			stops = append(stops, &databaseStop{m: m, id: id, c: c, in: in})
		}
	}
	if len(stops) == 0 {
		return points, nil
	}

	if runs(cs.Observed) {
		// From here on it does not run, and it is not stopped yet: a follower
		// would take that for the end of the project. Nothing counts as
		// applied, so should this process end in the middle, the next one
		// starts the project again, which ends the read-only state, too.
		stopping := cs.Observed
		stopping.Status, stopping.Message, stopping.AppliedHash = store.ContainerStarting, suspendMessage, ""
		if err := m.report(id, stopping); err != nil {
			return nil, err // before anything of it stopped
		}
	}
	if err := m.stopServices(ctx, id, func(service string) bool { return !databases[service] }); err != nil {
		return nil, err
	}
	errs := make([]error, len(stops))
	var wg sync.WaitGroup
	for i, s := range stops {
		wg.Go(func() { s.point, errs[i] = s.run(ctx) })
	}
	wg.Wait()
	for i, s := range stops {
		points[s.c.Service] = s.point
		if errs[i] != nil {
			errs[i] = fmt.Errorf("the database %s: %w", s.c.Service, errs[i])
		}
	}
	if err := errors.Join(errs...); err != nil {
		err = fmt.Errorf("%w (`sitebin cluster replica off %s` on a follower goes on without its replicas)", err, id)
		if open := m.cfg.Databases.OpenStreams; open != nil {
			for _, s := range stops {
				open(id, s.c.Service)
			}
		}
		return nil, err
	}
	return points, nil
}

// stopServices stops the containers of a site's services, those which has
// names. One that does not stop is no error: it is removed later, and until
// then its databases take no writes.
func (m *Manager) stopServices(ctx context.Context, id string, which func(service string) bool) error {
	list, err := m.eng.ContainerList(ctx, labelManaged+"=true", labelSite+"="+id)
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	for _, c := range list {
		if c.Labels[labelSite] != id || !m.own(c.Labels) || !which(c.Labels[labelService]) {
			continue
		}
		wg.Go(func() {
			if err := m.eng.ContainerStop(ctx, c.ID, appGrace); err != nil {
				slog.Warn("containers: a service did not stop before its databases", "site", id, "service", c.Labels[labelService], "err", err)
			}
		})
	}
	wg.Wait()
	return nil
}

// databaseStop is the stop of one database that was started with the settings
// for a replica.
type databaseStop struct {
	m     *Manager
	id    string
	c     candidate
	in    Inspect
	point string
}

// run stops the database and answers its checkpoint. It is Unproven, and the
// database left as it is, when no replica is connected. That is the relay's
// word, not the database's: a replica has no other way to it, and nobody can
// hold up the change of the writer from inside a database that has none.
//
// Whatever cannot be read is an error and never means that there is no replica.
func (s *databaseStop) run(ctx context.Context) (string, error) {
	streams := s.m.cfg.Streams
	// First, because a replica that lost its connection makes a new one after
	// 5 s: whoever is counted below was there, and nobody comes after it.
	ranOut := streams.Drain(s.id, s.c.Service)
	if !streams.follows(s.id, s.c.Service) {
		return Unproven, nil // it went while the other services stopped
	}
	// Whoever holds it may ask the database to begin its history again.
	w := s.m.watched(s.id, s.c.Service)
	if err := w.lock.lockCtx(ctx); err != nil {
		return "", fmt.Errorf("it was still being looked at when the wait ended: %w", err)
	}
	defer w.lock.Unlock()

	var dumps []dump
	if err := repeat(ctx, func(ctx context.Context) (err error) {
		dumps, _, err = s.sessions(ctx)
		return err
	}); err != nil {
		return "", fmt.Errorf("nobody knows how far its replicas are: %w", err)
	}
	if len(dumps) == 0 {
		return Unproven, nil // one that only connects may lack anything
	}
	if _, err := s.query(ctx, readOnlyMax, readOnlySQL); err != nil {
		var said sqlError
		if errors.As(err, &said) && said.Code == errLockWait {
			return "", errors.New("a statement that still runs in it keeps it from becoming read-only")
		}
		return "", fmt.Errorf("it did not become read-only: %w", err)
	}
	// A server that is read-only still takes the marks that a replica's check
	// writes. One after the history was read would not be in the checkpoint.
	streams.Close(s.id, s.c.Service, dbreplica.StreamChecks)
	if err := s.othersEnd(ctx); err != nil {
		return "", err
	}
	history, err := s.history(ctx)
	if err != nil {
		return "", err
	}
	if history == Checkpoint("") {
		return Unproven, nil // a server with nothing in it would have the same
	}
	if err := s.runOut(ctx, ranOut); err != nil {
		return "", fmt.Errorf("its replicas did not get everything: %w", err)
	}
	last, err := s.history(ctx)
	if err != nil {
		return "", err
	}
	if last != history {
		return "", errors.New("it was written to after it had become read-only")
	}
	if err := s.stop(ctx); err != nil {
		return "", err
	}
	return history, nil
}

// query runs a line of statements on the database, over TCP as ask does.
func (s *databaseStop) query(ctx context.Context, limit time.Duration, statement string) ([][]string, error) {
	eng, ok := s.m.eng.(dbexec.Engine)
	if !ok {
		return nil, errors.New("the container engine runs no commands")
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return clientQuery(ctx, eng, s.in.ID, dbreplica.Password(s.m.cfg.Databases.Secret, s.id, s.c.Folder), statement,
		"--protocol=TCP", "--host=127.0.0.1", "--port="+strconv.Itoa(s.c.Port), "--ssl-mode=REQUIRED")
}

// repeat asks one question until it is answered, for questionMax: on a busy host
// an answer may get lost. Its error is the last one that is not only the end of
// the time.
func repeat(ctx context.Context, ask func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, questionMax)
	defer cancel()
	var last error
	for {
		err := ask(ctx)
		if err == nil {
			return nil
		}
		if last == nil || ctx.Err() == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return last
		case <-time.After(lookAgain):
		}
	}
}

// dump is a session that sends the log to a replica. done is that it has sent
// all there is, as far as its socket.
type dump struct {
	id   string
	done bool
}

var sessionID = regexp.MustCompile(`^[0-9]{1,20}$`)

// sessions are the replicas' sessions in the database: those that send the log,
// and the number of all others.
func (s *databaseStop) sessions(ctx context.Context) (dumps []dump, others int, err error) {
	rows, err := s.query(ctx, questionMax, sessionsSQL)
	if err != nil {
		return nil, 0, err
	}
	for _, r := range rows {
		if len(r) != 3 || !sessionID.MatchString(r[0]) {
			return nil, 0, errNoAnswer
		}
		if strings.HasPrefix(r[1], "Binlog Dump") {
			dumps = append(dumps, dump{r[0], strings.Contains(r[2], sentAll)})
		} else {
			others++
		}
	}
	return dumps, others, nil
}

// othersEnd waits until the replicas have no session but those that send the
// log. The server ends one only once its statement did, also when the
// connection is gone.
func (s *databaseStop) othersEnd(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, endOthersMax)
	defer cancel()
	var failed error // the last look, unless the end of the time cut it off
	for {
		_, others, err := s.sessions(ctx)
		if err == nil && others == 0 {
			return nil
		}
		if ctx.Err() == nil {
			failed = err
		}
		select {
		case <-ctx.Done():
			if failed != nil {
				return fmt.Errorf("nobody knows what its replicas still ask: %w", failed)
			}
			return fmt.Errorf("what its replicas asked did not end: %w", ctx.Err())
		case <-time.After(lookAgain):
		}
	}
}

// history is the digest of all transactions the database ever had.
func (s *databaseStop) history(ctx context.Context) (string, error) {
	var rows [][]string
	if err := repeat(ctx, func(ctx context.Context) (err error) {
		rows, err = s.query(ctx, questionMax, historySQL)
		if err == nil && (len(rows) != 1 || len(rows[0]) != 1) {
			err = errNoAnswer
		}
		return err
	}); err != nil {
		return "", fmt.Errorf("its history cannot be read: %w", err)
	}
	return Checkpoint(rows[0][0]), nil
}

// runOut waits until the replicas have every byte of the log. That the server
// has sent everything only means that it wrote it to its socket. So it is told
// to end each of the sessions then: it closes them behind the last byte, and
// the streams end with it (ranOut). A database that waits for its replicas to
// go would need up to 8 s more to stop.
func (s *databaseStop) runOut(ctx context.Context, ranOut func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, runOutMax)
	defer cancel()
	ended := make(chan error, 1)
	// From the start: it also ends a stream on which nothing moves while the
	// server still has something to send.
	go func() {
		ended <- ranOut(ctx)
		cancel()
	}()
	done := map[string]bool{}
	var failed error // the last look, unless the end of the wait cut it off
	for {
		dumps, _, err := s.sessions(ctx)
		if ctx.Err() == nil {
			failed = err
		}
		before := done
		done = map[string]bool{}
		var ends sync.WaitGroup
		for _, d := range dumps {
			// Twice in a row: it may not have woken up for the last
			// transaction the first time.
			if done[d.id] = d.done; d.done && before[d.id] {
				ends.Go(func() {
					// Without its answer the session is there again the next time.
					_, _ = s.query(ctx, questionMax, "KILL "+d.id)
				})
			}
		}
		ends.Wait()
		select {
		case <-ctx.Done():
			err := <-ended
			if err != nil && failed != nil {
				return fmt.Errorf("nobody knows how far they are: %w; %w", failed, err)
			}
			return err
		case <-time.After(lookAgain):
		}
	}
}

// stop stops the server. One that did not end well, or that started again in
// the meantime and was not read-only then, proves nothing.
func (s *databaseStop) stop(ctx context.Context) error {
	if err := s.m.eng.ContainerStop(ctx, s.in.ID, databaseGrace); err != nil {
		return fmt.Errorf("it did not stop: %w", err)
	}
	in, err := s.m.eng.ContainerInspect(ctx, s.in.ID)
	switch {
	case err != nil:
		return fmt.Errorf("nobody knows how it ended: %w", err)
	case in.State.Running:
		return errors.New("it runs again after its stop")
	case in.State.ExitCode != 0:
		return fmt.Errorf("it did not end well (exit code %d)", in.State.ExitCode)
	case !in.State.StartedAt.Equal(s.in.State.StartedAt):
		return errors.New("it started again while it was being stopped")
	}
	return nil
}
