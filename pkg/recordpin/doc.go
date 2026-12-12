// Package recordpin pins small signed records to IPFS through a pluggable
// provider.
//
// A record's identity is the SHA-256 of its canonical bytes, never a CID:
// providers may wrap the record in their own document before pinning, so the
// same record can carry a different CID on each provider. Pinned.Document
// holds the exact bytes a provider pinned, so they can be re-pinned elsewhere
// under the same CID.
package recordpin
