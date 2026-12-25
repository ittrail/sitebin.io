package forms

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// scriptedPoster answers each attempt with the next status of its script,
// the last one again once the script is over.
type scriptedPoster struct {
	mu     sync.Mutex
	script []int
	slow   time.Duration
	at     []time.Time
	reqs   []WebhookRequest
}

func (p *scriptedPoster) Post(ctx context.Context, r WebhookRequest) WebhookResult {
	p.mu.Lock()
	p.at = append(p.at, time.Now())
	p.reqs = append(p.reqs, r)
	code := p.script[min(len(p.at), len(p.script))-1]
	slow := p.slow
	p.mu.Unlock()
	if slow > 0 {
		select {
		case <-time.After(slow):
		case <-ctx.Done():
			return WebhookResult{Reason: "the endpoint did not answer in time"}
		}
	}
	if code >= 200 && code <= 299 {
		return WebhookResult{Status: code}
	}
	return WebhookResult{Status: code, Reason: "the endpoint answered HTTP " + itoa(code)}
}

func itoa(n int) string {
	return string([]byte{byte('0' + n/100), byte('0' + n/10%10), byte('0' + n%10)})
}

func (p *scriptedPoster) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.at)
}

type queueHooks struct {
	target func(WebhookEvent) ([]string, bool, error)
	gone   []WebhookEvent
}

func testQueue(p WebhookPoster, h *queueHooks) (*WebhookQueue, *bytes.Buffer) {
	var log bytes.Buffer
	if h.target == nil {
		h.target = func(WebhookEvent) ([]string, bool, error) { return []string{"whsec_"}, true, nil }
	}
	return NewWebhookQueue(p, func(ev WebhookEvent) ([]string, bool, error) { return h.target(ev) },
		func(ev WebhookEvent) { h.gone = append(h.gone, ev) }, slog.New(slog.NewTextHandler(&log, nil))), &log
}

func event(id string) WebhookEvent {
	return WebhookEvent{ID: id, SiteID: "site1", FormKey: "form1", URL: "https://hooks.example.com/token", Body: []byte(`{"secret":"typed by a visitor"}`)}
}

func TestQueueRetriesOneSeries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &scriptedPoster{script: []int{500, 503, 200}}
		q, log := testQueue(p, &queueHooks{})
		start := time.Now()
		q.Offer(event("evt_1"))
		synctest.Wait()
		if p.count() != 1 {
			t.Fatalf("%d attempts at once, want 1", p.count())
		}
		if _, ok := q.Health("site1", "form1", event("").URL); ok {
			t.Error("an event still being tried counts already")
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		var offs []time.Duration
		for _, at := range p.at {
			offs = append(offs, at.Sub(start))
		}
		if !slices.Equal(offs, []time.Duration{0, 30 * time.Second, 5*time.Minute + 30*time.Second}) {
			t.Errorf("attempts at %v", offs)
		}
		for _, r := range p.reqs {
			if r.ID != "evt_1" || r.Event != WebhookSubmission || !bytes.Equal(r.Body, p.reqs[0].Body) {
				t.Errorf("an attempt differs: %+v", r)
			}
		}
		h, ok := q.Health("site1", "form1", event("").URL)
		if !ok || h.FailedInARow != 0 || h.LastSuccess.IsZero() || h.Reason != "" {
			t.Errorf("health = %+v %v", h, ok)
		}
		for name, r := range map[string]*room{"first": &q.first, "later": &q.later} {
			if r.events != 0 || r.bytes != 0 || len(r.sites) != 0 {
				t.Errorf("the %s attempts still hold %+v", name, *r)
			}
		}
		if s := log.String(); strings.Contains(s, "hooks.example.com") || strings.Contains(s, "visitor") || !strings.Contains(s, "evt_1") {
			t.Errorf("log = %s", s)
		}
	})
}

func TestQueueGivesUpAfterThreeAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &scriptedPoster{script: []int{500}}
		q, log := testQueue(p, &queueHooks{})
		for i := range 2 {
			q.Offer(event("evt_" + itoa(i)))
			time.Sleep(time.Hour)
		}
		if p.count() != 6 {
			t.Errorf("%d attempts for two events, want 6", p.count())
		}
		h, _ := q.Health("site1", "form1", event("").URL)
		if h.FailedInARow != 2 || h.Reason != "the endpoint answered HTTP 500" || h.LastFailure.IsZero() || !h.LastSuccess.IsZero() {
			t.Errorf("health = %+v", h)
		}
		if s := log.String(); strings.Count(s, "form webhook not delivered") != 2 || strings.Contains(s, "visitor") || strings.Contains(s, "hooks.example.com") {
			t.Errorf("log = %s", s)
		}
	})
}

