package state

import (
	"strings"
	"time"
)

// RequestState is where a pull or merge request stands.
type RequestState string

const (
	RequestOpen   RequestState = "open"
	RequestMerged RequestState = "merged"
	RequestClosed RequestState = "closed" // without being merged
)

// Checks sums up what CI says of a request's commit.
type Checks string

const (
	ChecksNone    Checks = ""
	ChecksRunning Checks = "running"
	ChecksPassed  Checks = "passed"
	ChecksFailed  Checks = "failed"
)

// Review sums up a request's reviews, "" when it has none and needs none.
type Review string

const (
	ReviewApproved Review = "approved"
	ReviewChanges  Review = "changes_requested"
	ReviewRequired Review = "review_required"
)

// Text is the review in words.
func (r Review) Text() string {
	text := strings.ReplaceAll(string(r), "_", " ")
	return text
}

// RequestStatus is a request as its forge had it when it was last read.
type RequestStatus struct {
	State RequestState `yaml:"state" json:"state"`
	Draft bool         `yaml:"draft,omitempty" json:"draft,omitempty"`
	// Conflict is set when it conflicts with the branch it is to be merged
	// into.
	Conflict bool   `yaml:"conflict,omitempty" json:"conflict,omitempty"`
	Checks   Checks `yaml:"checks,omitempty" json:"checks,omitempty"`
	Review   Review `yaml:"review,omitempty" json:"review,omitempty"`
	// Queued is set when the forge is to merge it once what holds it is done.
	Queued bool      `yaml:"queued,omitempty" json:"queued,omitempty"`
	Read   time.Time `yaml:"read" json:"read"`
}

// Text is the status in words: "open, checks failed, approved".
func (r RequestStatus) Text() string {
	if r.State != RequestOpen {
		return string(r.State)
	}
	parts := []string{string(r.State)}
	if r.Draft {
		parts = append(parts, "draft")
	}
	if r.Queued {
		parts = append(parts, "to be merged by its forge")
	}
	if r.Conflict {
		parts = append(parts, "conflicts")
	}
	if r.Checks != ChecksNone {
		parts = append(parts, "checks "+string(r.Checks))
	}
	if r.Review != "" {
		parts = append(parts, r.Review.Text())
	}
	text := strings.Join(parts, ", ")
	return text
}

// RequestText is a request for people: its URL and, when it has been read,
// where it stands.
func RequestText(url string, status *RequestStatus) string {
	if url == "" || status == nil {
		return url
	}
	text := url + " (" + status.Text() + ")"
	return text
}
