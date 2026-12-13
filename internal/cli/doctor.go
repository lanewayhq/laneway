package cli

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lanewayhq/laneway/internal/api"
	"github.com/lanewayhq/laneway/internal/client"
	"github.com/lanewayhq/laneway/internal/gitrepo"
	"github.com/lanewayhq/laneway/internal/paths"
	"github.com/lanewayhq/laneway/internal/platform"
	"github.com/lanewayhq/laneway/internal/recipe"
	"github.com/lanewayhq/laneway/internal/runtimes"
)

// The ports Laneway serves Domains on.
const (
	httpPort  = 80
	httpsPort = 443
)

// Check statuses, the first word of each doctor line.
const (
	statusOK   = "ok"
	statusWarn = "warn"
	statusFail = "FAIL"
)

// report prints doctor's checks and counts the failures.
type report struct {
	w        io.Writer
	failures int
}

// check prints one result line, plus a "fix:" line when fix isn't empty.
func (r *report) check(status, name, detail, fix string) {
	if status == statusFail {
		r.failures++
	}
	fmt.Fprintf(r.w, "%-4s  %s: %s\n", status, name, detail)
	if fix != "" {
		fmt.Fprintf(r.w, "      fix: %s\n", fix)
	}
}

func runDoctor(ctx context.Context, env Env, args []string) error {
	fs := newFlags(env, "doctor")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	p, err := paths.FromEnv(env.Getenv)
	if err != nil {
		return err
	}
	plat := platformOf(env)
	r := &report{w: env.Stdout}
	fmt.Fprintf(env.Stdout, "Laneway doctor (%s)\n\n", plat.Name())

	// Each call to the daemon gets its own time, so checks that take long
	// before it (asking Windows' trust store from WSL2 can take seconds)
	// don't use it up.
	daemonCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, 5*time.Second)
	}
	daemon, daemonErr := apiClient(env)
	var info api.DaemonInfo
	if daemonErr == nil {
		c, cancel := daemonCtx()
		info, daemonErr = daemon.Daemon(c)
		cancel()
	}
	if daemonErr != nil {
		r.check(statusFail, "daemon", daemonErr.Error(),
			"run `lane install`, or `systemctl --user start laneway` if it is installed")
	} else {
		detail := fmt.Sprintf("running (pid %d, HTTPS on %s", info.PID, info.ProxyAddr)
		if info.HTTPAddr != "" {
			detail += ", HTTP redirect on " + info.HTTPAddr
		}
		r.check(statusOK, "daemon", detail+")", "")
	}

	checkService(ctx, r, plat)
	// A file capability can hide the daemon's PID from ss even for the
	// same user. The daemon reports the addresses of its actual listeners.
	checkWebPort := func(port int, addr string) {
		if ap, err := netip.ParseAddrPort(addr); daemonErr == nil && err == nil && int(ap.Port()) == port {
			r.check(statusOK, fmt.Sprintf("port %d", port), "bound by Laneway", "")
			return
		}
		checkPort(ctx, r, plat, port, "", info.PID, false)
	}
	checkWebPort(httpsPort, info.ProxyAddr)
	checkWebPort(httpPort, info.HTTPAddr)
	if daemonErr == nil {
		// Each Service's port, which Laneway listens on to start it.
		c, cancel := daemonCtx()
		services, err := daemon.Services(c)
		cancel()
		if err != nil {
			r.check(statusWarn, "Service ports", "can't list the Services: "+err.Error(), "")
		}
		for _, s := range services {
			checkPort(ctx, r, plat, s.Port, s.Name, info.PID, s.Error == "")
		}
	}
	checkPortPermission(ctx, r, plat)
	checkCA(ctx, r, plat, p.CARootCert())
	if daemonErr == nil {
		c, cancel := daemonCtx()
		checkStaleEnvKeys(c, r, daemon)
		cancel()
		checkRemoteAccess(ctx, r, plat, info, p.GlobalConfig())
	}

	if e, err := plat.ContainerEngine(ctx); err != nil {
		r.check(statusFail, "container engine", err.Error(),
			"install Podman and run `systemctl --user enable --now podman.socket`, or start Docker")
	} else {
		r.check(statusOK, "container engine", fmt.Sprintf("%s at %s", e.Name, e.Address), "")
	}

	if v, err := plat.Mise(ctx); err != nil {
		r.check(statusWarn, "mise", err.Error()+"; Runtimes (PHP, Node, Ruby) are looked up on PATH instead",
			"install mise (https://mise.jdx.dev) to pin Runtime versions per Project")
	} else {
		r.check(statusOK, "mise", v, "")
	}
	// The Project's config, once the Plugins it needs are fetched, gives
	// the Runtime checks its database engine and gives its Test Database
	// warnings. Without it, the Runtimes are still checked, but not the PDO
	// extension for the database.
	dir := worktreeDir(ctx, env)
	checkProjectPlugins(ctx, r, env, dir)
	cfg, cfgErr := resolveProject(env, dir)
	if cfgErr != nil {
		checkRuntimes(ctx, r, env, dir, "")
		r.check(statusWarn, "database driver", "skipped: can't resolve the Project's config: "+cfgErr.Error(),
			"run `lane link` to see what to fix")
	} else {
		checkConfig(r, cfg)
		checkRuntimes(ctx, r, env, dir, cfg.Database.Engine)
		checkTestDatabase(r, cfg)
	}

	if r.failures > 0 {
		fmt.Fprintln(env.Stdout)
		return fmt.Errorf("%d problem(s) found", r.failures)
	}
	return nil
}

