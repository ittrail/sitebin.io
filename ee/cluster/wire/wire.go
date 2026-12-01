//go:build ee

package wire

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// Protocol is the cluster wire protocol version; every response carries it in
// ProtocolHeader.
const Protocol = 1

// ProtocolHeader names the protocol version header.
const ProtocolHeader = "Sitebin-Cluster-Protocol"

// maxErrorBody bounds how much of an error answer DecodePeerError reads.
const maxErrorBody = 16 << 10

// PeerError is a refusal another node answered.
type PeerError struct {
	Status        int
	Code, Message string
}

func (e *PeerError) Error() string { return e.Code + ": " + e.Message }

// WriteError answers {"error":"CODE","message":"..."}, never cached.
func WriteError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": code, "message": msg})
}

// DecodePeerError turns an error response into a *PeerError and closes its
// body. A body that is not the cluster's error shape still yields an error
// carrying the status, as HTTP_<status>.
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
	return &PeerError{Status: resp.StatusCode, Code: body.Error, Message: body.Message}
}
