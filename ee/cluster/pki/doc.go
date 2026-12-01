// Package pki is a cluster's own certificate authority: one CA per cluster,
// node certificates for mutual TLS between nodes, and the fingerprints a join
// token pins.
//
// Real implementation is under the `ee` build tag; doc.go keeps the community
// build compiling an empty package. Licensed under ee/LICENSE.
package pki
