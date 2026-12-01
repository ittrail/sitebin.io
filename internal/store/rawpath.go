package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"unicode/utf8"
)

// Names cross JSON losslessly. A file name is bytes: a legacy zip, an FTP client without
// UTF8 or a container may give a site one that is not valid UTF-8, and
// encoding/json turns every invalid byte into U+FFFD. A follower would then
// ask for, write and delete another name than the writer's, and a staged
// plan resumed after a crash would name other paths than it was made with.
//
// So every path a manifest, a plan or a delta request carries is a RawPath:
// a JSON string when it is valid UTF-8, exactly the document it always was,
// and otherwise {"b":"<standard base64 of its exact bytes>"}.

// RawPath is a path whose JSON form keeps its exact bytes.
type RawPath string

// rawPathBytes is the form of a RawPath that is not valid UTF-8.
type rawPathBytes struct {
	B []byte `json:"b"`
}

// MarshalJSON writes p as a JSON string when it is valid UTF-8, without
// HTML escaping (the writer's answers use none), else as {"b": base64}.
func (p RawPath) MarshalJSON() ([]byte, error) {
	if utf8.ValidString(string(p)) {
		return marshalNoEscape(string(p))
	}
	return json.Marshal(rawPathBytes{B: []byte(p)})
}

var errRawPath = errors.New("store: a path is a JSON string or {\"b\": base64}")

// UnmarshalJSON reads either form. Anything else is an error: a path is
// never null, a number or a list.
func (p *RawPath) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	switch {
	case len(b) >= 2 && b[0] == '"' && bytes.IndexByte(b, '\\') < 0 && utf8.Valid(b[1:len(b)-1]):
		// The common case, a manifest's every name: the decoder checked the
		// literal already, and without an escape its bytes are the string.
		*p = RawPath(b[1 : len(b)-1])
		return nil
	case len(b) > 0 && b[0] == '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*p = RawPath(s)
		return nil
	case len(b) > 0 && b[0] == '{':
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		var r rawPathBytes
		if err := dec.Decode(&r); err != nil {
			return err
		}
		if r.B == nil {
			return errRawPath
		}
		*p = RawPath(r.B)
		return nil
	}
	return errRawPath
}

// marshalNoEscape is json.Marshal without HTML escaping.
func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

// entryJSON is an Entry as JSON carries it: the fields and tags of Entry,
// with its two names as RawPaths.
type entryJSON struct {
	Path   RawPath   `json:"p"`
	Type   EntryType `json:"t"`
	Size   int64     `json:"s,omitempty"`
	Mtime  int64     `json:"m,omitempty"`
	Mode   uint32    `json:"o"`
	Target RawPath   `json:"l,omitempty"`
	Site   string    `json:"i,omitempty"`
}

// MarshalJSON writes e with its path and link target as RawPaths: an entry
// whose names are valid UTF-8 is the document it always was.
func (e Entry) MarshalJSON() ([]byte, error) {
	return marshalNoEscape(entryJSON{Path: RawPath(e.Path), Type: e.Type, Size: e.Size, Mtime: e.Mtime,
		Mode: e.Mode, Target: RawPath(e.Target), Site: e.Site})
}

// UnmarshalJSON reads what MarshalJSON writes.
func (e *Entry) UnmarshalJSON(b []byte) error {
	var j entryJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	*e = Entry{Path: string(j.Path), Type: j.Type, Size: j.Size, Mtime: j.Mtime, Mode: j.Mode,
		Target: string(j.Target), Site: j.Site}
	return nil
}

// planJSON is a Plan as plan.json holds it: Delete as RawPaths (Entries and
// Trust are Entries, which keep their names themselves).
type planJSON struct {
	planFields
	Delete []RawPath `json:"delete"`
}

// planFields is Plan without its methods; its own Delete is shadowed by
// planJSON's.
type planFields Plan

// MarshalJSON writes p with every deletion's exact bytes.
func (p Plan) MarshalJSON() ([]byte, error) {
	j := planJSON{planFields: planFields(p)}
	if p.Delete != nil {
		j.Delete = make([]RawPath, len(p.Delete))
		for i, d := range p.Delete {
			j.Delete[i] = RawPath(d)
		}
	}
	return marshalNoEscape(j)
}

// UnmarshalJSON reads what MarshalJSON writes.
func (p *Plan) UnmarshalJSON(b []byte) error {
	var j planJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	*p = Plan(j.planFields)
	p.Delete = nil
	if j.Delete != nil {
		p.Delete = make([]string, len(j.Delete))
		for i, d := range j.Delete {
			p.Delete[i] = string(d)
		}
	}
	return nil
}
