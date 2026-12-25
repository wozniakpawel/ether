package newznab

import "testing"

// A plugin can use another service on the indexer's machine, never the indexer.
func TestServesAt(t *testing.T) {
	for _, tc := range []struct {
		indexer, host, port string
		want                bool
	}{
		// The owner's machine: the port decides.
		{"http://192.168.1.5:9696", "192.168.1.5", "9696", true},
		{"http://192.168.1.5:9696", "::ffff:192.168.1.5", "9696", true},
		{"http://192.168.1.5:9696", "192.168.1.5", "", true},
		{"http://192.168.1.5:9696", "192.168.1.5", "7000", false},
		{"http://192.168.1.5:9696", "192.168.1.5", "80", false},
		{"http://192.168.1.5:9696", "192.168.1.6", "9696", false},
		{"http://192.168.1.5:9696", "192.168.1.5", "09696", true},
		{"http://192.168.1.5:09696", "192.168.1.5", "0009696", true},
		{"http://192.168.1.5", "192.168.1.5", "http", true},
		{"http://192.168.1.5", "192.168.1.5", "https", true},
		{"http://192.168.1.5:9696", "192.168.1.5", "http", false},
		{"http://192.168.1.5:9696", "192.168.1.5", "99999", true},
		{"http://192.168.1.5:9696", "192.168.1.5", "no such port", true},
		{"http://prowlarr", "prowlarr", "80", true},
		{"http://prowlarr", "Prowlarr.", "443", true},
		{"http://prowlarr", "prowlarr", "7000", false},
		{"http://localhost:9696", "localhost", "7000", false},
		{"http://localhost:9696", "127.0.0.1", "9696", true},
		{"http://127.0.0.1:9696", "LOCALHOST", "9696", true},
		{"http://127.0.0.1:9696", "::1", "9696", true},
		{"http://127.0.0.1:9696", "0.0.0.0", "9696", true},
		{"http://127.0.0.1:9696", "127.1", "9696", true},
		{"http://127.0.0.1:9696", "2130706433", "9696", true},
		{"http://127.0.0.1:9696", "0x7f000001", "9696", true},
		{"http://127.0.0.1:9696", "::1", "7000", false},
		{"http://192.168.1.5:9696", "0xc0.0xa8.1.5", "9696", true},
		{"http://192.168.1.5:9696", "0300.0250.01.05", "9696", true},
		// A name can begin with a digit, the indexer's too.
		{"http://192.168.1.5:9696", "4kserver", "7000", false},
		{"http://192.168.1.5:9696", "3f2a91bc44de", "9696", false},
		{"http://prowlarr:9696", "nas.2ndfloor", "9696", false},
		{"http://4kserver:9696", "4kserver", "9696", true},
		{"http://4kserver:9696", "4kserver", "7000", false},
		{"http://4kserver:9696", "addon.example.com", "443", false},
		{"http://127.1:9696", "addon.example.com", "443", false},
		{"http://127.1:9696", "127.1", "9696", true},
		{"http://4kprowlarr:9696", "api.themoviedb.org", "443", false},
		{"http://prowlarr:9696", "10gnas", "7000", false},
		// A public indexer is refused as a whole.
		{"https://api.indexer.com", "api.indexer.com", "443", true},
		{"https://api.indexer.com", "api.indexer.com", "80", true},
		{"https://api.indexer.com", "API.indexer.com.", "8443", true},
		{"https://api.indexer.com", "other.indexer.com", "443", false},
		{"https://8.8.8.8", "8.8.8.8", "8080", true},
		// A public name with a port of its own is often the owner's machine.
		{"https://home.owner.com:9696", "home.owner.com", "9696", true},
		{"https://home.owner.com:9696", "home.owner.com", "443", true},
		{"https://home.owner.com:9696", "home.owner.com", "7000", false},
		{"", "", "80", false},
	} {
		if got := ServesAt(tc.indexer, tc.host, tc.port); got != tc.want {
			t.Errorf("ServesAt(%q, %q, %q) = %v", tc.indexer, tc.host, tc.port, got)
		}
	}
}
