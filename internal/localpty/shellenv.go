package localpty

import "strings"

const shellEnvMarker = "__DOX_ENV_BEGIN__"

// parseEnvOutput extracts the NUL-delimited environment printed after the
// marker. Output before the marker (rc-file banners, motd, warnings) is ignored.
func parseEnvOutput(stdout string) map[string]string {
	idx := strings.Index(stdout, shellEnvMarker)
	if idx < 0 {
		return nil
	}
	rest := stdout[idx+len(shellEnvMarker):]
	rest = strings.TrimPrefix(rest, "\r\n")
	if strings.HasPrefix(rest, "\n") {
		rest = rest[1:]
	}
	out := make(map[string]string)
	for _, entry := range strings.Split(rest, "\x00") {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" || !validEnvName(k) {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func validEnvName(name string) bool {
	for i := 0; i < len(name); i++ {
		c := name[i]
		if i == 0 {
			if c != '_' && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
				return false
			}
			continue
		}
		if c != '_' && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
