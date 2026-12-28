package config

import "testing"

// A provider acts for the repos on its host, whose keys have no port.
func TestProviderFor_Host(t *testing.T) {
	tests := []struct {
		name, typ, url, key string
	}{
		{"a port", "forgejo", "https://git.example.com:3000", "git.example.com/acme/app"},
		{"a port and a path", "gitea", "http://git.example.com:3000/api/v1", "git.example.com/acme/app"},
		{"an API path", "github", "https://ghe.example.com/api/v3", "ghe.example.com/acme/app"},
		{"an API host", "github", "https://api.example.ghe.com", "example.ghe.com/acme/app"},
		{"no scheme", "gitlab", "gitlab.example.com:8443", "gitlab.example.com/acme/app"},
		{"no URL", "github", "", "github.com/acme/app"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Providers: []Provider{{Name: "p", Type: tt.typ, URL: tt.url}}}
			provider, err := cfg.ProviderFor(tt.key, "")
			if err != nil || provider == nil {
				t.Errorf("no provider for %s: %v", tt.key, err)
			}
			other, err := cfg.ProviderFor("elsewhere.example.com/acme/app", "")
			if err != nil || other != nil {
				t.Errorf("a provider for another host: %v, %v", other, err)
			}
		})
	}
}
