package plan

import (
	"encoding/json"
	"testing"
)

func TestPlan_JSONHasEmptyLists(t *testing.T) {
	data, err := json.Marshal(&Plan{})
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if got != `{"actions":[],"drift":[],"blocked":[]}` {
		t.Errorf("empty plan JSON = %s", got)
	}
}
