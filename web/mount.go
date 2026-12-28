package web

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/go-origo/origo/internal/channel"
)

func routePattern(method, path string) string {
	pattern := path
	if method != "" {
		pattern = method + " " + path
	}
	if strings.HasSuffix(path, "/") {
		pattern += "{$}" // only its own path, not the whole subtree
	}
	return pattern
}

func (s *Server) checkExclusivePath(path, label string) error {
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("%s %q must start with /", label, path)
	}
	if s.paths != nil {
		if prev, taken := s.paths[path]; taken {
			return fmt.Errorf("%s %q is already used at %s", label, path, prev)
		}
	}
	return nil
}

func (*Server) markHandled(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pw, ok := w.(*probeWriter); ok {
			pw.handled = true
			w = pw.ResponseWriter
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) registerRoute(at, pattern, path string, h http.Handler) error {
	if err := handle(s.mux, at, pattern, s.markHandled(h)); err != nil {
		return err
	}
	if s.paths != nil {
		if _, taken := s.paths[path]; !taken {
			s.paths[path] = at
		}
	}
	return nil
}

// openAPIPath returns the OpenAPI route path, or "" when no route is registered.
func (s *Server) openAPIPath() string {
	if s.cfg.OpenAPIPath == "-" {
		return ""
	}
	return s.cfg.OpenAPIPath
}

func (s *Server) attachDocs() error {
	if s.cfg.Docs == nil {
		return nil
	}
	docsPath := s.cfg.Docs.Path
	if docsPath == "" {
		docsPath = defaultDocsPath
	}
	if err := s.checkExclusivePath(docsPath, "web: Docs.Path"); err != nil {
		return err
	}
	specURL := s.openAPIPath()
	if s.cfg.Docs.Renderer == nil && specURL == "" {
		return errors.New("web: Docs with default SwaggerUI requires an active OpenAPI route")
	}
	renderer := s.cfg.Docs.Renderer
	if renderer == nil {
		renderer = SwaggerUI()
	}
	title := s.cfg.Title
	if title == "" {
		title = defaultDocsTitle
	}
	info := DocsInfo{
		Title:   title,
		SpecURL: specURL,
		Spec:    slices.Clone(s.spec),
	}
	docs := renderer(info)
	if docs == nil {
		return errors.New("web: Docs.Renderer returned a nil handler")
	}
	pattern := routePattern(http.MethodGet, docsPath)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Pattern = pattern
		w.Header().Set("X-Content-Type-Options", "nosniff")
		docs.ServeHTTP(w, r)
	})
	if err := s.registerRoute("OpenAPI Docs", pattern, docsPath, h); err != nil {
		return err
	}
	s.addStaticRoute(http.MethodGet, docsPath, h)
	s.docsRoute = docsPath
	return nil
}

func (s *Server) mountHandler(at, label, path string, h http.Handler) error {
	if path == "" {
		return fmt.Errorf("%s: path must not be empty", at)
	}
	if h == nil {
		return fmt.Errorf("%s %q: nil handler", at, path)
	}
	if err := s.checkExclusivePath(path, at+": path"); err != nil {
		return err
	}
	if err := s.registerRoute(at, path, path, h); err != nil {
		return err
	}
	s.dropStaticRoutes(path)
	if strings.HasSuffix(path, "/") {
		s.mountSubtrees = append(s.mountSubtrees, path)
	}
	if s.mountExact == nil {
		s.mountExact = map[string]bool{}
	}
	s.mountExact[strings.TrimSuffix(path, "/")] = true
	if strings.ContainsAny(path, "{%") {
		s.disableParamFor("")
	}
	s.mounts = append(s.mounts, mountedRoute{label: label, path: path})
	return nil
}

// mountModule adds the mount of a module to a mux of its own, so that no route of
// the app conflicts with it. modules are the modules mounted so far, by path.
func (s *Server) mountModule(path string, h channel.ModuleHandler, modules map[string]string) error {
	at := fmt.Sprintf("web: mount of the %s module", h.Module)
	if other, taken := modules[path]; taken {
		return fmt.Errorf("%s: path %q is already used by the %s module", at, path, other)
	}
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("%s: path %q must start with /", at, path)
	}
	if h.Handler == nil {
		return fmt.Errorf("%s %q: nil handler", at, path)
	}
	if err := s.checkModulePath(at, path, h.Module); err != nil {
		return err
	}
	if s.moduleMux == nil {
		s.moduleMux = http.NewServeMux()
	}
	if err := handle(s.moduleMux, at, path, s.markHandled(s.inApp(h.Handler))); err != nil {
		return err
	}
	modules[path] = h.Module
	s.mounts = append(s.mounts, mountedRoute{label: "Mount", path: path})
	return nil
}

