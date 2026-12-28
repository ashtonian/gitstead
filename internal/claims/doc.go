// Package claims gives a run, or a running agent's subagent, a replica of its
// own: one that is free, one made for it, or one whose last agent has been
// away long enough, its work archived first. It ends those claims again and
// retires the replicas made for them once nobody needs them.
package claims
