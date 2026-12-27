//go:build ee

package containers

import (
	"cmp"
	"errors"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

// gtidSet is a set of MySQL transactions. It is compared here and not by a
// server: which of the two servers would be asked, and in which session, would
// be one more thing that has to be right.
//
// No method changes the set it is called on.
type gtidSet map[gtidSource][]gtidRange

// gtidSource is who numbered a transaction: a server, or whoever chose a UUID,
// with a tag or without. Both are lower case.
type gtidSource struct{ uuid, tag string }

// gtidRange is the numbers from to to, both included. Those of a source are
// sorted, and there is a gap between any two.
type gtidRange struct{ from, to uint64 }

var (
	errNoGTIDs = errors.New("what the database answered is no set of transactions")

	gtidUUIDRe = regexp.MustCompile(`^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	gtidTagRe  = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,31}$`)
)

// parseGTIDs reads a set as MySQL prints it: `uuid:1-5:7:tag:1-3,` and so on,
// with line breaks. The error does not quote it.
func parseGTIDs(s string) (gtidSet, error) {
	s = strings.ToLower(strings.Join(strings.Fields(s), ""))
	g := gtidSet{}
	if s == "" {
		return g, nil
	}
	for entry := range strings.SplitSeq(s, ",") {
		parts := strings.Split(entry, ":")
		at := gtidSource{uuid: parts[0]}
		if !gtidUUIDRe.MatchString(at.uuid) || len(parts) < 2 {
			return nil, errNoGTIDs
		}
		numbered := false // at has a number
		for i, p := range parts[1:] {
			if gtidTagRe.MatchString(p) {
				if i > 0 && !numbered {
					return nil, errNoGTIDs
				}
				at.tag, numbered = p, false
				continue
			}
			r, ok := parseGTIDRange(p)
			if !ok {
				return nil, errNoGTIDs
			}
			g[at], numbered = append(g[at], r), true
		}
		if !numbered {
			return nil, errNoGTIDs
		}
	}
	for at := range g {
		g[at] = joinRanges(g[at])
	}
	return g, nil
}

func parseGTIDRange(s string) (gtidRange, bool) {
	number := func(s string) uint64 {
		if s == "" || strings.Trim(s, "0123456789") != "" {
			return 0
		}
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil || n >= math.MaxInt64 { // the largest number a server gives is one below
			return 0
		}
		return n
	}
	from, to, isRange := strings.Cut(s, "-")
	r := gtidRange{from: number(from)}
	r.to = r.from
	if isRange {
		r.to = number(to)
	}
	return r, r.from > 0 && r.to >= r.from
}

func joinRanges(in []gtidRange) []gtidRange {
	slices.SortFunc(in, func(a, b gtidRange) int { return cmp.Compare(a.from, b.from) })
	out := in[:1]
	for _, r := range in[1:] {
		if last := &out[len(out)-1]; r.from <= last.to+1 {
			last.to = max(last.to, r.to)
		} else {
			out = append(out, r)
		}
	}
	return out
}

// String is the set in the one form that all equal sets share: sources sorted,
// as few ranges as possible, no white space.
func (g gtidSet) String() string {
	var b strings.Builder
	last := ""
	for _, at := range slices.SortedFunc(maps.Keys(g), func(a, b gtidSource) int {
		return cmp.Or(cmp.Compare(a.uuid, b.uuid), cmp.Compare(a.tag, b.tag))
	}) {
		if at.uuid != last {
			if last != "" {
				b.WriteByte(',')
			}
			b.WriteString(at.uuid)
			last = at.uuid
		}
		if at.tag != "" {
			b.WriteString(":" + at.tag)
		}
		for _, r := range g[at] {
			b.WriteString(":" + strconv.FormatUint(r.from, 10))
			if r.to > r.from {
				b.WriteString("-" + strconv.FormatUint(r.to, 10))
			}
		}
	}
	return b.String()
}

// without is what g has and o has not.
func (g gtidSet) without(o gtidSet) gtidSet {
	out := gtidSet{}
	for at, have := range g {
		var left []gtidRange
		for _, r := range have {
			for _, x := range o[at] {
				if x.to < r.from || x.from > r.to {
					continue
				}
				if x.from > r.from {
					left = append(left, gtidRange{r.from, x.from - 1})
				}
				r.from = x.to + 1
			}
			if r.from <= r.to {
				left = append(left, r)
			}
		}
		if len(left) > 0 {
			out[at] = left
		}
	}
	return out
}

// with is what g or o has.
func (g gtidSet) with(o gtidSet) gtidSet {
	out := maps.Clone(o)
	if out == nil {
		out = gtidSet{}
	}
	for at, r := range g {
		out[at] = joinRanges(slices.Concat(r, out[at]))
	}
	return out
}

// has reports whether every transaction of o is in g.
func (g gtidSet) has(o gtidSet) bool { return len(o.without(g)) == 0 }

// holds reports whether transaction n of uuid, without a tag, is in g.
func (g gtidSet) holds(uuid string, n uint64) bool {
	return slices.ContainsFunc(g[gtidSource{uuid: strings.ToLower(uuid)}], func(r gtidRange) bool { return r.from <= n && n <= r.to })
}

// count is the number of transactions in g.
func (g gtidSet) count() uint64 {
	var n uint64
	for _, rs := range g {
		for _, r := range rs {
			n += r.to - r.from + 1
		}
	}
	return n
}

// highest is the highest number of uuid in g, without a tag; 0 for none.
func (g gtidSet) highest(uuid string) uint64 {
	if r := g[gtidSource{uuid: strings.ToLower(uuid)}]; len(r) > 0 {
		return r[len(r)-1].to
	}
	return 0
}

// changes is g without the marks of any replica: what somebody did to the
// database.
func (g gtidSet) changes() gtidSet {
	out := gtidSet{}
	for at, r := range g {
		if !dbreplica.IsMark(at.uuid) {
			out[at] = r
		}
	}
	return out
}
