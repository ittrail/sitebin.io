//go:build ee

// Package units is the table of every path in a Sitebin data directory: which
// unit of replicable state a path belongs to, or whether it is a folder the
// units sit in (Structural), a file that is never replicated (NodeLocal), a
// writer's scratch file (Temp), or something no rule names (an error). The
// cluster's journal, applier and digests all read their unit names, roots,
// classes and lanes from here, so a new kind of file under the data directory
// has to be named here before a cluster will carry it.
//
// It imports only internal/ and the standard library.
package units
