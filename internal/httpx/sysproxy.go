package httpx

import (
	"net/http"
	"net/url"
	"path"
	"strings"
)

// SystemProxy picks the proxy for req the way yt-dlp (Python's urllib)
// does when no proxy is configured: the environment's, else the one in
// Windows' Internet Settings, which proxy tools such as Clash set in their
// "system proxy" mode. Go itself only reads the environment.
func SystemProxy(req *http.Request) (*url.URL, error) {
	if u, err := http.ProxyFromEnvironment(req); u != nil || err != nil {
		return u, err
	}
	on, server, override := systemProxyServer()
	if !on || bypassed(override, req.URL.Hostname()) {
		return nil, nil
	}
	return proxyFor(server, req.URL.Scheme), nil
}

// SystemProxyURL is the proxy SystemProxy picks for rawURL, or "".
func SystemProxyURL(rawURL string) string {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return ""
	}
	if u, err := SystemProxy(req); err == nil && u != nil {
		return u.String()
	}
	return ""
}

// proxyFor reads ProxyServer: "host:port" for every scheme, or
// "http=host:port;https=host:port;socks=host:port".
func proxyFor(server, scheme string) *url.URL {
	server = strings.TrimSpace(server)
	if server == "" {
		return nil
	}
	if !strings.Contains(server, "=") {
		return withScheme(server, "http")
	}
	entries := map[string]string{}
	for _, part := range strings.Split(server, ";") {
		if k, v, ok := strings.Cut(part, "="); ok {
			entries[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	if v := entries[strings.ToLower(scheme)]; v != "" {
		return withScheme(v, "http")
	}
	if v := entries["socks"]; v != "" {
		return withScheme(v, "socks5")
	}
	return nil
}

func withScheme(v, scheme string) *url.URL {
	if !strings.Contains(v, "://") {
		v = scheme + "://" + v
	}
	u, err := url.Parse(v)
	if err != nil || u.Host == "" {
		return nil
	}
	return u
}

// bypassed reads ProxyOverride: hosts separated by ";", "*" wildcards, and
// "<local>" for names without a dot. Loopback is never proxied.
func bypassed(override, host string) bool {
	host = strings.ToLower(host)
	if host == "localhost" || strings.HasPrefix(host, "127.") || host == "::1" {
		return true
	}
	for _, p := range strings.Split(override, ";") {
		p = strings.ToLower(strings.TrimSpace(p))
		switch {
		case p == "":
		case p == "<local>":
			if !strings.Contains(host, ".") {
				return true
			}
		default:
			if ok, _ := path.Match(p, host); ok {
				return true
			}
		}
	}
	return false
}
