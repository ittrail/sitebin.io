package store

import (
	"crypto/sha256"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/auth"
)

var t0 = time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)

func tp(d time.Duration) *time.Time { t := t0.Add(d); return &t }

func off() *ViewAddress { return &ViewAddress{Mode: ViewOff} }

func TestStrictestRules(t *testing.T) {
	lock := &SiteLock{At: t0, By: "operator", Reason: "abuse"}
	running := func(id, ending string) *Test {
		return &Test{ID: id, StartedAt: t0, Ending: ending, Versions: []TestVersion{{Key: "b", Site: "site-of-" + id, Share: 50}}}
	}
	ended := func(id, outcome string) *Test {
		x := running(id, "")
		x.EndedAt, x.Outcome = tp(time.Hour), outcome
		return x
	}
	testIs := func(want *Test) func(*testing.T, Meta) {
		return func(t *testing.T, o Meta) {
			if !reflect.DeepEqual(o.Test, want) {
				t.Fatalf("the test is %+v, want %+v", o.Test, want)
			}
		}
	}
	cases := []struct {
		name     string
		old, new Meta
		check    func(t *testing.T, out Meta)
		tighter  bool
	}{
		{"lock from new", Meta{}, Meta{Locked: lock}, func(t *testing.T, o Meta) {
			if o.Locked == nil || o.Locked.Reason != "abuse" {
				t.Fatal("lock not taken")
			}
		}, true},
		{"lock kept when new has none", Meta{Locked: lock}, Meta{}, func(t *testing.T, o Meta) {
			if o.Locked == nil {
				t.Fatal("lock lost")
			}
		}, false},
		{"visitors' warning from new", Meta{}, Meta{VisitorWarning: tp(0)}, func(t *testing.T, o Meta) {
			if o.VisitorWarning == nil || !o.VisitorWarning.Equal(t0) {
				t.Fatalf("warning not taken: %v", o.VisitorWarning)
			}
		}, true},
		{"visitors' warning kept when new has none", Meta{VisitorWarning: tp(0)}, Meta{}, func(t *testing.T, o Meta) {
			if o.VisitorWarning == nil {
				t.Fatal("warning lost")
			}
		}, false},
		{"a test that started waits for the final meta", Meta{}, Meta{Test: running("aaaaaa", "")}, testIs(nil), false},
		{"a test kept with version a goes on until the final meta", Meta{Test: running("aaaaaa", "")}, Meta{Test: ended("aaaaaa", "a")}, testIs(running("aaaaaa", "")), false},
		{"a test that is ending with version b", Meta{Test: running("aaaaaa", "")}, Meta{Test: running("aaaaaa", "b")}, testIs(running("aaaaaa", "b")), true},
		{"a test that ended with version b is ending with it", Meta{Test: running("aaaaaa", "")}, Meta{Test: ended("aaaaaa", "b")}, testIs(running("aaaaaa", "b")), true},
		{"a test keeps ending with version b until the final meta", Meta{Test: running("aaaaaa", "b")}, Meta{Test: running("aaaaaa", "")}, testIs(running("aaaaaa", "b")), false},
		{"a test ending with version b where old has it ended", Meta{Test: ended("aaaaaa", "b")}, Meta{Test: running("aaaaaa", "b")}, testIs(running("aaaaaa", "b")), true},
		{"a test ending with version b where old has none", Meta{}, Meta{Test: running("aaaaaa", "b")}, testIs(running("aaaaaa", "b")), true},
		{"another test that is ending with version b", Meta{Test: running("aaaaaa", "")}, Meta{Test: running("bbbbbb", "b")}, testIs(running("bbbbbb", "b")), true},
		{"another test that ended with version b says nothing of old's", Meta{Test: running("aaaaaa", "")}, Meta{Test: ended("bbbbbb", "b")}, testIs(running("aaaaaa", "")), false},
		{"an ended test stays ended", Meta{Test: ended("aaaaaa", "a")}, Meta{Test: ended("bbbbbb", "b")}, testIs(ended("aaaaaa", "a")), false},
		{"closed from new", Meta{}, Meta{Closed: tp(0)}, func(t *testing.T, o Meta) {
			if o.Closed == nil || !o.Closed.Equal(t0) {
				t.Fatalf("not closed: %v", o.Closed)
			}
		}, true},
		{"closed stays when new is open", Meta{Closed: tp(0)}, Meta{}, func(t *testing.T, o Meta) {
			if o.Closed == nil {
				t.Fatal("open")
			}
		}, false},
		{"view password from new", Meta{}, Meta{ViewPasswordProtected: true, ViewPasswordHash: "n"}, func(t *testing.T, o Meta) {
			if !o.ViewPasswordProtected || o.ViewPasswordHash != "n" {
				t.Fatalf("got %v %q", o.ViewPasswordProtected, o.ViewPasswordHash)
			}
		}, true},
		{"view password kept when new removes it", Meta{ViewPasswordProtected: true, ViewPasswordHash: "o"}, Meta{}, func(t *testing.T, o Meta) {
			if !o.ViewPasswordProtected || o.ViewPasswordHash != "o" {
				t.Fatalf("got %v %q", o.ViewPasswordProtected, o.ViewPasswordHash)
			}
		}, false},
		{"view password changed admits nobody", Meta{ViewPasswordProtected: true, ViewPasswordHash: "o"}, Meta{ViewPasswordProtected: true, ViewPasswordHash: "n"}, func(t *testing.T, o Meta) {
			if !o.ViewPasswordProtected || o.ViewPasswordHash != "" {
				t.Fatalf("got %v %q", o.ViewPasswordProtected, o.ViewPasswordHash)
			}
		}, true},
		{"view password unchanged keeps the hash", Meta{ViewPasswordProtected: true, ViewPasswordHash: "o"}, Meta{ViewPasswordProtected: true, ViewPasswordHash: "o"}, func(t *testing.T, o Meta) {
			if o.ViewPasswordHash != "o" {
				t.Fatal("hash lost")
			}
		}, false},
		{"earlier expiry from new", Meta{ExpiresAt: tp(time.Hour)}, Meta{ExpiresAt: tp(time.Minute), ExpiryFromTier: true}, func(t *testing.T, o Meta) {
			if !o.ExpiresAt.Equal(*tp(time.Minute)) || !o.ExpiryFromTier {
				t.Fatalf("got %v %v", o.ExpiresAt, o.ExpiryFromTier)
			}
		}, true},
		{"later expiry ignored", Meta{ExpiresAt: tp(time.Minute), ExpiryFromTier: true}, Meta{ExpiresAt: tp(time.Hour)}, func(t *testing.T, o Meta) {
			if !o.ExpiresAt.Equal(*tp(time.Minute)) || !o.ExpiryFromTier {
				t.Fatal("expiry loosened")
			}
		}, false},
		{"expiry added by new", Meta{}, Meta{ExpiresAt: tp(time.Hour)}, func(t *testing.T, o Meta) {
			if o.ExpiresAt == nil {
				t.Fatal("expiry not taken")
			}
		}, true},
		{"expiry removed by new is ignored", Meta{ExpiresAt: tp(time.Hour)}, Meta{}, func(t *testing.T, o Meta) {
			if o.ExpiresAt == nil {
				t.Fatal("expiry lost")
			}
		}, false},
		{"routing fields are new's", Meta{CustomDomains: []string{"a.x", "b.x", "c.x"}}, Meta{CustomDomains: []string{"c.x", "a.x", "z.x"}}, func(t *testing.T, o Meta) {
			if !reflect.DeepEqual(o.CustomDomains, []string{"c.x", "a.x", "z.x"}) {
				t.Fatalf("got %v", o.CustomDomains)
			}
		}, true},
		{"domain claims kept from old", Meta{DomainClaims: []DomainClaim{{Domain: "a.x"}}}, Meta{}, func(t *testing.T, o Meta) {
			if len(o.DomainClaims) != 1 {
				t.Fatal("claims changed")
			}
		}, false},
		{"address off from new", Meta{}, Meta{ViewAddress: off()}, func(t *testing.T, o Meta) {
			if o.ViewAddress == nil || o.ViewAddress.Mode != ViewOff {
				t.Fatal("not off")
			}
		}, true},
		{"address off kept when new serves", Meta{CustomDomains: []string{"a.x"}, ViewAddress: off()}, Meta{CustomDomains: []string{"a.x"}}, func(t *testing.T, o Meta) {
			if o.ViewAddress == nil {
				t.Fatal("off lost")
			}
		}, false},
		{"redirect in new is stricter than serving", Meta{}, Meta{ViewAddress: &ViewAddress{Mode: ViewRedirect, To: "a.x", Code: 301}}, func(t *testing.T, o Meta) {
			if o.ViewAddress == nil || o.ViewAddress.Mode != ViewRedirect {
				t.Fatal("redirect not taken")
			}
		}, true},
		{"off in old beats redirect in new", Meta{CustomDomains: []string{"a.x"}, ViewAddress: off()}, Meta{CustomDomains: []string{"a.x", "b.x"}, ViewAddress: &ViewAddress{Mode: ViewRedirect, To: "a.x", Code: 301}}, func(t *testing.T, o Meta) {
			if o.ViewAddress == nil || o.ViewAddress.Mode != ViewOff {
				t.Fatal("off lost")
			}
		}, true},
		{"container from new", Meta{Mode: ModeWebserver}, Meta{Mode: ModeContainer}, func(t *testing.T, o Meta) {
			if o.Mode != ModeContainer {
				t.Fatal("mode")
			}
		}, true},
		{"container kept when new leaves it", Meta{Mode: ModeContainer}, Meta{Mode: ModeWebserver}, func(t *testing.T, o Meta) {
			if o.Mode != ModeContainer {
				t.Fatal("mode")
			}
		}, false},
		{"address new lacks is dropped", Meta{Addresses: []Address{{Endpoint: "a:80", Label: "aaa"}}}, Meta{}, func(t *testing.T, o Meta) {
			if _, ok := o.AddressByLabel("aaa"); ok {
				t.Fatal("dropped address still served")
			}
		}, true},
		{"address new switches off is off", Meta{Addresses: []Address{{Endpoint: "a:80", Label: "aaa"}}}, Meta{Addresses: []Address{{Endpoint: "a:80", Label: "aaa", Rule: off()}}}, func(t *testing.T, o Meta) {
			if o.Addresses[0].Rule == nil || o.Addresses[0].Rule.Mode != ViewOff {
				t.Fatal("not off")
			}
		}, true},
		{"address new serves stays as old", Meta{Mode: ModeContainer, CustomDomains: []string{"a.x"}, DomainTargets: map[string]string{"a.x": "a:80"}, Addresses: []Address{{Endpoint: "a:80", Label: "aaa", Rule: off()}}}, Meta{Mode: ModeContainer, CustomDomains: []string{"a.x"}, DomainTargets: map[string]string{"a.x": "a:80"}, Addresses: []Address{{Endpoint: "a:80", Label: "aaa"}}}, func(t *testing.T, o Meta) {
			if o.Addresses[0].Rule == nil {
				t.Fatal("off lost")
			}
		}, false},
		{"other fields follow old", Meta{Name: "o", EntryFile: "o.html", Admins: []SiteAdmin{{Account: "x"}}}, Meta{Name: "n", EntryFile: "n.html"}, func(t *testing.T, o Meta) {
			if o.Name != "o" || o.EntryFile != "o.html" || len(o.Admins) != 1 {
				t.Fatal("followed new")
			}
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := deepCopyMeta(c.old)
			out, tighter := Strictest(c.old, c.new)
			c.check(t, out)
			if tighter != c.tighter {
				t.Fatalf("tighter = %v, want %v", tighter, c.tighter)
			}
			if !reflect.DeepEqual(c.old, before) {
				t.Fatal("old was modified")
			}
			if again, more := Strictest(out, c.new); more {
				t.Fatalf("the result is tightened again, to %+v", again)
			}
		})
	}
}

