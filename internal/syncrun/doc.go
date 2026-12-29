// Package syncrun runs a sync from end to end: it finds and lines up the
// tracked repos, backs up and fetches every copy, then prunes archives,
// retires idle replicas and refreshes requests and mirrors. Each step is
// another use case's; their order, what one's failure means for the next, and
// what the whole run came to are this one's.
package syncrun
