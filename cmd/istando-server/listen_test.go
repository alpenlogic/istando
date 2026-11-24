package main

import (
	"strings"
	"testing"
)

func TestPlanListeners(t *testing.T) {
	for _, c := range []struct {
		addrs   []string
		cert    bool
		want    string // "" ok, else part of the error
		wantTLS []bool
	}{
		{nil, false, "", []bool{false}},
		{[]string{"127.0.0.1:8740", "[::1]:8740"}, false, "", []bool{false, false}},
		{[]string{"127.0.0.1:8740", "100.64.1.2:8740"}, true, "", []bool{false, true}},
		{[]string{"100.64.1.2:8740"}, false, "TLS only", nil},
		{[]string{"0.0.0.0:8740"}, true, "all interfaces", nil},
		{[]string{"[::]:8740"}, true, "all interfaces", nil},
		{[]string{":8740"}, true, "all interfaces", nil},
		{[]string{"localhost:8740"}, true, "no hostnames", nil},
		{[]string{"127.0.0.1:0"}, true, "not a usable", nil},
		{[]string{"127.0.0.1:8740", "127.0.0.1:8740"}, true, "twice", nil},
	} {
		got, err := planListeners(c.addrs, c.cert)
		if c.want != "" {
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%v: got %v, want error with %q", c.addrs, err, c.want)
			}
			continue
		}
		if err != nil || len(got) != len(c.wantTLS) {
			t.Errorf("%v: %v %v", c.addrs, err, got)
			continue
		}
		for i, l := range got {
			if l.tls != c.wantTLS[i] {
				t.Errorf("%v: listener %s tls=%v", c.addrs, l.addr, l.tls)
			}
		}
	}
}
