// Command flybase is the public (end-user) CLI for the platform. Users
// register with an email + password, receive a token cached on disk, and
// manage only their own instances.
//
// Usage:
//
//	flybase register <email>            create an account, cache a token
//	flybase login <email>               log in, cache a token
//	flybase logout                      revoke + forget the cached token
//	flybase create <name> [-password P] [-wait]
//	flybase ls                          list your instances
//	flybase get <name>
//	flybase rm <name>
//	flybase start|stop|restart <name>
//	flybase image <name>                show running vs latest platform image
//	flybase upgrade <name>              update the instance to the latest image
//	flybase hooks ls <name>
//	flybase hooks push <name> <file>    upload a *.pb.js hook or *.html template
//	flybase hooks rm <name> <file>      remove a *.pb.js hook or views/*.html template
//	flybase hooks sync <name> [-restart]
//	flybase deploy <name> [dir]         upload a static frontend (default ./)
//
// URL resolves as: -url flag, then $FLYBASE_URL, then the host baked in at
// build time (-ldflags -X main.defaultURL=...), then http://localhost:8080. The
// token is read from $FLYBASE_TOKEN or the cache file (~/.config/flybase/token).
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/jayjamieson/flybase/internal/assets"
)

// version is set at build time via -ldflags "-X main.version=<tag>".
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	args := os.Args[2:]
	var err error
	switch os.Args[1] {
	case "register":
		err = cmdAuth("register", args)
	case "login":
		err = cmdAuth("login", args)
	case "logout":
		err = cmdLogout(args)
	case "create":
		err = cmdCreate(args)
	case "ls", "list":
		err = cmdList(args)
	case "get":
		err = cmdGet(args)
	case "rm", "delete":
		err = cmdDelete(args)
	case "start", "stop", "restart":
		err = cmdAction(os.Args[1], args)
	case "image":
		err = cmdImage(args)
	case "upgrade":
		err = cmdUpgrade(args)
	case "hooks":
		err = cmdHooks(args)
	case "deploy":
		err = cmdDeploy(args)
	case "version", "--version", "-v":
		fmt.Println("flybase", version)
		return
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `flybase - manage your PocketBase instances

  register <email>                 create an account (prompts for password)
  login <email>                    log in
  logout                           revoke and forget the cached token
  create <name> [-password P] [-wait]
  ls                               list your instances
  get <name>                       show one instance
  rm <name>                        destroy an instance
  start|stop|restart <name>        control an instance's machine
  image <name>                     show the running image vs the latest available
  upgrade <name>                   update the instance to the latest platform image (in place)
  hooks ls <name>                  list hook + template files
  hooks push <name> <file>         upload a hook (*.pb.js) or template (*.html -> views/)
  hooks rm <name> <file>           delete a hook (*.pb.js) or template (views/*.html)
  hooks sync <name> [-restart]     apply hooks + templates to the running instance
  deploy <name> [dir]              upload a static frontend to pb_public (default ./)
  version                          print the CLI version

  -url URL   control-plane base URL (default: $FLYBASE_URL, else the built-in host, else http://localhost:8080)
`)
}

// ---- config / token cache ----

// defaultURL is the control-plane base URL baked in at build time via
// -ldflags "-X main.defaultURL=https://...". Released binaries carry the
// production host so the CLI works with no configuration; dev/source builds
// leave it empty and fall back to localhost. $FLYBASE_URL and -url override it.
var defaultURL = ""

// baseURL resolves the control-plane URL with precedence:
// -url flag  >  $FLYBASE_URL  >  build-time defaultURL  >  http://localhost:8080.
func baseURL(fs *flag.FlagSet) *string {
	def := os.Getenv("FLYBASE_URL")
	if def == "" {
		def = defaultURL
	}
	if def == "" {
		def = "http://localhost:8080"
	}
	return fs.String("url", def, "control-plane base URL")
}

func tokenPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "flybase", "token"), nil
}

func loadToken() string {
	if t := os.Getenv("FLYBASE_TOKEN"); t != "" {
		return t
	}
	p, err := tokenPath()
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func saveToken(tok string) error {
	p, err := tokenPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(tok), 0o600)
}

func requireToken() (string, error) {
	if t := loadToken(); t != "" {
		return t, nil
	}
	return "", fmt.Errorf("not logged in: run `flybase login <email>` first")
}

// ---- auth commands ----

