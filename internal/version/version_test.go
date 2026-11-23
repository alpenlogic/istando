package version

import (
	"slices"
	"testing"
)

func TestParse(t *testing.T) {
	tests := []struct {
		in   string
		want V
		ok   bool
	}{
		{"0.0.0", V{0, 0, 0, false}, true},
		{"1.2.3", V{1, 2, 3, false}, true},
		{"1.2.3-SNAPSHOT", V{1, 2, 3, true}, true},
		{"10.20.30", V{10, 20, 30, false}, true},
		{"1.02.0", V{}, false},
		{"01.2.3", V{}, false},
		{"1.2", V{}, false},
		{"1.2.3.4", V{}, false},
		{"v1.2.3", V{}, false},
		{"1.2.3-snapshot", V{}, false},
		{"1.2.3-rc1", V{}, false},
		{"1.2.3+build", V{}, false},
		{"1.2.-3", V{}, false},
		{"1..3", V{}, false},
		{"", V{}, false},
		{"1.2.3-SNAPSHOT-SNAPSHOT", V{}, false},
		{"99999999999999999999.0.0", V{}, false},
	}
	for _, tt := range tests {
		got, err := Parse(tt.in)
		if (err == nil) != tt.ok {
			t.Errorf("Parse(%q) error = %v, want ok=%v", tt.in, err, tt.ok)
			continue
		}
		if tt.ok && got != tt.want {
			t.Errorf("Parse(%q) = %+v, want %+v", tt.in, got, tt.want)
		}
		if tt.ok && got.String() != tt.in {
			t.Errorf("Parse(%q).String() = %q", tt.in, got.String())
		}
	}
}

func TestOrdering(t *testing.T) {
	// Ascending, from DESIGN section 1.
	want := []string{
		"0.9.0",
		"1.2.3-SNAPSHOT",
		"1.2.3",
		"1.2.4-SNAPSHOT",
		"1.2.9",
		"1.2.10",
		"1.9.0",
		"1.10.0",
		"2.0.0-SNAPSHOT",
		"2.0.0",
		"10.0.0",
	}
	var vs []V
	for i := len(want) - 1; i >= 0; i-- {
		v, err := Parse(want[i])
		if err != nil {
			t.Fatal(err)
		}
		vs = append(vs, v)
	}
	slices.SortFunc(vs, Compare)
	for i, v := range vs {
		if v.String() != want[i] {
			t.Fatalf("sorted[%d] = %s, want %s", i, v, want[i])
		}
	}
	for i := range vs {
		for j := range vs {
			got := Compare(vs[i], vs[j])
			exp := 0
			if i < j {
				exp = -1
			} else if i > j {
				exp = 1
			}
			if got != exp {
				t.Errorf("Compare(%s, %s) = %d, want %d", vs[i], vs[j], got, exp)
			}
		}
	}
}
