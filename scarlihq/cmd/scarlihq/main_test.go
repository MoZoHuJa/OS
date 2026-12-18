package main

import "testing"

// v21.0 (audit V4): the binary defaults to loopback; non-loopback is
// an explicit opt-in; hostnames and bad ports are refused loudly.
func TestParseListenAddr(t *testing.T) {
	cases := []struct {
		bind, port string
		wantAddr   string
		wantLoop   bool
		wantErr    bool
	}{
		{"", "8090", "127.0.0.1:8090", true, false},
		{"127.0.0.1", "8090", "127.0.0.1:8090", true, false},
		{"::1", "8090", "[::1]:8090", true, false},
		{"0.0.0.0", "8090", "0.0.0.0:8090", false, false},
		{"100.64.0.5", "8090", "100.64.0.5:8090", false, false},
		{"localhost", "8090", "", false, true},
		{"999.0.0.1", "8090", "", false, true},
		{"127.0.0.1", "0", "", false, true},
		{"127.0.0.1", "65536", "", false, true},
		{"127.0.0.1", "abc", "", false, true},
	}
	for _, c := range cases {
		addr, loop, err := parseListenAddr(c.bind, c.port)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseListenAddr(%q,%q): want error, got %q", c.bind, c.port, addr)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseListenAddr(%q,%q): unexpected error %v", c.bind, c.port, err)
			continue
		}
		if addr != c.wantAddr || loop != c.wantLoop {
			t.Errorf("parseListenAddr(%q,%q) = %q loopback=%v, want %q loopback=%v",
				c.bind, c.port, addr, loop, c.wantAddr, c.wantLoop)
		}
	}
}
