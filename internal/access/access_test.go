package access

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"testing"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func addr(s string) netip.Addr { return netip.MustParseAddr(s) }

func TestAddressesAndRanges(t *testing.T) {
	l, err := Parse([]string{"10.0.0.5", "192.168.10.0/24", "2001:db8::/32"}, nil, nil, quiet)
	if err != nil {
		t.Fatal(err)
	}
	for s, want := range map[string]bool{
		"10.0.0.5": true, "10.0.0.6": false, "192.168.10.200": true, "192.168.11.1": false,
		"2001:db8::1": true, "2001:db9::1": false, "::ffff:10.0.0.5": true, "127.0.0.1": false,
	} {
		if got := l.Allowed(addr(s)); got != want {
			t.Errorf("%s: allowed=%v, want %v", s, got, want)
		}
	}
	if open, _ := Parse(nil, nil, nil, quiet); !open.Open() || !open.Allowed(addr("8.8.8.8")) {
		t.Fatal("an empty list must allow every address")
	}
	for _, bad := range []string{"10.0.0.0/33", "300.1.1.1", "not a host!", ""} {
		if _, err := Parse([]string{bad}, nil, nil, quiet); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := Parse(nil, []string{"proxy.example.com"}, nil, quiet); err == nil {
		t.Error("a host name was accepted as a trusted proxy")
	}
}

// Host names are resolved on refresh; a failed lookup keeps the previous
// addresses, a successful one replaces them.
func TestHostNames(t *testing.T) {
	answers := map[string][]netip.Addr{"app.internal": {addr("10.1.1.1")}}
	fail := false
	res := func(_ context.Context, h string) ([]netip.Addr, error) {
		if fail {
			return nil, errors.New("dns down")
		}
		return answers[h], nil
	}
	l, err := Parse([]string{"App.Internal."}, nil, res, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if l.Allowed(addr("10.1.1.1")) {
		t.Fatal("allowed before the host was resolved")
	}
	l.Refresh(context.Background())
	if !l.Allowed(addr("10.1.1.1")) {
		t.Fatal("resolved address not allowed")
	}
	fail = true
	l.Refresh(context.Background())
	if !l.Allowed(addr("10.1.1.1")) {
		t.Fatal("a DNS failure removed the host's addresses")
	}
	fail = false
	answers["app.internal"] = []netip.Addr{addr("10.1.1.2")}
	l.Refresh(context.Background())
	if l.Allowed(addr("10.1.1.1")) || !l.Allowed(addr("10.1.1.2")) {
		t.Fatal("a changed address was not followed")
	}
}

func req(remote string, xff ...string) *http.Request {
	r, _ := http.NewRequest("GET", "http://x/", nil)
	r.RemoteAddr = remote
	for _, h := range xff {
		r.Header.Add("X-Forwarded-For", h)
	}
	return r
}

func TestClientAddressBehindProxies(t *testing.T) {
	l, _ := Parse([]string{"203.0.113.7"}, []string{"10.0.0.0/8"}, nil, quiet)
	cases := []struct {
		r    *http.Request
		want string
		ok   bool
	}{
		{req("10.0.0.2:5000", "203.0.113.7"), "203.0.113.7", true},
		{req("10.0.0.2:5000", "198.51.100.9, 203.0.113.7, 10.0.0.9"), "203.0.113.7", true}, // rightmost untrusted hop
		{req("10.0.0.2:5000"), "10.0.0.2", true},
		{req("10.0.0.2:5000", "garbage"), "", false},
		{req("198.51.100.1:5000", "203.0.113.7"), "198.51.100.1", true}, // not a trusted proxy: header ignored
		{req("[2001:db8::1]:443"), "2001:db8::1", true},
	}
	for i, c := range cases {
		got, ok := l.Client(c.r)
		if ok != c.ok || ok && got.String() != c.want {
			t.Errorf("case %d: %v %v, want %s %v", i, got, ok, c.want, c.ok)
		}
	}
	// Without trusted proxies a forged header changes nothing.
	plain, _ := Parse([]string{"203.0.113.7"}, nil, nil, quiet)
	if got, _ := plain.Client(req("198.51.100.1:1", "203.0.113.7")); plain.Allowed(got) {
		t.Fatal("a forged X-Forwarded-For was believed")
	}
}