func TestStrictestOutIsADeepCopy(t *testing.T) {
	old := Meta{
		CustomDomains: []string{"a.x"},
		Addresses:     []Address{{Endpoint: "a:80", Label: "aaa"}},
		Tags:          []string{"t"},
		ExpiresAt:     tp(time.Hour),
	}
	out, _ := Strictest(old, old)
	out.CustomDomains[0] = "changed"
	out.Addresses[0].Label = "changed"
	out.Tags[0] = "changed"
	*out.ExpiresAt = t0
	if old.CustomDomains[0] != "a.x" || old.Addresses[0].Label != "aaa" || old.Tags[0] != "t" || old.ExpiresAt.Equal(t0) {
		t.Fatal("out shares memory with old")
	}
}

func TestStrictestIdentity(t *testing.T) {
	m := Meta{
		ID: "x", Mode: ModeContainer, ViewPasswordProtected: true, ViewPasswordHash: "h",
		CustomDomains: []string{"a.x"}, ExpiresAt: tp(time.Hour), Locked: &SiteLock{At: t0, By: "op"},
		ViewAddress: off(), Addresses: []Address{{Endpoint: "a:80", Label: "aaa", Rule: off()}},
		Forms: []Form{}, CreatedAt: t0,
	}
	out, tighter := Strictest(m, m)
	if tighter || !reflect.DeepEqual(out, m) {
		t.Fatalf("identity changed: tighter=%v\n%+v\n%+v", tighter, out, m)
	}
	var zero Meta
	if out, tighter := Strictest(zero, zero); tighter || !reflect.DeepEqual(out, zero) {
		t.Fatal("zero identity changed")
	}
}

