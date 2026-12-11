package arc

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ryanfowler/match"
)

const (
	escapedSlashMarker = byte(0)
	escapedSlashCode   = byte('s')
)

// ErrDuplicateParamName reports a single registered pattern that captures the
// same parameter name more than once.
//
// A duplicate name is invalid even when the captures come from different
// segments or when one capture is a catch-all parameter.
var ErrDuplicateParamName = fmt.Errorf("%w: duplicate parameter names are not allowed within one pattern", match.ErrInvalidParam)

// ErrInvalidPathPattern reports a route, subrouter, or mount path pattern that
// is not an absolute HTTP path.
//
// Path patterns registered with [Router.Handle], [Router.HandleAny],
// [Router.SubRouter], and [Router.Mount] must begin with "/". SubRouter and
// Mount treat an empty pattern as "/"; route registrations do not.
var ErrInvalidPathPattern = errors.New("path patterns must begin with /")

// ErrInvalidHostPattern reports a host router pattern that is empty, contains
// characters outside supported host syntax, includes a port, or uses parameter
// syntax that Arc host patterns do not support.
//
// Host patterns registered with [Router.Host] and [Router.TryHost] must be a
// valid DNS host name, a colon-form host literal such as "::1", or a host name
// with parameters such as "{tenant}.example.com", "api-{region}.example.com",
// or "{*subdomain}.example.com". Host patterns are matched against the whole
// normalized request host.
var ErrInvalidHostPattern = fmt.Errorf("%w: host patterns must be valid host names or host parameters", match.ErrInvalidParam)

// ErrInvalidMethod reports a route method that is not a valid HTTP method
// token.
//
// Methods registered with [Router.Handle] and [Router.TryHandle] must use the
// HTTP token syntax. Extension methods are allowed, and method matching remains
// case-sensitive.
var ErrInvalidMethod = errors.New("HTTP methods must be valid tokens")

// Middleware wraps an HTTP handler on a [Router].
//
// Middleware uses the same shape as standard net/http middleware. If a router
// uses middleware a, b, and c, requests flow through:
//
//	a -> b -> c -> matched handler or fallback handler
type Middleware func(http.Handler) http.Handler

// Router is an [http.Handler] that dispatches application requests by host,
// path, and method.
//
// Build a router during startup by configuring fallback handlers and
// registering middleware, host routers, subrouters, mounted handlers, and
// routes. After it is built, pass it to [http.Server] or
// [http.ListenAndServe].
//
// A Router is safe for concurrent serving after registration is complete. The
// registration and configuration methods are not safe to call concurrently with
// ServeHTTP or with other registration and configuration methods.
type Router struct {
	pathRoutes             match.Router[*pathEntry]
	compiledPathRoutes     atomic.Pointer[match.Matcher[*pathEntry]]
	compileMu              sync.Mutex
	pathEntries            map[string]*pathEntry
	hostRoutes             hostMatcher[*childRouter]
	hasDynamicPathPatterns bool
	hasHosts               bool
	hasRoutes              bool
	hasSubRouters          bool
	singleChild            singleChildMatcher

	middleware []Middleware

	notFound                http.Handler
	methodNotAllowed        http.Handler
	notFoundHandler         http.Handler
	methodNotAllowedHandler http.Handler

	strictSlash   bool
	implicitHead  bool
	patternPrefix string
}

const (
	headerAllow               = "Allow"
	headerContentLength       = "Content-Length"
	headerContentType         = "Content-Type"
	headerXContentTypeOptions = "X-Content-Type-Options"

	defaultNotFoundContentType         = "text/plain; charset=utf-8"
	defaultNotFoundXContentTypeOptions = "nosniff"
)

var (
	defaultNotFoundContentTypeHeader         = []string{defaultNotFoundContentType}
	defaultNotFoundXContentTypeOptionsHeader = []string{defaultNotFoundXContentTypeOptions}
	defaultNotFoundBody                      = []byte("404 page not found\n")
)

type pathEntry struct {
	methods *routeMethods
	child   *childRouter
}

type route struct {
	handler http.Handler
	pattern string
}

type routeRegistration struct {
	method      string
	anyMethod   bool
	pattern     string
	fullPattern string
	route       *route
}

type routeMethods struct {
	methods                 []string
	routes                  map[string]*route
	get                     *route
	post                    *route
	put                     *route
	patch                   *route
	delete                  *route
	head                    *route
	options                 *route
	anyRoute                *route
	allow                   string
	allowValues             []string
	allowImplicitHead       string
	allowImplicitHeadValues []string
	pattern                 string
}

type singleChildKind uint8

const (
	singleChildNone singleChildKind = iota
	singleChildStatic
	singleChildTailParam
)

type singleChildMatcher struct {
	kind      singleChildKind
	prefix    string
	paramName string
	child     *childRouter
}

func parseSingleChildMatcher(matchPattern string, child *childRouter) singleChildMatcher {
	if !isDynamicMatchPattern(matchPattern) {
		return singleChildMatcher{
			kind:   singleChildStatic,
			prefix: matchPattern,
			child:  child,
		}
	}

	lastSlash := strings.LastIndexByte(matchPattern, '/')
	if lastSlash < 0 {
		return singleChildMatcher{}
	}
	prefix := matchPattern[:lastSlash+1]
	seg := matchPattern[lastSlash+1:]
	if isDynamicMatchPattern(prefix) || len(seg) < 3 || seg[0] != '{' || seg[len(seg)-1] != '}' {
		return singleChildMatcher{}
	}
	name := seg[1 : len(seg)-1]
	if name[0] == '*' || strings.ContainsAny(name, "{}") {
		return singleChildMatcher{}
	}
	return singleChildMatcher{
		kind:      singleChildTailParam,
		prefix:    prefix,
		paramName: name,
		child:     child,
	}
}

func (m *singleChildMatcher) match(path string, params *match.Params) (*childRouter, string, bool) {
	switch m.kind {
	case singleChildStatic:
		if m.prefix == "/" {
			if path == "" || path[0] != '/' {
				return nil, "", false
			}
			if len(path) >= 2 && path[1] == '/' {
				return m.child, remainingChildPath(path, 2), true
			}
			return m.child, remainingChildPath(path, 1), true
		}
		n := len(m.prefix)
		if len(path) < n || path[:n] != m.prefix {
			return nil, "", false
		}
		if len(path) == n {
			return m.child, "/", true
		}
		if path[n] != '/' {
			return nil, "", false
		}
		if n+1 == len(path) {
			return m.child, "/", true
		}
		if path[n+1] == '/' {
			return m.child, remainingChildPath(path, n+2), true
		}
		return m.child, path[n:], true

	case singleChildTailParam:
		n := len(m.prefix)
		if len(path) <= n || path[:n] != m.prefix {
			return nil, "", false
		}
		tail := path[n:]
		slash := strings.IndexByte(tail, '/')
		if slash < 0 {
			params.Append(m.paramName, tail)
			return m.child, "/", true
		}
		if slash == 0 {
			return nil, "", false
		}
		params.Append(m.paramName, tail[:slash])
		sep := n + slash
		if sep+1 == len(path) {
			return m.child, "/", true
		}
		if path[sep+1] == '/' {
			return m.child, remainingChildPath(path, sep+2), true
		}
		return m.child, path[sep:], true
	}
	return nil, "", false
}

