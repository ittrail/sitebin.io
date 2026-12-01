//go:build ee

package repl

import (
	"fmt"

	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Locks runs fn holding the lock that guards a unit's writes, so a manifest
// and the state read with it are one consistent picture.
type Locks interface {
	ReadUnit(u units.Unit, fn func() error) error
}

// NewLocks routes a unit to the store that guards it: core units through
// core (store.ReadUnit, or ext.ClusterHost.ReadUnit), account/<id> through
// account, ownership through owner; every other unit runs fn plainly. A nil
// func runs fn plainly too.
func NewLocks(core func(unit string, fn func() error) (bool, error), account func(id string, fn func() error) error, owner func(fn func() error) error) Locks {
	return locks{core: core, account: account, owner: owner}
}

type locks struct {
	core    func(unit string, fn func() error) (bool, error)
	account func(id string, fn func() error) error
	owner   func(fn func() error) error
}

func (l locks) ReadUnit(u units.Unit, fn func() error) error {
	if _, core := store.CoreUnitRoots(u.Name); core {
		if l.core == nil {
			return fn()
		}
		ok, err := l.core(u.Name, fn)
		if !ok && err == nil {
			// The core store does not know a name units calls core: never
			// read it unlocked as if nothing were wrong.
			return fmt.Errorf("repl: the core store holds no lock for unit %s", u.Name)
		}
		return err
	}
	switch u.Kind {
	case units.Account:
		// Only an account id can have a writer: a folder under accounts/ with
		// another name is never written by the account store, which keeps no
		// lock for it (it refuses such an id).
		if l.account == nil || !ids.ValidID(u.Key) {
			return fn()
		}
		return l.account(u.Key, fn)
	case units.Ownership:
		if l.owner == nil {
			return fn()
		}
		return l.owner(fn)
	}
	return fn()
}

// plainLocks runs every unit unlocked: the bootstrap units before Attach.
type plainLocks struct{}

func (plainLocks) ReadUnit(_ units.Unit, fn func() error) error { return fn() }
