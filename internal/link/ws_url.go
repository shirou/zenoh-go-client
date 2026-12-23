package link

import "net/url"

// wsURL builds the URL to dial. url.URL escapes the % of an IPv6 zone, and
// characters such as / that would otherwise end the host early and leave
// the port out of it.
func wsURL(addr string) string {
	return (&url.URL{Scheme: "ws", Host: addr, Path: "/"}).String()
}