func (r *Router) registerChild(matchPattern string, child *childRouter) {
	if !r.hasSubRouters {
		r.singleChild = parseSingleChildMatcher(matchPattern, child)
		r.hasSubRouters = true
		return
	}
	r.singleChild = singleChildMatcher{}
}

type childRouter struct {
	router               *Router
	handler              http.Handler
	middleware           []Middleware
	mounted              bool
	pattern              string
	staticMountedHandler http.Handler
}

// New creates a [Router] with defaults suitable for a typical net/http
// application.
//
// By default:
//
//   - unmatched requests receive the same response as [http.NotFoundHandler];
//   - paths registered for a different method receive 405 Method Not Allowed;
//   - GET routes handle HEAD requests unless an explicit HEAD or any-method
//     route matches.
//
// Child routers and host routers copy the parent router's current settings when
// they are created.
func New() *Router {
	r := &Router{
		pathEntries:      make(map[string]*pathEntry),
		notFound:         defaultNotFoundHandler{},
		methodNotAllowed: defaultMethodNotAllowedHandler{},
		strictSlash:      true,
		implicitHead:     true,
	}
	r.compileFallbacks()
	return r
}

// SetNotFound sets the handler used when no host router, subrouter, mounted
// handler, or route matches a request.
//
// The handler runs through the router's current middleware stack.
//
// Passing nil leaves the router's existing not-found handler unchanged.
func (r *Router) SetNotFound(h http.Handler) {
	if h != nil {
		r.notFound = h
		r.compileFallbacks()
	}
}

// SetMethodNotAllowed sets the handler used when a request path matches a route
// pattern, but the request method was not registered for that pattern.
//
// Arc sets the Allow header before calling the handler. The handler runs
// through the router's current middleware stack.
//
// Passing nil leaves the router's existing method-not-allowed handler
// unchanged.
func (r *Router) SetMethodNotAllowed(h http.Handler) {
	if h != nil {
		r.methodNotAllowed = h
		r.compileFallbacks()
	}
}

// SetImplicitHead controls whether HEAD requests may use GET routes when no
// explicit HEAD or any-method route matches the same path.
//
// Implicit HEAD matching is enabled by default. Explicit HEAD and any-method
// routes take precedence when present.
func (r *Router) SetImplicitHead(enabled bool) {
	r.implicitHead = enabled
}

// SetStrictSlash controls whether route matching treats a trailing slash as
// significant.
//
// Strict slash matching is enabled by default. When disabled, a request path
// ending in "/" may match a route registered without that final slash:
//
//	r.SetStrictSlash(false)
//	r.Get("/users/{id}", getUser) // matches /users/42 and /users/42/
//
// Exact route matches still take precedence.
//
// Subrouters and host routers copy this setting when they are created. Later
// changes on the parent do not affect existing children.
func (r *Router) SetStrictSlash(strict bool) {
	r.strictSlash = strict
}

type defaultNotFoundHandler struct{}

func (defaultNotFoundHandler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	// Mirror http.NotFound without Header.Set or string-to-byte allocations.
	// The shared header value slices have len == cap == 1, so Header.Add
	// allocates a replacement slice instead of appending to shared storage.
	h := w.Header()
	delete(h, headerContentLength)
	h[headerContentType] = defaultNotFoundContentTypeHeader
	h[headerXContentTypeOptions] = defaultNotFoundXContentTypeOptionsHeader
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write(defaultNotFoundBody)
}

type defaultMethodNotAllowedHandler struct{}

func (defaultMethodNotAllowedHandler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// Use appends middleware to the router.
//
// Middleware applies only to routes, subrouters, host routers, and mounted
// handlers registered after the call to Use. Fallback handlers use the router's
// current middleware stack. This lets applications build separate sections of a
// router with different middleware stacks:
//
//	r.Get("/healthz", health) // no auth middleware
//
//	r.Use(requireAuth)
//	r.Get("/account", account) // uses requireAuth
//
// Middleware is executed in the order it is added. Use panics if any middleware
// is nil.
func (r *Router) Use(mw ...Middleware) {
	for _, m := range mw {
		if m == nil {
			panic("arc: nil middleware")
		}
		r.middleware = append(r.middleware, m)
	}
	r.compileFallbacks()
}

// ServeHTTP dispatches req to the best matching host router, route, subrouter,
// or mounted handler.
//
// Dispatch checks host routers first. Inside a host or ordinary router, routes,
// subrouters, and mounted handlers share one path matcher. The most specific
// path wins, so a direct route can handle a path below a subrouter or mounted
// prefix; other paths below that prefix are still owned by the child, including
// not-found and method-not-allowed handling.
//
// Route and subrouter matching uses req.URL.Path unless req.URL.RawPath
// preserves an escaped slash. In that case, Arc matches an internal decoded
// path where the escaped slash stays inside its segment and restores captured
// parameters before exposing them through [http.Request.PathValue]. Arc does
// not perform net/http.ServeMux path cleaning redirects.
//
// ServeHTTP satisfies [http.Handler]. It should usually be called by net/http
// rather than directly.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if !r.hasHosts && !r.hasDynamicPathPatterns && r.hasRoutes && (req.URL.RawPath == "" || !hasEscapedSlash(req.URL.RawPath)) {
		if entry := r.pathEntries[req.URL.Path]; entry != nil && entry.methods != nil {
			r.serveRouteMethodsNoParams(w, req, entry.methods)
			return
		}
		if !r.hasSubRouters && r.strictSlash {
			req.Pattern = ""
			r.notFoundHandler.ServeHTTP(w, req)
			return
		}
	}
	r.serveSlow(w, req)
}

func (r *Router) serveSlow(w http.ResponseWriter, req *http.Request) {
	path := req.URL.Path
	decodeParams := false
	if req.URL.RawPath != "" && hasEscapedSlash(req.URL.RawPath) {
		path, decodeParams = escapedSlashMatchPath(req)
	}
	var params match.Params
	if r.hasHosts && r.serveHost(w, req, path, &params, decodeParams) {
		return
	}
	if r.servePath(w, req, path, &params, decodeParams) {
		return
	}
	r.notFoundHandler.ServeHTTP(w, requestForHandler(req, &params, ""))
}

// serve dispatches req below r. Every routing level appends its captures to
// params, so that one buffer holds the parameters of the whole request. A
// deeper level's parameter has precedence over a parameter with the same name
// from an earlier level, because setPathValues writes them in order.
func (r *Router) serve(w http.ResponseWriter, req *http.Request, path string, params *match.Params, decodeParams bool) {
	if r.hasHosts && r.serveHost(w, req, path, params, decodeParams) {
		return
	}
	if r.servePath(w, req, path, params, decodeParams) {
		return
	}

	r.notFoundHandler.ServeHTTP(w, requestForHandler(req, params, ""))
}

