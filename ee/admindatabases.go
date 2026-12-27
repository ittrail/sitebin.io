//go:build ee

package ee

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

// What the Cluster view says about databases: a member's replicas, the sites
// the writer holds back and the copies that are kept. It all comes from the
// members' reports, so it is bounded there and escaped by the page.

type clusterDatabase struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

type clusterHeld struct {
	Node   string    `json:"node"`
	Site   string    `json:"site"`
	Folder string    `json:"folder"`
	Text   string    `json:"text"`
	Since  time.Time `json:"since,omitzero"`
}

type clusterKept struct {
	Node   string `json:"node"`
	Site   string `json:"site"`
	Folder string `json:"folder"`
	Name   string `json:"name"`
	Day    string `json:"day"`
	Size   string `json:"size"`
	Text   string `json:"text"`
	Waits  bool   `json:"waits,omitempty"`
}

// replicaColours are a replica's states, the worst first, and their colours.
var replicaColours = []struct {
	state dbreplica.State
	class string
}{{dbreplica.Broken, "bad"}, {dbreplica.Waiting, "warn"}, {dbreplica.Seeding, "warn"}, {dbreplica.None, "off"}, {dbreplica.Replicating, "ok"}}

// clusterReplicas is a follower's column ("3 of 4" replicating), the colour
// of its worst state, its list and how many the list leaves out. A node that
// reports nothing about databases, as an older release does, shows "—".
func clusterReplicas(c *cluster.Currency) (label, class string, list []clusterDatabase, more int) {
	if c != nil && c.DatabasesUnknown {
		return "not known yet", "off", nil, 0
	}
	total := 0
	if c != nil {
		for _, s := range replicaColours {
			if n := c.DatabaseCounts[s.state]; n > 0 {
				total += n
				class = cmp.Or(class, s.class)
			}
		}
	}
	if total == 0 {
		return "—", "off", nil, 0
	}
	for _, s := range c.Databases {
		if class == "ok" && s.Behind > time.Minute {
			class = "warn"
		}
		list = append(list, clusterDatabase{Name: s.Site + "/" + s.Service, Text: replicaText(s)})
	}
	return fmt.Sprintf("%d of %d", c.DatabaseCounts[dbreplica.Replicating], total), class, list, max(total-len(list), 0)
}

// replicaText says how one replica is. Having none by design is no error.
func replicaText(s dbreplica.Status) string {
	if s.Aside != "" {
		aside := s.Aside
		s.Aside = ""
		return replicaText(s) + "; a record of it could not be read and was set aside: " + aside
	}
	why := s.Reason.Text()
	if a := s.Reason.Advice(); a != "" {
		why += ". " + a
	}
	switch {
	case s.Reason == dbreplica.ReasonMemoryLimit:
		limit := "its memory limit"
		if s.LimitMB > 0 {
			limit = fmt.Sprintf("the memory limit of %d MB", s.LimitMB)
		}
		return "no replica: the kernel ended its server at " + limit + "; copied as files"
	case s.State == dbreplica.None && s.Reason == dbreplica.ReasonPostgres:
		return "no replica (PostgreSQL)"
	case s.State == dbreplica.None:
		if why == "" {
			return "no replica, copied as files"
		}
		return "no replica (" + why + "), copied as files"
	case s.State == dbreplica.Seeding:
		return "being made"
	case s.State == dbreplica.Replicating && s.Behind >= time.Second:
		return "replicating, " + shortAge(s.Behind) + " behind"
	case why == "":
		return string(s.State)
	}
	return string(s.State) + ": " + why
}

// shortAge is a duration in whole seconds or minutes.
func shortAge(d time.Duration) string {
	if d < 2*time.Minute {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	return fmt.Sprintf("%dm", int(d/time.Minute))
}

// clusterDatabaseLists are the held sites and the kept copies of the members
// named names, each by its report in cur (nil: none), the copies that wait
// for a decision first.
func clusterDatabaseLists(names []string, cur []*cluster.Currency) (held []clusterHeld, kept []clusterKept, warnings []string) {
	for i, c := range cur {
		if c == nil {
			continue
		}
		node := names[i]
		for _, h := range c.Held {
			held = append(held, clusterHeld{Node: node, Site: h.Site, Folder: h.Folder, Text: h.Reason.Text(), Since: h.Since})
		}
		for _, k := range c.KeptCopies {
			day, size := "not known", "size not known yet"
			if !k.Since.IsZero() {
				day = k.Since.UTC().Format("2006-01-02")
			}
			if !k.SizeUnknown {
				size = byteSize(k.Bytes)
			}
			var text []string
			if k.Why != "" {
				text = append(text, k.Why.Text())
			}
			switch {
			case k.Stays != "":
				text = append(text, "stays: "+k.Stays.Text())
			case !k.DeletedOn.IsZero():
				text = append(text, "deleted on "+k.DeletedOn.UTC().Format("2006-01-02"))
			}
			kept = append(kept, clusterKept{Node: node, Site: k.Site, Folder: k.Folder, Name: k.Name, Day: day, Size: size,
				Text: strings.Join(text, "; "), Waits: k.Waits})
		}
		if c.KeptUnknown {
			warnings = append(warnings, node+" cannot list all its database copies: there may be more than shown.")
		}
		if more := c.KeptCount - len(c.KeptCopies); more > 0 {
			warnings = append(warnings, fmt.Sprintf("%d more database copies on %s are not listed here: sitebin cluster status on that node names them.", more, node))
		}
	}
	slices.SortStableFunc(kept, func(a, b clusterKept) int {
		switch {
		case a.Waits == b.Waits:
			return 0
		case a.Waits:
			return -1
		}
		return 1
	})
	return held, kept, warnings
}

func byteSize(n int64) string {
	units := []string{"KB", "MB", "GB", "TB"}
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	v, i := float64(n)/1024, 0
	for v >= 1024 && i < len(units)-1 {
		v, i = v/1024, i+1
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}
