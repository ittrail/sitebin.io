package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
)

// ServingFormat is the version of what a stored field means to authz and
// Caddy. Bump it whenever a Meta field (or a marker) changes what is served,
// so a cluster never runs nodes that read the same bytes differently.
//
//   - 1: the first one.
//   - 2: Meta.Test and Meta.Closed. A running test serves some of a site's
//     visitors another site's files, and all of them while that site's files
//     replace the site's own (Test.Ending); a node on format 1 would serve
//     everybody the site's own. A Closed site is shown to nobody; a node on
//     format 1 would show it.
const ServingFormat = 2

// EncodeMeta is the one encoding of meta.json: writeMeta's bytes.
func EncodeMeta(m Meta) ([]byte, error) {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// DecodeMeta parses meta.json bytes. Bytes that are not a meta object are an
// error; the nil slices readMeta always normalised are normalised here.
func DecodeMeta(b []byte) (Meta, error) {
	var m Meta
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		return Meta{}, errors.New("meta is null")
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return Meta{}, err
	}
	if m.CustomDomains == nil {
		m.CustomDomains = []string{}
	}
	if m.Forms == nil {
		m.Forms = []Form{}
	}
	return m, nil
}

// Strictest works on EFFECTIVE decisions. authz serves Meta.ViewRule,
// LabelRule and DomainRedirect, and those depend on CustomDomains: an "off"
// holds only while a custom domain serves, a redirect only while its target
// is attached. So the rules cannot be taken on the stored fields alone
// (intersecting two domain lists can drop exactly the
// domain that kept an "off" in effect).
//
//   - Routing fields (CustomDomains, DomainTargets, DomainRedirects) are the
//     writer's current truth: NEW's values. Routing is not confidentiality,
//     and a request is served only when the follower's own index link
//     agrees too (servedAt).
//   - The generated address's stored rules (ViewAddress, each Address.Rule)
//     take the stricter STORED rule of old and new (off > redirect > serve),
//     evaluated against NEW's domains, so the effective decision is never
//     looser than new's. The address list itself is new's: an address the
//     writer dropped is not served.
//   - Content protection (Locked, view password, expiry, container mode, the
//     visitors' warning, Closed) keeps the strictest of both. Container mode wins from either side because a
//     container site's files hold database files and passwords; for that
//     one transition the address and redirect decisions are those of a
//     container site, which serves an upstream, never the files.
//   - A view password that CHANGED (both protected, different hashes)
//     admits nobody until the final meta: the site stays protected with
//     a hash that verifies nothing, which also voids every cookie (the
//     cookie subject derives from the hash).
//   - A test that ends with version b replaces the site's files with those of
//     another site. A half-applied unit holds some of each, so it says that
//     the test is ending with version b (Test.Ending) from the first of these
//     metas on, and everybody is served the other site, whole.
//
// tightened are the Meta fields Strictest derives from both metas.
var tightened = map[string]string{
	"Locked":                "the lock of either side",
	"ViewPasswordProtected": "protected if either is",
	"ViewPasswordHash":      "new's when only new is protected; empty (admits nobody) when the hash changed",
	"ExpiresAt":             "the earlier of the two",
	"ExpiryFromTier":        "from the side the expiry came from",
	"Mode":                  "container if either is",
	"VisitorWarning":        "the warning of either side",
	"Closed":                "closed if either is",
	"ViewAddress":           "the stricter stored rule",
	"Addresses":             "new's list, each rule the stricter stored one",
	"Test":                  "old's, ending with version b as soon as new's files are, or are becoming, version b's",
}

// fromNew are the routing fields: the writer's current values.
var fromNew = map[string]string{
	"CustomDomains":   "new's, so effective off/redirect rules are judged against the writer's domains",
	"DomainTargets":   "new's",
	"DomainRedirects": "new's stored redirects, judged against new's CustomDomains",
}