func (r *Router) serveHost(w http.ResponseWriter, req *http.Request, path string, params *match.Params, decodeParams bool) bool {
	host := normalizeRequestHost(req.Host)
	if host == "" {
		return false
	}

	child, ok := r.hostRoutes.MatchAppend(host, params)
	if !ok {
		return false
	}

	child.serve(w, req, path, params, decodeParams)
	return true
}

func (r *Router) servePath(w http.ResponseWriter, req *http.Request, path string, params *match.Params, decodeParams bool) bool {
	var entry *pathEntry
	var ok bool
	// The captures of this level are the parameters at index base and above.
	base := params.Len()

	if r.hasRoutes {
		// A map lookup is substantially cheaper than walking the matcher. It is
		// sufficient when every registered pattern is literal. Dynamic routers
		// still use the matcher so that static and parameterized patterns keep
		// their normal precedence.
		if r.hasDynamicPathPatterns {
			entry, ok = r.matchPath(path, params)
		} else {
			entry, ok = r.pathEntries[path]
		}
		if ok && entry.methods != nil {
			if decodeParams {
				restoreParams(params, base)
			}
			r.serveRouteMethods(w, req, entry.methods, params)
			return true
		}

		if relaxedPath, relaxed := r.relaxedSlashPath(path); relaxed {
			if params.Len() != base {
				if r.serveRelaxedSlashWithScratch(w, req, relaxedPath, params, base, decodeParams) {
					return true
				}
			} else {
				var relaxedEntry *pathEntry
				var relaxedOK bool
				if r.hasDynamicPathPatterns {
					relaxedEntry, relaxedOK = r.matchPath(relaxedPath, params)
				} else {
					relaxedEntry, relaxedOK = r.pathEntries[relaxedPath]
				}
				if relaxedOK && relaxedEntry.methods != nil && !routePatternEndsInSlash(relaxedEntry.methods.pattern) {
					if decodeParams {
						restoreParams(params, base)
					}
					r.serveRouteMethods(w, req, relaxedEntry.methods, params)
					return true
				}
				params.Truncate(base)
			}
		}
	}

	if ok && entry.child != nil {
		if decodeParams {
			restoreParams(params, base)
		}
		entry.child.serve(w, req, "/", params, decodeParams)
		return true
	}

	if !r.hasSubRouters {
		return false
	}

	child, childPath, childOK := r.matchChildPrefix(path, params)
	if !childOK {
		return false
	}
	if decodeParams {
		restoreParams(params, base)
	}
	child.serve(w, req, childPath, params, decodeParams)
	return true
}

// matchPath appends the captured parameters to params. When the result is
// false, params is unchanged.
func (r *Router) matchPath(path string, params *match.Params) (*pathEntry, bool) {
	return r.compiledMatcher().MatchAppend(path, params)
}

func (r *Router) compiledMatcher() *match.Matcher[*pathEntry] {
	if compiled := r.compiledPathRoutes.Load(); compiled != nil {
		return compiled
	}
	return r.compilePathRoutesSlow()
}

func (r *Router) compilePathRoutesSlow() *match.Matcher[*pathEntry] {
	r.compileMu.Lock()
	defer r.compileMu.Unlock()
	if compiled := r.compiledPathRoutes.Load(); compiled != nil {
		return compiled
	}
	compiled := r.pathRoutes.Compile()
	r.compiledPathRoutes.Store(compiled)
	return compiled
}

// matchChildPrefix finds the subrouter or mounted handler that owns path. It
// appends the captures of the matched prefix to params and returns the path
// that remains for the child. When the result is false, params is unchanged.
func (r *Router) matchChildPrefix(path string, params *match.Params) (*childRouter, string, bool) {
	if r.singleChild.kind != singleChildNone {
		return r.singleChild.match(path, params)
	}

	base := params.Len()

	mount, rest, ok := r.compiledMatcher().MatchPrefixAppend(path, params)
	if ok && mount.child != nil {
		return mount.child, rest, true
	}
	params.Truncate(base)

	for end := len(path); ; {
		slash := strings.LastIndexByte(path[:end], '/')
		if slash < 0 {
			return nil, "", false
		}

		prefix := path[:slash]
		if slash == 0 {
			prefix = "/"
		}

		entry, ok := r.matchPath(prefix, params)
		if ok && entry.child != nil {
			return entry.child, childPrefixRest(path, prefix), true
		}
		params.Truncate(base)

		if slash == 0 {
			return nil, "", false
		}
		end = slash
	}
}

func childPrefixRest(path, prefix string) string {
	if prefix == "/" {
		return remainingChildPath(path, 1)
	}
	if len(prefix) >= len(path) {
		return "/"
	}
	if path[len(prefix)] != '/' {
		return "/"
	}
	return remainingChildPath(path, len(prefix)+1)
}

func remainingChildPath(path string, index int) string {
	// Callers pass index as the first byte after a matched child prefix, so it is
	// always at least 1.
	if index < 0 || index > len(path) || index == len(path) {
		return "/"
	}
	if path[index] == '/' {
		if index == 1 && len(path) > 1 && path[0] == '/' {
			return "/" + path[index+1:]
		}
		return path[index:]
	}
	return path[index-1:]
}

func (r *Router) serveRelaxedSlashWithScratch(w http.ResponseWriter, req *http.Request, relaxedPath string, params *match.Params, base int, decodeParams bool) bool {
	// The first lookup matched a subrouter and its captures must
	// stay in params in case the relaxed lookup is not used. Match
	// the relaxed path into a separate buffer.
	var scratch match.Params
	for i := 0; i < base; i++ {
		param := params.At(i)
		scratch.Append(param.Key, param.Val)
	}
	var relaxedEntry *pathEntry
	var relaxedOK bool
	if r.hasDynamicPathPatterns {
		relaxedEntry, relaxedOK = r.matchPath(relaxedPath, &scratch)
	} else {
		relaxedEntry, relaxedOK = r.pathEntries[relaxedPath]
	}
	if relaxedOK && relaxedEntry.methods != nil && !routePatternEndsInSlash(relaxedEntry.methods.pattern) {
		if decodeParams {
			restoreParams(&scratch, base)
		}
		r.serveRouteMethods(w, req, relaxedEntry.methods, &scratch)
		return true
	}
	return false
}

func (r *Router) serveRouteMethods(w http.ResponseWriter, req *http.Request, methods *routeMethods, params *match.Params) {
	route := methods.routeFor(req.Method, r.implicitHead)
	if route == nil {
		r.setAllowHeader(w, methods)
		r.methodNotAllowedHandler.ServeHTTP(w, requestForHandler(req, params, methods.pattern))
		return
	}

	route.handler.ServeHTTP(w, requestForHandler(req, params, route.pattern))
}

func (r *Router) serveRouteMethodsNoParams(w http.ResponseWriter, req *http.Request, methods *routeMethods) {
	route := methods.routeFor(req.Method, r.implicitHead)
	if route == nil {
		r.setAllowHeader(w, methods)
		req.Pattern = methods.pattern
		r.methodNotAllowedHandler.ServeHTTP(w, req)
		return
	}

	req.Pattern = route.pattern
	route.handler.ServeHTTP(w, req)
}

