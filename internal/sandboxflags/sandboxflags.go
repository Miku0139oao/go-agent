// Package sandboxflags recognizes docker run arguments that weaken a sandbox
// container's isolation. Both the configuration validator and the docker
// backend consult it, so their blocklists cannot drift apart.
package sandboxflags

import "strings"

// blockedLong lists docker run flags that weaken sandbox isolation: adding
// capabilities, changing namespaces, mounting host paths, or overriding the
// privilege and resource limits the sandbox sets itself. Matching is by
// prefix, so one entry covers a flag's whole family ("net" also covers
// --network, "memory" covers --memory-swap and friends).
var blockedLong = []string{
	"privileged", "cap-add", "volume", "mount", "device",
	"security-opt", "net", "ipc", "uts", "userns", "cgroupns",
	"pid", "read-only", "memory", "cpus", "pids-limit", "user", "ulimit",
}

// blockedShorthand names the one-letter aliases of blocked flags.
var blockedShorthand = map[byte]string{
	'm': "memory",
	'u': "user",
	'v': "volume",
}

// valueShorthand lists the one-letter flags that consume the rest of their
// token (or the next argument) as a value. Inside a shorthand cluster the
// characters after one of these are its value, not further flags.
var valueShorthand = map[byte]bool{
	'a': true, 'c': true, 'e': true, 'h': true, 'l': true, 'm': true,
	'p': true, 'u': true, 'v': true, 'w': true,
}

// Blocked reports whether arg is a docker run flag that weakens the sandbox
// container's isolation, and names the canonical long flag that matched.
//
// Every spelling docker accepts is normalized before matching: "=" values on
// long flags, values attached to short flags ("-v/:/host", "-u0") and
// shorthand clusters ("-dv/:/host") all resolve to their flag first, so the
// blocklist cannot be sidestepped by changing how a value is attached. A bare
// token without a leading dash is a value for the preceding flag (an env var,
// a mount spec) and is never treated as a flag.
func Blocked(arg string) (matched string, blocked bool) {
	a := strings.ToLower(strings.TrimSpace(arg))
	switch {
	case !strings.HasPrefix(a, "-"):
		return "", false
	case a == "--privileged=false":
		// Explicitly switching a hardening flag off is harmless.
		return "", false
	case strings.HasPrefix(a, "--"):
		name := a[2:]
		for _, flag := range blockedLong {
			if strings.HasPrefix(name, flag) && len(flag) > len(matched) {
				matched = flag
			}
		}
		return matched, matched != ""
	}
	// A single-dash token is a shorthand cluster: each letter is a flag until
	// one consumes the rest of the token as its value.
	for i := 1; i < len(a); i++ {
		if flag, ok := blockedShorthand[a[i]]; ok {
			return flag, true
		}
		if valueShorthand[a[i]] {
			break
		}
	}
	return "", false
}
