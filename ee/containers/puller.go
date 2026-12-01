//go:build ee

package containers

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// pullEvery is how often a follower makes sure the images of the cluster's
// enabled projects are on its Docker Engine.
const pullEvery = 5 * time.Minute

// imageCheckTimeout bounds one question to the Docker Engine whether it has
// an image: an Engine that does not answer holds a round up for that long
// per image, not for ever. A var so the tests can shorten it.
var imageCheckTimeout = 10 * time.Second

// Puller keeps the images of the cluster's enabled projects on a follower's
// Docker Engine, so that a switchover to it starts them without a pull. It
// reads the sites and pulls images; it starts nothing, removes nothing and
// writes nothing to the data root.
type Puller struct {
	eng    engine
	sites  ext.SiteService
	report func(missing []string)
}

// NewPuller builds a puller on cfg's Docker Engine. report, when set, gets
// after each round the images still missing (their Display names, sorted;
// none when all are there).
func NewPuller(cfg Config, sites ext.SiteService, report func(missing []string)) (*Puller, error) {
	c, err := NewClient(cfg.DockerHost)
	if err != nil {
		return nil, err
	}
	return &Puller{eng: c, sites: sites, report: report}, nil
}

// Run pulls at once, then every pullEvery, until ctx ends.
func (p *Puller) Run(ctx context.Context) {
	t := time.NewTicker(pullEvery)
	defer t.Stop()
	for {
		p.round(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// round pulls what is missing of the images the enabled projects use: an
// enabled container site that is neither locked nor expired, with a compose
// file that parses. An image the Engine does not say it has within
// imageCheckTimeout is reported missing and not pulled this round (an
// Engine that cannot answer that is no Engine to pull with); the next round
// asks again. A round that cannot list the sites, or ends with ctx, reports
// nothing: what is missing is not known.
func (p *Puller) round(ctx context.Context) {
	all, err := p.sites.ContainerSites()
	if err != nil {
		slog.Warn("containers: pulling ahead: list sites", "err", err)
		return
	}
	want := map[string]Image{}
	for _, cs := range all {
		if !wanted(cs) || cs.ComposeErr != "" {
			continue
		}
		spec, err := Parse(cs.Compose)
		if err != nil {
			continue
		}
		for _, img := range uniqueImages(spec) {
			want[img.Name] = img
		}
	}
	var missing []string
	for _, name := range slices.Sorted(maps.Keys(want)) {
		img := want[name]
		cctx, cancel := context.WithTimeout(ctx, imageCheckTimeout)
		ok, err := p.eng.ImageExists(cctx, img.Ref())
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Warn("containers: pulling ahead: the Docker Engine did not say whether it has an image", "image", img.Display, "err", err)
			missing = append(missing, img.Display)
			continue
		}
		if ok {
			continue
		}
		pctx, cancel := context.WithTimeout(ctx, applyTimeout)
		err = p.eng.Pull(pctx, img.Repo, img.Digest)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Warn("containers: pulling ahead failed", "image", img.Display, "err", err)
			missing = append(missing, img.Display)
			continue
		}
		slog.Info("containers: pulled ahead", "image", img.Display)
	}
	sort.Strings(missing)
	if p.report != nil {
		p.report(missing)
	}
}