func (r *Router) setAllowHeader(w http.ResponseWriter, methods *routeMethods) {
	if _, ok := r.methodNotAllowed.(defaultMethodNotAllowedHandler); ok {
		// Header.Set allocates a one-element slice; the cached header value has
		// len == cap == 1, so Header.Add allocates a replacement slice.
		w.Header()[headerAllow] = methods.allowHeaderValues(r.implicitHead)
		return
	}
	w.Header().Set(headerAllow, methods.allowHeader(r.implicitHead))
}

func (r *Router) relaxedSlashPath(path string) (string, bool) {
	if r.strictSlash || len(path) <= 1 || path[len(path)-1] != '/' {
		return "", false
	}
	return path[:len(path)-1], true
}

func routePatternEndsInSlash(pattern string) bool {
	return len(pattern) > 0 && pattern[len(pattern)-1] == '/'
}

func joinPatterns(prefix, pattern string) string {
	if prefix == "" || prefix == "/" {
		return pattern
	}
	if pattern == "" {
		return prefix
	}
	if pattern == "/" {
		return prefix + "/"
	}
	if pattern[0] == '/' {
		return prefix + pattern
	}
	return prefix + "/" + pattern
}

func (r *Router) insertRoute(reg routeRegistration) error {
	return insertRouteRegistration(r, reg)
}

// compilePathRoutes invalidates compiledPathRoutes after a change to pathRoutes
// so it is rebuilt lazily on the first lookup that needs it.
func (r *Router) compilePathRoutes() {
	r.compiledPathRoutes.Store(nil)
}

func (r *Router) ensurePathEntries(capHint int) {
	if r.pathEntries == nil {
		r.pathEntries = make(map[string]*pathEntry, capHint)
	}
}

func insertRouteRegistration(r *Router, reg routeRegistration) error {
	if err := validateUniqueParamNames(reg.pattern); err != nil {
		return err
	}

	entry := r.pathEntries[reg.pattern]
	if entry == nil {
		r.ensurePathEntries(1)
		entry = &pathEntry{}
		if err := r.pathRoutes.TryInsert(reg.pattern, entry); err != nil {
			return err
		}
		r.pathEntries[reg.pattern] = entry
		if isDynamicMatchPattern(reg.pattern) {
			r.hasDynamicPathPatterns = true
		}
		r.compilePathRoutes()
	}

	if entry.methods == nil {
		entry.methods = &routeMethods{pattern: reg.fullPattern}
	}

	if err := entry.methods.addRoute(reg); err != nil {
		return err
	}

	r.hasRoutes = true
	return nil
}

type childPathRegistration struct {
	pattern string
	child   *childRouter
}

type childPathRegistrationSet struct {
	entries [2]childPathRegistration
	count   int
}

type pendingChildPathEntry struct {
	pattern string
	child   *childRouter
	entry   *pathEntry
	new     bool
}

func (r *Router) insertChildPathEntries(regs childPathRegistrationSet) error {
	if r.canInsertStaticChildPathEntries(regs) {
		return r.insertStaticChildPathEntries(regs)
	}

	return r.insertTransactionalChildPathEntries(regs)
}

func (r *Router) canInsertStaticChildPathEntries(regs childPathRegistrationSet) bool {
	if r.hasDynamicPathPatterns {
		return false
	}
	for i := 0; i < regs.count; i++ {
		reg := regs.entries[i]
		if isDynamicMatchPattern(reg.pattern) {
			return false
		}
	}
	return true
}

// When the matcher contains only literal patterns, new literal patterns can
// only conflict by exact duplicate, so the static path can validate with
// pathEntries and commit directly. Dynamic patterns use the cloned matcher
// transaction below.
func (r *Router) insertStaticChildPathEntries(regs childPathRegistrationSet) error {
	var pending [2]pendingChildPathEntry
	pendingCount := 0

	for i := 0; i < regs.count; i++ {
		reg := regs.entries[i]
		if i == 1 && reg.pattern == regs.entries[0].pattern {
			return &match.ConflictError{Route: reg.pattern, With: reg.pattern}
		}

		entry := r.pathEntries[reg.pattern]
		if entry != nil {
			if entry.child != nil {
				return &match.ConflictError{Route: reg.pattern, With: reg.pattern}
			}
			pending[pendingCount] = pendingChildPathEntry{
				pattern: reg.pattern,
				child:   reg.child,
				entry:   entry,
			}
			pendingCount++
			continue
		}

		pending[pendingCount] = pendingChildPathEntry{
			pattern: reg.pattern,
			entry: &pathEntry{
				child: reg.child,
			},
			new: true,
		}
		pendingCount++
	}

	r.ensurePathEntries(pendingCount)
	// Deferred, because an insert error can leave an earlier pattern registered.
	defer r.compilePathRoutes()
	for i := 0; i < pendingCount; i++ {
		entry := pending[i]
		if entry.new {
			if err := r.pathRoutes.TryInsert(entry.pattern, entry.entry); err != nil {
				return err
			}
			r.pathEntries[entry.pattern] = entry.entry
			continue
		}
		entry.entry.child = entry.child
	}

	return nil
}

func (r *Router) insertTransactionalChildPathEntries(regs childPathRegistrationSet) error {
	var pending [2]pendingChildPathEntry
	pendingCount := 0
	var nextRoutes match.Router[*pathEntry]
	routesCloned := false

	for i := 0; i < regs.count; i++ {
		reg := regs.entries[i]
		if i == 1 && reg.pattern == regs.entries[0].pattern {
			return &match.ConflictError{Route: reg.pattern, With: reg.pattern}
		}

		entry := r.pathEntries[reg.pattern]
		if entry != nil {
			if entry.child != nil {
				return &match.ConflictError{Route: reg.pattern, With: reg.pattern}
			}
			pending[pendingCount] = pendingChildPathEntry{
				pattern: reg.pattern,
				child:   reg.child,
				entry:   entry,
			}
			pendingCount++
			continue
		}

		entry = &pathEntry{
			child: reg.child,
		}
		if !routesCloned {
			nextRoutes = r.pathRoutes.Clone()
			routesCloned = true
		}
		if err := nextRoutes.TryInsert(reg.pattern, entry); err != nil {
			return err
		}
		pending[pendingCount] = pendingChildPathEntry{
			pattern: reg.pattern,
			entry:   entry,
			new:     true,
		}
		pendingCount++
	}

	if routesCloned {
		r.pathRoutes = nextRoutes
	}
	r.ensurePathEntries(pendingCount)

	for i := 0; i < pendingCount; i++ {
		entry := pending[i]
		if entry.new {
			r.pathEntries[entry.pattern] = entry.entry
			if isDynamicMatchPattern(entry.pattern) {
				r.hasDynamicPathPatterns = true
			}
			continue
		}
		entry.entry.child = entry.child
	}
	if routesCloned {
		r.compilePathRoutes()
	}

	return nil
}

func isDynamicMatchPattern(pattern string) bool {
	return strings.ContainsAny(pattern, "{}")
}

