//go:build ee

package dbreplica

// Known reports whether this version has a text for r.
func (r Reason) Known() bool {
	_, ok := reasonTexts[r]
	return ok
}

// advice is what a person does about a reason, where one sentence says it.
var advice = map[Reason]string{
	"writes-hang": "Make room on the writer's disk. Nothing else is needed: the replica goes on by itself.",
}

// Advice is that sentence, "" for most reasons.
func (r Reason) Advice() string { return advice[r] }