// A dead endpoint gets one attempt per event once five in a row were lost,
// and three again after a success.
func TestQueueStopsRetryingADeadEndpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &scriptedPoster{script: []int{500}}
		q, _ := testQueue(p, &queueHooks{})
		lose := func(n int) int {
			before := p.count()
			for range n {
				q.Offer(event("evt"))
				time.Sleep(time.Hour)
			}
			return p.count() - before
		}
		if got := lose(5); got != 15 {
			t.Fatalf("the first five events took %d attempts, want 15", got)
		}
		if got := lose(3); got != 3 {
			t.Errorf("three more took %d attempts, want one each", got)
		}
		q.Succeeded("site1", "form1", event("").URL) // the owner's test reached it
		if h, _ := q.Health("site1", "form1", event("").URL); h.FailedInARow != 0 {
			t.Errorf("health after a success = %+v", h)
		}
		if got := lose(1); got != 3 {
			t.Errorf("after a success an event took %d attempts, want 3", got)
		}
	})
}

func TestQueueAsksBeforeEveryAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &scriptedPoster{script: []int{500}}
		allowed := true
		q, _ := testQueue(p, &queueHooks{target: func(WebhookEvent) ([]string, bool, error) { return nil, allowed, nil }})
		q.Offer(event("evt_1"))
		synctest.Wait()
		allowed = false // the owner removed the webhook, or the site was locked
		time.Sleep(time.Hour)
		if p.count() != 1 {
			t.Errorf("%d attempts, want none after the webhook was gone", p.count())
		}
		if _, ok := q.Health("site1", "form1", event("").URL); ok {
			t.Error("a dropped event counts as a failure of the endpoint")
		}
	})
}

func TestQueueReadErrorIsNoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &scriptedPoster{script: []int{200}}
		n := 0
		q, _ := testQueue(p, &queueHooks{target: func(WebhookEvent) ([]string, bool, error) {
			if n++; n == 1 {
				return nil, false, errors.New("the disk hiccuped")
			}
			return nil, true, nil
		}})
		q.Offer(event("evt_1"))
		time.Sleep(time.Hour)
		if p.count() != 1 || n != 2 {
			t.Errorf("%d attempts after %d reads, want 1 after 2: an error is not a removal", p.count(), n)
		}
	})
}

func TestQueueGoneStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &scriptedPoster{script: []int{410}}
		h := &queueHooks{}
		q, _ := testQueue(p, h)
		q.Offer(event("evt_1"))
		time.Sleep(time.Hour)
		if p.count() != 1 || len(h.gone) != 1 || h.gone[0].ID != "evt_1" {
			t.Errorf("%d attempts, gone = %v", p.count(), h.gone)
		}
	})
}

// crowd answers by site and counts the requests under way: a "dead" site's
// endpoint answers 500, a "hanging" one's nothing, any other 204.
type crowd struct {
	mu        sync.Mutex
	tried     map[string]int // by site
	now, peak int
}

func (c *crowd) Post(ctx context.Context, r WebhookRequest) WebhookResult {
	site := string(r.Body[:strings.IndexByte(string(r.Body), ' ')])
	c.mu.Lock()
	c.tried[site]++
	c.now++
	c.peak = max(c.peak, c.now)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.now--
	}()
	switch {
	case strings.HasPrefix(site, "dead"):
		return WebhookResult{Status: 500, Reason: "the endpoint answered HTTP 500"}
	case strings.HasPrefix(site, "hanging"):
		select {
		case <-time.After(webhookTimeout):
		case <-ctx.Done():
		}
		return WebhookResult{Reason: "the endpoint did not answer in time"}
	}
	return WebhookResult{Status: 204}
}

// of is how often a site's endpoint was tried, under a lock.
func (c *crowd) of(site string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tried[site]
}

func (c *crowd) all() (n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range c.tried {
		n += k
	}
	return n
}

func from(site string) WebhookEvent {
	return WebhookEvent{ID: "evt_" + site, SiteID: site, FormKey: "form1", URL: "https://hooks.example.com/" + site, Body: []byte(site + " typed by a visitor")}
}

