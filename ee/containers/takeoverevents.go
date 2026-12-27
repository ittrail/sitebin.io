//go:build ee

package containers

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/fsx"
)

// The events of a database that a replica became.
//
// A replica has every event of its primary switched off. The first start of the
// database here switches on those that ran on the old writer, with a statement
// each in the init file: an ALTER EVENT makes whoever runs it the definer, so each
// one names the definer there was. Once the server has answered which are still off,
// the statements go, and the site's owner is told of the ones that nobody meant to
// be off.

// eventsQuery names the events that a server has from its primary and does not
// run, with their definers. In HEX: a customer chose the names.
const eventsQuery = "SELECT HEX(event_schema), HEX(event_name), HEX(definer) FROM information_schema.events " +
	"WHERE status IN ('REPLICA_SIDE_DISABLED','SLAVESIDE_DISABLED') ORDER BY event_schema, event_name"

// eventsAgain is how often a server is asked whether its owner has switched on
// what was left off.
const eventsAgain = time.Hour

// Lines of an events.sql, which mysqld skips.
const (
	eventsUnread = "-- Which events the database has could not be read, so none is switched on.\n"
	eventsNone   = "-- Which events were switched off is not known, so none is switched on.\n"
	eventsSome   = "-- The events that ran before this node took the database over.\n"
	eventOff     = "-- off: "
	eventsOf     = "-- of: " // begins the file: the words that are in the database's folder, too
)

var switchOnRe = regexp.MustCompile("(?m)^ALTER DEFINER=`(?:[^`]|``)*`@`(?:[^`]|``)*` EVENT (`(?:[^`]|``)+`\\.`(?:[^`]|``)+`) ENABLE;$")

// writeEvents writes what the first start of the replica's database runs. That is
// for this database alone, so the same words begin the file and are in its folder.
func (t *taking) writeEvents(r dbreplica.Record, sql []byte) error {
	of := fmt.Sprintf("%s %d", r.Data, t.epoch)
	if err := dbreplica.MarkCopy(t.m.dataDir, t.site, r.Folder, r.Data, of); err != nil {
		return err
	}
	return dbreplica.WriteEvents(t.m.dataDir, t.site, r.Folder, slices.Concat([]byte(eventsOf+of+"\n"), sql))
}

// takenOver answers the statements that a take-over left for a database's next
// start, and whether they are for the one that is in the site's folder.
func takenOver(dataDir, id, folder string) (sql []byte, there, same bool, err error) {
	sql, there, err = dbreplica.ReadEvents(dataDir, id, folder)
	if !there || err != nil {
		return nil, there, false, err
	}
	of, found := strings.CutPrefix(string(sql), eventsOf)
	of, _, _ = strings.Cut(of, "\n")
	mark, err := takeOverMark(siteFiles(dataDir, id), folder)
	return sql, true, found && of != "" && of == mark, err
}

// takeOverMark is what TakeOverMark says in a site's folder, "" without one. The
// site's owner can write it as any other file there, so it is only compared.
func takeOverMark(files, folder string) (string, error) {
	root, err := os.OpenRoot(files)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	defer root.Close()
	f, _, err := fsx.OpenRegular(root, folder+"/"+dbreplica.TakeOverMark)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fsx.ErrNotRegular) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 100))
	return string(b), err
}

// dropOthersEvents removes the statements for a database that is not in its folder
// any more. The one that is there has its events as its owner left them.
func (m *Manager) dropOthersEvents(id string, c candidate) error {
	_, there, same, err := takenOver(m.dataDir, id, c.Folder)
	if err != nil || !there || same {
		return err
	}
	slog.Warn("containers: another database is in the place of one that was taken over, or its mark is gone; its events stay as they are", "site", id, "service", c.Service)
	return dbreplica.RemoveEvents(m.dataDir, id, c.Folder)
}

