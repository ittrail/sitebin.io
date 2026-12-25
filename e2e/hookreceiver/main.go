// Command hookreceiver is the endpoint of the form webhook E2E
// (e2e/forms.ps1): an HTTPS server with a certificate of its own CA, which
// records what it is sent and answers as it is told.
//
//	hookreceiver -hosts hooks.example.com,inner.example.com -ca /ca/ca.pem
//
// Port 443 records every request. Port 8080, plain HTTP, is the test's side:
// GET /requests lists what arrived, POST /answer?code=500 sets the status of
// every answer from then on (3xx redirects to /elsewhere, 0 never answers).
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"flag"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type request struct {
	Host    string            `json:"host"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

type receiver struct {
	mu   sync.Mutex
	got  []request
	code int
}

func (rc *receiver) hook(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	h := map[string]string{}
	for k, v := range r.Header {
		h[strings.ToLower(k)] = strings.Join(v, ", ")
	}
	rc.mu.Lock()
	rc.got = append(rc.got, request{Host: r.Host, Path: r.URL.RequestURI(), Headers: h, Body: string(body)})
	code := rc.code
	rc.mu.Unlock()
	switch {
	case code == 0:
		<-r.Context().Done()
	case code >= 300 && code <= 399:
		http.Redirect(w, r, "/elsewhere", code)
	default:
		w.WriteHeader(code)
	}
}

func (rc *receiver) requests(w http.ResponseWriter, _ *http.Request) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"requests": append([]request{}, rc.got...)})
}

func (rc *receiver) answer(w http.ResponseWriter, r *http.Request) {
	code, err := strconv.Atoi(r.URL.Query().Get("code"))
	if err != nil || code != 0 && (code < 200 || code > 599) {
		http.Error(w, "code must be 0 or 200-599", http.StatusBadRequest)
		return
	}
	rc.mu.Lock()
	rc.code = code
	rc.mu.Unlock()
}

// certificate makes a CA, writes its certificate to caFile, and returns a
// server certificate it signed for hosts.
func certificate(hosts []string, caFile string) (tls.Certificate, error) {
	var none tls.Certificate
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return none, err
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "webhook E2E CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return none, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return none, err
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: hosts[0]}, DNSNames: hosts,
		NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		return none, err
	}
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o644); err != nil {
		return none, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

func main() {
	hosts := flag.String("hosts", "", "comma-separated names for the certificate")
	caFile := flag.String("ca", "", "where to write the CA's certificate")
	flag.Parse()
	if *hosts == "" || *caFile == "" {
		log.Fatal("usage: hookreceiver -hosts name[,name] -ca file")
	}
	cert, err := certificate(strings.Split(*hosts, ","), *caFile)
	if err != nil {
		log.Fatal(err)
	}
	rc := &receiver{code: http.StatusNoContent}
	control := http.NewServeMux()
	control.HandleFunc("GET /requests", rc.requests)
	control.HandleFunc("POST /answer", rc.answer)
	go func() { log.Fatal(http.ListenAndServe(":8080", control)) }()
	srv := &http.Server{Addr: ":443", Handler: http.HandlerFunc(rc.hook), TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}}
	log.Fatal(srv.ListenAndServeTLS("", ""))
}
