package gitops

import "testing"

func TestScanConcurrency(t *testing.T) {
	tests := []struct {
		name       string
		configured int
		cpus       int
		want       int
	}{
		{name: "a third of the CPUs when more is configured", configured: 8, cpus: 12, want: 4},
		{name: "a third rounds down", configured: 8, cpus: 10, want: 3},
		{name: "what is configured when that is less", configured: 2, cpus: 12, want: 2},
		{name: "two on few CPUs", configured: 8, cpus: 2, want: 2},
		{name: "one when one is configured", configured: 1, cpus: 12, want: 1},
		{name: "one when nothing is configured", configured: 0, cpus: 12, want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := scanConcurrency(tt.configured, tt.cpus)
			if got != tt.want {
				t.Errorf("got %d, want %d", got, tt.want)
			}
		})
	}
}
