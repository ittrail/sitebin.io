// Package fsxtest makes, for tests, what a container can plant in a folder
// it shares with Sitebin: named pipes, sockets, and names that change what
// they lead to while somebody looks (unix only). Opening a pipe nobody else
// has open blocks in the kernel, for ever and beyond any context, so what a
// test does near one runs inside Within, which has a time limit and lets a
// stuck open go.
package fsxtest