const propID = "aaaaaaaaaaaaaaaaaaaaaaaaaa"

var (
	propLabels  = []string{propID, "bbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccc"}
	propDomains = []string{"a.x", "b.x", "c.x", "d.x"}
	propEnds    = []string{"web:80", "adm:81"}
	propOffsets = []time.Duration{-time.Hour, -time.Minute, 0, time.Minute, time.Hour, 48 * time.Hour}
)

func randRule(r *rand.Rand) *ViewAddress {
	switch r.Intn(3) {
	case 0:
		return off()
	case 1:
		return &ViewAddress{Mode: ViewRedirect, To: propDomains[r.Intn(len(propDomains))], Code: 301}
	}
	return nil
}

func randMeta(r *rand.Rand) Meta {
	m := Meta{ID: propID}
	if r.Intn(3) == 0 {
		m.Locked = &SiteLock{At: t0, By: "op"}
	}
	if r.Intn(3) == 0 {
		m.VisitorWarning = tp(time.Duration(r.Intn(3)) * time.Second)
	}
	if r.Intn(3) == 0 {
		m.Closed = tp(time.Duration(r.Intn(3)) * time.Second)
	}
	if r.Intn(2) == 0 {
		m.ViewPasswordProtected = true
		m.ViewPasswordHash = []string{"h1", "h2", "h3"}[r.Intn(3)]
	}
	if r.Intn(3) != 0 {
		m.ExpiresAt = tp(propOffsets[r.Intn(len(propOffsets))] + time.Duration(r.Intn(3))*time.Second)
		m.ExpiryFromTier = r.Intn(2) == 0
	}
	m.Mode = []string{ModeWebserver, ModeViewer, ModeContainer}[r.Intn(3)]
	for _, d := range propDomains {
		if r.Intn(2) == 0 {
			continue
		}
		m.CustomDomains = append(m.CustomDomains, d)
		if r.Intn(3) == 0 {
			m.DomainRedirects = map[string]Redirect{}
		}
		if r.Intn(2) == 0 {
			if m.DomainTargets == nil {
				m.DomainTargets = map[string]string{}
			}
			m.DomainTargets[d] = propEnds[r.Intn(len(propEnds))]
		}
	}
	for _, d := range m.CustomDomains {
		if r.Intn(3) == 0 {
			if m.DomainRedirects == nil {
				m.DomainRedirects = map[string]Redirect{}
			}
			m.DomainRedirects[d] = Redirect{To: propDomains[r.Intn(len(propDomains))], Code: 302}
		}
	}
	m.ViewAddress = randRule(r)
	for i, l := range propLabels {
		if r.Intn(3) == 0 {
			continue
		}
		m.Addresses = append(m.Addresses, Address{Endpoint: propEnds[i%len(propEnds)], Label: l, Rule: randRule(r)})
	}
	return m
}