// checkRuntimes reports the Runtimes resolved for the Worktree in dir (or
// directory, outside a git repository), and how they fit what the Project
// declares and its database engine, engine ("" for none or unknown). A
// Runtime that is neither found nor needed isn't mentioned.
func checkRuntimes(ctx context.Context, r *report, env Env, dir, engine string) {
	rt := runtimes.Environ(ctx, dir, environOf(env))
	found := rt.Find(ctx)
	warned := map[string]bool{}
	for _, w := range append(rt.Warnings, runtimes.Check(dir, found, engine)...) {
		warned[w.Runtime] = true
		name := w.Runtime
		if name == "mise" {
			name = "mise env"
		}
		r.check(statusWarn, name, w.Message, w.Fix)
	}
	for _, f := range found {
		if warned[f.Name] || f.Version == "" {
			continue
		}
		from := "from PATH"
		if f.Source == "mise" {
			from = "through mise"
		}
		r.check(statusOK, f.Name, fmt.Sprintf("%s at %s (%s)", f.Version, f.Path, from), "")
	}
}

// resolveProject resolves the config of the Project in dir with the
// installed Plugins.
func resolveProject(env Env, dir string) (recipe.Resolved, error) {
	plugins, err := openPlugins(env)
	if err != nil {
		return recipe.Resolved{}, err
	}
	defer plugins.Close()
	return plugins.ResolveDir(dir)
}

// checkConfig reports the problems in the config resolved as cfg that
// didn't stop it resolving, as `lane link` warns about them: a Recipe's or
// an Integration's warnings about the Project's files, and unknown keys.
func checkConfig(r *report, cfg recipe.Resolved) {
	for _, w := range cfg.Warnings {
		r.check(statusWarn, "config", w, "")
	}
}

// checkTestDatabase reports why the tests of the Project resolved as cfg may
// not use its Test Database, such as a phpunit.xml that hard-codes
// DB_DATABASE.
func checkTestDatabase(r *report, cfg recipe.Resolved) {
	for _, w := range cfg.TestDatabaseWarnings {
		r.check(statusWarn, "Test Database", w, "")
	}
}

// checkProjectPlugins has the daemon, if running, fetch the Catalog Plugins
// the Project in dir needs, as Linking it would, and reports what it
// fetched, or why it couldn't.
func checkProjectPlugins(ctx context.Context, r *report, env Env, dir string) {
	c, err := apiClient(env)
	if err != nil {
		return
	}
	res, err := c.FetchPlugins(ctx, api.FetchPluginsRequest{Dir: dir, Command: "lane doctor"})
	var apiErr *api.Error
	switch {
	case errors.Is(err, client.ErrDaemonNotRunning), errors.As(err, &apiErr) && apiErr.Code == api.CodeNotGitRepo:
		return
	case err != nil:
		// It says what to do, such as to run `lane doctor` again once
		// Laneway can reach the Catalog.
		r.check(statusWarn, "Plugins", err.Error(), "")
		return
	}
	for _, w := range res.Warnings {
		r.check(statusWarn, "Plugins", w, "")
	}
	for _, p := range res.Fetched {
		r.check(statusOK, "Plugins", fmt.Sprintf("fetched %s %s from the Catalog for this Project", p.Name, p.Version), "")
	}
}

// worktreeDir is the root of the Worktree the CLI runs in, or its directory
// outside a git repository.
func worktreeDir(ctx context.Context, env Env) string {
	if c, err := gitrepo.Resolve(ctx, env.Dir); err == nil {
		return c.Dir
	}
	return env.Dir
}

