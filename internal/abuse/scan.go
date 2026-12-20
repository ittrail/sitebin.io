package abuse

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"mime"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxScanBytes is how much of one file is matched against the rules. A
	// kit is a few kilobytes; the cap bounds what a hostile 100 MB "HTML"
	// file can cost. The whole file is still hashed.
	MaxScanBytes = 8 << 20
	// chunkSize is how much is matched at a time; overlap is how much of the
	// previous chunk is matched again, so a pattern straddling the edge is
	// still found. No pattern is meant to span more than overlap bytes.
	chunkSize  = 64 << 10
	overlap    = 4 << 10
	excerptMax = 160
)

// activeExt are the files a browser renders or runs when a static host
// serves them. A rule blocks only in one of these; the same hit in a .txt or
// a .php (served as text or a download here — Caddy never sniffs a type) is
// only a flag. IsActive also asks the MIME table the server itself uses, so
// an extension the container's mailcap maps to a markup or script type counts
// too; this list is what holds wherever that table is thinner.
var activeExt = map[string]bool{
	"html": true, "htm": true, "xhtml": true, "xht": true, "shtml": true, "svg": true,
	"xml": true, "xsl": true, "xslt": true, "rss": true, "atom": true,
	"js": true, "mjs": true, "cjs": true, "es": true, "jsm": true,
}

// binaryExt are skipped without reading a byte.
var binaryExt = map[string]bool{
	"png": true, "jpg": true, "jpeg": true, "gif": true, "webp": true, "avif": true, "ico": true,
	"bmp": true, "tif": true, "tiff": true, "heic": true, "psd": true,
	"woff": true, "woff2": true, "ttf": true, "otf": true, "eot": true,
	"mp4": true, "webm": true, "mov": true, "m4v": true, "mkv": true, "avi": true,
	"mp3": true, "wav": true, "ogg": true, "oga": true, "flac": true, "aac": true, "m4a": true,
	"zip": true, "gz": true, "tgz": true, "bz2": true, "xz": true, "7z": true, "rar": true,
	"br": true, "zst": true, "pdf": true, "wasm": true, "exe": true, "dll": true, "so": true,
}

func ext(p string) string { return strings.ToLower(strings.TrimPrefix(path.Ext(p), ".")) }

// IsActive reports whether a file at p is one a browser renders or runs:
// HTML, XHTML, SVG or any XML (an XHTML-namespaced root runs script in any
// XML type), or JavaScript — by extension, and by the type Caddy will send,
// which comes from the same MIME table (mime.TypeByExtension reads the
// container's /etc/mime.types).
func IsActive(p string) bool {
	e := ext(p)
	if activeExt[e] {
		return true
	}
	if e == "" {
		return false // no extension: no type, never rendered
	}
	t, _, _ := strings.Cut(strings.ToLower(mime.TypeByExtension("."+e)), ";")
	t = strings.TrimSpace(t)
	switch {
	case t == "text/html", t == "text/xml", t == "text/xsl", t == "application/xml",
		strings.HasSuffix(t, "+xml"),
		strings.Contains(t, "javascript"), strings.Contains(t, "ecmascript"):
		return true
	}
	return false
}

// Hit is one rule that matched a file.
type Hit struct {
	Rule     string
	Severity Severity
	// UntrustedOnly is the rule's: the hit means nothing on a site the
	// guard would not hold.
	UntrustedOnly bool
	// Excerpt is the matched text in context: one line, lowercased, at most
	// excerptMax characters, and prefixed "decoded: " when the file only
	// showed the match once decoded.
	Excerpt string
}

// Result is what a scan found in one file.
type Result struct {
	Path string
	// SHA256 fingerprints the file's bytes.
	SHA256 string
	// Active reports whether the file is rendered or run by a browser.
	Active bool
	Hits   []Hit
}

// Blocks reports whether the result holds a block hit in an active file —
// the only kind that holds a site.
func (r Result) Blocks() bool { return r.has(Block) }

// Warns reports whether the result holds a warn hit in an active file.
func (r Result) Warns() bool { return r.has(Warn) }

func (r Result) has(sev Severity) bool {
	return r.Active && slices.ContainsFunc(r.Hits, func(h Hit) bool { return h.Severity == sev })
}

// Scan matches one file as it is written. It is an io.Writer that never
// fails, so it can sit beside the real destination in an io.MultiWriter.
type Scan struct {
	rs      *RuleSet
	path    string
	h       hash.Hash
	scanned int64
	buf     []byte
	carry   []byte
	found   []bool
	excerpt []string
	// page is the document read so far, for the page patterns: nil for a
	// file they do not apply to. At most MaxScanBytes, like the matching.
	page *bytes.Buffer
}

// NewScan starts a scan of the file at path (slash-separated, relative to
// the site). It returns nil for a file that is never scanned (a known binary
// type); a nil *Scan must not be written to.
func (rs *RuleSet) NewScan(p string) *Scan {
	if binaryExt[ext(p)] {
		return nil
	}
	s := &Scan{
		rs:      rs,
		path:    p,
		h:       sha256.New(),
		found:   make([]bool, len(rs.patterns)),
		excerpt: make([]string, len(rs.patterns)),
	}
	if rs.pages && isPage(p) {
		s.page = &bytes.Buffer{}
	}
	return s
}

