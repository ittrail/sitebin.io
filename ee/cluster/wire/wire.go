//go:build ee

package wire

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Protocol is the cluster wire protocol version; every response carries it in
// ProtocolHeader.
const Protocol = 1

// ProtocolHeader names the protocol version header.
const ProtocolHeader = "Sitebin-Cluster-Protocol"

// maxErrorBody bounds how much of an error answer DecodePeerError reads.
const maxErrorBody = 16 << 10

// maxErrorText bounds each text of a refusal.
const maxErrorText = 1 << 10

// PeerError is a refusal another node answered.
type PeerError struct {
	Status        int
	Code, Message string
}

func (e *PeerError) Error() string { return e.Code + ": " + e.Message }

// CleanText cuts s, which a peer wrote, to max bytes on a character boundary
// and replaces every character that does not print, and every invalid byte,
// with '?': such a text ends up on an operator's terminal.
func CleanText(s string, max int) string {
	var b strings.Builder
	for _, r := range s {
		if !unicode.IsPrint(r) || r == utf8.RuneError {
			r = '?'
		}
		if b.Len()+utf8.RuneLen(r) > max {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

// WriteError answers {"error":"CODE","message":"..."}, never cached.
func WriteError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": code, "message": msg})
}

// DecodePeerError turns an error response into a *PeerError and closes its
// body. A body that is not the cluster's error shape still yields an error
// carrying the status, as HTTP_<status>. Both texts are cleaned (CleanText).
func DecodePeerError(resp *http.Response) error {
	defer resp.Body.Close()
	var body struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if json.Unmarshal(b, &body) != nil || body.Error == "" {
		body.Error = fmt.Sprintf("HTTP_%d", resp.StatusCode)
		body.Message = http.StatusText(resp.StatusCode)
	}
	return &PeerError{Status: resp.StatusCode, Code: CleanText(body.Error, maxErrorText), Message: CleanText(body.Message, maxErrorText)}
}
