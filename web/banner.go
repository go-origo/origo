package web

import (
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"

	"github.com/go-origo/origo/internal/term"
)

func formatListenURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://" + addr
	}
	switch host {
	case "", "::", "0.0.0.0":
		host = "127.0.0.1"
	default:
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
	}
	return "http://" + host + ":" + port
}

func (s *Server) startupBanner(boundAddr string, color bool) string {
	title := s.cfg.Title
	if title == "" {
		title = "Server"
	}
	listenURL := formatListenURL(boundAddr)

	headline := term.Paint(color, term.Bold+term.Brand, "◎ origo") + "  " + term.Paint(color, term.Bold, title)
	if s.cfg.Version != "" {
		headline += "  " + term.Paint(color, term.Cyan, "v"+s.cfg.Version)
	}
	addrLine := term.Paint(color, term.Bold+term.Green, listenURL)
	if hostPort, ok := strings.CutPrefix(listenURL, "http://"); !ok || hostPort != boundAddr {
		addrLine += "  " + term.Paint(color, term.Muted, "("+boundAddr+")")
	}
	headerSec := []string{headline, addrLine}

	type kv struct{ k, v, code string }
	var rows []kv
	if s.openAPIRoute != "" {
		rows = append(rows, kv{"OpenAPI", listenURL + s.openAPIRoute, term.Cyan})
	} else {
		rows = append(rows, kv{"OpenAPI", "disabled", term.Muted})
	}
	if s.docsRoute != "" {
		rows = append(rows, kv{"Docs", listenURL + s.docsRoute, term.Cyan})
	}
	for _, m := range s.mounts {
		rows = append(rows, kv{m.label, listenURL + m.path, term.Cyan})
	}
	if len(s.channels) > 0 {
		rows = append(rows, kv{"Channels", strings.Join(s.channels, ", "), term.Pink})
	}
	runtimeInfo := fmt.Sprintf("Handlers %d  ·  PID %d  ·  %s  ·  Procs %d", s.routeCount, os.Getpid(), runtime.Version(), runtime.GOMAXPROCS(0))
	rows = append(rows, kv{"Runtime", runtimeInfo, term.Muted})

	keyW := 0
	for _, r := range rows {
		keyW = max(keyW, len(r.k))
	}
	infoSec := make([]string, len(rows))
	for i, r := range rows {
		infoSec[i] = term.Paint(color, term.Muted, term.PadRight(r.k, keyW)) + "  " + term.Paint(color, r.code, r.v)
	}

	return term.Box([][]string{headerSec, infoSec}, color)
}