// followsOld are the fields Strictest leaves as old has them, so a
// half-applied unit never mixes settings. Each is classified on purpose; a
// new Meta field must be added to one of the three maps.
var followsOld = map[string]string{
	"ID": "", "EditID": "", "EditPasswordHash": "", "WebDAVEnabled": "", "FTPEnabled": "",
	"DomainClaims": "kept from old; claims decide nothing that is served",
	"EntryFile":    "", "SPAFallback": "", "Cache": "", "NotFoundPage": "",
	// A browser-cache rule protects nothing, like the policy it refines,
	// and stays with it from the same side.
	"CacheRules":     "",
	"OwnerAccountID": "", "OwnerSince": "", "Name": "", "Tags": "",
	"Admins": "admins are never served",
	// Forms belong to the writer; a follower forwards submissions to it.
	"Forms":     "forms are the writer's (a follower forwards them)",
	"Analytics": "", "Origin": "",
	"QuotaBytes": "", "QuotaFiles": "", "QuotaExpiryDays": "", "QuotaDomains": "",
	"QuotaWebDAV": "", "QuotaGit": "", "QuotaAnalytics": "", "QuotaForms": "",
	"Container": "", "Abuse": "", "CreatedAt": "", "UpdatedAt": "",
	// The account cap bounds a write, which only the writer takes.
	"QuotaAccountBytes": "",
	"TestOf":            "a hint; the other site's test decides",
	"QuotaABTests":      "the plan's answer; it pauses a test, protects nothing",
}

// nestedFields are the fields of the types a rule above copies whole. A field
// added inside one of them may be protective, or change what is served; the
// classification test fails until it is looked at here.
var nestedFields = map[reflect.Type][]string{
	reflect.TypeOf(SiteLock{}):      {"At", "Reason", "By", "Hold"},
	reflect.TypeOf(Address{}):       {"Endpoint", "Label", "Rule"},
	reflect.TypeOf(ViewAddress{}):   {"Mode", "To", "Code"},
	reflect.TypeOf(ContainerMeta{}): {"Enabled", "RestartSeq", "Limits", "Status", "Message", "AppliedHash", "AppliedSeq", "AppliedAt", "RanHash", "Services", "ObservedAt", "Restoring", "Notes"},
	reflect.TypeOf(Redirect{}):      {"To", "Code"},
	reflect.TypeOf(Test{}):          {"ID", "StartedAt", "EndedAt", "Outcome", "Ending", "Goal", "Versions"},
	reflect.TypeOf(TestVersion{}):   {"Key", "Site", "Share"},
}

// effRank orders effective generated-address decisions: serve < redirect < off.
func effRank(v ViewAddress) int {
	switch v.Mode {
	case ViewOff:
		return 2
	case ViewRedirect:
		return 1
	}
	return 0
}

