//go:build !windows

package httpx

// systemProxyServer: only Windows has Internet Settings.
func systemProxyServer() (on bool, server, override string) { return false, "", "" }
