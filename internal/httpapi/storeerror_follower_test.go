package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ittrail/sitebin.io/internal/store"
)

// slogRecorder is a slog handler that keeps every record, for the tests of
// what storeError logs through the default logger.
type slogRecorder struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (h *slogRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (h *slogRecorder) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recs = append(h.recs, r)
	return nil
}

func (h *slogRecorder) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *slogRecorder) WithGroup(string) slog.Handler      { return h }

// above answers the messages of the records above level.
func (h *slogRecorder) above(level slog.Level) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, r := range h.recs {
		if r.Level > level {
			out = append(out, r.Level.String()+" "+r.Message)
		}
	}
	return out
}

// recordDefaultLog makes a slogRecorder the default logger for the test.
func recordDefaultLog(t *testing.T) *slogRecorder {
	t.Helper()
	h := &slogRecorder{}
	old := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(old) })
	return h
}

// A write the store refused because this node turned cluster follower
// while it ran (a planned switchover's freeze) is the cluster gate's
// unavailable answer -- 503, Retry-After, no-store -- which a client asks
// again, and nothing above INFO is logged: it is an expected end of a
// switchover, not an internal error.
func TestStoreErrorFollowerIsUnavailable(t *testing.T) {
	logs := recordDefaultLog(t)
	w := httptest.NewRecorder()
	storeError(w, fmt.Errorf("save file: %w", store.ErrFollower))
	if w.Code != 503 || w.Header().Get("Retry-After") != "30" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("ErrFollower = %d, Retry-After %q, Cache-Control %q", w.Code, w.Header().Get("Retry-After"), w.Header().Get("Cache-Control"))
	}
	if !strings.Contains(w.Body.String(), msgFollower) {
		t.Errorf("the answer = %s", w.Body)
	}
	if got := logs.above(slog.LevelInfo); len(got) != 0 {
		t.Errorf("logged above INFO: %v", got)
	}
	honestCut(t, "the API's answer", w.Body.String(), "site list", "by its id")

	// Through a route: an upload into a store in follower mode.
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "<p>hi</p>"})
	edit := editIDFrom(t, c.EditURL)
	e.st.SetFollower(true)
	t.Cleanup(func() { e.st.SetFollower(false) })
	rec := e.public(t, authed(uploadReq(t, edit, "late.txt", "late"), c.EditPassword))
	if rec.Code != 503 || rec.Header().Get("Retry-After") != "30" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("an upload into a follower = %d %s, Retry-After %q", rec.Code, rec.Body, rec.Header().Get("Retry-After"))
	}
	if got := logs.above(slog.LevelInfo); len(got) != 0 {
		t.Errorf("logged above INFO: %v", got)
	}
}

// honestCut requires that the answer to a write the barrier cut admits
// that the request may have taken effect, and asks for a check, with the
// ways to check named, before it is sent again: what it wrote before the
// cut stays, and a creation sent again blindly would make a second site.
func honestCut(t *testing.T, what, answer string, checks ...string) {
	t.Helper()
	for _, bad := range []string{"nothing was changed", "nothing changed", "try again in a moment"} {
		if strings.Contains(strings.ToLower(answer), bad) {
			t.Errorf("%s says %q: %s", what, bad, answer)
		}
	}
	for _, want := range append([]string{"may have taken effect in part or in full", "check what it changed"}, checks...) {
		if !strings.Contains(answer, want) {
			t.Errorf("%s does not say %q: %s", what, want, answer)
		}
	}
}

// MCP answers a cut write as the API does: the call may have taken effect,
// so the agent checks, with the tools named, before it calls again. It is
// an expected end of a switchover: nothing is logged above INFO.
func TestMCPCutWriteAsksForACheck(t *testing.T) {
	logs := &slogRecorder{}
	err := mcpOps{a: &API{log: slog.New(logs)}}.mcpError(fmt.Errorf("create site: %w", store.ErrFollower))
	if err == nil {
		t.Fatal("no error for a cut write")
	}
	honestCut(t, "the MCP answer", err.Error(), "list_sites", "get_site", "edit_id")
	if got := logs.above(slog.LevelInfo); len(got) != 0 {
		t.Errorf("logged above INFO: %v", got)
	}
}

// On a single instance nothing turns the store follower, so the same upload
// is saved, with no Retry-After, and an error storeError does not know is
// still a 500 logged at ERROR, as before.
func TestStoreErrorSingleInstanceUnchanged(t *testing.T) {
	logs := recordDefaultLog(t)
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "<p>hi</p>"})
	rec := e.public(t, authed(uploadReq(t, editIDFrom(t, c.EditURL), "more.txt", "more"), c.EditPassword))
	if rec.Code != 200 || rec.Header().Get("Retry-After") != "" {
		t.Fatalf("an upload on a single instance = %d %s, Retry-After %q", rec.Code, rec.Body, rec.Header().Get("Retry-After"))
	}
	w := httptest.NewRecorder()
	storeError(w, errors.New("disk on fire"))
	if w.Code != 500 || w.Header().Get("Retry-After") != "" {
		t.Errorf("an unknown error = %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	if got := logs.above(slog.LevelWarn); len(got) != 1 || !strings.Contains(got[0], "internal error") {
		t.Errorf("logged above WARN: %v, want the one internal error", got)
	}
}