func rank(v ViewAddress) int {
	switch v.Mode {
	case ViewOff:
		return 2
	case ViewRedirect:
		return 1
	}
	return 0
}

func TestStrictestNeverLooserThanEither(t *testing.T) {
	r := rand.New(rand.NewSource(20261110))
	for i := 0; i < 5000; i++ {
		old, nw := randMeta(r), randMeta(r)
		out, _ := Strictest(old, nw)
		fail := func(what string) {
			t.Fatalf("iteration %d: %s\nold=%+v\nnew=%+v\nout=%+v", i, what, old, nw, out)
		}

		// content protection: never looser than either side
		if (old.Locked != nil || nw.Locked != nil) && out.Locked == nil {
			fail("lock lost")
		}
		if (old.VisitorWarning != nil || nw.VisitorWarning != nil) && out.VisitorWarning == nil {
			fail("visitors' warning lost")
		}
		if (old.Closed != nil || nw.Closed != nil) && out.Closed == nil {
			fail("a closed site is open")
		}
		if (old.ViewPasswordProtected || nw.ViewPasswordProtected) && !out.ViewPasswordProtected {
			fail("view password lost")
		}
		for _, d := range propOffsets {
			at := t0.Add(d)
			if (old.Expired(at) || nw.Expired(at)) && !out.Expired(at) {
				fail("expiry loosened at " + d.String())
			}
		}
		if (old.Mode == ModeContainer || nw.Mode == ModeContainer) && out.Mode != ModeContainer {
			fail("container mode lost")
		}
		if old.ViewPasswordProtected && nw.ViewPasswordProtected && old.ViewPasswordHash != nw.ViewPasswordHash && out.ViewPasswordHash != "" {
			fail("changed password admits somebody")
		}

		// effective decisions: never looser than NEW's (the writer's). When
		// the mode differs, the output is a container site and serves an
		// upstream, never the files (see the comment on Strictest).
		if (out.Mode == ModeContainer) != (nw.Mode == ModeContainer) {
			continue
		}
		if rank(out.ViewRule()) < rank(nw.ViewRule()) {
			fail("ViewRule looser than new's")
		}
		for _, l := range propLabels {
			if rank(out.LabelRule(l)) < rank(nw.LabelRule(l)) {
				fail("LabelRule(" + l + ") looser than new's")
			}
			if _, inNew := nw.AddressByLabel(l); !inNew {
				if _, inOut := out.AddressByLabel(l); inOut {
					fail("an address new lacks is served")
				}
			}
		}
		for _, d := range propDomains {
			_, nr := nw.DomainRedirect(d)
			_, or := out.DomainRedirect(d)
			if nr && !or {
				fail("DomainRedirect(" + d + ") looser than new's")
			}
			if strContains(out.CustomDomains, d) != strContains(nw.CustomDomains, d) {
				fail("domain list is not new's")
			}
		}
	}
}

