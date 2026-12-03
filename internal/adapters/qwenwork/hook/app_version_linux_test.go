package hook

import "testing"

func TestDebAppVersion(t *testing.T) {
	for _, tc := range []struct{ output, want string }{
		{"installed\t2.3.4\n", "2.3.4"},
		{"installed\t2.3.4-1\n", "2.3.4-1"},
		{"config-files\t2.3.4\n", ""},
		{"unpacked\t2.3.4\n", ""},
		{"installed\t\n", ""},
		{"installed\t2.3.4\ninstalled\t2.3.5\n", ""},
		{"", ""},
	} {
		if got := debAppVersion(tc.output); got != tc.want {
			t.Errorf("debAppVersion(%q) = %q, want %q", tc.output, got, tc.want)
		}
	}
}
