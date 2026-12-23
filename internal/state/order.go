package state

import (
	"cmp"
	"slices"
	"strings"
)

// CompareAgents orders agents' names the way they read: a run of digits by
// its value, so agent-9 comes before agent-10. Names that differ only in
// leading zeros fall back to the order of their text.
func CompareAgents(a, b string) int {
	order := compareNatural(a, b)
	if order != 0 {
		return order
	}
	order = strings.Compare(a, b)
	return order
}

func compareNatural(a, b string) int {
	for a != "" && b != "" {
		aDigits := leadingDigits(a)
		bDigits := leadingDigits(b)
		if aDigits == 0 || bDigits == 0 {
			if a[0] != b[0] {
				order := cmp.Compare(a[0], b[0])
				return order
			}
			a = a[1:]
			b = b[1:]
			continue
		}
		// Without leading zeros, the longer number is the larger, and
		// numbers of one length compare as text.
		aNumber := strings.TrimLeft(a[:aDigits], "0")
		bNumber := strings.TrimLeft(b[:bDigits], "0")
		if len(aNumber) != len(bNumber) {
			order := cmp.Compare(len(aNumber), len(bNumber))
			return order
		}
		if aNumber != bNumber {
			order := strings.Compare(aNumber, bNumber)
			return order
		}
		a = a[aDigits:]
		b = b[bDigits:]
	}
	order := cmp.Compare(len(a), len(b))
	return order
}

// leadingDigits is how many ASCII digits s starts with.
func leadingDigits(s string) int {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	return n
}

// SortReplicas puts the workspace's replicas in their agents' name order
// (CompareAgents), the order every listing and every claim goes through
// them in. It moves replicas, so pointers to them taken before don't hold.
func (ws *WorkspaceState) SortReplicas() {
	byAgent := func(a, b ReplicaState) int {
		order := CompareAgents(a.Agent, b.Agent)
		return order
	}
	slices.SortStableFunc(ws.Replicas, byAgent)
}
