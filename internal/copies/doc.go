// Package copies is what gitstead does to one working copy at a time, a
// tracked repo's clone or a workspace copy: backing it up, fetching and
// fast-forwarding it, taking it offsite, maintaining it and recording how
// that went; listing and restoring backups; and committing, pulling, pushing
// and running commands across a workspace's copies.
package copies