func (m *routeMethods) addRoute(reg routeRegistration) error {
	if reg.anyMethod {
		if m.anyRoute != nil {
			return &match.ConflictError{Route: reg.pattern, With: reg.pattern}
		}
		m.anyRoute = reg.route
		return nil
	}

	if m.routeForMethod(reg.method) != nil {
		return &match.ConflictError{Route: reg.pattern, With: reg.pattern}
	}

	m.setRouteForMethod(reg.method, reg.route)
	m.add(reg.method)
	return nil
}

func (m *routeMethods) routeFor(method string, implicitHead bool) *route {
	if route := m.routeForMethod(method); route != nil {
		return route
	}
	if m.anyRoute != nil {
		return m.anyRoute
	}
	if method == http.MethodHead && implicitHead {
		return m.get
	}
	return nil
}

func (m *routeMethods) routeForMethod(method string) *route {
	switch method {
	case http.MethodGet:
		return m.get
	case http.MethodPost:
		return m.post
	case http.MethodPut:
		return m.put
	case http.MethodPatch:
		return m.patch
	case http.MethodDelete:
		return m.delete
	case http.MethodHead:
		return m.head
	case http.MethodOptions:
		return m.options
	default:
		return m.routes[method]
	}
}

func (m *routeMethods) setRouteForMethod(method string, rt *route) {
	switch method {
	case http.MethodGet:
		m.get = rt
	case http.MethodPost:
		m.post = rt
	case http.MethodPut:
		m.put = rt
	case http.MethodPatch:
		m.patch = rt
	case http.MethodDelete:
		m.delete = rt
	case http.MethodHead:
		m.head = rt
	case http.MethodOptions:
		m.options = rt
	default:
		if m.routes == nil {
			m.routes = make(map[string]*route)
		}
		m.routes[method] = rt
	}
}

func (m *routeMethods) add(method string) {
	i := sort.SearchStrings(m.methods, method)
	if i < len(m.methods) && m.methods[i] == method {
		return
	}

	m.methods = append(m.methods, "")
	copy(m.methods[i+1:], m.methods[i:])
	m.methods[i] = method
	m.updateAllowHeaders()
}

func (m *routeMethods) updateAllowHeaders() {
	m.allow = strings.Join(m.methods, ", ")
	m.allowValues = []string{m.allow}
	m.allowImplicitHead = m.allow
	m.allowImplicitHeadValues = m.allowValues

	if !m.has(http.MethodGet) || m.has(http.MethodHead) {
		return
	}

	i := sort.SearchStrings(m.methods, http.MethodHead)
	methods := make([]string, len(m.methods)+1)
	copy(methods, m.methods[:i])
	methods[i] = http.MethodHead
	copy(methods[i+1:], m.methods[i:])
	m.allowImplicitHead = strings.Join(methods, ", ")
	m.allowImplicitHeadValues = []string{m.allowImplicitHead}
}

func (m *routeMethods) allowHeader(implicitHead bool) string {
	if implicitHead {
		return m.allowImplicitHead
	}
	return m.allow
}

func (m *routeMethods) allowHeaderValues(implicitHead bool) []string {
	if implicitHead {
		return m.allowImplicitHeadValues
	}
	return m.allowValues
}

func (m *routeMethods) has(method string) bool {
	i := sort.SearchStrings(m.methods, method)
	return i < len(m.methods) && m.methods[i] == method
}

func compose(h http.Handler, middleware []Middleware) http.Handler {
	for i := len(middleware) - 1; i >= 0; i-- {
		if middleware[i] == nil {
			continue
		}
		h = middleware[i](h)
	}
	return h
}

func serveWithMiddleware(w http.ResponseWriter, req *http.Request, h http.Handler, middleware []Middleware) {
	if len(middleware) == 0 {
		h.ServeHTTP(w, req)
		return
	}
	// Mount dispatch state is carried on the call stack, so the final handler is
	// request-specific.
	compose(h, middleware).ServeHTTP(w, req)
}

func (r *Router) compileFallbacks() {
	r.notFoundHandler = compose(r.notFound, r.middleware)
	r.methodNotAllowedHandler = compose(r.methodNotAllowed, r.middleware)
}

func newChildRouter(parent *Router) *childRouter {
	r := New()
	r.SetNotFound(parent.notFound)
	r.SetMethodNotAllowed(parent.methodNotAllowed)
	r.SetStrictSlash(parent.strictSlash)
	r.SetImplicitHead(parent.implicitHead)
	r.patternPrefix = parent.patternPrefix
	r.middleware = slices.Clone(parent.middleware)
	r.compileFallbacks()
	return &childRouter{
		router: r,
	}
}

func (c *childRouter) serve(w http.ResponseWriter, req *http.Request, path string, params *match.Params, decodeParams bool) {
	if c.mounted {
		req.Pattern = c.pattern
		if params.Len() != 0 {
			setPathValues(req, params)
		}
		if !decodeParams && c.staticMountedHandler != nil {
			c.staticMountedHandler.ServeHTTP(w, req)
			return
		}
		mountPath := path
		rawMountPath := ""
		if decodeParams {
			rawMountPath = escapedSlashRawPath(mountPath)
			mountPath = decodedMatchPath(mountPath)
		}
		if len(c.middleware) == 0 {
			serveWithURLPath(w, req, c.handler, mountPath, rawMountPath)
			return
		}
		final := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			serveWithURLPath(w, req, c.handler, mountPath, rawMountPath)
		})
		serveWithMiddleware(w, req, final, c.middleware)
		return
	}

	c.router.serve(w, req, path, params, decodeParams)
}

func requestForHandler(req *http.Request, params *match.Params, pattern string) *http.Request {
	req.Pattern = pattern
	if params.Len() != 0 {
		setPathValues(req, params)
	}
	return req
}

type staticMountHandler struct {
	prefix  string
	handler http.Handler
}

func (h staticMountHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	serveWithURLPath(w, req, h.handler, childPrefixRest(req.URL.Path, h.prefix), "")
}

func serveWithURLPath(w http.ResponseWriter, req *http.Request, h http.Handler, path, rawPath string) {
	if req.URL.Path == path && (rawPath == "" || req.URL.RawPath == rawPath) {
		h.ServeHTTP(w, req)
		return
	}

	oldPath := req.URL.Path
	oldRawPath := req.URL.RawPath
	req.URL.Path = path
	req.URL.RawPath = rawPath
	defer func() {
		req.URL.Path = oldPath
		req.URL.RawPath = oldRawPath
	}()
	h.ServeHTTP(w, req)
}

var validRawPathBytes = [256]bool{
	'a': true, 'b': true, 'c': true, 'd': true, 'e': true, 'f': true, 'g': true, 'h': true,
	'i': true, 'j': true, 'k': true, 'l': true, 'm': true, 'n': true, 'o': true, 'p': true,
	'q': true, 'r': true, 's': true, 't': true, 'u': true, 'v': true, 'w': true, 'x': true,
	'y': true, 'z': true,
	'A': true, 'B': true, 'C': true, 'D': true, 'E': true, 'F': true, 'G': true, 'H': true,
	'I': true, 'J': true, 'K': true, 'L': true, 'M': true, 'N': true, 'O': true, 'P': true,
	'Q': true, 'R': true, 'S': true, 'T': true, 'U': true, 'V': true, 'W': true, 'X': true,
	'Y': true, 'Z': true,
	'0': true, '1': true, '2': true, '3': true, '4': true, '5': true, '6': true, '7': true,
	'8': true, '9': true,
	'-': true, '_': true, '.': true, '~': true,
	'!': true, '$': true, '&': true, '\'': true, '(': true, ')': true, '*': true, '+': true,
	',': true, ';': true, '=': true, ':': true, '@': true, '[': true, ']': true, '/': true,
}