func cmdAuth(kind string, args []string) error {
	fs := flag.NewFlagSet(kind, flag.ExitOnError)
	u := baseURL(fs)
	pw := fs.String("password", "", "password (prompted if omitted)")
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("%s requires an email", kind)
	}
	email := pos[0]
	password := *pw
	if password == "" {
		var err error
		if password, err = promptPassword(); err != nil {
			return err
		}
	}
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	raw, code, err := do(http.MethodPost, *u+"/public/"+kind, "", body, 30*time.Second)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("%s failed: %s", kind, serverMessage(raw, code))
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Token == "" {
		return fmt.Errorf("no token in response: %s", string(raw))
	}
	if err := saveToken(out.Token); err != nil {
		return fmt.Errorf("save token: %w", err)
	}
	fmt.Printf("%s ok, token cached at %s\n", kind, mustTokenPath())
	return nil
}

func cmdLogout(args []string) error {
	fs := flag.NewFlagSet("logout", flag.ExitOnError)
	u := baseURL(fs)
	_ = fs.Parse(args)
	tok := loadToken()
	if tok == "" {
		return fmt.Errorf("not logged in")
	}
	_, _, _ = do(http.MethodPost, *u+"/public/logout", tok, nil, 30*time.Second)
	if p, err := tokenPath(); err == nil {
		_ = os.Remove(p)
	}
	fmt.Println("logged out")
	return nil
}

// ---- instance commands ----

func cmdCreate(args []string) error {
	fs := flag.NewFlagSet("create", flag.ExitOnError)
	u := baseURL(fs)
	pw := fs.String("password", "", "PocketBase superuser password (min 8 chars; generated if omitted)")
	wait := fs.Bool("wait", false, "block until the instance is healthy")
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("create requires an instance name")
	}
	tok, err := requireToken()
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"name": pos[0], "password": *pw})
	endpoint := *u + "/public/instances"
	timeout := 30 * time.Second
	if *wait {
		endpoint += "?wait=true"
		timeout = 5 * time.Minute
	}
	return printResult(http.MethodPost, endpoint, tok, body, timeout)
}

func cmdList(args []string) error {
	fs := flag.NewFlagSet("ls", flag.ExitOnError)
	u := baseURL(fs)
	_ = parsePositionals(fs, args)
	tok, err := requireToken()
	if err != nil {
		return err
	}
	return printResult(http.MethodGet, *u+"/public/instances", tok, nil, 30*time.Second)
}

func cmdGet(args []string) error {
	fs := flag.NewFlagSet("get", flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("get requires an instance name")
	}
	tok, err := requireToken()
	if err != nil {
		return err
	}
	return printResult(http.MethodGet, *u+"/public/instances/"+url.PathEscape(pos[0]), tok, nil, 30*time.Second)
}

func cmdDelete(args []string) error {
	fs := flag.NewFlagSet("rm", flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("rm requires an instance name")
	}
	tok, err := requireToken()
	if err != nil {
		return err
	}
	return printResult(http.MethodDelete, *u+"/public/instances/"+url.PathEscape(pos[0]), tok, nil, 60*time.Second)
}

func cmdAction(action string, args []string) error {
	fs := flag.NewFlagSet(action, flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("%s requires an instance name", action)
	}
	tok, err := requireToken()
	if err != nil {
		return err
	}
	return printResult(http.MethodPost, *u+"/public/instances/"+url.PathEscape(pos[0])+"/"+action, tok, nil, 60*time.Second)
}

// ---- image / upgrade ----

func cmdImage(args []string) error {
	fs := flag.NewFlagSet("image", flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("image requires an instance name")
	}
	tok, err := requireToken()
	if err != nil {
		return err
	}
	return printResult(http.MethodGet, *u+"/public/instances/"+url.PathEscape(pos[0])+"/image", tok, nil, 30*time.Second)
}

func cmdUpgrade(args []string) error {
	fs := flag.NewFlagSet("upgrade", flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("upgrade requires an instance name")
	}
	tok, err := requireToken()
	if err != nil {
		return err
	}
	// An upgrade wakes the Machine and waits for it to restart on the new image.
	return printResult(http.MethodPost, *u+"/public/instances/"+url.PathEscape(pos[0])+"/upgrade", tok, nil, 3*time.Minute)
}

// ---- hooks ----

