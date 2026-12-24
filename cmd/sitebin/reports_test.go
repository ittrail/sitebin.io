package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/store"
)

// What a stranger wrote into a report is shown as text: the terminal acts on
// none of it, and none of it looks like a line of the command's own.
func TestReportsAreShownAsText(t *testing.T) {
	st, err := store.New(t.TempDir(), "example.com", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	evil := "x\x1b[2J\x1b]52;c;QQ==\x07"
	if err := st.AddReport(store.Report{
		Time: time.Now(), Target: "https://example.com/" + evil + "\n2026-01-01 00:00:00  target=forged",
		Reason:  "phishing" + evil + "\n2026-01-01 00:00:00  target=forged",
		Details: "first line\n2026-01-01 00:00:00  target=forged\r\nthird " + evil,
		Source:  evil, Contact: evil + "@example.com",
	}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := listReports(st, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if strings.ContainsAny(got, "\x1b\x07\r") {
		t.Errorf("a control character reached the terminal: %q", got)
	}
	if n := strings.Count("\n"+got, "\n2026-01-01"); n > 0 {
		t.Errorf("a report made %d line(s) that look like another report:\n%s", n, got)
	}
	for _, want := range []string{`x\x1b[2J`, "first line", "third x"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is not shown:\n%s", want, got)
		}
	}
}

func TestErrorsAreShownAsText(t *testing.T) {
	got := stderrOf(t, func() {
		complain("restore failed:", errors.Join(errors.New("openat a\x1b[2Jb"), errors.New("another")))
	})
	if want := "restore failed: openat a\\x1b[2Jb\n    another\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
