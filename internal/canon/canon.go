// Package canon produces canonical JSON (RFC 8785 style: sorted keys, no
// insignificant whitespace, no HTML escaping) for stored metadata and for
// content MACs.
package canon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
)

// number is the JSON number grammar (RFC 8259).
var number = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

// JSON returns the canonical encoding of v, a tree of maps, slices and
// scalars as produced by the strict parsers.
func JSON(v any) ([]byte, error) {
	if err := check(v, ""); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil { // map keys are sorted by encoding/json
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// check rejects values JSON cannot represent, with the field path.
func check(v any, path string) error {
	switch x := v.(type) {
	case nil, bool, string, int, int64, uint64:
		return nil
	case json.Number:
		// Kept as written (ParseJSON and typed CSV cells produce it).
		if !number.MatchString(string(x)) {
			return fmt.Errorf("canon: %s: %q is not a JSON number", where(path), string(x))
		}
		return nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return fmt.Errorf("canon: %s: NaN and infinity are not allowed", where(path))
		}
		return nil
	case map[string]any:
		for k, e := range x {
			p := k
			if path != "" {
				p = path + "." + k
			}
			if err := check(e, p); err != nil {
				return err
			}
		}
		return nil
	case []any:
		for i, e := range x {
			if err := check(e, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("canon: %s: unsupported value type %T", where(path), v)
	}
}

func where(path string) string {
	if path == "" {
		return "value"
	}
	return path
}

// MACInput is what content_mac covers (DESIGN section 6, entry storage):
// canonical JSON of {metadata, summary}, a 0x00 byte, then the body. The
// separator is unambiguous because canonical JSON never contains a raw NUL.
// Missing metadata (nil or an empty map) is encoded as {}, so an entry has
// one MAC however it arrived; an empty summary is encoded as null.
//
// The MAC binds content, not location: the same metadata, summary and body
// at two coordinates have the same MAC. That is what tombstones need
// (proving which text was purged), and coordinates are stored beside it.
func MACInput(metadata map[string]any, summary string, body []byte) ([]byte, error) {
	if metadata == nil {
		metadata = map[string]any{}
	}
	head := map[string]any{"metadata": metadata, "summary": nil}
	if summary != "" {
		head["summary"] = summary
	}
	h, err := JSON(head)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(h)+1+len(body))
	out = append(append(append(out, h...), 0), body...)
	return out, nil
}