func cmdHooks(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("hooks requires a subcommand: ls|push|rm|sync")
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("hooks "+sub, flag.ExitOnError)
	u := baseURL(fs)
	restart := fs.Bool("restart", false, "force a machine restart after sync")
	pos := parsePositionals(fs, rest)
	tok, err := requireToken()
	if err != nil {
		return err
	}
	base := func(name string) string {
		return *u + "/public/instances/" + url.PathEscape(name) + "/hooks"
	}
	switch sub {
	case "ls":
		if len(pos) < 1 {
			return fmt.Errorf("hooks ls requires an instance name")
		}
		return printResult(http.MethodGet, base(pos[0]), tok, nil, 30*time.Second)
	case "push":
		if len(pos) < 2 {
			return fmt.Errorf("hooks push requires <instance> <file.pb.js|file.html>")
		}
		content, err := os.ReadFile(pos[1])
		if err != nil {
			return fmt.Errorf("read %s: %w", pos[1], err)
		}
		file := storedHookName(pos[1])
		return printResult(http.MethodPut, base(pos[0])+"/"+escapePath(file), tok, content, 30*time.Second)
	case "rm":
		if len(pos) < 2 {
			return fmt.Errorf("hooks rm requires <instance> <file.pb.js|views/file.html>")
		}
		return printResult(http.MethodDelete, base(pos[0])+"/"+escapePath(pos[1]), tok, nil, 30*time.Second)
	case "sync":
		if len(pos) < 1 {
			return fmt.Errorf("hooks sync requires an instance name")
		}
		endpoint := base(pos[0]) + "/sync"
		if *restart {
			endpoint += "?restart=true"
		}
		return printResult(http.MethodPost, endpoint, tok, nil, 2*time.Minute)
	default:
		return fmt.Errorf("unknown hooks subcommand %q", sub)
	}
}

// ---- deploy (static frontend) ----

func cmdDeploy(args []string) error {
	fs := flag.NewFlagSet("deploy", flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("deploy requires an instance name (and optional build directory)")
	}
	name := pos[0]
	dir := "."
	if len(pos) >= 2 {
		dir = pos[1]
	}
	tok, err := requireToken()
	if err != nil {
		return err
	}
	payload, err := assets.Collect(dir)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(payload)
	fmt.Fprintf(os.Stderr, "deploying %d file(s) from %s to %s...\n", len(payload.Files), dir, name)
	endpoint := *u + "/public/instances/" + url.PathEscape(name) + "/assets"
	return printResult(http.MethodPut, endpoint, tok, body, 5*time.Minute)
}

// ---- HTTP plumbing ----

func do(method, endpoint, token string, body []byte, timeout time.Duration) ([]byte, int, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, endpoint, rdr)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return raw, resp.StatusCode, nil
}

// printResult performs the request, pretty-prints JSON, and errors on non-2xx.
func printResult(method, endpoint, token string, body []byte, timeout time.Duration) error {
	raw, code, err := do(method, endpoint, token, body, timeout)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		var v any
		if json.Unmarshal(raw, &v) == nil {
			out, _ := json.MarshalIndent(v, "", "  ")
			fmt.Println(string(out))
		} else {
			fmt.Println(string(raw))
		}
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("server returned %d", code)
	}
	return nil
}

func serverMessage(raw []byte, code int) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Error != "" {
		return e.Error
	}
	return fmt.Sprintf("status %d", code)
}

func promptPassword() (string, error) {
	fmt.Fprint(os.Stderr, "password: ")
	if term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	// Non-interactive stdin (e.g. piped): read a line.
	var line string
	_, _ = fmt.Fscanln(os.Stdin, &line)
	return strings.TrimSpace(line), nil
}

func mustTokenPath() string {
	p, _ := tokenPath()
	return p
}

// storedHookName maps a local file to its stored (server-side) name. A *.pb.js
// file keeps its basename; a *.html file becomes a views/ template so it lands
// where $template.loadFiles resolves it (${__hooks}/views/...).
func storedHookName(localPath string) string {
	b := filepath.Base(localPath)
	if strings.HasSuffix(b, ".html") {
		return "views/" + b
	}
	return b
}

// escapePath percent-escapes each path segment but keeps the "/" separators
// literal, so a stored name like views/hello.html maps to a clean URL path
// (matched by the {file...} wildcard route) rather than an encoded %2F.
func escapePath(name string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// parsePositionals parses a FlagSet allowing flags and positionals to be
// interleaved (the standard flag package stops at the first positional). It
// returns the positional arguments in order.
func parsePositionals(fs *flag.FlagSet, args []string) []string {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return pos // ExitOnError already handled the error path
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return pos
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}
