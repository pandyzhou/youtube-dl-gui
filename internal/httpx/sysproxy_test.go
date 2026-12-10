package httpx

import "testing"

func TestProxyFor(t *testing.T) {
	for _, c := range []struct{ server, scheme, want string }{
		{"127.0.0.1:7890", "https", "http://127.0.0.1:7890"},
		{"http=127.0.0.1:7890;https=127.0.0.1:7891", "https", "http://127.0.0.1:7891"},
		{"http=127.0.0.1:7890;https=127.0.0.1:7891", "http", "http://127.0.0.1:7890"},
		{"socks=127.0.0.1:1080", "https", "socks5://127.0.0.1:1080"},
		{"socks5://127.0.0.1:1080", "https", "socks5://127.0.0.1:1080"},
		{"ftp=127.0.0.1:21", "https", ""},
		{"", "https", ""},
	} {
		got := ""
		if u := proxyFor(c.server, c.scheme); u != nil {
			got = u.String()
		}
		if got != c.want {
			t.Errorf("proxyFor(%q, %q) = %q, want %q", c.server, c.scheme, got, c.want)
		}
	}
}

func TestBypassed(t *testing.T) {
	override := "*.local;10.*;<local>;example.com"
	for host, want := range map[string]bool{
		"localhost": true, "127.0.0.1": true, "printer.local": true, "10.1.2.3": true, "intranet": true,
		"example.com": true, "www.example.com": false, "rr1---sn-a.googlevideo.com": false,
	} {
		if bypassed(override, host) != want {
			t.Errorf("bypassed(%q) = %v", host, !want)
		}
	}
}