var hexValues = [256]byte{
	0x00: 0xff, 0x01: 0xff, 0x02: 0xff, 0x03: 0xff, 0x04: 0xff, 0x05: 0xff, 0x06: 0xff, 0x07: 0xff,
	0x08: 0xff, 0x09: 0xff, 0x0a: 0xff, 0x0b: 0xff, 0x0c: 0xff, 0x0d: 0xff, 0x0e: 0xff, 0x0f: 0xff,
	0x10: 0xff, 0x11: 0xff, 0x12: 0xff, 0x13: 0xff, 0x14: 0xff, 0x15: 0xff, 0x16: 0xff, 0x17: 0xff,
	0x18: 0xff, 0x19: 0xff, 0x1a: 0xff, 0x1b: 0xff, 0x1c: 0xff, 0x1d: 0xff, 0x1e: 0xff, 0x1f: 0xff,
	0x20: 0xff, 0x21: 0xff, 0x22: 0xff, 0x23: 0xff, 0x24: 0xff, 0x25: 0xff, 0x26: 0xff, 0x27: 0xff,
	0x28: 0xff, 0x29: 0xff, 0x2a: 0xff, 0x2b: 0xff, 0x2c: 0xff, 0x2d: 0xff, 0x2e: 0xff, 0x2f: 0xff,
	'0': 0, '1': 1, '2': 2, '3': 3, '4': 4, '5': 5, '6': 6, '7': 7, '8': 8, '9': 9,
	0x3a: 0xff, 0x3b: 0xff, 0x3c: 0xff, 0x3d: 0xff, 0x3e: 0xff, 0x3f: 0xff, 0x40: 0xff,
	'A': 10, 'B': 11, 'C': 12, 'D': 13, 'E': 14, 'F': 15,
	0x47: 0xff, 0x48: 0xff, 0x49: 0xff, 0x4a: 0xff, 0x4b: 0xff, 0x4c: 0xff, 0x4d: 0xff, 0x4e: 0xff,
	0x4f: 0xff, 0x50: 0xff, 0x51: 0xff, 0x52: 0xff, 0x53: 0xff, 0x54: 0xff, 0x55: 0xff, 0x56: 0xff,
	0x57: 0xff, 0x58: 0xff, 0x59: 0xff, 0x5a: 0xff, 0x5b: 0xff, 0x5c: 0xff, 0x5d: 0xff, 0x5e: 0xff,
	0x5f: 0xff, 0x60: 0xff,
	'a': 10, 'b': 11, 'c': 12, 'd': 13, 'e': 14, 'f': 15,
	0x67: 0xff, 0x68: 0xff, 0x69: 0xff, 0x6a: 0xff, 0x6b: 0xff, 0x6c: 0xff, 0x6d: 0xff, 0x6e: 0xff,
	0x6f: 0xff, 0x70: 0xff, 0x71: 0xff, 0x72: 0xff, 0x73: 0xff, 0x74: 0xff, 0x75: 0xff, 0x76: 0xff,
	0x77: 0xff, 0x78: 0xff, 0x79: 0xff, 0x7a: 0xff, 0x7b: 0xff, 0x7c: 0xff, 0x7d: 0xff, 0x7e: 0xff,
	0x7f: 0xff, 0x80: 0xff, 0x81: 0xff, 0x82: 0xff, 0x83: 0xff, 0x84: 0xff, 0x85: 0xff, 0x86: 0xff,
	0x87: 0xff, 0x88: 0xff, 0x89: 0xff, 0x8a: 0xff, 0x8b: 0xff, 0x8c: 0xff, 0x8d: 0xff, 0x8e: 0xff,
	0x8f: 0xff, 0x90: 0xff, 0x91: 0xff, 0x92: 0xff, 0x93: 0xff, 0x94: 0xff, 0x95: 0xff, 0x96: 0xff,
	0x97: 0xff, 0x98: 0xff, 0x99: 0xff, 0x9a: 0xff, 0x9b: 0xff, 0x9c: 0xff, 0x9d: 0xff, 0x9e: 0xff,
	0x9f: 0xff, 0xa0: 0xff, 0xa1: 0xff, 0xa2: 0xff, 0xa3: 0xff, 0xa4: 0xff, 0xa5: 0xff, 0xa6: 0xff,
	0xa7: 0xff, 0xa8: 0xff, 0xa9: 0xff, 0xaa: 0xff, 0xab: 0xff, 0xac: 0xff, 0xad: 0xff, 0xae: 0xff,
	0xaf: 0xff, 0xb0: 0xff, 0xb1: 0xff, 0xb2: 0xff, 0xb3: 0xff, 0xb4: 0xff, 0xb5: 0xff, 0xb6: 0xff,
	0xb7: 0xff, 0xb8: 0xff, 0xb9: 0xff, 0xba: 0xff, 0xbb: 0xff, 0xbc: 0xff, 0xbd: 0xff, 0xbe: 0xff,
	0xbf: 0xff, 0xc0: 0xff, 0xc1: 0xff, 0xc2: 0xff, 0xc3: 0xff, 0xc4: 0xff, 0xc5: 0xff, 0xc6: 0xff,
	0xc7: 0xff, 0xc8: 0xff, 0xc9: 0xff, 0xca: 0xff, 0xcb: 0xff, 0xcc: 0xff, 0xcd: 0xff, 0xce: 0xff,
	0xcf: 0xff, 0xd0: 0xff, 0xd1: 0xff, 0xd2: 0xff, 0xd3: 0xff, 0xd4: 0xff, 0xd5: 0xff, 0xd6: 0xff,
	0xd7: 0xff, 0xd8: 0xff, 0xd9: 0xff, 0xda: 0xff, 0xdb: 0xff, 0xdc: 0xff, 0xdd: 0xff, 0xde: 0xff,
	0xdf: 0xff, 0xe0: 0xff, 0xe1: 0xff, 0xe2: 0xff, 0xe3: 0xff, 0xe4: 0xff, 0xe5: 0xff, 0xe6: 0xff,
	0xe7: 0xff, 0xe8: 0xff, 0xe9: 0xff, 0xea: 0xff, 0xeb: 0xff, 0xec: 0xff, 0xed: 0xff, 0xee: 0xff,
	0xef: 0xff, 0xf0: 0xff, 0xf1: 0xff, 0xf2: 0xff, 0xf3: 0xff, 0xf4: 0xff, 0xf5: 0xff, 0xf6: 0xff,
	0xf7: 0xff, 0xf8: 0xff, 0xf9: 0xff, 0xfa: 0xff, 0xfb: 0xff, 0xfc: 0xff, 0xfd: 0xff, 0xfe: 0xff,
	0xff: 0xff,
}