func strContains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// The reviewer's probes, with their effective decisions.
func TestStrictestEffectiveProbes(t *testing.T) {
	id := propID
	bid := propLabels[1]

	// 1. generated address off in both, domain swapped a.x -> b.x
	old := Meta{ID: id, Mode: ModeWebserver, CustomDomains: []string{"a.x"}, ViewAddress: off()}
	nw := Meta{ID: id, Mode: ModeWebserver, CustomDomains: []string{"b.x"}, ViewAddress: off()}
	if out, _ := Strictest(old, nw); out.ViewRule().Mode != ViewOff {
		t.Errorf("case 1: out serves an address both switch off: %v", out.ViewRule())
	}

	// 2. generated address redirects in both, to its own domain
	old = Meta{ID: id, Mode: ModeWebserver, CustomDomains: []string{"a.x"}, ViewAddress: &ViewAddress{Mode: ViewRedirect, To: "a.x", Code: 301}}
	nw = Meta{ID: id, Mode: ModeWebserver, CustomDomains: []string{"b.x"}, ViewAddress: &ViewAddress{Mode: ViewRedirect, To: "b.x", Code: 301}}
	if out, _ := Strictest(old, nw); out.ViewRule().Mode != ViewRedirect || out.ViewRule().To != "b.x" {
		t.Errorf("case 2: got %v", out.ViewRule())
	}

	// 3. old off, new serves with another domain: stricter than new is fine
	old = Meta{ID: id, Mode: ModeWebserver, CustomDomains: []string{"a.x"}, ViewAddress: off()}
	nw = Meta{ID: id, Mode: ModeWebserver, CustomDomains: []string{"b.x"}}
	if out, _ := Strictest(old, nw); out.ViewRule().Mode != ViewOff {
		t.Errorf("case 3: got %v", out.ViewRule())
	}

	// 4. a domain's redirect in both turns into a redirect to another target
	old = Meta{ID: id, Mode: ModeWebserver, CustomDomains: []string{"a.x", "b.x"}, DomainRedirects: map[string]Redirect{"a.x": {To: "b.x", Code: 301}}}
	nw = Meta{ID: id, Mode: ModeWebserver, CustomDomains: []string{"a.x", "c.x"}, DomainRedirects: map[string]Redirect{"a.x": {To: "c.x", Code: 301}}}
	out, _ := Strictest(old, nw)
	if r, ok := out.DomainRedirect("a.x"); !ok || r.To != "c.x" {
		t.Errorf("case 4: a.x redirect = %v %v", r, ok)
	}

	// 5. a container port the writer dropped
	old = Meta{ID: id, Mode: ModeContainer, Addresses: []Address{{Endpoint: "web:80", Label: id}, {Endpoint: "adm:81", Label: bid}}}
	nw = Meta{ID: id, Mode: ModeContainer, Addresses: []Address{{Endpoint: "web:80", Label: id}}}
	out, _ = Strictest(old, nw)
	if _, ok := out.AddressByLabel(bid); ok {
		t.Error("case 5: the dropped port's address is still served")
	}

	// 6. off on a container address survives the writer's domain swap
	old = Meta{ID: id, Mode: ModeContainer, CustomDomains: []string{"a.x"}, DomainTargets: map[string]string{"a.x": "web:80"},
		Addresses: []Address{{Endpoint: "web:80", Label: id, Rule: off()}}}
	nw = Meta{ID: id, Mode: ModeContainer, CustomDomains: []string{"b.x"}, DomainTargets: map[string]string{"b.x": "web:80"},
		Addresses: []Address{{Endpoint: "web:80", Label: id, Rule: off()}}}
	if out, _ := Strictest(old, nw); out.LabelRule(id).Mode != ViewOff || out.ViewRule().Mode != ViewOff {
		t.Errorf("case 6: got %v", out.LabelRule(id))
	}
}

