//go:build ee

package cluster

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A removed node keeps the instance secret, and whoever holds it can sign in
// as anybody. So removing a node also replaces the secret: AskNewSecret leaves
// NewSecretFile, the running writer sees it and ends, its next start makes the
// new secret before the core reads one, and the followers end and start again
// as they do for every new secret (secretChanged). Only a start replaces it, so
// no process ever runs with another secret than the one on disk.

// errNewSecret is why the writer ends when a new secret was asked for.
var errNewSecret = errors.New("a new instance secret was asked for; this node ends to start again with one")

// AskNewSecret asks the writer in dataDir to start again with a new instance
// secret. It asks for nothing, and names them, while there is no contact with
// other members, or when that cannot be told: a writer's start waits for the
// members it cannot reach, so the restart could take the cluster offline until
// the operator steps in.
func AskNewSecret(dataDir string) (unreached []string, err error) {
	if u, err := unreachedMembers(dataDir); err != nil || len(u) > 0 {
		return u, err
	}
	return nil, withNodeLock(dataDir, func() error { return writeMarker(dataDir, NewSecretFile, nil) })
}

// renewSecret replaces the instance secret when a new one was asked for, before
// the core reads it. The marker goes last: after a crash in between, the next
// start makes another one, which nobody has seen either. It reports whether the
// writer may go on to watch for the marker: not when one is still there, or
// the node would end again and again.
func (n *Node) renewSecret() (watch bool) {
	ok, err := readMarker(n.dir, NewSecretFile, nil)
	if err == nil && !ok {
		return true
	}
	if err == nil {
		b := make([]byte, 32)
		rand.Read(b) // never fails
		if err = writeDurable(abs(n.dir, SecretFile), b); err == nil {
			err = withNodeLock(n.dir, func() error {
				_, err := takeMarker(n.dir, NewSecretFile)
				return err
			})
		}
	}
	if err != nil {
		n.o.Logger.Error("cluster: the instance secret could not be replaced after a node was removed; "+secretByHand, "error", err)
		return false
	}
	n.o.Logger.Warn("cluster: this node has a new instance secret, because a node was removed; the other nodes start again with it, and everybody signs in again")
	return true
}

// dropNewSecret removes the marker on a node that is no longer the writer: the
// secret is the new writer's to replace.
func (n *Node) dropNewSecret() {
	var ok bool
	err := withNodeLock(n.dir, func() error {
		var err error
		ok, err = takeMarker(n.dir, NewSecretFile)
		return err
	})
	if ok || err != nil {
		n.o.Logger.Error("cluster: a node was removed here, but another node became the writer before the instance secret was replaced; on the writer: "+secretByHand, "error", err)
	}
}

// watchNewSecret ends the running writer once a new secret is asked for, by the
// console or by the CLI beside it. A switchover comes first.
func (n *Node) watchNewSecret(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !n.Writer() {
			continue
		}
		if ok, err := readMarker(n.dir, NewSecretFile, nil); err == nil && ok {
			n.o.Logger.Warn("cluster: a node was removed; this node ends to start again with a new instance secret")
			n.end(errNewSecret)
			return
		}
	}
}

// secretByHand is how an operator replaces the instance secret.
const secretByHand = "stop Sitebin on the writer, delete the file " + SecretFile + " in its data folder and start it again"

// removedKeeps says what the folder of a removed node still holds.
func removedKeeps(name string) string {
	return name + "'s folder still holds a copy of this cluster's data, its instance secret and its CA key.\n"
}

// SecretNotReplaced says why the secret was not replaced after name was
// removed, and what to do unless its folder is erased.
func SecretNotReplaced(name string, unreached []string, err error) string {
	why := fmt.Sprintf("%s could not be reached or has not confirmed the removal, and a restart of the writer would wait for it", strings.Join(unreached, ", "))
	if err != nil {
		why = err.Error()
	}
	return "The instance secret was NOT replaced: " + why + ". With the old one, whoever has " + name +
		"'s folder can sign in here as any account. Unless that folder is erased or in good hands: " + secretByHand +
		". The other nodes start again with the new one, everybody signs in again, and form webhooks need new signing secrets."
}
