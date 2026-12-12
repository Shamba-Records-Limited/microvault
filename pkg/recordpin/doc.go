// Package recordpin pins the hash of a signed record through a pluggable
// provider.
//
// Only a record's SHA-256 and its tag ever leave the platform. The record
// bytes stay with whoever built them; anyone later handed those bytes can hash
// them and check the result against the pinned hash.
package recordpin
