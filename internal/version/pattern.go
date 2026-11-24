package version

import (
	"fmt"
	"strings"
)

// Pattern is a search version pattern (DESIGN section 2): an exact
// version, or leading numeric parts followed only by wildcards (x, X or
// *). Matching is on integer parts, never string prefixes.
type Pattern struct {
	exact bool
	v     V
	fixed int // wildcard patterns: how many leading parts are numeric (0-2)
}

// ParsePattern parses a version pattern. The empty pattern matches every
// version. Ambiguous patterns are errors: 1.2 (1.2.0 or 1.2.x?), 1.x.3,
// x.2.x, v1.2.3, 1.2.3.4.
func ParsePattern(s string) (Pattern, error) {
	if s == "" {
		return Pattern{}, nil
	}
	if strings.HasSuffix(s, snapshotSuffix) {
		v, err := Parse(s)
		if err != nil {
			return Pattern{}, fmt.Errorf("version pattern %q: a SNAPSHOT pattern must be an exact version", s)
		}
		return Pattern{exact: true, v: v}, nil
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		return Pattern{}, fmt.Errorf("version pattern %q: at most three parts", s)
	}
	p := Pattern{}
	var nums [3]int64
	wild := false
	for i, part := range parts {
		if part == "x" || part == "X" || part == "*" {
			wild = true
			continue
		}
		if wild {
			return Pattern{}, fmt.Errorf("version pattern %q: once a part is a wildcard, every part after it must be one too", s)
		}
		n, err := parsePart(part)
		if err != nil {
			return Pattern{}, fmt.Errorf("version pattern %q: %w", s, err)
		}
		nums[i] = n
		p.fixed++
	}
	if !wild {
		if len(parts) != 3 {
			return Pattern{}, fmt.Errorf("version pattern %q is ambiguous; write %s.0 or %s.x", s, s, s)
		}
		return Pattern{exact: true, v: V{Major: nums[0], Minor: nums[1], Patch: nums[2]}}, nil
	}
	p.v = V{Major: nums[0], Minor: nums[1]}
	return p, nil
}

// Exact returns the version an exact pattern names.
func (p Pattern) Exact() (V, bool) { return p.v, p.exact }

// Fixed returns the numeric parts a wildcard pattern fixes: major when
// n >= 1, minor when n >= 2.
func (p Pattern) Fixed() (major, minor int64, n int) { return p.v.Major, p.v.Minor, p.fixed }

// Match reports whether v matches. Wildcard patterns match releases only,
// unless includeSnapshots; an exact pattern means exactly what it says.
func (p Pattern) Match(v V, includeSnapshots bool) bool {
	if p.exact {
		return v == p.v
	}
	if v.Snapshot && !includeSnapshots {
		return false
	}
	return (p.fixed < 1 || v.Major == p.v.Major) && (p.fixed < 2 || v.Minor == p.v.Minor)
}