// eventsStayOff ends the statements of a database that is about to start without
// the init file: at a later start they would run over what its owner chose
// meanwhile. The owner is told of the events instead.
func (m *Manager) eventsStayOff(id string, c candidate) {
	sql, there, same, err := takenOver(m.dataDir, id, c.Folder)
	if err == nil && !there {
		return
	}
	if err == nil && same {
		var names []string
		for _, on := range switchOnRe.FindAllSubmatch(sql, -1) {
			names = append(names, string(on[1]))
		}
		b, merr := json.Marshal(names) // "null" when nobody knows which: then every one counts
		if err = merr; err == nil && (len(names) > 0 || !strings.Contains(string(sql), eventsSome)) {
			err = dbreplica.SetNote(m.dataDir, id, c.Folder, dbreplica.NoteEventsOff, string(b))
		}
	}
	if err == nil {
		err = dbreplica.RemoveEvents(m.dataDir, id, c.Folder)
	}
	if err != nil {
		slog.Error("containers: end the statements for the events of a database that was taken over", "site", id, "service", c.Service, "err", err)
	}
}

// replicaEvent is an event that a server has from its primary.
type replicaEvent struct{ schema, name, definer string }

func (e replicaEvent) String() string { return dbreplica.EventName(e.schema, e.name) }

// readEvents reads the answer to eventsQuery.
func readEvents(rows [][]string) ([]replicaEvent, error) {
	out := make([]replicaEvent, 0, len(rows))
	for _, row := range rows {
		if len(row) != 3 {
			return nil, errReplicaAnswer
		}
		var v [3]string
		for i := range row {
			raw, err := hex.DecodeString(row[i])
			if err != nil {
				return nil, errReplicaAnswer
			}
			v[i] = string(raw)
		}
		out = append(out, replicaEvent{v[0], v[1], v[2]})
	}
	return out, nil
}

// eventsFile is what the first start of the database runs to switch its events on,
// a statement a line, and how many those are. An event that did not run on the old
// writer is named in a comment.
//
// What the customer chose is in a statement only between quotes, and never with a
// character that would end the line: the server runs each line as root.
func (t *taking) eventsFile(r dbreplica.Record, events []replicaEvent) (file []byte, on int) {
	if r.EventsUnknown || len(r.EventsOff) >= dbreplica.MaxEventsOff {
		return []byte(eventsNone), 0 // one that is not on a full list may have been off
	}
	var b strings.Builder
	b.WriteString(eventsSome)
	for _, name := range r.EventsOff {
		b.WriteString(eventOff + strconv.QuoteToASCII(name) + "\n")
	}
	for _, e := range events {
		if slices.Contains(r.EventsOff, e.String()) {
			continue
		}
		at := strings.LastIndexByte(e.definer, '@')
		if at < 0 || !quotable(e.schema) || !quotable(e.name) || !quotable(e.definer) {
			slog.Warn("containers: an event of a database stays switched off, since its name or its definer cannot be written into a statement",
				append(t.log(), "service", r.Service, "event", strconv.QuoteToASCII(e.String()))...)
			continue
		}
		quote := func(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }
		fmt.Fprintf(&b, "ALTER DEFINER=%s@%s EVENT %s ENABLE;\n", quote(e.definer[:at]), quote(e.definer[at+1:]), e)
		on++
	}
	return []byte(b.String()), on
}

// quotable reports whether s can stand between backticks on one line.
func quotable(s string) bool {
	return s != "" && utf8.ValidString(s) && !strings.ContainsFunc(s, func(c rune) bool {
		return unicode.IsControl(c) || c == '\u2028' || c == '\u2029'
	})
}

// meantOff are the events that an events.sql says were off before.
func meantOff(file []byte) (off []string) {
	for line := range strings.Lines(string(file)) {
		if quoted, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), eventOff); ok {
			if name, err := strconv.Unquote(quoted); err == nil {
				off = append(off, name)
			}
		}
	}
	return off
}

