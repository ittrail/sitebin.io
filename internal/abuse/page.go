package abuse

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/net/html"
)

// Page patterns ask about an HTML document as a whole, where the other
// patterns look for text in it. A rule names them like any pattern:
//
//   - "page:login": the page is a login and little else — a password field
//     and a field for who signs in, at most loginMaxFields fields, fewer than
//     loginMaxWords words to read, and nothing that makes it part of a site: no
//     link to another page of it, no stylesheet or script file of its own.
//   - "page:password-posts-away": a form with a password field sends it to
//     another host.
//
// Both are decided from the one file, never from what else the site holds:
// files arrive one at a time and in any order.
const (
	pageLogin             = "login"
	pagePasswordPostsAway = "password-posts-away"
)

const (
	loginMaxWords  = 100
	loginMaxFields = 4
)

// formFacts is one form of the page; the zero id is every field outside one.
type formFacts struct {
	action   string // where it, or one of its buttons, sends to another host
	password bool
}

// pageFacts is what the page patterns know.
type pageFacts struct {
	password, user bool
	fields, words  int
	ownRefs        int
	away           string
}

// isPage reports whether the file at p is markup a browser renders, so that
// page patterns apply.
func isPage(p string) bool {
	switch ext(p) {
	case "js", "mjs", "cjs", "es", "jsm":
		return false
	}
	return IsActive(p)
}

// match answers one page pattern, with the text a finding shows.
func (f pageFacts) match(name string) (string, bool) {
	switch name {
	case pageLogin:
		ok := f.password && f.user && f.fields <= loginMaxFields && f.words < loginMaxWords && f.ownRefs == 0
		return fmt.Sprintf("a login and little else: %d fields, %d words", f.fields, f.words), ok
	case pagePasswordPostsAway:
		return Clean("the password is sent to " + f.away), f.away != ""
	}
	return "", false
}

// readPage collects the facts from the markup as a browser would see it:
// comments, scripts and styles are not text, and entities in attributes are
// decoded. What a script writes later is not seen here; the password-field
// rule, which looks at the text, sees that.
func readPage(b []byte) pageFacts {
	var f pageFacts
	forms := []*formFacts{{}}
	byID := map[string]*formFacts{}
	cur := forms[0]
	hidden := "" // the element whose text nobody reads
	z := html.NewTokenizer(bytes.NewReader(b))
	for {
		switch z.Next() {
		case html.ErrorToken:
			for _, fm := range forms {
				if fm.password && fm.action != "" {
					f.away = fm.action
				}
			}
			return f
		case html.TextToken:
			if hidden == "" {
				f.words += len(bytes.Fields(z.Text()))
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case hidden:
				hidden = ""
			case "form":
				cur = forms[0]
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			t := z.Token()
			at := func(key string) string {
				for _, a := range t.Attr {
					if a.Key == key {
						return strings.TrimSpace(a.Val)
					}
				}
				return ""
			}
			switch t.Data {
			case "script", "style", "template", "title":
				if t.Type == html.StartTagToken {
					hidden = t.Data
				}
				if t.Data == "script" && ownRef(at("src")) {
					f.ownRefs++
				}
			case "a":
				if ownRef(at("href")) {
					f.ownRefs++
				}
			case "link":
				if strings.Contains(strings.ToLower(at("rel")), "stylesheet") && ownRef(at("href")) {
					f.ownRefs++
				}
			case "form":
				cur = formFor(byID, &forms, at("id"))
				if otherHost(at("action")) {
					cur.action = at("action")
				}
			case "textarea":
				f.fields++
			case "button", "input":
				fm := cur
				if id := at("form"); id != "" {
					fm = formFor(byID, &forms, id)
				}
				if otherHost(at("formaction")) {
					fm.action = at("formaction")
				}
				if t.Data == "button" {
					continue
				}
				switch strings.ToLower(at("type")) {
				case "password":
					f.password, fm.password = true, true
				case "hidden", "checkbox", "radio", "submit", "button", "reset", "image", "range", "color":
					continue
				case "", "text", "email", "tel", "number":
					f.user = true
				}
				f.fields++
			}
		}
	}
}

// formFor is the page's form of that id, made known by whichever comes
// first: the form, or a field that names it.
func formFor(byID map[string]*formFacts, forms *[]*formFacts, id string) *formFacts {
	if fm := byID[id]; id != "" && fm != nil {
		return fm
	}
	fm := &formFacts{}
	*forms = append(*forms, fm)
	if id != "" {
		byID[id] = fm
	}
	return fm
}

// otherHost reports whether a form's target names a host. The site's own
// address is not known here, and no site needs to spell it out; on an
// untrusted site no form can be sent anywhere in any case (form-action).
func otherHost(u string) bool {
	u = strings.ToLower(u)
	return slices.ContainsFunc([]string{"http:", "https:", "//", `\\`, `/\`}, func(p string) bool { return strings.HasPrefix(u, p) })
}

// ownRef reports whether u names another file of the same site: not a
// fragment, another host, another scheme (data:, javascript:) or the root.
func ownRef(u string) bool {
	if u == "" || u == "/" || u[0] == '#' || u[0] == '?' || otherHost(u) {
		return false
	}
	scheme, _, ok := strings.Cut(u, ":")
	return !ok || strings.ContainsAny(scheme, "/?#")
}
