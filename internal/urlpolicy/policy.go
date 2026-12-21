// Package urlpolicy mirrors Dox's openHttpExternal allowlist: absolute HTTP(S) only.
package urlpolicy

import (
	"net/url"
	"strings"
)

// Allowed reports whether raw is an absolute http/https URL with a host.
func Allowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return (scheme == "http" || scheme == "https") && u.Host != ""
}