// escapedSlashMatchPath validates RawPath against Path (preserving net/url's
// hint semantics) and marks escaped slashes in a single pass.
func escapedSlashMatchPath(req *http.Request) (string, bool) {
	path := req.URL.Path
	rawPath := req.URL.RawPath

	var stackBuf [128]byte
	buf := stackBuf[:0]
	decodedStart := 0
	pathIndex := 0
	marked := false
	escapeMarkers := false

	for i := 0; i < len(rawPath); i++ {
		c := rawPath[i]
		if c != '%' {
			if !validRawPathBytes[c] || pathIndex >= len(path) || path[pathIndex] != c {
				return path, false
			}
			pathIndex++
			continue
		}

		if i+2 >= len(rawPath) {
			return path, false
		}
		hi := hexValues[rawPath[i+1]]
		lo := hexValues[rawPath[i+2]]
		if (hi|lo)&0x80 != 0 {
			return path, false
		}
		decoded := hi<<4 | lo
		if pathIndex >= len(path) || path[pathIndex] != decoded {
			return path, false
		}
		i += 2

		if decoded == escapedSlashMarker {
			escapeMarkers = true
		}
		if decoded == '/' {
			if !marked {
				if len(path)+1 > len(stackBuf) {
					buf = make([]byte, 0, len(path)+1)
				}
				marked = true
			}
			buf = appendDecodedMatchChunk(buf, path[decodedStart:pathIndex], escapeMarkers)
			buf = append(buf, escapedSlashMarker, escapedSlashCode)
			pathIndex++
			decodedStart = pathIndex
		} else {
			pathIndex++
		}
	}

	if pathIndex != len(path) || !marked {
		return path, false
	}
	buf = appendDecodedMatchChunk(buf, path[decodedStart:], escapeMarkers)
	return string(buf), true
}

func appendDecodedMatchChunk(dst []byte, s string, escapeMarkers bool) []byte {
	if !escapeMarkers {
		return append(dst, s...)
	}
	for i := 0; i < len(s); i++ {
		if s[i] == escapedSlashMarker {
			dst = append(dst, escapedSlashMarker, escapedSlashMarker)
		} else {
			dst = append(dst, s[i])
		}
	}
	return dst
}

func hasEscapedSlash(path string) bool {
	for i := 0; i+2 < len(path); {
		idx := strings.IndexByte(path[i:], '%')
		if idx < 0 {
			return false
		}
		i += idx
		if i+2 >= len(path) {
			return false
		}
		if path[i+1] == '2' && (path[i+2] == 'f' || path[i+2] == 'F') {
			return true
		}
		i++
	}
	return false
}

func markEscapedSlashes(decoded, escaped string) (string, bool) {
	var b strings.Builder
	decodedStart := 0
	decodedIndex := 0
	marked := false
	escapeMarkers := false

	for i := 0; i < len(escaped); {
		idx := strings.IndexByte(escaped[i:], '%')
		if idx < 0 {
			break
		}
		decodedIndex += idx
		i += idx
		if i+2 >= len(escaped) {
			break
		}

		if escaped[i+1] == '0' && escaped[i+2] == '0' {
			escapeMarkers = true
		}
		if escaped[i+1] == '2' && (escaped[i+2] == 'f' || escaped[i+2] == 'F') {
			if !marked {
				b.Grow(len(decoded) + 1)
				marked = true
			}
			writeDecodedMatchChunk(&b, decoded[decodedStart:decodedIndex], escapeMarkers)
			b.WriteByte(escapedSlashMarker)
			b.WriteByte(escapedSlashCode)
			decodedIndex++
			decodedStart = decodedIndex
		} else {
			decodedIndex++
		}
		i += 3
	}

	if !marked {
		return decoded, false
	}
	writeDecodedMatchChunk(&b, decoded[decodedStart:], escapeMarkers)
	return b.String(), true
}

func writeDecodedMatchChunk(b *strings.Builder, s string, escapeMarkers bool) {
	if !escapeMarkers {
		b.WriteString(s)
		return
	}
	for i := 0; i < len(s); i++ {
		if s[i] == escapedSlashMarker {
			b.WriteByte(escapedSlashMarker)
			b.WriteByte(escapedSlashMarker)
		} else {
			b.WriteByte(s[i])
		}
	}
}

// normalizePercentEncodedPattern decodes percent-encoded bytes in literal
// pattern text. Parameter syntax is router grammar, so escapes inside params are
// left alone; decoded slashes use the internal marker to stay within a segment.
func normalizePercentEncodedPattern(pattern string) string {
	if strings.IndexByte(pattern, '%') < 0 {
		return pattern
	}

	var b strings.Builder
	b.Grow(len(pattern))
	inParam := false
	decoded := false
	for i := 0; i < len(pattern); {
		if inParam {
			b.WriteByte(pattern[i])
			if pattern[i] == '{' && i+1 < len(pattern) && pattern[i+1] == '{' {
				b.WriteByte(pattern[i+1])
				i += 2
				continue
			}
			if pattern[i] == '}' {
				if i+1 < len(pattern) && pattern[i+1] == '}' {
					b.WriteByte(pattern[i+1])
					i += 2
					continue
				}
				inParam = false
			}
			i++
			continue
		}

		switch pattern[i] {
		case '{':
			b.WriteByte(pattern[i])
			if i+1 < len(pattern) && pattern[i+1] == '{' {
				b.WriteByte(pattern[i+1])
				i += 2
				continue
			}
			inParam = true
			i++
		case '}':
			b.WriteByte(pattern[i])
			if i+1 < len(pattern) && pattern[i+1] == '}' {
				b.WriteByte(pattern[i+1])
				i += 2
				continue
			}
			i++
		case '%':
			if i+2 >= len(pattern) {
				b.WriteByte(pattern[i])
				i++
				continue
			}
			hi, ok := fromHex(pattern[i+1])
			if !ok {
				b.WriteByte(pattern[i])
				i++
				continue
			}
			lo, ok := fromHex(pattern[i+2])
			if !ok {
				b.WriteByte(pattern[i])
				i++
				continue
			}
			decoded = true
			writePatternByte(&b, hi<<4|lo)
			i += 3
		default:
			if pattern[i] == escapedSlashMarker {
				b.WriteByte(escapedSlashMarker)
				b.WriteByte(escapedSlashMarker)
			} else {
				b.WriteByte(pattern[i])
			}
			i++
		}
	}
	if !decoded {
		return pattern
	}
	return b.String()
}

