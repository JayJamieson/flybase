// Command pbctl is the CLI for the flybase control plane. It speaks HTTP+JSON
// to the ingress app (no auth in the PoC).
//
// Usage:
//
//	pbctl [-url URL] create <name> [-region iad] [-wait]
//	pbctl [-url URL] list
//	pbctl [-url URL] get <name>
//	pbctl [-url URL] delete <name>
//
// URL resolves as: -url flag, then $FLYBASE_URL, then the host baked in at
// build time (-ldflags -X main.defaultURL=...), then http://localhost:8080.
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
	"time"

	"github.com/jayjamieson/flybase/internal/assets"
)

// version is set at build time via -ldflags "-X main.version=<tag>".
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "version", "--version", "-v":
		fmt.Println("pbctl", version)
		return
	case "create":
		err = cmdCreate(args)
	case "list":
		err = cmdList(args)
	case "get":
		err = cmdGet(args)
	case "creds", "credentials":
		err = cmdCreds(args)
	case "start", "stop", "restart":
		err = cmdMachineAction(cmd, args)
	case "image":
		err = cmdImage(args)
	case "upgrade":
		err = cmdUpgrade(args)
	case "disable", "enable":
		err = cmdTenantToggle(cmd, args)
	case "users":
		err = cmdUsers(args)
	case "user-apps":
		err = cmdUserApps(args)
	case "disable-user", "enable-user":
		err = cmdUserToggle(cmd, args)
	case "deploy":
		err = cmdDeploy(args)
	case "delete":
		err = cmdDelete(args)
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `pbctl - flybase control-plane CLI

Commands:
  create <name> [-region REGION] [-wait]   provision a tenant
  list                                      list tenants
  get <name>                                show one tenant
  creds <name>                              show a tenant's superuser login
  start <name>                              start a tenant's machine
  stop <name>                               stop a tenant's machine
  restart <name>                            restart a tenant's machine
  image <name>                              show the tenant's running image vs the current TENANT_IMAGE
  upgrade <name>                            update the tenant to the current TENANT_IMAGE in place
  disable <name>                            block access to a tenant (ingress returns 403)
  enable <name>                             re-enable a disabled tenant
  users                                     list users (with instance counts)
  user-apps <email>                         list a user's instances
  disable-user <email>                      disable a user and all their instances
  enable-user <email>                       re-enable a user and all their instances
  deploy <name> [dir]                       upload a static frontend to pb_public (default ./)
  delete <name> [-force]                    destroy a tenant (-force: drop record even if Fly teardown fails)

Global:
  -url URL   control-plane base URL (default $FLYBASE_URL or http://localhost:8080)
`)
}

// defaultURL is the control-plane base URL baked in at build time via
// -ldflags "-X main.defaultURL=https://...". Empty on dev/source builds, which
// fall back to localhost. $FLYBASE_URL and -url override it.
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

func cmdCreate(args []string) error {
	fs := flag.NewFlagSet("create", flag.ExitOnError)
	u := baseURL(fs)
	region := fs.String("region", "", "Fly region (default: control-plane default)")
	wait := fs.Bool("wait", false, "block until the tenant is healthy")
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("create requires a tenant name")
	}
	name := pos[0]

	body, _ := json.Marshal(map[string]string{"name": name, "region": *region})
	endpoint := *u + "/api/tenants"
	if *wait {
		endpoint += "?wait=true"
	}
	// A synchronous create can take a couple of minutes (machine boot + PB
	// bootstrap), so give -wait a generous client timeout.
	timeout := 30 * time.Second
	if *wait {
		timeout = 5 * time.Minute
	}
	return doJSON(http.MethodPost, endpoint, body, timeout, true)
}

func cmdList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	u := baseURL(fs)
	_ = parsePositionals(fs, args)
	return doJSON(http.MethodGet, *u+"/api/tenants", nil, 30*time.Second, true)
}

func cmdGet(args []string) error {
	fs := flag.NewFlagSet("get", flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("get requires a tenant name")
	}
	return doJSON(http.MethodGet, *u+"/api/tenants/"+url.PathEscape(pos[0]), nil, 30*time.Second, true)
}

func cmdCreds(args []string) error {
	fs := flag.NewFlagSet("creds", flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("creds requires a tenant name")
	}
	return doJSON(http.MethodGet, *u+"/api/tenants/"+url.PathEscape(pos[0])+"/credentials", nil, 30*time.Second, true)
}

