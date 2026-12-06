package web

import (
	"strings"

	"github.com/origo-go/origo/internal/channel"
)

const maxFastParams = 8

type routeNode struct {
	literals   []literalEdge
	firstBytes []byte
	paramChild *routeNode
	handler    *endpoint
}

type literalEdge struct {
	seg   string
	child *routeNode
}

// add accepts only clean, single-segment parameter patterns.
func (n *routeNode) add(path string, e *endpoint) bool {
	if e.raw != nil || !isCleanPath(path) || strings.HasSuffix(path, "/") || !strings.Contains(path, "{") {
		return false
	}
	paramCount := 0
	for seg := range strings.SplitSeq(path[1:], "/") {
		if !strings.ContainsAny(seg, "{}") {
			continue
		}
		_, wildcard, ok := channel.PathParam(seg)
		if !ok || wildcard || paramCount == maxFastParams {
			return false
		}
		paramCount++
	}
	if paramCount == 0 {
		return false
	}
	for seg := range strings.SplitSeq(path[1:], "/") {
		if seg[0] == '{' {
			if n.paramChild == nil {
				n.paramChild = new(routeNode)
			}
			n = n.paramChild
			continue
		}
		child := n.literal(seg)
		if child == nil {
			child = new(routeNode)
			n.literals = append(n.literals, literalEdge{seg, child})
			n.firstBytes = append(n.firstBytes, seg[0])
		}
		n = child
	}
	if n.handler != nil {
		return false
	}
	n.handler = e
	return true
}

func (n *routeNode) literal(seg string) *routeNode {
	for i, first := range n.firstBytes {
		if first == seg[0] && n.literals[i].seg == seg {
			return n.literals[i].child
		}
	}
	return nil
}

// match captures parameter values in path order without allocating.
func (n *routeNode) match(path string, vals *[maxFastParams]string) (*endpoint, int) {
	return n.matchSegments(path[1:], vals, 0)
}

func (n *routeNode) matchSegments(rest string, vals *[maxFastParams]string, count int) (*endpoint, int) {
	seg, tail := rest, ""
	i := strings.IndexByte(rest, '/')
	if i >= 0 {
		seg, tail = rest[:i], rest[i+1:]
	}
	if seg == "" {
		return nil, 0
	}
	if child := n.literal(seg); child != nil {
		if i >= 0 {
			if e, size := child.matchSegments(tail, vals, count); e != nil {
				return e, size
			}
		} else if child.handler != nil {
			return child.handler, count
		}
	}
	if child := n.paramChild; child != nil {
		previous := vals[count]
		vals[count] = seg
		if i >= 0 {
			if e, size := child.matchSegments(tail, vals, count+1); e != nil {
				return e, size
			}
		} else if child.handler != nil {
			return child.handler, count + 1
		}
		vals[count] = previous
	}
	return nil, 0
}
