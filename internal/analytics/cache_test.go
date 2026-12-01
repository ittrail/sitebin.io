package analytics

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func sumFiles(dir string) []string {
	var out []string
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(p, ".sum.json") {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func TestEngineReadOnlyWritesNoSummary(t *testing.T) {
	vienna, err := time.LoadLocation("Europe/Vienna")
	if err != nil {
		t.Skipf("no tz database: %v", err)
	}
	build := func() string {
		dir := t.TempDir()
		writeDay(t, dir, "2026-11-02", []Record{
			pv("2026-11-02T10:00:00+01:00", "a", "/"),
			pv("2026-11-02T10:05:00+01:00", "a", "/x"),
			pv("2026-11-02T11:00:00+01:00", "b", "/"),
		})
		return dir
	}
	qu := days(vienna, "2026-11-02", "2026-11-02")

	wDir := build()
	want, err := newTestEngine().Overview(wDir, qu, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sumFiles(wDir)) == 0 {
		t.Fatal("control: the writable engine wrote no summary")
	}

	rDir := build()
	e := newTestEngine()
	e.SetReadOnly(func() bool { return true })
	got, err := e.Overview(rDir, qu, false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("read-only answer differs:\n%+v\n%+v", got, want)
	}
	if s := sumFiles(rDir); len(s) != 0 {
		t.Fatalf("read-only engine wrote %v", s)
	}
}