// Write consumes the next bytes of the file.
//
// NUL bytes are dropped before matching, never taken as "binary, skip": a
// browser renders an HTML page with a NUL in a comment all the same, and a
// UTF-16 page is NULs between ASCII letters — without them it is the text a
// rule looks for. (Real binary types are skipped by extension, unread.)
func (s *Scan) Write(p []byte) (int, error) {
	n := len(p)
	s.h.Write(p)
	if bytes.IndexByte(p, 0) >= 0 {
		p = bytes.ReplaceAll(p, []byte{0}, nil)
	}
	// Past the cap only the hash moves.
	left := MaxScanBytes - s.scanned - int64(len(s.buf))
	if left <= 0 {
		return n, nil
	}
	if int64(len(p)) > left {
		p = p[:left]
	}
	if s.page != nil {
		s.page.Write(p)
	}
	for len(p) > 0 {
		take := min(chunkSize-len(s.buf), len(p))
		s.buf = append(s.buf, p[:take]...)
		p = p[take:]
		if len(s.buf) == chunkSize {
			s.flush()
		}
	}
	return n, nil
}

// flush matches the buffered chunk, with the tail of the previous one.
func (s *Scan) flush() {
	if len(s.buf) == 0 {
		return
	}
	s.scanned += int64(len(s.buf))
	text := append(s.carry, s.buf...)
	lower := bytes.ToLower(text)
	// The decoded text is matched only for what the text as written does not
	// already show (see decode). An encoding cut at the chunk edge is whole
	// in the next chunk, which starts with the carry.
	var decoded []byte
	if d := decode(text); d != nil {
		decoded = bytes.ToLower(d)
	}
	for i, p := range s.rs.patterns {
		if s.found[i] || p.page != "" {
			continue
		}
		if at, end := p.find(lower); at >= 0 {
			s.found[i] = true
			s.excerpt[i] = excerpt(lower, at, end)
		} else if decoded != nil {
			if at, end := p.find(decoded); at >= 0 {
				s.found[i] = true
				s.excerpt[i] = Clean(decodedMark + excerpt(decoded, at, end))
			}
		}
	}
	keep := min(overlap, len(text))
	s.carry = append([]byte(nil), text[len(text)-keep:]...)
	s.buf = s.buf[:0]
}

// Result finishes the scan and evaluates the rules.
func (s *Scan) Result() Result {
	r := Result{Path: s.path, Active: IsActive(s.path)}
	s.flush()
	if s.page != nil {
		facts := readPage(s.page.Bytes())
		s.page = nil
		for i, p := range s.rs.patterns {
			if p.page != "" {
				s.excerpt[i], s.found[i] = facts.match(p.page)
			}
		}
	}
	r.SHA256 = hex.EncodeToString(s.h.Sum(nil))
	e := ext(s.path)
	for _, cr := range s.rs.rules {
		if cr.files != nil && !cr.files[e] {
			continue
		}
		ok := true
		for _, i := range cr.all {
			if !s.found[i] {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		ex := ""
		if len(cr.any) > 0 {
			ok = false
			for _, i := range cr.any {
				if s.found[i] {
					ok, ex = true, s.excerpt[i]
					break
				}
			}
			if !ok {
				continue
			}
		} else {
			ex = s.excerpt[cr.all[0]]
		}
		r.Hits = append(r.Hits, Hit{Rule: cr.ID, Severity: cr.Severity, UntrustedOnly: cr.UntrustedOnly, Excerpt: ex})
	}
	return r
}

// find reports where p first matches text, or -1, -1.
func (p pattern) find(text []byte) (at, end int) {
	if p.re != nil {
		if p.need != nil && !bytes.Contains(text, p.need) {
			return -1, -1
		}
		if loc := p.re.FindIndex(text); loc != nil {
			return loc[0], loc[1]
		}
		return -1, -1
	}
	if j := bytes.Index(text, p.lit); j >= 0 {
		return j, j + len(p.lit)
	}
	return -1, -1
}

// excerpt is the match with some context around it, as one clean line.
func excerpt(text []byte, at, end int) string {
	from := max(0, at-40)
	to := min(len(text), end+60)
	// don't cut a UTF-8 sequence in half at either end
	for from > 0 && !utf8.RuneStart(text[from]) {
		from--
	}
	for to < len(text) && !utf8.RuneStart(text[to]) {
		to++
	}
	return Clean(string(text[from:to]))
}

// Clean makes untrusted text safe to store and show on one line: valid
// UTF-8, no control characters, runs of space collapsed, at most excerptMax
// characters.
func Clean(s string) string {
	s = strings.ToValidUTF8(s, "?")
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > excerptMax {
		s = string([]rune(s)[:excerptMax])
	}
	return s
}