func checkService(ctx context.Context, r *report, plat platform.Platform) {
	s, err := plat.ServiceStatus(ctx)
	switch {
	case err != nil:
		r.check(statusFail, "service", err.Error(), "")
	case !s.Installed:
		r.check(statusFail, "service", s.Unit+" is not installed", "run `lane install`")
	case !s.Enabled:
		r.check(statusFail, "service", s.Unit+" is installed but not enabled", "run `lane install`")
	case !s.Active:
		r.check(statusFail, "service", s.Unit+" is enabled but not running",
			"see `journalctl --user -u "+s.Unit+"`, then `systemctl --user restart "+s.Unit+"`")
	default:
		r.check(statusOK, "service", s.Unit+" is enabled and running", "")
	}
}

// checkPort reports who holds port, which Laneway needs for what (such as
// "redis:7"; "" for its own HTTP and HTTPS ports). daemonPID is the running
// daemon's, or 0.
func checkPort(ctx context.Context, r *report, plat platform.Platform, port int, what string, daemonPID int, serviceReady bool) {
	name := fmt.Sprintf("port %d", port)
	if what != "" {
		name += " (" + what + ")"
	}
	holders, err := plat.PortHolders(ctx, port)
	if err != nil {
		r.check(statusWarn, name, "can't tell who is listening: "+err.Error(), "")
		return
	}
	var others []string
	for _, h := range holders {
		// A Service reports an error if it failed to bind. Only use this
		// evidence when ss cannot identify the process holding its port.
		if daemonPID != 0 && !h.Windows && (h.PID == daemonPID || (h.PID == 0 && serviceReady)) {
			r.check(statusOK, name, "bound by Laneway", "")
			return
		}
		others = append(others, h.String())
	}
	switch {
	case len(others) > 0:
		r.check(statusFail, name, "in use by "+strings.Join(others, ", "),
			fmt.Sprintf("stop it or move it off port %d; Laneway needs this port", port))
	default:
		r.check(statusFail, name, "free, but Laneway is not listening on it",
			"start the daemon with `lane install`; if it is running, see `journalctl --user -u laneway.service`")
	}
}

func checkPortPermission(ctx context.Context, r *report, plat platform.Platform) {
	exe, _ := executable()
	perm, err := plat.PortPermission(ctx, exe)
	switch {
	case err != nil:
		r.check(statusFail, "port permission", err.Error(), "")
	case !perm.Allowed:
		r.check(statusFail, "port permission", "Laneway may not bind ports 80 and 443: "+perm.Detail, "run `lane install`")
	case !perm.Persisted:
		r.check(statusWarn, "port permission", perm.Detail, "run `lane install` so it survives a reboot")
	default:
		r.check(statusOK, "port permission", perm.Detail, "")
	}
}

func checkCA(ctx context.Context, r *report, plat platform.Platform, caFile string) {
	ca, err := readCA(caFile)
	for _, store := range plat.TrustStores() {
		name := "CA in " + store.Name()
		if err != nil {
			r.check(statusFail, name, err.Error(), "start the daemon (`lane install`); it creates the CA")
			continue
		}
		trusted, terr := store.Trusted(ctx, ca)
		switch {
		case terr != nil:
			r.check(statusFail, name, "can't tell: "+terr.Error(), "")
		case !trusted:
			r.check(statusFail, name, "Laneway's CA is not trusted", "run `lane install`")
		default:
			r.check(statusOK, name, "Laneway's CA is trusted", "")
		}
	}
}

// readCA reads Laneway's root CA certificate.
func readCA(file string) (*x509.Certificate, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("Laneway's CA doesn't exist yet (%s)", file)
	}
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("%s holds no PEM certificate", file)
	}
	return x509.ParseCertificate(block.Bytes)
}

// executable is the path of the running lane binary, with symlinks
// resolved: what the service runs and what a file capability is set on.
func executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// checkStaleEnvKeys lists, for every Worktree's env file, the keys outside
// its Env Patch whose values still name .localhost or the previous Root
// Domain, which Laneway doesn't change. Never their values: env files hold
// secrets.
func checkStaleEnvKeys(ctx context.Context, r *report, daemon *client.Client) {
	const name = "stale env keys"
	projects, err := daemon.Projects(ctx)
	if err != nil {
		r.check(statusWarn, name, "can't list the Projects: "+err.Error(), "")
		return
	}
	found := false
	for _, p := range projects {
		for _, w := range p.Worktrees {
			var files []string
			keys := map[string][]string{}
			for _, k := range w.StaleEnvKeys {
				if _, ok := keys[k.File]; !ok {
					files = append(files, k.File)
				}
				keys[k.File] = append(keys[k.File], k.Key)
			}
			for _, file := range files {
				found = true
				r.check(statusWarn, name, filepath.Join(w.Path, file)+": "+strings.Join(keys[file], ", "),
					"their values still name .localhost or the previous Root Domain; Laneway only changes the "+
						"Env Patch's keys, so change these to the Worktree's URLs (`lane info` shows them)")
			}
		}
	}
	if !found {
		r.check(statusOK, name, "none", "")
	}
}
