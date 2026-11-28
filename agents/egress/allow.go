package main

import (
	"net"
	"strings"
)

// Allowed reports whether a request matches one of the session's patterns
// "METHOD host/path". Method and host compare case-insensitively, a default
// :443/:80 port is ignored, "*" matches exactly one path segment, the query
// string is not part of the match.
func Allowed(patterns []string, method, host, path string) bool {
	host = strings.ToLower(stripPort(host))
	segs := splitPath(path)
	for _, p := range patterns {
		pm, rest, ok := strings.Cut(strings.TrimSpace(p), " ")
		if !ok || !strings.EqualFold(pm, method) {
			continue
		}
		ph, ppath, _ := strings.Cut(strings.TrimSpace(rest), "/")
		if !strings.EqualFold(ph, host) {
			continue
		}
		if segmentsMatch(splitPath("/"+ppath), segs) {
			return true
		}
	}
	return false
}

func stripPort(host string) string {
	if h, port, err := net.SplitHostPort(host); err == nil && (port == "443" || port == "80") {
		return h
	}
	return host
}

func splitPath(p string) []string {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	if p == "" || p == "/" {
		return nil
	}
	return strings.Split(strings.TrimPrefix(p, "/"), "/")
}

func segmentsMatch(pattern, path []string) bool {
	if len(pattern) != len(path) {
		return false
	}
	for i, s := range pattern {
		if s != "*" && s != path[i] {
			return false
		}
		if s == "*" && path[i] == "" {
			return false
		}
	}
	return true
}
