// Package archives keeps what is saved before a clone or a workspace copy is
// taken away: the catalog of archives, restoring and deleting them, pruning
// those past their retention, and taking a tracked repo's clone away with its
// unique work archived first.
package archives
