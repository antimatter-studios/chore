package chorefile

import "testing"

func TestCheckGroupName(t *testing.T) {
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{"agents", true},
		{"antimatter-vps", true},
		{"", false},
		{"a:b", false},
		{"a b", false},
		{"a\tb", false},
		{"a.b", false},
	} {
		if err := CheckGroupName(tc.name); (err == nil) != tc.ok {
			t.Errorf("CheckGroupName(%q) = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}