func TestStrictestChangedViewPasswordAdmitsNobody(t *testing.T) {
	oh, nh := auth.HashPassword("old-secret"), auth.HashPassword("new-secret")
	old := Meta{ID: propID, ViewPasswordProtected: true, ViewPasswordHash: oh}
	nw := Meta{ID: propID, ViewPasswordProtected: true, ViewPasswordHash: nh}
	out, tighter := Strictest(old, nw)
	if !tighter || !out.ViewPasswordProtected {
		t.Fatalf("tighter=%v protected=%v", tighter, out.ViewPasswordProtected)
	}
	for _, pw := range []string{"old-secret", "new-secret", ""} {
		if auth.VerifyPassword(out.ViewPasswordHash, pw) {
			t.Fatalf("%q opens the output", pw)
		}
	}
	// the cookie subject (httpapi.tokenSubject) hashes the stored hash
	if sha256.Sum256([]byte(out.ViewPasswordHash)) == sha256.Sum256([]byte(oh)) {
		t.Fatal("an old cookie still matches")
	}
	// and the same hash on both sides keeps the password working
	same, _ := Strictest(old, old)
	if !auth.VerifyPassword(same.ViewPasswordHash, "old-secret") {
		t.Fatal("unchanged password stopped working")
	}
}

func TestStrictestClassifiesEveryField(t *testing.T) {
	typ := reflect.TypeOf(Meta{})
	seen := map[string]bool{}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i).Name
		seen[f] = true
		n := 0
		for _, m := range []map[string]string{tightened, fromNew, followsOld} {
			if _, ok := m[f]; ok {
				n++
			}
		}
		switch n {
		case 0:
			t.Errorf("classify Meta.%s in Strictest, and bump ServingFormat if it changes what authz or Caddy serve", f)
		case 1:
		default:
			t.Errorf("Meta.%s is classified more than once", f)
		}
	}
	for _, m := range []map[string]string{tightened, fromNew, followsOld} {
		for f := range m {
			if !seen[f] {
				t.Errorf("Strictest classifies Meta.%s, which does not exist", f)
			}
		}
	}
}

