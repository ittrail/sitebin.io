package forms

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Bounds of the queue. It lives in memory only: a submission is never
// written down, so what waits here is lost with the process, and the mail
// that was sent first is what the owner keeps. They hold for a room, of which
// there are two (WebhookQueue).
const (
	webhookMaxEvents  = 256
	webhookMaxBytes   = 16 << 20
	webhookSiteEvents = 20
	webhookSiteBytes  = 4 << 20
	// After this many lost events in a row an endpoint counts as dead: later
	// events get one attempt each until one succeeds.
	webhookDeadAfter = 5
	webhookHealthMax = 4096
)

// webhookWaits are the pauses between an event's attempts: a receiver's
// restart is over after the first, a deploy after the second.
var webhookWaits = []time.Duration{30 * time.Second, 5 * time.Minute}

// WebhookEvent is one submission on its way to its form's webhook. URL is
// the webhook the form had when it was mailed: an event never follows the
// form to another one.
type WebhookEvent struct {
	ID      string
	SiteID  string
	FormKey string
	URL     string
	Body    []byte
}

// WebhookHealth is how a webhook's last deliveries went. It holds nothing of
// what was sent.
type WebhookHealth struct {
	LastSuccess  time.Time
	LastFailure  time.Time
	Reason       string // of the last failure, while FailedInARow is not 0
	FailedInARow int    // events lost since the last success
}

// room holds events up to the bounds: all together, and each site's share, so
// that no site takes it all.
type room struct {
	events, bytes int
	sites         map[string]share
}

type share struct{ events, bytes int }

func (r *room) take(ev WebhookEvent) bool {
	s, n := r.sites[ev.SiteID], len(ev.Body)
	if r.events >= webhookMaxEvents || r.bytes+n > webhookMaxBytes || s.events >= webhookSiteEvents || s.bytes+n > webhookSiteBytes {
		return false
	}
	r.events++
	r.bytes += n
	r.sites[ev.SiteID] = share{s.events + 1, s.bytes + n}
	return true
}

func (r *room) give(ev WebhookEvent) {
	s, n := r.sites[ev.SiteID], len(ev.Body)
	r.events--
	r.bytes -= n
	if s.events == 1 {
		delete(r.sites, ev.SiteID)
		return
	}
	r.sites[ev.SiteID] = share{s.events - 1, s.bytes - n}
}

// WebhookQueue delivers events in the background, each with its own series
// of attempts. The process that mailed a submission offers its event once,
// so there is exactly one series, whatever the cluster does meanwhile.
type WebhookQueue struct {
	post WebhookPoster
	// target is asked before every attempt: the secrets to sign with, and
	// whether the event may still go out. An error is neither: the attempt
	// fails.
	target func(WebhookEvent) (secrets []string, deliver bool, err error)
	gone   func(WebhookEvent) // the endpoint answered 410 Gone
	log    *slog.Logger

	ctx     context.Context
	cancel  context.CancelFunc
	closing chan struct{}
	wg      sync.WaitGroup

	mu     sync.Mutex
	closed bool
	// An event is in first during its first attempt, which ends within
	// webhookTimeout, and in later until its last. Dead endpoints fill later,
	// for minutes; that costs an event its other attempts, never the first.
	first, later room
	health       map[string]*WebhookHealth // site, form and URL: a new URL starts afresh
}

func NewWebhookQueue(post WebhookPoster, target func(WebhookEvent) ([]string, bool, error), gone func(WebhookEvent), log *slog.Logger) *WebhookQueue {
	q := &WebhookQueue{post: post, target: target, gone: gone, log: log,
		closing: make(chan struct{}), first: room{sites: map[string]share{}}, later: room{sites: map[string]share{}}, health: map[string]*WebhookHealth{}}
	q.ctx, q.cancel = context.WithCancel(context.Background())
	return q
}

// Offer takes ev for delivery and returns at once. An event over the bounds of
// the first attempts is lost, which counts like one the endpoint refused.
func (q *WebhookQueue) Offer(ev WebhookEvent) {
	q.mu.Lock()
	taken := !q.closed && q.first.take(ev)
	if taken {
		q.wg.Add(1)
	}
	q.mu.Unlock()
	if !taken {
		q.failed(ev, "too many deliveries were under way", 0)
		return
	}
	go q.run(ev)
}

