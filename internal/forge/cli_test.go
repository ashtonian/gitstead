package forge

import "testing"

func TestLastURL(t *testing.T) {
	out := "a pull request for branch \"x\" into branch \"main\" already exists:\nhttps://github.com/me/app/pull/7"
	got := lastURL(out)
	if got != "https://github.com/me/app/pull/7" {
		t.Errorf("lastURL = %q", got)
	}
	got = lastURL("nothing here")
	if got != "" {
		t.Errorf("lastURL = %q", got)
	}
}
