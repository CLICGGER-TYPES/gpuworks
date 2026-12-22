// Package inferencecatalog is the flat inference template catalog (ADR 0009):
// the types of a model and its executable specs, how a document or a package
// of them is read, validated, projected onto store rows and written back, and
// the use cases of the installed template library.
//
// Library holds those use cases. Everything that changes the library runs in
// Library.Update, one at a time under the server's one catalog lock: publish
// at most one immutable package, change the database, remove the new package
// when that failed and nothing references it, and prune the packages nothing
// references any more. Deleting a template or a spec (DeleteTemplate,
// DeleteSpec) and reading a consistent Snapshot to export are complete here;
// the imports, the clone and the official catalog still run their own steps in
// the API handlers, through Update and the parts it needs: the component
// models a document does not carry, a template's files, the choice of specs a
// portable catalog can hold.
//
// The packages themselves are reached through PackageStore, which the packages
// subpackage implements. This package imports neither net/http nor the
// handlers: a refusal is an error with a Kind.
package inferencecatalog
