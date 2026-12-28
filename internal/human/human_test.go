package human

import (
	"testing"
	"time"
)

func TestAgo(t *testing.T) {
	for d, want := range map[time.Duration]string{12 * time.Second: "12s ago", 4 * time.Minute: "4m ago", 3 * time.Hour: "3h ago", 72 * time.Hour: "3d ago"} {
		got := Ago(d)
		if got != want {
			t.Errorf("Ago(%s) = %s", d, got)
		}
	}
}

// Text shown has its credentials hidden and the home directory shortened,
// but not a folder that only starts like it.
func TestTildify(t *testing.T) {
	tests := []struct {
		name, text, home, want string
	}{
		{"a path under home", "/home/me/src/api", "/home/me", "~/src/api"},
		{"home given with a slash", "/home/me/src/api", "/home/me/", "~/src/api"},
		{"another's home", "/home/meredith/api", "/home/me", "/home/meredith/api"},
		{"paths within a message", "moving /home/me/a to /home/me/b", "/home/me", "moving ~/a to ~/b"},
		{"no home", "/home/me/src/api", "", "/home/me/src/api"},
		{"a credential in a URL", "https://me:s3cret@github.com/acme/api.git", "/home/me", "https://***@github.com/acme/api.git"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Tildify(tt.text, tt.home)
			if got != tt.want {
				t.Errorf("Tildify(%q, %q) = %q, want %q", tt.text, tt.home, got, tt.want)
			}
		})
	}
}
