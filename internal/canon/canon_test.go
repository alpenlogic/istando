package canon

import (
	"encoding/json"
	"math"
	"testing"
)

func TestJSON(t *testing.T) {
	tests := []struct {
		in   any
		want string
	}{
		{map[string]any{"b": 1, "a": []any{"x<y", true, nil}}, `{"a":["x<y",true,null],"b":1}`},
		{map[string]any{"n": 1.5, "i": 10, "u": "é"}, `{"i":10,"n":1.5,"u":"é"}`},
		{map[string]any{}, `{}`},
	}
	for _, tt := range tests {
		got, err := JSON(tt.in)
		if err != nil || string(got) != tt.want {
			t.Errorf("JSON(%v) = %s, %v; want %s", tt.in, got, err, tt.want)
		}
	}
	for _, bad := range []any{
		map[string]any{"x": math.NaN()},
		map[string]any{"x": []any{math.Inf(1)}},
		map[string]any{"x": struct{}{}},
	} {
		if _, err := JSON(bad); err == nil {
			t.Errorf("JSON(%v) accepted", bad)
		}
	}
}

func TestMACInput(t *testing.T) {
	got, err := MACInput(map[string]any{"scope": "either"}, "", []byte("body"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "{\"metadata\":{\"scope\":\"either\"},\"summary\":null}\x00body"; string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	a, _ := MACInput(nil, "s", nil)
	b, _ := MACInput(map[string]any{}, "s", []byte{})
	if string(a) != string(b) {
		t.Fatalf("nil and empty metadata differ: %q vs %q", a, b)
	}
}

func TestJSONNumber(t *testing.T) {
	b, err := JSON(map[string]any{"n": json.Number("12345678901234567890"), "f": json.Number("1.50")})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"f":1.50,"n":12345678901234567890}` {
		t.Fatalf("got %s", b)
	}
	if _, err := JSON(json.Number("0x1")); err == nil {
		t.Fatal("bad number accepted")
	}
}
