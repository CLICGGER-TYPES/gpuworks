// Package inferencecatalog is the flat inference template catalog (ADR 0009):
// the types of a model and its executable specs, how a document or a package
// of them is read, validated, projected onto store rows and written back, and
// the use cases of the installed template library.
//
// Library holds those use cases. Everything that changes the library runs in
// Library.Update, one at a time under the server's one catalog lock: publish
// at most one immutable package, change the database, remove the new package
// when that failed and nothing references it, and prune the packages nothing
// references any more: importing a document or a package (Import), a spec
// chosen from a channel (ImportOnline) and the official catalog
// (ApplyOfficial), copying a template (Clone) and deleting a template or a spec
// (DeleteTemplate, DeleteSpec). What a site has to be asked, a missing weight
// size, is asked before the lock through a function the caller passes in.
// Evaluate finds what an import would without writing or locking, and Snapshot
// reads a consistent template to export.
//
// The packages themselves are reached through PackageStore, which the packages
// subpackage implements. This package imports neither net/http nor the
// handlers: a refusal is an error with a Kind.
package inferencecatalog
