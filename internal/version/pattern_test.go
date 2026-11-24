package version

import "testing"

// The rows of DESIGN section 2's pattern table, plus the wildcard
// spellings.
func TestPattern(t *testing.T) {
	tests := []struct {
		pattern  string
		match    []string
		noMatch  []string
		snapshot []string // matched only with includeSnapshots
	}{
		{"1.2.3", []string{"1.2.3"}, []string{"1.2.3-SNAPSHOT", "1.2.30", "11.2.3"}, nil},
		{"1.2.3-SNAPSHOT", []string{"1.2.3-SNAPSHOT"}, []string{"1.2.3"}, nil},
		{"1.2.x", []string{"1.2.0", "1.2.3", "1.2.10"}, []string{"1.20.0", "1.3.0", "11.2.0"}, []string{"1.2.4-SNAPSHOT"}},
		{"1.2.*", []string{"1.2.0", "1.2.10"}, []string{"1.20.0"}, nil},
		{"1.x.x", []string{"1.0.0", "1.2.3", "1.10.0"}, []string{"10.0.0", "2.0.0", "0.9.0"}, nil},
		{"1.x", []string{"1.0.0", "1.10.0"}, []string{"10.0.0"}, []string{"1.3.0-SNAPSHOT"}},
		{"1.*", []string{"1.2.3"}, []string{"2.0.0"}, nil},
		{"1.X", []string{"1.2.3"}, []string{"2.0.0"}, nil},
		{"x", []string{"0.0.1", "9.9.9"}, nil, []string{"1.0.0-SNAPSHOT"}},
		{"x.x.x", []string{"0.0.1"}, nil, nil},
		{"*", []string{"0.0.1"}, nil, nil},
		{"", []string{"0.0.1"}, nil, nil},
	}
	for _, tt := range tests {
		p, err := ParsePattern(tt.pattern)
		if err != nil {
			t.Errorf("%q: %v", tt.pattern, err)
			continue
		}
		check := func(vs string, snaps, want bool) {
			v, err := Parse(vs)
			if err != nil {
				t.Fatal(err)
			}
			if got := p.Match(v, snaps); got != want {
				t.Errorf("%q.Match(%s, snapshots=%v) = %v", tt.pattern, vs, snaps, got)
			}
		}
		for _, v := range tt.match {
			check(v, false, true)
		}
		for _, v := range tt.noMatch {
			check(v, true, false)
		}
		for _, v := range tt.snapshot {
			check(v, false, false)
			check(v, true, true)
		}
	}
	for _, bad := range []string{"1.x.3", "x.2.x", "1.2", "v1.2.3", "1.2.3.4", "1", "1.x-SNAPSHOT", "01.x", "1..x", "1.2.y"} {
		if _, err := ParsePattern(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
