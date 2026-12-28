// Package retirement takes agents' copies away without losing work: retiring
// agents, removing the copies nothing would be lost with, and removing or
// forgetting whole workspaces. Unique work is archived and verified before a
// copy goes, unless it is to be discarded, and each copy leaves a tombstone.
package retirement
