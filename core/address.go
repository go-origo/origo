package core

import (
	"strings"
)

var (
	examples = map[string]string{"http": `"/admin"`, "cli": `"admin"`, "mcp": `"admin"`, "cron": `"@every 1m"`, "ws": `"admin"`, "grpc": `"admin.v1.Admin"`, "queue": `"admin"`}
	joins    = map[string]string{"http": "", "cli": " ", "mcp": "_", "cron": "", "ws": ".", "grpc": "/", "queue": "."}
)

func isRegexSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

func isMCPByte(c byte) bool {
	return isASCIILetter(c) || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

func isHTTPPrefix(s string) bool {
	if len(s) < 2 || s[0] != '/' || s[len(s)-1] == '/' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if isRegexSpace(c) || (c == '/' && s[i-1] == '/') {
			return false
		}
	}
	return true
}

func isHTTPAddress(s string) bool {
	method, path, ok := strings.Cut(s, " ")
	if !ok || path == "" || path[0] != '/' {
		return false
	}
	switch method {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
	default:
		return false
	}
	for i := 1; i < len(path); i++ {
		if isRegexSpace(path[i]) {
			return false
		}
	}
	return true
}

func isCLIAddress(s string) bool {
	if s == "" {
		return false
	}
	start := true
	for i := range len(s) {
		c := s[i]
		if start {
			if isRegexSpace(c) || c == '-' {
				return false
			}
			start = false
			continue
		}
		if c == ' ' {
			start = true
			continue
		}
		if isRegexSpace(c) {
			return false
		}
	}
	return !start
}

func isMCPAddress(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if !isMCPByte(s[i]) {
			return false
		}
	}
	return true
}

func isWSAddress(s string) bool {
	if s == "" {
		return false
	}
	start := true
	for i := range len(s) {
		c := s[i]
		if c == '.' {
			if start {
				return false
			}
			start = true
			continue
		}
		if !isMCPByte(c) {
			return false
		}
		start = false
	}
	return !start
}

func isCronAddress(s string) bool {
	if s == "" || isRegexSpace(s[0]) {
		return false
	}
	return strings.IndexByte(s[1:], '\n') < 0
}

func isGRPCIdent(s string) bool {
	if s == "" || (!isASCIILetter(s[0]) && s[0] != '_') {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !isASCIILetter(c) && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

func isGRPCPrefix(s string) bool {
	if s == "" {
		return false
	}
	for part := range strings.SplitSeq(s, ".") {
		if !isGRPCIdent(part) {
			return false
		}
	}
	return true
}

func isGRPCAddress(s string) bool {
	if service, method, ok := strings.Cut(s, "/"); ok {
		return isGRPCPrefix(service) && isGRPCIdent(method)
	}
	return isGRPCIdent(s)
}

func matchPrefix(ch, s string) bool {
	switch ch {
	case "http":
		return isHTTPPrefix(s)
	case "cli":
		return isCLIAddress(s)
	case "mcp":
		return isMCPAddress(s)
	case "ws", "queue":
		return isWSAddress(s)
	case "grpc":
		return isGRPCPrefix(s)
	default:
		return false
	}
}

func matchAddress(ch, s string) bool {
	switch ch {
	case "http":
		return isHTTPAddress(s)
	case "cli":
		return isCLIAddress(s)
	case "mcp":
		return isMCPAddress(s)
	case "cron":
		return isCronAddress(s)
	case "ws", "queue":
		return isWSAddress(s)
	case "grpc":
		return isGRPCAddress(s)
	default:
		return false
	}
}
