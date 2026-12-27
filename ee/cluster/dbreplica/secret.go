//go:build ee

package dbreplica

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
)

// Password is User's password for one database. Every node computes it from
// the instance secret, so nothing has to be sent or kept. It has the 32
// characters MySQL allows for a replication password; the fixed beginning
// brings an upper and a lower case letter, a digit and a special character,
// which MySQL's password policies ask for. None of its characters needs
// quoting.
func Password(secret []byte, site, folder string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("sitebin/database-replica\x00" + site + "\x00" + folder))
	return "Sb1-" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))[:28]
}
