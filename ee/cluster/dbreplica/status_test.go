//go:build ee

package dbreplica

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestWorstFirst(t *testing.T) {
	st := func(site, service string, s State) Status { return Status{Site: site, Service: service, State: s} }
	want := []Status{
		st("b", "db", "from-a-later-version"),
		st("a", "db", Broken), st("c", "a", Broken), st("c", "b", Broken),
		st("b", "db", Waiting),
		st("a", "db", Seeding),
		st("a", "db", None),
		st("a", "db", Replicating), st("z", "db", Replicating),
	}
	all := slices.Clone(want)
	slices.Reverse(all)
	before := slices.Clone(all)
	if got := Worst(all, MaxStatuses); !reflect.DeepEqual(got, want) {
		t.Errorf("Worst = %v", got)
	}
	if got := Worst(all, 4); !reflect.DeepEqual(got, want[:4]) {
		t.Errorf("the worst four are %v", got)
	}
	if !reflect.DeepEqual(all, before) {
		t.Error("the caller's list changed")
	}
	for _, n := range []int{0, -1} {
		if got := Worst(all, n); len(got) != 0 {
			t.Errorf("Worst(…, %d) = %v", n, got)
		}
	}
	if got := Worst(nil, 5); len(got) != 0 {
		t.Errorf("Worst of nothing = %v", got)
	}
}

func TestReasonTexts(t *testing.T) {
	words := map[Reason]string{
		ReasonPostgres: "postgres", ReasonWrapper: "wrapper", ReasonNoVolume: "no-volume", ReasonSharedVolume: "shared-volume",
		ReasonOwnInitFile: "own-init-file", ReasonOwnDatadir: "own-datadir", ReasonFilteredLog: "filtered-log",
		ReasonNoBinaryLog: "no-binary-log", ReasonMountInTheWay: "mount-in-the-way", ReasonNotInnoDB: "not-innodb",
		ReasonWritesElsewhere: "writes-elsewhere",
		ReasonRestartNeeded:   "restart-needed", ReasonSettingsOverridden: "settings-overridden", ReasonTLSOff: "tls-off",
		ReasonOff: "off", ReasonWriterOff: "writer-off", ReasonWriterTooOld: "writer-too-old", ReasonNewerVersion: "newer-version",
		ReasonStopped: "stopped", ReasonNoRoom: "no-room", ReasonNoMemory: "no-memory", ReasonNoConnection: "no-connection",
		ReasonNoAccount: "no-account", ReasonCloneRefused: "clone-refused", ReasonGaveUp: "gave-up", ReasonDiverged: "diverged",
		ReasonLogPurged: "log-purged", ReasonApplierError: "applier-error", ReasonEngine: "engine",
		ReasonMemoryLimit: "memory-limit", ReasonEmpty: "empty", ReasonNoCopy: "no-copy", ReasonUnreadable: "unreadable",
		ReasonTakingOver: "taking-over", ReasonContainersOff: "containers-off", ReasonReplaced: "replaced",
		ReasonOlderVersion: "older-version", ReasonInterrupted: "interrupted", ReasonInTheWay: "in-the-way",
		ReasonNoContainerSite: "no-container-site", ReasonUnknown: "unknown", ReasonOtherFileSystem: "other-file-system",
		ReasonOwnReplication: "own-replication", ReasonSettingsRefused: "settings-refused",
		ReasonInitConnect: "init-connect", ReasonWritesHang: "writes-hang",
		ReasonUnknownOption: "unknown-option", ReasonRecordSetAside: "record-set-aside", ReasonUnfinished: "unfinished",
		ReasonInUse: "in-use", ReasonLocked: "locked", ReasonOnlyCopy: "only-copy",
	}
	if len(words) != 52 || len(words) != len(reasonTexts) {
		t.Fatalf("%d words, %d texts", len(words), len(reasonTexts))
	}
	seen := map[string]Reason{}
	for r, word := range words {
		if string(r) != word {
			t.Errorf("%q should be %q", string(r), word)
		}
		text := r.Text()
		if text == "" || text == word || strings.HasSuffix(text, ".") || strings.TrimSpace(text) != text {
			t.Errorf("%s: %q does not fit after a colon", word, text)
		}
		if other, twice := seen[text]; twice {
			t.Errorf("%s and %s say the same: %q", word, string(other), text)
		}
		seen[text] = r
	}
}

// A word this version does not know comes from another node.
func TestAnUnknownReasonShowsAsItselfCleaned(t *testing.T) {
	for in, want := range map[Reason]string{
		"":                               "",
		"moon-phase":                     "moon-phase",
		"a\x1b[31mb\nc":                  "a?[31mb?c",
		"x\u202ey":                       "x?y", // it would turn the text after it round
		"bad\xffbyte":                    "bad?byte",
		Reason(strings.Repeat("ä", 200)): strings.Repeat("ä", 64),
	} {
		if got := in.Text(); got != want {
			t.Errorf("Text(%q) = %q, want %q", string(in), got, want)
		}
	}
}
