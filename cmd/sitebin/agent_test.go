package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAgentRefusesAnIncompleteSetup(t *testing.T) {
	data := t.TempDir()
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"no data":         {nil, "-data is required"},
		"data not a dir":  {[]string{"-data", data + "/missing"}, "is not a directory"},
		"unknown source":  {[]string{"-data", data, "-source", "s3"}, "borg or dir"},
		"dir without dir": {[]string{"-data", data, "-source", "dir"}, "needs -dir"},
	} {
		err := runAgent(c.args)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

// The agent's Writer asks the CLI write gate about its data folder, afresh
// for every request, and keeps nothing the gate gives it: an answer that
// lets it through is finished at once, with nothing observed. Without the
// gate there is no Writer.
func TestAgentWriterAsksTheGate(t *testing.T) {
	data := t.TempDir()
	args := []string{"-data", data, "-source", "dir", "-dir", t.TempDir()}
	writer := func(t *testing.T) func() error {
		t.Helper()
		s, err := parseAgent(args)
		if err != nil {
			t.Fatal(err)
		}
		return s.cfg.Writer
	}

	withProvider(t, nil)
	if writer(t) != nil {
		t.Fatal("without a provider the agent has a Writer")
	}
	withProvider(t, plainExt{})
	if writer(t) != nil {
		t.Fatal("with a provider that has no gate the agent has a Writer")
	}

	refusing := &fakeGate{err: errFollower}
	withProvider(t, refusing)
	w := writer(t)
	for range 2 {
		if err := w(); !errors.Is(err, errFollower) {
			t.Fatalf("Writer on a follower = %v, want the gate's refusal", err)
		}
	}
	if refusing.calls != 2 || !slices.Equal(refusing.dirs, []string{data, data}) || refusing.finished != 0 {
		t.Fatalf("gate asked %d times for %v, finished %d; want twice for %s", refusing.calls, refusing.dirs, refusing.finished, data)
	}

	allowing := &fakeGate{}
	withProvider(t, allowing)
	w = writer(t)
	if err := w(); err != nil {
		t.Fatalf("Writer on the writer = %v", err)
	}
	if allowing.calls != 1 || allowing.finished != 1 || len(allowing.heard()) != 0 {
		t.Fatalf("gate asked %d, finished %d, heard %v; want once, finished at once, nothing", allowing.calls, allowing.finished, allowing.heard())
	}
	allowing.finishErr = errors.New("the change note could not be written")
	if err := w(); !errors.Is(err, allowing.finishErr) {
		t.Fatalf("Writer = %v, want Finish's error", err)
	}
}

// The agent extracts a snapshot through the core's restore, so it skips
// every entry below cluster/ but cluster/id, as every restore does.
func TestAgentExtractSkipsTheClusterFiles(t *testing.T) {
	withProvider(t, nil)
	s, err := parseAgent([]string{"-data", t.TempDir(), "-source", "dir", "-dir", t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "member.tar.gz")
	writeTarFiles(t, archive,
		[]string{"sites/abc/meta.json", "cluster/", "cluster/cluster.json", "cluster/id", "cluster/node/", "cluster/node/node.key"},
		map[string]string{
			"sites/abc/meta.json":   `{"id":"abc"}`,
			"cluster/cluster.json":  `{"cluster_id":"member"}`,
			"cluster/id":            "member-id\n",
			"cluster/node/node.key": "the node key",
		})
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dst := filepath.Join(t.TempDir(), "incoming")
	if warnings, err := s.cfg.Extract(dst, f); err != nil || len(warnings) != 0 {
		t.Fatalf("Extract = %q, %v", warnings, err)
	}
	if got := treeEntries(t, filepath.Join(dst, "cluster"), func(string) bool { return false }); len(got) != 1 || got["id"] != "file:member-id\n" {
		t.Fatalf("cluster/ holds %v, want only id", got)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "sites", "abc", "meta.json")); err != nil || string(b) != `{"id":"abc"}` {
		t.Errorf("the site was not extracted: %q %v", b, err)
	}
}
