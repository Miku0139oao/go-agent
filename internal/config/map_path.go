package config

import (
	"reflect"
	"strings"
)

// Configuration paths are dotted, but a map key may itself contain dots: a
// model id such as "deepseek-v4.1-flash", an environment variable, a header
// name. A bare segment cannot express that, so a key can also be bracketed,
// with or without quotes:
//
//	context_window_overrides["deepseek-v4.1-flash"]
//	mcp_servers.fs.env[MY.KEY]
//	mcp_servers[fs].lazy            (same path as mcp_servers.fs.lazy)
//
// splitDotPath turns a path into segments, resolving the brackets. It returns
// nil for empty or malformed input, including an unclosed bracket and a
// trailing ".".
func splitDotPath(path string) []string {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	// Fast path: no brackets means plain dotted segments, byte-for-byte the
	// historical behavior.
	if !strings.ContainsRune(path, '[') {
		return splitPlainPath(path)
	}

	var parts []string
	var cur strings.Builder
	flush := func() bool {
		seg := strings.TrimSpace(cur.String())
		cur.Reset()
		if seg == "" {
			return false
		}
		parts = append(parts, seg)
		return true
	}

	runes := []rune(path)
	for i := 0; i < len(runes); i++ {
		switch runes[i] {
		case '.':
			if !flush() {
				return nil
			}
		case '[':
			end := i + 1
			var inner strings.Builder
			for ; end < len(runes) && runes[end] != ']'; end++ {
				inner.WriteRune(runes[end])
			}
			if end >= len(runes) {
				return nil // unclosed bracket
			}
			key := strings.TrimSpace(inner.String())
			if len(key) >= 2 {
				if q := key[0]; (q == '"' || q == '\'') && key[len(key)-1] == q {
					key = strings.TrimSpace(key[1 : len(key)-1])
				}
			}
			if key == "" {
				return nil
			}
			// Text buffered before the bracket is its own segment, so
			// "mcp_servers[fs]" and "mcp_servers.fs" address the same field.
			if strings.TrimSpace(cur.String()) != "" && !flush() {
				return nil
			}
			parts = append(parts, key)
			i = end
			if i+1 < len(runes) {
				// A dot after the closing bracket is the separator, not a new
				// (empty) segment: step over it.
				if runes[i+1] != '.' {
					return nil // "a[b]c" is ambiguous, refuse it
				}
				i++
			}
		default:
			cur.WriteRune(runes[i])
		}
	}
	if strings.TrimSpace(cur.String()) != "" && !flush() {
		return nil
	}
	if len(parts) == 0 {
		return nil
	}
	return parts
}

// splitPlainPath is the historical dotted split: no bracket handling.
func splitPlainPath(path string) []string {
	parts := strings.Split(path, ".")
	for i, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil
		}
		parts[i] = part
	}
	return parts
}

// mapKeySegments decides how many of parts name the map key at the head of a
// map traversal.
//
// A map of scalars takes the whole remainder, because dots inside such a key
// are data, not nesting: "context_window_overrides.deepseek-v4.1-flash" must
// find the key "deepseek-v4.1-flash". A map of structs descends instead, so
// its key is the longest prefix that already names an entry — the only
// unambiguous reading. With no matching entry the first segment is used, which
// yields the more useful "no entry %q" error.
func mapKeySegments(parts []string, elemType reflect.Type, m reflect.Value) int {
	if len(parts) <= 1 {
		return 1
	}
	if !descendableValueType(elemType) {
		// A map of scalars has no nesting, so every remaining segment belongs
		// to the key.
		return len(parts)
	}
	for n := len(parts) - 1; n >= 1; n-- {
		if m.MapIndex(reflect.ValueOf(strings.Join(parts[:n], ".")).Convert(m.Type().Key())).IsValid() {
			return n
		}
	}
	return 1
}

// descendableValueType reports whether setPath/getPath can walk into a value of
// this type. Maps and structs (and pointers to them) can be descended; a
// scalar — including an interface value, which has no addressable field — is a
// leaf.
func descendableValueType(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct, reflect.Map:
		return true
	default:
		return false
	}
}
