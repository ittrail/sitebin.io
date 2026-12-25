// Package abtest is the arithmetic of a test between two versions of a
// site: which version a visitor gets, and what the counted visitors say
// about the difference. It reads no site, no request and no clock.
package abtest

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"regexp"
)

// The keys of the two versions: A is the site the address belongs to, B the
// one tested against it.
const (
	KeyA = "a"
	KeyB = "b"
)

const (
	idChars = "abcdefghijklmnopqrstuvwxyz0123456789"
	idLen   = 6
)

// NewID returns a random test id: 6 characters of a-z and 0-9. It is no
// secret; it keeps the records of two tests apart and deals the visitors
// anew for each test.
func NewID() string {
	id := make([]byte, 0, idLen)
	var b [16]byte
	for {
		rand.Read(b[:]) // never fails: it ends the program instead
		for _, c := range b {
			if int(c) >= 256/len(idChars)*len(idChars) {
				continue // the rest of a byte's range would favour some characters
			}
			if id = append(id, idChars[int(c)%len(idChars)]); len(id) == idLen {
				return string(id)
			}
		}
	}
}

// Bucket is a visitor's place in a test, 0 to 99. It follows from the test
// and the visitor's network alone, so every request of a visitor and every
// node of a cluster gets the same one with nothing stored anywhere. Another
// value for the same input would move visitors to the other version in the
// middle of a test: never change it.
func Bucket(testID, network string) int {
	h := sha256.Sum256([]byte(testID + "\n" + network))
	return int(binary.BigEndian.Uint64(h[:8]) % 100)
}

// Pick is the version a visitor gets: B for share percent of the networks,
// A for the rest.
func Pick(testID, network string, share int) string {
	if Bucket(testID, network) < share {
		return KeyB
	}
	return KeyA
}

// Stamp names a version of a test on an analytics record, "k3x9ab:b".
func Stamp(testID, key string) string { return testID + ":" + key }

var stampRe = regexp.MustCompile(`^[a-z0-9]{6}:[a-z]$`)

// ValidStamp reports whether s has the shape Stamp gives a valid test id
// and version key.
func ValidStamp(s string) bool { return stampRe.MatchString(s) }
