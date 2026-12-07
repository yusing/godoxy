package rules

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/rs/zerolog"
	"github.com/yusing/godoxy/internal/logging"
	"github.com/yusing/godoxy/internal/logging/accesslog"
	gphttp "github.com/yusing/godoxy/internal/net/gphttp"
	nettypes "github.com/yusing/godoxy/internal/net/types"
	"github.com/yusing/godoxy/internal/notif"
	"github.com/yusing/godoxy/internal/route/routes"
	"github.com/yusing/godoxy/internal/routing"
	gperr "github.com/yusing/goutils/errs"
	httputils "github.com/yusing/goutils/http"
	"github.com/yusing/goutils/http/reverseproxy"
)

type (
	Command struct {
		raw  string
		pre  Commands // runs before w.WriteHeader
		post Commands
	}

	httpRoute interface {
		http.Handler
	}
)

const (
	CommandUpstream     = "upstream"
	CommandUpstreamOld  = "bypass"
	CommandUpstreamOld2 = "pass"

	CommandRequireAuth      = "require_auth"
	CommandMiddleware       = "middleware"
	CommandRewrite          = "rewrite"
	CommandHandle           = "handle"
	CommandServe            = "serve"
	CommandServeFile        = "serve_file"
	CommandProxy            = "proxy"
	CommandRedirect         = "redirect"
	CommandRoute            = "route"
	CommandError            = "error"
	CommandRequireBasicAuth = "require_basic_auth"
	CommandSet              = "set"
	CommandAdd              = "add"
	CommandRemove           = "remove"
	CommandLog              = "log"
	CommandNotify           = "notify"
)

type (
	AuthHandler               func(w http.ResponseWriter, r *http.Request) (proceed bool)
	RequestMiddleware         func(w http.ResponseWriter, r *http.Request) (proceed bool)
	RequestMiddlewareResolver func(name string, options map[string]any) (ResolvedRequestMiddleware, error)
	RouteOverlayCleaner       func(r *http.Request) *http.Request
)

var (
	authHandler               AuthHandler
	requestMiddlewareResolver RequestMiddlewareResolver
	routeOverlayCleaner       RouteOverlayCleaner
)

func InitAuthHandler(handler AuthHandler) {
	authHandler = handler
}

func GetAuthHandler() AuthHandler {
	return authHandler
}

// InitRequestMiddlewareResolver connects rule actions to request middleware without creating a package import cycle.
func InitRequestMiddlewareResolver(resolver RequestMiddlewareResolver) {
	requestMiddlewareResolver = resolver
}

// InitRouteOverlayCleaner connects the route handoff to the middleware package without
// creating a package import cycle. The cleaner drops the source route's consumed
// overlay markers so the target route evaluates its own middlewares.
func InitRouteOverlayCleaner(cleaner RouteOverlayCleaner) {
	routeOverlayCleaner = cleaner
}

func init() {
	commands[CommandUpstreamOld] = commands[CommandUpstream]
	commands[CommandUpstreamOld2] = commands[CommandUpstream]
}