func validateUniqueParamNames(pattern string) error {
	var seenNames [8]string
	seenCount := 0
	var seenMap map[string]struct{}
	paramsInSegment := 0

	for i := 0; i < len(pattern); {
		switch pattern[i] {
		case '/':
			paramsInSegment = 0
			i++
		case '{':
			if i+1 < len(pattern) && pattern[i+1] == '{' {
				i += 2
				continue
			}

			end, err := findPatternParamEnd(pattern, i+1)
			if err != nil {
				return err
			}
			name := unescapePatternParamName(pattern[i+1 : end])
			if name == "" {
				return match.ErrInvalidParam
			}

			paramsInSegment++
			if paramsInSegment > 1 {
				return match.ErrInvalidParamSegment
			}

			if name[0] == '*' {
				name = name[1:]
				if name == "" {
					return match.ErrInvalidParam
				}
				if end+1 != len(pattern) {
					return match.ErrInvalidCatchAll
				}
			}

			if seenMap != nil {
				if _, ok := seenMap[name]; ok {
					return ErrDuplicateParamName
				}
				seenMap[name] = struct{}{}
			} else {
				for j := 0; j < seenCount; j++ {
					if seenNames[j] == name {
						return ErrDuplicateParamName
					}
				}
				if seenCount < len(seenNames) {
					seenNames[seenCount] = name
					seenCount++
				} else {
					seenMap = make(map[string]struct{}, seenCount+1)
					for _, seenName := range seenNames {
						seenMap[seenName] = struct{}{}
					}
					seenMap[name] = struct{}{}
				}
			}
			i = end + 1
		case '}':
			if i+1 < len(pattern) && pattern[i+1] == '}' {
				i += 2
				continue
			}
			return match.ErrInvalidParam
		default:
			i++
		}
	}

	return nil
}

func validateHTTPPathPattern(pattern string) error {
	if pattern == "" || pattern[0] != '/' {
		return ErrInvalidPathPattern
	}
	return nil
}

func patternHasFinalCatchAll(pattern string) bool {
	finalCatchAll := false
	for i := 0; i < len(pattern); {
		switch pattern[i] {
		case '{':
			if i+1 < len(pattern) && pattern[i+1] == '{' {
				i += 2
				continue
			}
			end, err := findPatternParamEnd(pattern, i+1)
			if err != nil {
				return false
			}
			name := unescapePatternParamName(pattern[i+1 : end])
			finalCatchAll = len(name) > 1 && name[0] == '*' && end+1 == len(pattern)
			i = end + 1
		case '}':
			if i+1 < len(pattern) && pattern[i+1] == '}' {
				i += 2
				continue
			}
			return false
		default:
			i++
		}
	}
	return finalCatchAll
}

func findPatternParamEnd(pattern string, start int) (int, error) {
	for i := start; i < len(pattern); i++ {
		switch pattern[i] {
		case '{':
			if i+1 < len(pattern) && pattern[i+1] == '{' {
				i++
				continue
			}
		case '}':
			if i+1 < len(pattern) && pattern[i+1] == '}' {
				i++
				continue
			}
			if i == start || pattern[i-1] == '*' {
				return 0, match.ErrInvalidParam
			}
			return i, nil
		case '/':
			return 0, match.ErrInvalidParam
		case '*':
			if i != start {
				return 0, match.ErrInvalidParam
			}
			if i+1 == len(pattern) || pattern[i+1] == '}' {
				return 0, match.ErrInvalidParam
			}
		}
	}

	return 0, match.ErrInvalidParam
}

func unescapePatternParamName(s string) string {
	for i := 0; i < len(s); i++ {
		if i+1 < len(s) && ((s[i] == '{' && s[i+1] == '{') || (s[i] == '}' && s[i+1] == '}')) {
			var b strings.Builder
			b.Grow(len(s) - 1)
			b.WriteString(s[:i])
			for ; i < len(s); i++ {
				if i+1 < len(s) && ((s[i] == '{' && s[i+1] == '{') || (s[i] == '}' && s[i+1] == '}')) {
					b.WriteByte(s[i])
					i++
					continue
				}
				b.WriteByte(s[i])
			}
			return b.String()
		}
	}

	return s
}

func writePatternByte(b *strings.Builder, c byte) {
	switch c {
	case '{':
		b.WriteString("{{")
	case '}':
		b.WriteString("}}")
	default:
		writeMatchByte(b, c)
	}
}

func writeMatchByte(b *strings.Builder, c byte) {
	switch c {
	case '/':
		b.WriteByte(escapedSlashMarker)
		b.WriteByte(escapedSlashCode)
	case escapedSlashMarker:
		b.WriteByte(escapedSlashMarker)
		b.WriteByte(escapedSlashMarker)
	default:
		b.WriteByte(c)
	}
}

func fromHex(c byte) (byte, bool) {
	v := hexValues[c]
	if v == 0xff {
		return 0, false
	}
	return v, true
}

func restoreEscapedSlash(path string) string {
	restored, ok := restoreEscapedSlashValue(path)
	if !ok {
		return path
	}
	return restored
}

func restoreEscapedSlashValue(path string) (string, bool) {
	first := strings.IndexByte(path, escapedSlashMarker)
	if first < 0 {
		return path, false
	}

	return restoreEscapedSlashFrom(path, first), true
}

func restoreEscapedSlashFrom(path string, first int) string {
	var stackBuf [64]byte
	var buf []byte
	if len(path) <= len(stackBuf) {
		buf = stackBuf[:0]
	} else {
		buf = make([]byte, 0, len(path))
	}
	buf = append(buf, path[:first]...)
	for i := first; i < len(path); i++ {
		if path[i] != escapedSlashMarker {
			buf = append(buf, path[i])
			continue
		}
		if i+1 >= len(path) {
			buf = append(buf, path[i])
			continue
		}
		i++
		switch path[i] {
		case escapedSlashCode:
			buf = append(buf, '/')
		case escapedSlashMarker:
			buf = append(buf, escapedSlashMarker)
		default:
			buf = append(buf, escapedSlashMarker, path[i])
		}
	}
	return string(buf)
}

// restoreParams restores escaped slashes in the parameters at index from and
// above.
func restoreParams(params *match.Params, from int) {
	for i := from; i < params.Len(); i++ {
		if val, ok := restoreEscapedSlashValue(params.At(i).Val); ok {
			params.SetVal(i, val)
		}
	}
}

func decodedMatchPath(path string) string {
	return restoreEscapedSlash(path)
}

func escapedSlashRawPath(path string) string {
	if strings.IndexByte(path, escapedSlashMarker) < 0 {
		return ""
	}

	var b strings.Builder
	b.Grow(len(path) + 2)
	chunkStart := 0
	for i := 0; i < len(path); i++ {
		switch path[i] {
		case '/':
			writeEscapedPathChunk(&b, path[chunkStart:i])
			b.WriteByte('/')
			chunkStart = i + 1
		case escapedSlashMarker:
			writeEscapedPathChunk(&b, path[chunkStart:i])
			if i+1 >= len(path) {
				b.WriteString("%00")
				chunkStart = i + 1
				continue
			}
			i++
			switch path[i] {
			case escapedSlashCode:
				b.WriteString("%2F")
			case escapedSlashMarker:
				b.WriteString("%00")
			default:
				b.WriteString("%00")
				b.WriteString(url.PathEscape(path[i : i+1]))
			}
			chunkStart = i + 1
		}
	}
	writeEscapedPathChunk(&b, path[chunkStart:])
	return b.String()
}

func writeEscapedPathChunk(b *strings.Builder, s string) {
	if s == "" {
		return
	}
	b.WriteString(url.PathEscape(s))
}

func setPathValues(req *http.Request, params *match.Params) {
	for i := 0; i < params.Len(); i++ {
		param := params.At(i)
		req.SetPathValue(param.Key, param.Val)
	}
}