func cmdMachineAction(action string, args []string) error {
	fs := flag.NewFlagSet(action, flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("%s requires a tenant name", action)
	}
	endpoint := *u + "/api/tenants/" + url.PathEscape(pos[0]) + "/" + action
	return doJSON(http.MethodPost, endpoint, nil, 60*time.Second, true)
}

func cmdImage(args []string) error {
	fs := flag.NewFlagSet("image", flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("image requires a tenant name")
	}
	return doJSON(http.MethodGet, *u+"/api/tenants/"+url.PathEscape(pos[0])+"/image", nil, 30*time.Second, true)
}

func cmdUpgrade(args []string) error {
	fs := flag.NewFlagSet("upgrade", flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("upgrade requires a tenant name")
	}
	// An upgrade wakes the Machine and waits for it to restart on the new image.
	return doJSON(http.MethodPost, *u+"/api/tenants/"+url.PathEscape(pos[0])+"/upgrade", nil, 3*time.Minute, true)
}

func cmdTenantToggle(action string, args []string) error {
	fs := flag.NewFlagSet(action, flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("%s requires a tenant name", action)
	}
	return doJSON(http.MethodPost, *u+"/api/tenants/"+url.PathEscape(pos[0])+"/"+action, nil, 30*time.Second, true)
}

func cmdUsers(args []string) error {
	fs := flag.NewFlagSet("users", flag.ExitOnError)
	u := baseURL(fs)
	_ = parsePositionals(fs, args)
	return doJSON(http.MethodGet, *u+"/api/users", nil, 30*time.Second, true)
}

func cmdUserApps(args []string) error {
	fs := flag.NewFlagSet("user-apps", flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("user-apps requires an email")
	}
	return doJSON(http.MethodGet, *u+"/api/users/"+url.PathEscape(pos[0])+"/instances", nil, 30*time.Second, true)
}

func cmdUserToggle(cmd string, args []string) error {
	action := "disable"
	if cmd == "enable-user" {
		action = "enable"
	}
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("%s requires an email", cmd)
	}
	return doJSON(http.MethodPost, *u+"/api/users/"+url.PathEscape(pos[0])+"/"+action, nil, 30*time.Second, true)
}

func cmdDeploy(args []string) error {
	fs := flag.NewFlagSet("deploy", flag.ExitOnError)
	u := baseURL(fs)
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("deploy requires a tenant name (and optional build directory)")
	}
	name := pos[0]
	dir := "."
	if len(pos) >= 2 {
		dir = pos[1]
	}
	payload, err := assets.Collect(dir)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(payload)
	fmt.Fprintf(os.Stderr, "deploying %d file(s) from %s to %s...\n", len(payload.Files), dir, name)
	endpoint := *u + "/api/tenants/" + url.PathEscape(name) + "/assets"
	return doJSON(http.MethodPut, endpoint, body, 5*time.Minute, true)
}

func cmdDelete(args []string) error {
	fs := flag.NewFlagSet("delete", flag.ExitOnError)
	u := baseURL(fs)
	force := fs.Bool("force", false, "remove the registry record even if the Fly teardown fails")
	pos := parsePositionals(fs, args)
	if len(pos) < 1 {
		return fmt.Errorf("delete requires a tenant name")
	}
	endpoint := *u + "/api/tenants/" + url.PathEscape(pos[0])
	if *force {
		endpoint += "?force=true"
	}
	return doJSON(http.MethodDelete, endpoint, nil, 60*time.Second, true)
}

// parsePositionals parses a FlagSet allowing flags and positionals to be
// interleaved (the standard flag package stops at the first positional).
func parsePositionals(fs *flag.FlagSet, args []string) []string {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return pos
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return pos
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

// doJSON performs the request and pretty-prints the JSON response. It returns
// an error for non-2xx responses.
func doJSON(method, endpoint string, body []byte, timeout time.Duration, pretty bool) error {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, endpoint, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Admin CLI authenticates with the platform token when set.
	if tok := os.Getenv("FLYBASE_ADMIN_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if pretty && len(bytes.TrimSpace(raw)) > 0 {
		var v any
		if json.Unmarshal(raw, &v) == nil {
			out, _ := json.MarshalIndent(v, "", "  ")
			fmt.Println(string(out))
		} else {
			fmt.Println(string(raw))
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("server returned %s", resp.Status)
	}
	return nil
}