// checkModulePath fails for a route or mount of the app that matches some of the paths
// under path without being more or less specific, such as /{a}/{b} beside /storage/: it
// would hide a few files of the module. One on path itself replaces the module on purpose.
func (s *Server) checkModulePath(at, path, module string) error {
	for _, own := range slices.Sorted(maps.Keys(s.paths)) {
		pattern := own
		if !slices.Contains(s.mountSubtrees, own) {
			pattern = routePattern("", own)
		}
		if i := strings.LastIndex(own, "/{"); i >= 0 && strings.HasSuffix(own, "...}") && own[:i+1] == path {
			continue
		}
		mux := http.NewServeMux()
		mux.Handle(path, http.NotFoundHandler())
		if handle(mux, at, pattern, http.NotFoundHandler()) != nil && own != path {
			return fmt.Errorf("%s: %s and %s, at %s, match some of the same paths: change that route, or the path in the settings of the %s module", at, path, own, s.paths[own], module)
		}
	}
	return nil
}

// takenByModule reports whether the mount of a module answers r: when nothing of
// the app does, or only a catch-all for a wider path.
func (s *Server) takenByModule(r *http.Request) bool {
	_, mount := s.moduleMux.Handler(r)
	if mount == "" {
		return false
	}
	_, route := s.mux.Handler(r)
	return route == "" || wider(route, mount)
}

// wider reports whether route is a catch-all, such as "GET /{path...}" or "/", for
// more than the paths of mount. Both match one request.
func wider(route, mount string) bool {
	if _, path, ok := strings.Cut(route, " "); ok {
		route = path
	}
	above, catchAll := fixedSegments(route)
	under, _ := fixedSegments(mount)
	if !catchAll || len(above) != len(under) {
		return catchAll && len(above) < len(under)
	}
	for i, segment := range above {
		if strings.HasPrefix(segment, "{") && !strings.HasPrefix(under[i], "{") {
			return true
		}
	}
	return false
}

// fixedSegments returns the segments of a pattern's path before the "/" or "{path...}"
// that takes every path beneath, and whether it has one.
func fixedSegments(path string) (segments []string, catchAll bool) {
	segments = strings.Split(path, "/")[1:]
	last := segments[len(segments)-1]
	if last == "" || strings.HasSuffix(last, "...}") {
		return segments[:len(segments)-1], true
	}
	return segments, false
}

// Mount adds configured Mounts and the handlers of other channels, such as MCP, after every Attach.
func (s *Server) Mount(_ channel.Key, mounters []channel.HTTPMounter) error {
	if s.mux == nil {
		return errors.New("web: Mount before Attach")
	}
	if s.paths == nil {
		s.paths = map[string]string{}
	}
	// Release the build-time path conflict map once all mounts are registered.
	defer func() { s.paths = nil }()
	var errs []error
	if !s.configMounted {
		s.configMounted = true
		modules := map[string]string{}
		for i, m := range s.cfg.Mounts {
			at := fmt.Sprintf("web: Mounts[%d]", i)
			h := m.Handler
			if mh, ok := h.(channel.ModuleHandler); ok {
				if err := s.mountModule(m.Path, mh, modules); err != nil {
					errs = append(errs, err)
				}
				continue
			}
			if h != nil {
				h = s.inApp(h)
			}
			if err := s.mountHandler(at, "Mount", m.Path, h); err != nil {
				errs = append(errs, err)
			}
		}
	}
	for _, m := range mounters {
		path, h := m.MountHTTP(channel.Key{})
		if path == "" || h == nil {
			continue
		}
		at := fmt.Sprintf("mount %T", m)
		label := "Mount"
		if named, ok := m.(interface{ Name() string }); ok && named.Name() != "" {
			label = strings.ToUpper(named.Name())
		}
		if err := s.mountHandler(at, label, path, h); err != nil {
			errs = append(errs, err)
			continue
		}
		if label == "MCP" {
			s.mcpPattern = path
		}
		if d, ok := m.(channel.HTTPDrainer); ok {
			s.drainers = append(s.drainers, d)
		}
	}
	var vals [maxFastParams]string
	for idx, root := range s.paramRoutes {
		if root == nil {
			s.paramMountOverlap[idx] = false
			continue
		}
		overlap := len(s.mountSubtrees) > 0
		if !overlap {
			for p := range s.mountExact {
				if p != "" && p[0] == '/' {
					if ep, _ := root.match(p, &vals); ep != nil {
						overlap = true
						break
					}
				}
			}
		}
		s.paramMountOverlap[idx] = overlap
	}
	return errors.Join(errs...)
}

// Match through the same mux as the request, including subtrees and wildcards.
func (s *Server) matchesMCP(r *http.Request) bool {
	_, pattern := s.mux.Handler(r)
	return pattern == s.mcpPattern
}

func (s *Server) dropStaticRoutes(mountPath string) {
	trimmed := strings.TrimSuffix(mountPath, "/")
	prefix, _, hasWild := strings.Cut(mountPath, "{")
	isSubtree := strings.HasSuffix(mountPath, "/")
	for i := range s.staticRoutes {
		m := s.staticRoutes[i]
		if len(m) == 0 {
			continue
		}
		delete(m, mountPath)
		if isSubtree {
			delete(m, trimmed)
		}
		if isSubtree || hasWild {
			p := mountPath
			if hasWild {
				p = prefix
			}
			for k := range m {
				if strings.HasPrefix(k, p) {
					delete(m, k)
				}
			}
		}
	}
}