// moveOn takes ev from the first room to the later one, when that has a place
// for it.
func (q *WebhookQueue) moveOn(ev WebhookEvent) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.later.take(ev) {
		return false
	}
	q.first.give(ev)
	return true
}

func (q *WebhookQueue) leave(r *room, ev WebhookEvent) {
	q.mu.Lock()
	defer q.mu.Unlock()
	r.give(ev)
}

func (q *WebhookQueue) run(ev WebhookEvent) {
	defer q.wg.Done()
	in := &q.first
	defer func() { q.leave(in, ev) }()
	waits := webhookWaits
	if h, _ := q.Health(ev.SiteID, ev.FormKey, ev.URL); h.FailedInARow >= webhookDeadAfter {
		waits = nil
	}
	for n := 1; ; n++ {
		secrets, deliver, err := q.target(ev)
		var res WebhookResult
		switch {
		case err != nil:
			res.Reason = "the form's settings could not be read"
		case !deliver:
			q.log.Info("form webhook dropped: the form no longer has it", "id", ev.SiteID, "form", ev.FormKey, "event", ev.ID)
			return
		default:
			res = q.post.Post(q.ctx, WebhookRequest{URL: ev.URL, Event: WebhookSubmission, ID: ev.ID, Secrets: secrets, Body: ev.Body})
		}
		if res.OK() {
			q.Succeeded(ev.SiteID, ev.FormKey, ev.URL)
			q.log.Info("form webhook delivered", "id", ev.SiteID, "form", ev.FormKey, "event", ev.ID, "attempts", n)
			return
		}
		if res.Status == http.StatusGone {
			q.failed(ev, res.Reason, n)
			q.gone(ev)
			return
		}
		if n > len(waits) {
			q.failed(ev, res.Reason, n)
			return
		}
		if n == 1 {
			if !q.moveOn(ev) {
				q.failed(ev, res.Reason, n)
				return
			}
			in = &q.later
		}
		select {
		case <-time.After(waits[n-1]):
		case <-q.closing:
			waits = nil // the last attempt, now
		}
	}
}

func healthKey(siteID, formKey, url string) string { return siteID + "|" + formKey + "|" + url }

// Health is what is known of a webhook since this process started; ok is
// false before its first delivery ended.
func (q *WebhookQueue) Health(siteID, formKey, url string) (h WebhookHealth, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if p := q.health[healthKey(siteID, formKey, url)]; p != nil {
		return *p, true
	}
	return WebhookHealth{}, false
}

// Succeeded notes that the webhook accepted a request: a delivery, or a test
// its owner sent.
func (q *WebhookQueue) Succeeded(siteID, formKey, url string) {
	q.note(healthKey(siteID, formKey, url), func(h *WebhookHealth) {
		h.LastSuccess, h.FailedInARow, h.Reason = time.Now(), 0, ""
	})
}

func (q *WebhookQueue) failed(ev WebhookEvent, reason string, attempts int) {
	q.note(healthKey(ev.SiteID, ev.FormKey, ev.URL), func(h *WebhookHealth) {
		h.LastFailure, h.Reason = time.Now(), reason
		h.FailedInARow++
	})
	q.log.Warn("form webhook not delivered", "id", ev.SiteID, "form", ev.FormKey, "event", ev.ID, "attempts", attempts, "reason", reason)
}

func (q *WebhookQueue) note(key string, change func(*WebhookHealth)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	h := q.health[key]
	if h == nil {
		if len(q.health) >= webhookHealthMax {
			q.dropOldest()
		}
		h = &WebhookHealth{}
		q.health[key] = h
	}
	change(h)
}

// dropOldest forgets the webhook that has been quiet the longest.
func (q *WebhookQueue) dropOldest() {
	var oldest string
	var when time.Time
	for k, h := range q.health {
		t := h.LastSuccess
		if h.LastFailure.After(t) {
			t = h.LastFailure
		}
		if oldest == "" || t.Before(when) {
			oldest, when = k, t
		}
	}
	delete(q.health, oldest)
}

// Close takes no more events, gives each waiting one its last attempt at
// once, and answers how many were still under way after at most wait.
func (q *WebhookQueue) Close(wait time.Duration) (left int) {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.closing)
	}
	q.mu.Unlock()
	done := make(chan struct{})
	go func() { q.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(wait):
		q.mu.Lock()
		left = q.first.events + q.later.events
		q.mu.Unlock()
		q.log.Warn("form webhooks lost at shutdown", "events", left)
	}
	q.cancel()
	<-done
	return left
}
