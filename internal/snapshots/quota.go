package snapshots

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
)

// A container site's app writes to the disk by itself. Sitebin adds its files
// up and stops it above its limit, but sees no file the app deleted and still
// holds open. The file system sees every block: the agent, root on the host,
// makes the site's files a project of their own there and sets its limit.
//
// The site's files folder is the project, never the site's folder: Sitebin's
// own records beside it must stay writable when the site is full.

var (
	// ErrNoQuota is the answer where the file system the instance's data is
	// on keeps no limits by project.
	ErrNoQuota = errors.New("the file system keeps no project quotas")
	// ErrQuotaPart is the answer when the limit is set, but the site's
	// folders are nested too deep, or hold too many names, to go through:
	// the limit does not count all of them.
	ErrQuotaPart = errors.New("the limit does not count all files: folders nested too deep, or too many entries")
)

type quotaRequest struct {
	Bytes   int64 `json:"bytes"`
	Entries int64 `json:"entries"`
	// All goes through all that is there, so that it counts too. The limit
	// alone counts what is made from now on in the folders that count.
	All bool `json:"all,omitempty"`
}

type quotaSites struct {
	Sites []string `json:"sites"`
}

// handleQuota ends with the request: a caller that gave up leaves no work
// behind. Calls for several sites run beside each other, so nothing an app does
// to its own folders keeps another site's limit waiting.
func (a *Agent) handleQuota(w http.ResponseWriter, r *http.Request) {
	view := r.PathValue("view")
	if !ValidViewID(view) {
		writeErr(w, 400, "not a site id")
		return
	}
	var q quotaRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&q); err != nil || q.Bytes < 0 || q.Entries < 0 {
		writeErr(w, 400, "bytes and entries: numbers, 0 for no limit")
		return
	}
	switch err := setQuota(r.Context(), a.cfg.DataDir, view, q); {
	case errors.Is(err, ErrNoQuota):
		writeErr(w, http.StatusNotImplemented, ErrNoQuota.Error())
	case errors.Is(err, ErrQuotaPart):
		writeErr(w, http.StatusUnprocessableEntity, ErrQuotaPart.Error())
	case errors.Is(err, fs.ErrNotExist):
		writeErr(w, 404, "not found")
	case err != nil:
		a.cfg.Log.Error("snapshots: a site's storage limit was not set", "site", view, "err", err)
		writeErr(w, 500, "the storage limit could not be set")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *Agent) handleQuotaSites(w http.ResponseWriter, r *http.Request) {
	sites, err := limitedSites(r.Context(), a.cfg.DataDir)
	switch {
	case errors.Is(err, ErrNoQuota):
		writeErr(w, http.StatusNotImplemented, ErrNoQuota.Error())
	case err != nil:
		a.cfg.Log.Error("snapshots: the storage limits could not be read", "err", err)
		writeErr(w, 500, "the storage limits could not be read")
	default:
		writeJSON(w, 200, quotaSites{Sites: sites})
	}
}

// SetQuota has the file system refuse the site's files more than bytes of
// disk and entries files and folders, 0 for no such limit. all goes through
// everything that is there, so that it counts too: ErrQuotaPart when that is
// not possible. ErrNoQuota says that the file system keeps no limits.
func (c *Client) SetQuota(ctx context.Context, view string, bytes, entries int64, all bool) error {
	res, err := c.do(ctx, "PUT", "/v1/quota/"+url.PathEscape(view), quotaRequest{Bytes: bytes, Entries: entries, All: all})
	if err != nil {
		return err
	}
	res.Body.Close()
	return nil
}

// QuotaSites are the sites whose files have a limit now. ErrNotFound is the
// answer of an agent that knows no limits yet.
func (c *Client) QuotaSites(ctx context.Context) ([]string, error) {
	var q quotaSites
	err := c.getJSON(ctx, "/v1/quota", &q)
	return q.Sites, err
}