// eventsOff reports whether events of a database are off that ran before this node
// took it over. The first answer of its server after that ends the statements that
// switched them on.
func (m *Manager) eventsOff(ctx context.Context, cs ext.ContainerSite, c candidate) bool {
	id, key := cs.ViewID, cs.ViewID+"/"+c.Folder
	failed := func(err error) {
		if m.saysNew("events of "+key, err.Error()) {
			slog.Error("containers: look which events of a database are switched on", "site", id, "service", c.Service, "err", err)
		}
	}
	file, fresh, err := dbreplica.ReadEvents(m.dataDir, id, c.Folder)
	word, noted, nerr := dbreplica.ReadNote(m.dataDir, id, c.Folder, dbreplica.NoteEventsOff)
	if err = errors.Join(err, nerr); err != nil {
		failed(err)
		return noted
	}
	m.mu.Lock()
	soon := m.now().Sub(m.takes.askedAt["events of "+key]) < eventsAgain
	m.mu.Unlock()
	if !fresh && (!noted || soon) {
		return noted
	}
	in, found, err := m.databaseContainer(ctx, id, c.Service)
	if err != nil || !found || !in.State.Running {
		return noted
	}
	rows, err := m.ask(ctx, in.ID, id, c, eventsQuery)
	if err != nil {
		if hasSettings(in) {
			return noted // it is still starting, as a rule
		}
		// It runs without the init file, and may not know the account.
		return noted || fresh && strings.Contains(string(file), "\nALTER ")
	}
	events, err := readEvents(rows)
	if err != nil {
		failed(err)
		return noted
	}
	var before []string
	if !fresh {
		if err := json.Unmarshal([]byte(word), &before); err != nil {
			before = nil // of a note that says nothing, every event counts
		}
	}
	var off []string
	meant := meantOff(file)
	for _, e := range events {
		if name := e.String(); !slices.Contains(meant, name) && (fresh || before == nil || slices.Contains(before, name)) && len(off) < dbreplica.MaxEventsOff {
			off = append(off, strings.ToValidUTF8(name, "\ufffd"))
		}
	}
	if len(off) == 0 {
		err = dbreplica.ClearNote(m.dataDir, id, c.Folder, dbreplica.NoteEventsOff)
	} else if b, merr := json.Marshal(off); merr != nil {
		err = merr
	} else if string(b) != word {
		err = dbreplica.SetNote(m.dataDir, id, c.Folder, dbreplica.NoteEventsOff, string(b))
	}
	if err == nil && fresh {
		err = m.endEvents(cs, c)
		if errors.Is(err, errBusySite) {
			return len(off) > 0 // the next look comes back to it
		}
		if err == nil && len(off) > 0 {
			slog.Warn("containers: events of a database stayed switched off when this node took it over; its owner is told", "site", id, "service", c.Service, "events", len(off))
		}
	}
	if err != nil {
		failed(err)
		return len(off) > 0
	}
	m.saidOver("events of " + key)
	m.mu.Lock()
	m.takes.askedAt["events of "+key] = m.now()
	m.mu.Unlock()
	return len(off) > 0
}

var errBusySite = errors.New("somebody else is at work on the site")

// endEvents gives a database that was asked its ordinary init file. A start that
// runs at the same time would join the statements to it again.
func (m *Manager) endEvents(was ext.ContainerSite, c candidate) error {
	l := m.siteLock(was.ViewID)
	if !l.tryLock() {
		return errBusySite
	}
	defer l.Unlock()
	cs, err := m.sites.ContainerSite(was.ViewID)
	if err != nil {
		return err
	}
	if !cs.Observed.AppliedAt.Equal(was.Observed.AppliedAt) {
		return errBusySite
	}
	return dbreplica.EndEvents(m.dataDir, was.ViewID, c.Folder, dbreplica.Password(m.cfg.Databases.Secret, was.ViewID, c.Folder))
}