// Strictest returns old with every protective field tightened by new, the
// routing fields taken from new, and whether that changed anything. Both
// metas are present and parsed: a missing meta (the site is gone) and an
// unreadable one (unknown, changes nothing) are the caller's to tell apart. A
// follower may be briefly stricter than the writer, never looser. See the
// comment above for the rules.
func Strictest(old, new Meta) (out Meta, tighter bool) {
	out = deepCopyMeta(old)

	// the lock
	if new.Locked != nil {
		out.Locked = deepCopyValue(new.Locked)
	}

	// the view password
	switch {
	case new.ViewPasswordProtected && old.ViewPasswordProtected && new.ViewPasswordHash != old.ViewPasswordHash:
		out.ViewPasswordHash = "" // VerifyPassword refuses it: nobody gets in
	case new.ViewPasswordProtected && !old.ViewPasswordProtected:
		out.ViewPasswordProtected = true
		out.ViewPasswordHash = new.ViewPasswordHash
	}

	// the earlier expiry (nil is never)
	if new.ExpiresAt != nil && (old.ExpiresAt == nil || new.ExpiresAt.Before(*old.ExpiresAt)) {
		t := *new.ExpiresAt
		out.ExpiresAt = &t
		out.ExpiryFromTier = new.ExpiryFromTier
	}

	// container mode
	if new.Mode == ModeContainer {
		out.Mode = ModeContainer
	}

	// the visitors' warning
	if out.VisitorWarning == nil && new.VisitorWarning != nil {
		out.VisitorWarning = deepCopyValue(new.VisitorWarning)
	}

	// the test
	out.Test = strictestTest(out.Test, new.Test)
	// closed to visitors
	if out.Closed == nil && new.Closed != nil {
		out.Closed = deepCopyValue(new.Closed)
	}

	// routing: the writer's current truth
	nc := deepCopyMeta(new)
	out.CustomDomains = nc.CustomDomains
	out.DomainTargets = nc.DomainTargets
	out.DomainRedirects = nc.DomainRedirects

	// the generated address's rules, judged against new's domains
	// A rule is compared by what it DOES under new's domains (an "off" that
	// no serving domain justifies serves), not by what it says: old's rule
	// replaces new's only when it is effectively stricter, a tie keeps new's.
	out.Addresses = nc.Addresses
	probe := deepCopyMeta(nc)
	probe.ViewAddress = deepCopyValue(old.ViewAddress)
	if effRank(probe.ViewRule()) > effRank(nc.ViewRule()) {
		out.ViewAddress = deepCopyValue(old.ViewAddress)
	} else {
		out.ViewAddress = deepCopyValue(new.ViewAddress)
	}
	for i, a := range nc.Addresses {
		oa, ok := old.AddressByLabel(a.Label)
		if !ok {
			continue
		}
		probe := deepCopyMeta(nc)
		probe.Addresses[i].Rule = deepCopyValue(oa.Rule)
		if effRank(probe.AddressRule(probe.Addresses[i])) > effRank(nc.AddressRule(a)) {
			out.Addresses[i].Rule = deepCopyValue(oa.Rule)
		}
	}

	return out, !reflect.DeepEqual(out, old)
}

// strictestTest is the test a half-applied unit serves by. A test protects
// nothing: it chooses between two sites' files, and each site's lock, password
// and expiry are in its own meta. So old's stands, or none, until the final
// meta.
//
// Unless version b's files are what is being applied. The site's own folder
// then holds some of each version until the final meta, and nobody may be
// served that as version a, nor counted for it. The writer says so itself
// while it replaces the files, and once the test has ended there, old's running
// test says it. It says so to a node that becomes the writer in this state,
// too: version a cannot be kept there any more.
func strictestTest(old, new *Test) *Test {
	switch {
	case new.Running() && new.Ending != "":
		return deepCopyValue(new)
	case old.Running() && new != nil && new.ID == old.ID && new.Outcome == "b":
		ending := deepCopyValue(old)
		ending.Ending = "b"
		return ending
	}
	return old
}

func deepCopyMeta(m Meta) Meta { return deepCopyValue(m) }

// deepCopyValue copies v with every pointer, slice and map below it copied
// too (nil stays nil, empty stays empty). Unexported fields (time.Time's) are
// carried by the shallow struct copy.
func deepCopyValue[T any](v T) T {
	return deepCopy(reflect.ValueOf(&v).Elem()).Interface().(T)
}

func deepCopy(v reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		p := reflect.New(v.Type().Elem())
		p.Elem().Set(deepCopy(v.Elem()))
		return p
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		s := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			s.Index(i).Set(deepCopy(v.Index(i)))
		}
		return s
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		m := reflect.MakeMapWithSize(v.Type(), v.Len())
		for _, k := range v.MapKeys() {
			m.SetMapIndex(k, deepCopy(v.MapIndex(k)))
		}
		return m
	case reflect.Struct:
		c := reflect.New(v.Type()).Elem()
		c.Set(v) // unexported fields travel with the shallow copy
		for i := 0; i < v.NumField(); i++ {
			if c.Field(i).CanSet() {
				c.Field(i).Set(deepCopy(v.Field(i)))
			}
		}
		return c
	}
	return v
}
