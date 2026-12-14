package githuboauth

import "testing"

func TestCheckBaseURL_RequiresHTTPS(t *testing.T) {
	for _, tc := range []struct {
		url string
		ok  bool
	}{
		{"https://github.com", true},
		{"http://127.0.0.1:8080", true},
		{"http://localhost:8080", true},
		{"http://github.example.com", false},
		{"ftp://github.com", false},
		{"not a url", false},
	} {
		if err := CheckBaseURL(tc.url); (err == nil) != tc.ok {
			t.Errorf("CheckBaseURL(%q) = %v, want ok=%v", tc.url, err, tc.ok)
		}
	}
}