// The types a rule copies whole: a field added inside one may be protective.
func TestStrictestNestedTypesAreKnown(t *testing.T) {
	for typ, want := range nestedFields {
		var got []string
		for i := 0; i < typ.NumField(); i++ {
			got = append(got, typ.Field(i).Name)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s fields changed (%v, recorded %v): decide whether the new field protects anything, tell Strictest, then update nestedFields, and bump ServingFormat if it changes what authz or Caddy serve", typ.Name(), got, want)
		}
	}
}

// setNonZero makes v non-zero, recursively where it must.
func setNonZero(v reflect.Value) {
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(true)
	case reflect.String:
		v.SetString("x")
	case reflect.Int, reflect.Int64:
		v.SetInt(7)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		setNonZero(v.Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		setNonZero(v.Index(0))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		k, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		setNonZero(k)
		setNonZero(e)
		v.SetMapIndex(k, e)
	case reflect.Struct:
		if v.Type() == reflect.TypeOf(time.Time{}) {
			v.Set(reflect.ValueOf(t0))
			return
		}
		for i := 0; i < v.NumField(); i++ {
			setNonZero(v.Field(i))
		}
	}
}

// Every field classified as following old really does, whatever new holds.
func TestStrictestFollowsOldFields(t *testing.T) {
	for f := range followsOld {
		var nw Meta
		setNonZero(reflect.ValueOf(&nw).Elem().FieldByName(f))
		old := Meta{}
		out, _ := Strictest(old, nw)
		got := reflect.ValueOf(out).FieldByName(f).Interface()
		want := reflect.ValueOf(old).FieldByName(f).Interface()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Meta.%s follows old, but out has %v (old %v)", f, got, want)
		}
	}
}

func TestDecodeMetaRefusesGarbage(t *testing.T) {
	for _, in := range []string{`{"id":`, `[]`, `""`, `null`, ``, `42`} {
		if _, err := DecodeMeta([]byte(in)); err == nil {
			t.Errorf("DecodeMeta(%q) = nil error", in)
		}
	}
	m, err := DecodeMeta([]byte(`{"id":"x"}`))
	if err != nil || m.ID != "x" || m.CustomDomains == nil || m.Forms == nil {
		t.Fatalf("got %+v, %v", m, err)
	}
}

func TestEncodeMetaMatchesWriteMeta(t *testing.T) {
	dir := t.TempDir()
	m := Meta{ID: "x", CustomDomains: []string{"a.x"}, Forms: []Form{}, ExpiresAt: tp(time.Hour), CreatedAt: t0}
	if err := writeMeta(dir, m); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := EncodeMeta(m)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("bytes differ:\n%s\n%s", got, want)
	}
	back, err := DecodeMeta(got)
	if err != nil || back.ID != "x" {
		t.Fatal(err)
	}
}
