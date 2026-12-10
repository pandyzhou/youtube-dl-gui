package httpx

import "golang.org/x/sys/windows/registry"

// systemProxyServer reads the proxy of Windows' Internet Settings.
func systemProxyServer() (on bool, server, override string) {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return false, "", ""
	}
	defer k.Close()
	if enabled, _, err := k.GetIntegerValue("ProxyEnable"); err != nil || enabled == 0 {
		return false, "", ""
	}
	server, _, _ = k.GetStringValue("ProxyServer")
	override, _, _ = k.GetStringValue("ProxyOverride")
	return server != "", server, override
}
