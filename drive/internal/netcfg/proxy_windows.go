package netcfg

import "golang.org/x/sys/windows/registry"

// readSystem reads the static proxy of Internet Options, for this user. A proxy script (PAC) isn't read.
func readSystem() systemProxy {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return systemProxy{}
	}
	defer func() { _ = k.Close() }()
	enabled, _, _ := k.GetIntegerValue("ProxyEnable")
	server, _, _ := k.GetStringValue("ProxyServer")
	override, _, _ := k.GetStringValue("ProxyOverride")
	script, _, _ := k.GetStringValue("AutoConfigURL")
	return parseSystem(enabled != 0, server, override, script)
}