// Events of dead endpoints wait minutes for another attempt. That must not
// cost anybody else a delivery, and their own site no first attempt.
func TestWaitingEventsKeepNobodyOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &crowd{tried: map[string]int{}}
		q, _ := testQueue(c, &queueHooks{})
		for i := range webhookMaxEvents/webhookSiteEvents + 1 {
			for range webhookSiteEvents {
				q.Offer(from("dead" + itoa(i)))
			}
		}
		synctest.Wait()
		if q.later.events != webhookMaxEvents {
			t.Fatalf("%d events wait, want the room full with %d", q.later.events, webhookMaxEvents)
		}
		for range 3 {
			q.Offer(from("healthy"))
		}
		synctest.Wait()
		if c.of("healthy") != 3 {
			t.Errorf("a healthy endpoint got %d of 3 events while others' wait", c.of("healthy"))
		}
		if h, ok := q.Health("healthy", "form1", from("healthy").URL); !ok || h.LastSuccess.IsZero() || h.FailedInARow != 0 {
			t.Errorf("health of the healthy endpoint = %+v", h)
		}
		// No room to wait: the first attempt, and that was it.
		q.Offer(from("deadlate"))
		synctest.Wait()
		if h, _ := q.Health("deadlate", "form1", from("deadlate").URL); c.of("deadlate") != 1 || h.FailedInARow != 1 || h.Reason != "the endpoint answered HTTP 500" {
			t.Errorf("an event without room to wait: %d attempts, health %+v", c.of("deadlate"), h)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if c.of("deadlate") != 1 {
			t.Errorf("it was tried again: %d attempts", c.of("deadlate"))
		}
		if q.later.events != 0 || len(q.later.sites) != 0 {
			t.Errorf("the room still holds %+v", q.later)
		}
	})
}

func TestQueueIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &crowd{tried: map[string]int{}}
		q, _ := testQueue(c, &queueHooks{})
		// A site's share: what is over it is lost, and counts.
		for range webhookSiteEvents + 3 {
			q.Offer(from("hanging000"))
		}
		synctest.Wait()
		h, _ := q.Health("hanging000", "form1", from("hanging000").URL)
		if c.of("hanging000") != webhookSiteEvents || h.FailedInARow != 3 || h.Reason != "too many deliveries were under way" {
			t.Errorf("%d requests to one site's endpoint at once, health %+v", c.of("hanging000"), h)
		}
		big := from("big")
		big.Body = append([]byte("big "), make([]byte, webhookSiteBytes)...)
		q.Offer(big)
		synctest.Wait()
		if c.of("big") != 0 {
			t.Error("an event over a site's share of the memory was taken")
		}
		// All sites together.
		for i := range webhookMaxEvents {
			q.Offer(from("hanging" + itoa(i+1)))
		}
		synctest.Wait()
		if c.all() != webhookMaxEvents || c.peak != webhookMaxEvents {
			t.Errorf("%d requests at once, want %d", c.peak, webhookMaxEvents)
		}
		// A hanging endpoint holds its place for one attempt's time only.
		time.Sleep(webhookTimeout)
		synctest.Wait()
		q.Offer(from("healthy"))
		synctest.Wait()
		if c.of("healthy") != 1 {
			t.Error("an event ten seconds later was not tried")
		}
		time.Sleep(time.Hour)
		if c.peak > 2*webhookMaxEvents {
			t.Errorf("%d requests at once", c.peak)
		}
	})
}
func TestQueueCloseTriesOnceMore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &scriptedPoster{script: []int{500, 200}}
		q, _ := testQueue(p, &queueHooks{})
		q.Offer(event("evt_1"))
		synctest.Wait()
		start := time.Now()
		if left := q.Close(5 * time.Second); left != 0 || time.Since(start) != 0 {
			t.Errorf("Close left %d after %v", left, time.Since(start))
		}
		if p.count() != 2 {
			t.Errorf("%d attempts, want the last one at once", p.count())
		}
		q.Offer(event("evt_2"))
		synctest.Wait()
		if p.count() != 2 {
			t.Error("a closed queue took an event")
		}
		q.Close(time.Second) // again is harmless
	})
	synctest.Test(t, func(t *testing.T) {
		p := &scriptedPoster{script: []int{500}, slow: time.Minute}
		q, log := testQueue(p, &queueHooks{})
		q.Offer(event("evt_1"))
		synctest.Wait()
		start := time.Now()
		if left := q.Close(5 * time.Second); left != 1 || time.Since(start) != 5*time.Second {
			t.Errorf("Close of a hanging delivery left %d after %v", left, time.Since(start))
		}
		if !strings.Contains(log.String(), "form webhooks lost at shutdown") {
			t.Errorf("log = %s", log)
		}
	})
}

func TestQueueHealthIsBounded(t *testing.T) {
	q, _ := testQueue(&scriptedPoster{script: []int{200}}, &queueHooks{})
	for i := range webhookHealthMax + 10 {
		q.Succeeded("site", "form", string(rune(i)))
	}
	if len(q.health) != webhookHealthMax {
		t.Errorf("%d health records, want at most %d", len(q.health), webhookHealthMax)
	}
}