var commands = map[string]struct {
	help             Help
	validate         ValidateFunc
	validateBlock    func(args []string, body string) (PhaseFlag, any, error)
	build            func(args any) HandlerFunc
	requestPhaseOnly bool
	terminate        bool
}{
	CommandUpstream: {
		help: Help{
			command:     CommandUpstream,
			description: makeLines("Pass the request to the upstream"),
			args:        helpArgs(),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			if len(args) != 0 {
				return phase, nil, ErrExpectNoArg
			}
			return phase, nil, nil
		},
		build: func(args any) HandlerFunc {
			return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
				upstream(w, r)
				return errTerminateRule
			}
		},
		terminate: true,
	},
	CommandRequireAuth: {
		requestPhaseOnly: true,
		help: Help{
			command:     CommandRequireAuth,
			description: makeLines("Require HTTP authentication for incoming requests", "Request-phase only; cannot run in response-phase rules or nested blocks."),
			args:        helpArgs(),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			phase = PhasePre
			if len(args) != 0 {
				return phase, nil, ErrExpectNoArg
			}
			return phase, nil, nil
		},
		build: func(args any) HandlerFunc {
			return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
				if authHandler == nil { // no auth handler configured, allow request to proceed
					return nil
				}
				if proceed := authHandler(w, r); !proceed {
					return errTerminateRule
				}
				return nil
			}
		},
	},
	CommandMiddleware: {
		requestPhaseOnly: true,
		help: Help{
			command:     CommandMiddleware,
			description: makeLines("Run a request middleware and continue if it permits the request"),
			args: helpArgs(
				helpArg{"name", "the built-in or composed middleware name"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			phase = PhasePre
			if len(args) != 1 {
				return phase, nil, ErrExpectOneArg
			}
			if requestMiddlewareResolver == nil {
				return phase, nil, errors.New("request middleware resolver is not initialized")
			}

			middleware, err := requestMiddlewareResolver(args[0], nil)
			if err != nil {
				return phase, nil, err
			}
			return phase, middleware, nil
		},
		validateBlock: func(args []string, body string) (phase PhaseFlag, parsedArgs any, err error) {
			phase = PhasePre
			if len(args) != 1 {
				return phase, nil, ErrExpectOneArg
			}
			if requestMiddlewareResolver == nil {
				return phase, nil, errors.New("request middleware resolver is not initialized")
			}

			options, err := parseMiddlewareOptionsBlock(body)
			if err != nil {
				return phase, nil, err
			}

			middleware, err := requestMiddlewareResolver(args[0], options)
			if err != nil {
				return phase, nil, err
			}

			return phase, middleware, nil
		},
		build: func(args any) HandlerFunc {

			middleware := args.(ResolvedRequestMiddleware).Run
			return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
				if proceed := middleware(w, r); !proceed {
					return errTerminateRule
				}
				return nil
			}
		},
	},

	CommandRewrite: {
		help: Help{
			command: CommandRewrite,
			description: makeLines(
				"Rewrite a request path from one prefix to another, e.g.:",
				helpExample(CommandRewrite, "/foo", "/bar"),
			),
			args: helpArgs(
				helpArg{"from", "the path to rewrite, must start with /"},
				helpArg{"to", "the path to rewrite to, must start with /"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			phase = PhasePre
			if len(args) != 2 {
				return phase, nil, ErrExpectTwoArgs
			}
			path1, err1 := validateURLPath(args[:1])
			path2, err2 := validateURLPath(args[1:])
			if err1 != nil {
				err1 = gperr.Errorf("from: %w", err1)
			}
			if err2 != nil {
				err2 = gperr.Errorf("to: %w", err2)
			}
			if err1 != nil || err2 != nil {
				return phase, nil, gperr.Join(err1, err2)
			}
			return phase, &StrTuple{path1.(string), path2.(string)}, nil
		},
		build: func(args any) HandlerFunc {
			orig, repl := args.(*StrTuple).Unpack()
			return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
				path := r.URL.Path
				if len(path) > 0 && path[0] != '/' {
					path = "/" + path
				}
				if !strings.HasPrefix(path, orig) {
					return nil
				}
				path = repl + path[len(orig):]
				r.URL.Path = path
				r.URL.RawPath = ""
				r.RequestURI = ""
				return nil
			}
		},
	},
	CommandHandle: {
		help: Help{
			command: CommandHandle,
			description: makeLines(
				"Serve the request with a registered in-process HTTP handler, e.g.:",
				helpExample(CommandHandle, "api"),
			),
			args: helpArgs(
				helpArg{"name", "the registered handler name"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			phase = PhasePre
			if len(args) != 1 {
				return phase, nil, ErrExpectOneArg
			}
			if args[0] == "" {
				return phase, nil, ErrInvalidArguments.Withf("empty handler name")
			}
			return phase, args[0], nil
		},
		build: func(args any) HandlerFunc {
			name := args.(string)
			return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
				handler, ok := GetHandler(name)
				if !ok {
					return fmt.Errorf("handler %q not found", name)
				}
				handler.ServeHTTP(w, r)
				return errTerminateRule
			}
		},
		terminate: true,
	},
	CommandServe: {
		help: Help{
			command: CommandServe,
			description: makeLines(
				"Serve static files from a local directory, e.g.:",
				helpExample(CommandServe, "/var/www"),
			),
			args: helpArgs(
				helpArg{"root", "the file system path to serve, must be an existing directory"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			phase = PhasePre
			parsedArgs, err = validateFSPath(args)
			return
		},
		build: func(args any) HandlerFunc {
			root := args.(string)
			return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
				http.ServeFile(w, r, path.Join(root, path.Clean(r.URL.Path)))
				return errTerminateRule
			}
		},
		terminate: true,
	},
	CommandServeFile: {
		help: Help{
			command: CommandServeFile,
			description: makeLines(
				"Serve a single local file, e.g.:",
				helpExample(CommandServeFile, "/var/www/index.html"),
			),
			args: helpArgs(
				helpArg{"file", "the file system path to serve, must be an existing file"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			phase = PhasePre
			parsedArgs, err = validateFSFilePath(args)
			return
		},
		build: func(args any) HandlerFunc {
			file := args.(string)
			return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
				http.ServeFile(w, r, file)
				return errTerminateRule
			}
		},
		terminate: true,
	},
	CommandRedirect: {
		help: Help{
			command: CommandRedirect,
			description: makeLines(
				"Redirect request to another URL, e.g.:",
				helpExample(CommandRedirect, "https://example.com"),
				"Request variables are expanded at request time, e.g.:",
				helpExample(CommandRedirect, "/v2$req_uri"),
				"$req_uri keeps percent-encoding and the query string, while $req_path is the decoded path.",
				"Write a literal '$' as '%24', e.g.:",
				helpExample(CommandRedirect, "/store/%24price"),
			),
			args: helpArgs(
				helpArg{"to", "the url to redirect to, can be relative or absolute URL"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			phase = PhasePre
			if len(args) != 1 {
				return phase, nil, ErrExpectOneArg
			}
			if !NeedExpandVars(args[0]) {
				parsedArgs, err = validateURL(args)
				return
			}
			tmplPhase, tmpl, err := validateTemplate(args[0], false)
			if err != nil {
				return phase, nil, err
			}
			// redirect terminates the request, response variables are never available.
			if tmplPhase.IsPostRule() {
				return phase, nil, ErrInvalidArguments.Withf("redirect runs in the request phase, response variables are not supported")
			}
			// An absolute target must keep a literal host: a variable in the host
			// position would let request data choose the destination host.
			if authority, ok := absoluteTemplateAuthority(args[0]); ok && authority == "" {
				return phase, nil, ErrInvalidArguments.Withf("redirect target must not contain variables in the host")
			}
			return phase, tmpl, nil
		},
		build: func(args any) HandlerFunc {
			if target, ok := args.(*nettypes.URL); ok {
				redirectTo := target.String()
				return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
					http.Redirect(w, r, redirectTo, http.StatusTemporaryRedirect)
					return errTerminateRule
				}
			}
			tmpl := args.(templateString)
			return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
				var buf strings.Builder
				if _, err := tmpl.ExpandVars(w, r, &buf); err != nil {
					return err
				}
				target := buf.String()
				if target == "" {
					return errors.New("redirect target expanded to an empty string")
				}
				// The expanded target can carry request data such as header values,
				// so the error describes the shape violation, never the target itself.
				if err := validateDynamicRedirectTarget(tmpl.string, target); err != nil {
					return fmt.Errorf("redirect target: %w", err)
				}
				http.Redirect(w, r, target, http.StatusTemporaryRedirect)
				return errTerminateRule
			}
		},
		terminate: true,
	},
	CommandRoute: {
		help: Help{
			command: CommandRoute,
			description: makeLines(
				"Route the request to another route, e.g.:",
				helpExample(CommandRoute, "route1"),
			),
			args: helpArgs(
				helpArg{"route", "the route to route to"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			phase = PhasePre
			if len(args) != 1 {
				return phase, nil, ErrExpectOneArg
			}
			return phase, args[0], nil
		},
		build: func(args any) HandlerFunc {
			route := args.(string)
			return func(w *httputils.ResponseModifier, req *http.Request, upstream http.HandlerFunc) error {
				ep := routing.EntrypointFromCtx(req.Context())
				if ep == nil {
					return errors.New("entrypoint not found")
				}
				r, ok := ep.HTTPRoutes().Get(route)
				var h http.Handler
				if ok {
					h = r
				}
				if !ok {
					excluded, has := ep.ExcludedRoutes().Get(route)
					if has {
						h, ok = excluded.(httpRoute)
					}
				}
				if ok {
					if routeOverlayCleaner != nil {
						// The source route's consumed overlay markers must not leak into the
						// target route, otherwise its middlewares are silently skipped.
						req = routeOverlayCleaner(req)
					}
					h.ServeHTTP(w, req)
				} else {
					http.Error(w, fmt.Sprintf("Route %q not found", route), http.StatusNotFound)
				}
				return errTerminateRule
			}
		},
		terminate: true,
	},
	CommandError: {
		help: Help{
			command: CommandError,
			description: makeLines(
				"Send an HTTP error response and terminate processing, e.g.:",
				helpExample(CommandError, "400", "bad request"),
			),
			args: helpArgs(
				helpArg{"code", "the http status code to return"},
				helpArg{"text", "the error message to return"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			phase = PhasePre
			if len(args) != 2 {
				return phase, nil, ErrExpectTwoArgs
			}
			codeStr, text := args[0], args[1]
			code, err := strconv.Atoi(codeStr)
			if err != nil {
				return phase, nil, ErrInvalidArguments.With(err)
			}
			if !httputils.IsStatusCodeValid(code) {
				return phase, nil, ErrInvalidArguments.Subject(codeStr)
			}
			tmplReq, textTmpl, err := validateTemplate(text, true)
			if err != nil {
				return phase, nil, ErrInvalidArguments.With(err)
			}
			phase |= tmplReq
			return phase, &Tuple[int, templateString]{code, textTmpl}, nil
		},
		build: func(args any) HandlerFunc {
			code, textTmpl := args.(*Tuple[int, templateString]).Unpack()
			return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
				// error command should overwrite the response body
				w.ResetBody()
				if code >= 400 && code < 500 {
					accesslog.RecordDenied(r, "rules", CommandError+" "+strconv.Itoa(code))
				}
				w.WriteHeader(code)
				if code == http.StatusNoContent || code == http.StatusNotModified {
					return errTerminateRule
				}
				_, err := textTmpl.ExpandVars(w, r, w.BodyBuffer())
				if err != nil {
					return err
				}
				return errTerminateRule
			}
		},
		terminate: true,
	},
	CommandRequireBasicAuth: {
		requestPhaseOnly: true,
		help: Help{
			command: CommandRequireBasicAuth,
			description: makeLines(
				"Send a 401 Basic authentication challenge and terminate processing.",
				"Use with a basic_auth matcher to check credentials before challenging.",
				"Request-phase only; cannot run in response-phase rules or nested blocks.",
				helpExample(CommandRequireBasicAuth, "Restricted Area"),
			),
			args: helpArgs(
				helpArg{"realm", "the authentication realm"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			phase = PhasePre
			if len(args) == 1 {
				return phase, args[0], nil
			}
			return phase, nil, ErrExpectOneArg
		},
		build: func(args any) HandlerFunc {
			realm := args.(string)
			return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Basic realm=%q`, realm))
				accesslog.RecordDenied(r, "rules", CommandRequireBasicAuth)
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return errTerminateRule
			}
		},
		terminate: true,
	},
	CommandProxy: {
		help: Help{
			command: CommandProxy,
			description: makeLines(
				"Proxy the request to the specified absolute URL, e.g.:",
				helpExample(CommandProxy, "http://upstream:8080"),
			),
			args: helpArgs(
				helpArg{"to", "the url to proxy to, must be an absolute URL"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			phase = PhasePre
			parsedArgs, err = validateURL(args)
			return
		},
		build: func(args any) HandlerFunc {
			target := args.(*nettypes.URL)
			if target.Scheme == "" {
				target.Scheme = "http"
			}
			if target.Host == "" {
				rawPath := target.EscapedPath()
				return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
					url := target.URL
					url.Host = routes.TryGetUpstreamHostPort(r)
					if url.Host == "" {
						return fmt.Errorf("no upstream host: %s", r.URL.String())
					}
					rp := reverseproxy.NewReverseProxy(url.Host, &url, gphttp.NewTransport())
					r.URL.Path = target.Path
					r.URL.RawPath = rawPath
					r.RequestURI = ""
					rp.ServeHTTP(w, r)
					return errTerminateRule
				}
			}
			rp := reverseproxy.NewReverseProxy("", &target.URL, gphttp.NewTransport())
			return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
				rp.ServeHTTP(w, r)
				return errTerminateRule
			}
		},
		terminate: true,
	},
	CommandSet: {
		help: Help{
			command: CommandSet,
			description: makeLines(
				"Set a field in the request or response, e.g.:",
				helpExample(CommandSet, "header", "User-Agent", "godoxy"),
			),
			args: helpArgs(
				helpArg{"target", "the target to set, can be " + strings.Join(AllFields, ", ")},
				helpArg{"field", "the field to set"},
				helpArg{"value", "the value to set"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			return validateModField(ModFieldSet, args)
		},
		build: func(args any) HandlerFunc {
			return args.(HandlerFunc)
		},
	},
	CommandAdd: {
		help: Help{
			command: CommandAdd,
			description: makeLines(
				"Add a value to a field in the request or response, e.g.:",
				helpExample(CommandAdd, "header", "X-Foo", "bar"),
			),
			args: helpArgs(
				helpArg{"target", "the target to add, can be " + strings.Join(AllFields, ", ")},
				helpArg{"field", "the field to add"},
				helpArg{"value", "the value to add"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			return validateModField(ModFieldAdd, args)
		},
		build: func(args any) HandlerFunc {
			return args.(HandlerFunc)
		},
	},
	CommandRemove: {
		help: Help{
			command: CommandRemove,
			description: makeLines(
				"Remove a field from the request or response, e.g.:",
				helpExample(CommandRemove, "header", "User-Agent"),
			),
			args: helpArgs(
				helpArg{"target", "the target to remove, can be " + strings.Join(AllFields, ", ")},
				helpArg{"field", "the field to remove"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			return validateModField(ModFieldRemove, args)
		},
		build: func(args any) HandlerFunc {
			return args.(HandlerFunc)
		},
	},
	CommandLog: {
		help: Help{
			command: CommandLog,
			description: makeLines(
				"Write a log line from a template.",
				"Use request and response variables such as $req_method, $req_url and $status_code.",
				"For response logging with proxy or route, put log in a separate matching rule before the terminating action.",
				"",
				"Example:",
				helpExample(CommandLog, "info", "/dev/stdout", "$req_method $req_url $status_code"),
			),
			args: helpArgs(
				helpArg{"level", "the log level"},
				helpArg{"path", "the log path (/dev/stdout for stdout, /dev/stderr for stderr)"},
				helpArg{"template", "the template to log"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			if len(args) != 3 {
				return phase, nil, ErrExpectThreeArgs
			}
			phase, tmpl, err := validateTemplate(args[2], true)
			if err != nil {
				return phase, nil, err
			}
			level, err := validateLevel(args[0])
			if err != nil {
				return phase, nil, err
			}
			// NOTE: file will stay opened forever
			// it leverages accesslog.NewFileIO so
			// it will be opened only once for the same path
			f, err := openFile(args[1])
			if err != nil {
				return phase, nil, err
			}
			return phase, &onLogArgs{level, f, tmpl}, nil
		},
		build: func(args any) HandlerFunc {
			level, f, tmpl := args.(*onLogArgs).Unpack()
			var logger io.Writer
			isStdLogger := f == stdout || f == stderr
			if isStdLogger {
				logger = logging.NewLoggerWithFixedLevel(level, f)
			} else {
				logger = f
			}
			return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
				if isStdLogger {
					bufPool := w.BufPool()
					buf := bufPool.GetBuffer()
					defer bufPool.PutBuffer(buf)

					if _, err := tmpl.ExpandVars(w, r, buf); err != nil {
						return err
					}
					if buf.Len() == 0 {
						return nil
					}
					_, err := logger.Write(buf.Bytes())
					return err
				}
				_, err := tmpl.ExpandVars(w, r, logger)
				return err
			}
		},
	},
	CommandNotify: {
		help: Help{
			command: CommandNotify,
			description: makeLines(
				"Send a notification from templates.",
				"The template supports the following variables:",
				helpListItem("Request", "the request object"),
				helpListItem("Response", "the response object"),
				"",
				"Example:",
				helpExample(CommandNotify, "info", "ntfy", "Received request to $req_url", "$req_method $status_code"),
			),
			args: helpArgs(
				helpArg{"level", "the log level"},
				helpArg{"provider", "the notification provider (must be defined in config `providers.notification`)"},
				helpArg{"title", "the title of the notification"},
				helpArg{"body", "the body of the notification"},
			),
		},
		validate: func(args []string) (phase PhaseFlag, parsedArgs any, err error) {
			if len(args) != 4 {
				return phase, nil, ErrExpectFourArgs
			}
			req1, titleTmpl, err := validateTemplate(args[2], false)
			if err != nil {
				return phase, nil, err
			}
			req2, bodyTmpl, err := validateTemplate(args[3], false)
			if err != nil {
				return phase, nil, err
			}
			level, err := validateLevel(args[0])
			if err != nil {
				return phase, nil, err
			}

			phase |= req1 | req2
			return phase, &onNotifyArgs{level, args[1], titleTmpl, bodyTmpl}, nil
		},
		build: func(args any) HandlerFunc {
			level, provider, titleTmpl, bodyTmpl := args.(*onNotifyArgs).Unpack()
			to := []string{provider}

			return func(w *httputils.ResponseModifier, r *http.Request, upstream http.HandlerFunc) error {
				var respBuf strings.Builder

				_, err := titleTmpl.ExpandVars(w, r, &respBuf)
				if err != nil {
					return err
				}
				titleLen := respBuf.Len()
				_, err = bodyTmpl.ExpandVars(w, r, &respBuf)
				if err != nil {
					return err
				}

				s := respBuf.String()
				notif.FromCtx(r.Context()).Notify(&notif.LogMessage{
					Level: level,
					Title: s[:titleLen],
					Body:  notif.MessageBodyBytes(s[titleLen:]),
					To:    to,
				})
				return nil
			}
		},
	},
}

type (
	onLogArgs    = Tuple3[zerolog.Level, io.WriteCloser, templateString]
	onNotifyArgs = Tuple4[zerolog.Level, string, templateString, templateString]
)

// absoluteTemplateAuthority reports whether tmpl is written in absolute form,
// i.e. "://" appears before the first '/', '?' or '#', and returns the literal
// part of its authority segment. The literal part ends at the first variable:
// a variable in the host position extends the host, so the expanded host must
// still equal that literal part exactly.
func absoluteTemplateAuthority(tmpl string) (literalAuthority string, ok bool) {
	sep := strings.Index(tmpl, "://")
	if sep <= 0 {
		return "", false
	}
	for i := 0; i < sep; i++ {
		switch tmpl[i] {
		case '/', '?', '#':
			return "", false
		}
	}
	authority := tmpl[sep+3:]
	if end := strings.IndexAny(authority, "/?#"); end != -1 {
		authority = authority[:end]
	}
	if end := strings.IndexByte(authority, '$'); end != -1 {
		authority = authority[:end]
	}
	return authority, true
}

// validateDynamicRedirectTarget keeps template-expanded redirect targets within
// the shape the template promised: an absolute HTTP(S) URL whose host is written
// literally in the template, or a root-relative path. Protocol-relative targets,
// non-HTTP schemes and userinfo are rejected, so a template can not turn request
// data into an open redirect.
//
// Backslashes and control characters are rejected as well: browsers normalize
// "/\host" to "//host", and control characters may be stripped or reinterpreted
// before the target is parsed.
//
// Errors describe the violated shape only: the expanded target may carry request
// data such as header values and must not reach the logs.
func validateDynamicRedirectTarget(tmpl, target string) error {
	// "//host" is a network-path reference and "///host" is one as well once a
	// browser normalizes it, even though it parses as a rooted path here, so
	// reject the raw prefix before parsing instead of trusting the parsed shape.
	if strings.HasPrefix(target, "//") {
		return ErrInvalidArguments.Withf("target must not start with '//'")
	}
	if strings.ContainsRune(target, '\\') {
		return ErrInvalidArguments.Withf("target must not contain a backslash")
	}
	if i := strings.IndexFunc(target, isRedirectControlChar); i != -1 {
		return ErrInvalidArguments.Withf("target must not contain a control character at position %d", i)
	}
	u, err := nettypes.ParseURL(target)
	if err != nil {
		// The parse error echoes the target, so report the shape violation only.
		return ErrInvalidArguments.Withf("target is not a valid URL")
	}
	if u.Scheme != "" {
		if u.Scheme != "http" && u.Scheme != "https" {
			return ErrInvalidArguments.Withf("target scheme must be http or https")
		}
		if u.Host == "" {
			return ErrInvalidArguments.Withf("http(s) target must include a host")
		}
		if u.User != nil {
			return ErrInvalidArguments.Withf("target must not contain userinfo")
		}
		tmplAuthority, tmplAbsolute := absoluteTemplateAuthority(tmpl)
		if !tmplAbsolute {
			return ErrInvalidArguments.Withf("absolute target requires an absolute template")
		}
		if !strings.EqualFold(u.Host, tmplAuthority) {
			return ErrInvalidArguments.Withf("target host must equal the template host")
		}
		return nil
	}
	if u.Host != "" {
		return ErrInvalidArguments.Withf("target must not be protocol relative")
	}
	if !strings.HasPrefix(u.Path, "/") {
		return ErrInvalidArguments.Withf("relative target must start with '/'")
	}
	if strings.HasPrefix(u.Path, "//") {
		return ErrInvalidArguments.Withf("target path must be rooted at a single '/'")
	}
	return nil
}

// isRedirectControlChar reports whether r is a control character that must not
// appear in a redirect target.
func isRedirectControlChar(r rune) bool {
	return r < 0x20 || r == 0x7f
}

// Parse implements strutils.Parser.
func (cmd *Command) Parse(v string) error {
	executors, parseErr := parseDoWithBlocks(v)
	if parseErr != nil {
		return parseErr
	}

	if len(executors) == 0 {
		cmd.raw = v
		cmd.pre = nil
		cmd.post = nil
		return nil
	}

	cmd.raw = v
	for _, executor := range executors {
		if executor.Phase().IsPostRule() {
			cmd.post = append(cmd.post, executor)
		} else {
			cmd.pre = append(cmd.pre, executor)
		}
	}
	return nil
}

func (cmd *Command) String() string {
	return cmd.raw
}

func (cmd *Command) MarshalText() ([]byte, error) {
	return []byte(cmd.String()), nil
}
