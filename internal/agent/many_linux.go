package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Bey0ndStack/ersava-cli/internal/web"
)

const (
	jobWithin       = 15 * time.Minute
	manyHealthyWith = 8 * time.Minute // many programs that start on a few processors at once
)

func init() {
	var limit syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit) == nil {
		openFiles = min(openFiles, limit.Max)
	}
}

func (h *Host) manyFileOf(app string) string { return h.appFile(app, "many.json") }

// bringUpMany starts what is new or different, level by level, and leaves the rest running. When
// something does not work, the file of the release before is taken up again.
func (d *deployment) bringUpMany(ctx context.Context) ([]Thing, error) {
	if err := d.step("APPLY", "PREPARE_FAILED", func() (string, []string, error) { return d.prepare(ctx) }); err != nil {
		return nil, err
	}
	if err := d.step("BUILD", "BUILD_FAILED", func() (string, []string, error) { return d.build(ctx) }); err != nil {
		return nil, err
	}
	content, err := manyFile(d.plan, factsOf(d.plan, d.state.Secret, d.state.Random), d.secrets, d.plan.filesAccess(d.state.Secret))
	if err != nil {
		return nil, err
	}
	file := d.manyFileOf(d.plan.App)
	before, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := writeFile(file, content, 0o600); err != nil {
		return nil, err
	}
	back := func(cause error) error { return d.manyBack(ctx, file, before, cause) }
	if err := d.releaseCommandsOfMany(ctx, file); err != nil {
		return nil, back(err)
	}
	if err := d.step("ROLLOUT", "RELEASE_NOT_HEALTHY", func() (string, []string, error) { return d.startMany(ctx, file) }); err != nil {
		return nil, back(err)
	}
	if err := d.step("HEALTH_CHECK", "HEALTH_CHECK_FAILED", func() (string, []string, error) { return d.checkSite(ctx) }); err != nil {
		return nil, back(err)
	}
	if err := d.writeSite(); err != nil {
		return nil, err
	}
	// what an earlier design of another shape left
	if err := d.stopOthers(ctx); err != nil {
		return nil, err
	}
	return d.things(ctx), d.settle(ctx)
}

func (d *deployment) writeSite() error { return writeJSON(d.siteFile(d.plan.Release), d.manyEntry()) }

func (d *deployment) manyEntry() siteEntry {
	entry := entryOf(d.plan)
	entry.Release, entry.Many = manyRelease, true
	return entry
}

// startMany goes through the levels. The proxy learns about the release at the end.
func (d *deployment) startMany(ctx context.Context, file string) (string, []string, error) {
	running := d.runningIDs(ctx)
	for _, level := range d.plan.levels() {
		var names []string
		for _, s := range level {
			if s.One.Role != "job" {
				names = append(names, s.Name)
				continue
			}
			if log, err := d.runJob(ctx, file, s); err != nil {
				return "", log, err
			}
		}
		if len(names) == 0 {
			continue
		}
		if _, err := d.docker(ctx, append(upCommand(file), names...)...); err != nil {
			return "", logOf(err), err
		}
		if err := d.giveFolders(ctx, level); err != nil {
			return "", logOf(err), err
		}
		for _, s := range level {
			if s.One.Role == "job" {
				continue
			}
			if err := d.waitForOne(ctx, s); err != nil {
				return "", logOf(err), err
			}
		}
	}
	err := d.changeSites(ctx, func(s *sites) {
		if len(d.plan.Site.Routes) == 0 {
			delete(s.Apps, d.plan.App)
			return
		}
		s.Image, s.Apps[d.plan.App] = d.plan.ProxyImage, d.manyEntry()
	})
	if err != nil {
		return "", logOf(err), err
	}
	if err := d.dropOld(ctx); err != nil {
		return "", logOf(err), err
	}
	if err := d.steady(ctx); err != nil {
		return "", logOf(err), err
	}
	kept := 0
	for id := range d.runningIDs(ctx) {
		if running[id] {
			kept++
		}
	}
	return fmt.Sprintf("%d containers run; %d of them went on without a restart", len(d.runningIDs(ctx)), kept), nil, nil
}

// runJob runs a container that has an end, and waits for it.
func (d *deployment) runJob(ctx context.Context, file string, s Service) ([]string, error) {
	ctx, stop := context.WithTimeout(ctx, jobWithin)
	defer stop()
	var said transcript
	err := d.run(ctx, nil, &said, "docker", "compose", "-f", file, "run", "--rm", "--no-deps", "--no-TTY", s.Name)
	if err == nil {
		return nil, nil
	}
	return append(said.tail(), logOf(err)...), fmt.Errorf("%s did not end well: %w", s.Name, err)
}

// releaseCommandsOfMany may need what the application starts first, such as the job that makes its
// databases, so everything below the service of the command is brought up before.
func (d *deployment) releaseCommandsOfMany(ctx context.Context, file string) error {
	if len(d.plan.ReleaseCommands) == 0 {
		d.tell(StepReport{Step: "RELEASE", Status: "SKIPPED"})
		return nil
	}
	return d.step("RELEASE", "RELEASE_COMMAND_FAILED", func() (string, []string, error) {
		ready := map[string]bool{}
		var said transcript
		for _, c := range d.plan.ReleaseCommands {
			if log, err := d.bringNeeded(ctx, file, c.Service, ready); err != nil {
				return "", log, err
			}
			err := d.run(ctx, nil, &said, "docker", "compose", "-f", file, "run", "--rm", "--no-deps", "--no-TTY", "--entrypoint", "sh", c.Service, "-c", c.Command)
			if err != nil {
				return "", append(said.tail(), logOf(err)...), fmt.Errorf("%s: %w", c.Command, err)
			}
		}
		return "", said.tail(), nil
	})
}

func (d *deployment) bringNeeded(ctx context.Context, file, name string, ready map[string]bool) ([]string, error) {
	by := map[string]Service{}
	for _, s := range d.plan.Services {
		by[s.Name] = s
	}
	for _, other := range by[name].One.After {
		s, known := by[other]
		if !known || ready[other] || (s.One.Role != "job" && s.One.Role != "store") {
			continue // a service of the same release waits for the command itself
		}
		ready[other] = true
		if log, err := d.bringNeeded(ctx, file, other, ready); err != nil {
			return log, err
		}
		if s.One.Role == "job" {
			if log, err := d.runJob(ctx, file, s); err != nil {
				return log, err
			}
			continue
		}
		if _, err := d.docker(ctx, append(upCommand(file), other)...); err != nil {
			return logOf(err), err
		}
		if err := d.giveFolders(ctx, []Service{s}); err != nil {
			return logOf(err), err
		}
		if err := d.waitForOne(ctx, s); err != nil {
			return logOf(err), err
		}
	}
	return nil, nil
}

type oneState struct {
	container
	Health string
}

func (d *deployment) copyOf(ctx context.Context, service string) (*oneState, error) {
	ids, err := d.manyIDs(ctx, service)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	found, err := d.inspect(ctx, ids[:1])
	if err != nil || len(found) == 0 {
		return nil, err
	}
	health, err := d.docker(ctx, "inspect", "--format", "{{if .State.Health}}{{.State.Health.Status}}{{end}}", ids[0])
	return &oneState{container: found[0], Health: health}, err
}

// waitForOne: a page for what answers visitors, its own command where the authors gave one, an
// open port for the rest, and ten quiet seconds for what has no port.
func (d *deployment) waitForOne(ctx context.Context, s Service) error {
	deadline := d.now().Add(manyHealthyWith)
	visitor := web.Client(5 * time.Second)
	for quiet := 0; ; quiet++ {
		c, err := d.copyOf(ctx, s.Name)
		if err != nil {
			return err
		}
		if c == nil {
			return fmt.Errorf("%s was not started", s.Name)
		}
		if err := d.crashed(ctx, s, c.container); err != nil {
			return err
		}
		address := c.NetworkSettings.Networks[d.plan.App].IPAddress
		last := errors.New("it is still starting")
		switch {
		case c.State.Status != "running":
		case s.One.Visitors:
			var status int
			status, last = asks(ctx, visitor, fmt.Sprintf("http://%s%s", net.JoinHostPort(address, strconv.Itoa(s.Port)), s.HealthPath), d.host())
			if d.plan.enough(s.Name, status) {
				last = nil
			}
		case len(s.One.Health) > 0:
			if c.Health == "healthy" {
				last = nil
			}
		case s.Port != 0:
			last = listens(ctx, address, s.Port)
		case quiet >= 5:
			last = nil
		}
		if last == nil {
			return nil
		}
		if d.now().After(deadline) {
			return d.whatItSaid(ctx, c.container, fmt.Errorf("%s does not work: %w", s.Name, last))
		}
		if err := d.pause(ctx, 2*time.Second); err != nil {
			return err
		}
	}
}

// steady waits until every container has stayed up for a while. One can answer once and end a
// moment later, again and again: Immich did, when its database ran out of memory. What this release
// did not touch has been up for long, so it costs no time.
func (d *deployment) steady(ctx context.Context) error {
	deadline := d.now().Add(steadyWithin)
	for {
		wait := time.Duration(0)
		for _, s := range d.plan.Services {
			if s.One.Role == "job" {
				continue
			}
			c, err := d.copyOf(ctx, s.Name)
			if err != nil {
				return err
			}
			if c == nil {
				return fmt.Errorf("%s was not started", s.Name)
			}
			if c.State.OOMKilled {
				d.starved = append(d.starved, c.ID)
			}
			rest := steadyFor
			if c.State.Status == "running" {
				rest = steadyFor - d.now().Sub(c.State.StartedAt)
			}
			if rest > 0 && d.now().Add(rest).After(deadline) {
				return d.whatItSaid(ctx, c.container, d.whyNotSteady(ctx, s, c.container))
			}
			wait = max(wait, rest)
		}
		if wait <= 0 {
			return nil
		}
		if err := d.pause(ctx, min(wait, 5*time.Second)); err != nil {
			return err
		}
	}
}

// whyNotSteady names the one that ran out of memory, which can be another than the one that ends:
// an application that loses its database goes as well.
func (d *deployment) whyNotSteady(ctx context.Context, s Service, c container) error {
	for _, other := range d.plan.Services {
		if one, err := d.copyOf(ctx, other.Name); err == nil && one != nil && slices.Contains(d.starved, one.ID) {
			return d.hungry(other, s)
		}
	}
	return fmt.Errorf("%s answers, and ends again and again: it was started %d times", s.Name, c.RestartCount+1)
}

func listens(ctx context.Context, address string, port int) error {
	dialer := net.Dialer{Timeout: 3 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(address, strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("nothing answers on port %d", port)
	}
	return conn.Close()
}

// ───────────────────────── containers that are there ─────────────────────────

func manyFilter(app string) string {
	return "label=com.docker.compose.project=" + releaseProject(app, manyRelease)
}

func (d *deployment) manyIDs(ctx context.Context, service string) ([]string, error) {
	return d.lines(ctx, "ps", "--all", "--quiet", "--no-trunc", "--filter", manyFilter(d.plan.App),
		"--filter", "label=com.docker.compose.oneoff=False", "--filter", "label="+labelService+"="+service)
}

func (d *deployment) runningIDs(ctx context.Context) map[string]bool {
	ids, _ := d.lines(ctx, "ps", "--quiet", "--no-trunc", "--filter", manyFilter(d.plan.App))
	found := map[string]bool{}
	for _, id := range ids {
		found[id] = true
	}
	return found
}

// dropOld removes the containers that the plan no longer has.
func (d *deployment) dropOld(ctx context.Context) error {
	wanted := map[string]bool{}
	for _, s := range d.plan.Services {
		wanted[s.Name] = true
	}
	return d.removeMany(ctx, func(service string) bool { return !wanted[service] })
}

func (d *deployment) removeMany(ctx context.Context, which func(service string) bool) error {
	out, err := d.docker(ctx, "ps", "--all", "--no-trunc", "--filter", manyFilter(d.plan.App), "--format", `{{.ID}} {{.Label "`+labelService+`"}}`)
	if err != nil {
		return err
	}
	var ids []string
	for _, line := range strings.Split(out, "\n") {
		if id, service, ok := strings.Cut(line, " "); ok && which(service) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if _, err := d.docker(ctx, append([]string{"stop", "--timeout", "30"}, ids...)...); err != nil {
		return err
	}
	_, err = d.docker(ctx, append([]string{"rm", "--force", "--volumes"}, ids...)...)
	return err
}

// manyBack takes up the containers of the release before. What did not change was never touched.
func (d *deployment) manyBack(ctx context.Context, file string, before []byte, cause error) error {
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
	defer stop()
	if len(before) == 0 {
		// the first one of its kind: an application of another shape may still run beside it
		err := errors.Join(d.manyAway(ctx), d.sitesBackFromMany(ctx))
		return errors.Join(cause, err)
	}
	if err := writeFile(file, before, 0o600); err != nil {
		return errors.Join(cause, err)
	}
	var old struct {
		Services map[string]struct {
			Restart string `json:"restart"`
		} `json:"services"`
	}
	if err := readJSON(file, &old); err != nil {
		return errors.Join(cause, err)
	}
	args := upCommand(file)
	for name, s := range old.Services {
		if s.Restart != "no" { // a job ran already
			args = append(args, name)
		}
	}
	if _, err := d.docker(ctx, args...); err != nil {
		return errors.Join(cause, fmt.Errorf("the release before could not be started again: %w", err))
	}
	err := d.removeMany(ctx, func(service string) bool { _, known := old.Services[service]; return !known })
	return errors.Join(cause, err, d.sitesBackFromMany(ctx))
}

func (d *deployment) sitesBackFromMany(ctx context.Context) error {
	known, err := d.loadSites()
	entry, open := known.Apps[d.plan.App]
	if err != nil || !open || !entry.Many {
		return err
	}
	old := siteEntry{}
	if d.state.Release != "" {
		if err := readJSON(d.siteFile(d.state.Release), &old); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return d.changeSites(ctx, func(s *sites) {
		if len(old.Site.Routes) == 0 {
			delete(s.Apps, d.plan.App)
		} else {
			s.Apps[d.plan.App] = old
		}
	})
}

// manyAway removes the containers of an application of many, and keeps its folders.
func (d *deployment) manyAway(ctx context.Context) error {
	if err := d.removeMany(ctx, func(string) bool { return true }); err != nil {
		return err
	}
	if err := os.Remove(d.manyFileOf(d.plan.App)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// ───────────────────────── data stores ─────────────────────────

// openFiles waits for the store for files, makes its buckets, and lets the proxy lead to it before
// the containers start: some look for their bucket first.
func (d *deployment) openFiles(ctx context.Context) error {
	files := d.plan.Site.Files
	var commands strings.Builder
	for _, bucket := range files.Buckets {
		fmt.Fprintf(&commands, "s3.bucket.create -name %s\n", bucket.Name)
	}
	deadline := d.now().Add(readyWithin)
	for {
		var out transcript
		err := d.run(ctx, strings.NewReader("s3.bucket.list\n"), &out, "docker", "compose", "-p", dataProject(d.plan.App), "exec", "--no-TTY", "files", "weed", "shell")
		there := strings.Join(out.tail(), "\n")
		missing := 0
		for _, bucket := range files.Buckets {
			if !strings.Contains(there, bucket.Name) {
				missing++
			}
		}
		if err == nil && missing == 0 {
			break
		}
		if d.now().After(deadline) {
			log, _ := d.docker(ctx, "compose", "-p", dataProject(d.plan.App), "logs", "--no-log-prefix", "--tail", "40", "files")
			return &Failure{Program: "The store for files did not start", Log: tail(log + "\n" + there), Err: errors.New("it has no buckets")}
		}
		_ = d.run(ctx, strings.NewReader(commands.String()), &out, "docker", "compose", "-p", dataProject(d.plan.App), "exec", "--no-TTY", "files", "weed", "shell")
		if err := d.pause(ctx, 2*time.Second); err != nil {
			return err
		}
	}
	known, err := d.loadSites()
	if err != nil {
		return err
	}
	entry, open := known.Apps[d.plan.App]
	if open && (entry.Site.Domain != d.plan.Site.Domain || entry.Site.Files != nil) {
		return nil
	}
	if !open {
		entry = d.manyEntry()
	}
	entry.Site.Files = files
	return d.changeSites(ctx, func(s *sites) { s.Image, s.Apps[d.plan.App] = d.plan.ProxyImage, entry })
}

// openToAll lets the user of a MySQL database make one for each service. PostgreSQL's may already.
func (d *deployment) openToAll(ctx context.Context) error {
	if d.plan.Database == nil || d.plan.Database.Engine != "mysql" {
		return nil
	}
	grant := `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -h 127.0.0.1 -u root -e "GRANT ALL PRIVILEGES ON *.* TO '$MYSQL_USER'@'%'"`
	return d.inDatabase(ctx, d.plan.App, nil, &transcript{}, []string{"sh", "-c", grant})
}

func (d *deployment) makeRandom() error {
	if d.plan.Site.Files != nil && d.state.Secret.Files == "" {
		for _, one := range []*string{&d.state.Secret.FilesKey, &d.state.Secret.Files} {
			made, err := password()
			if err != nil {
				return err
			}
			*one = made
		}
	}
	for _, name := range d.plan.Many.Random {
		if d.state.Random[name] != "" {
			continue
		}
		made, err := password()
		if err != nil {
			return err
		}
		if d.state.Random == nil {
			d.state.Random = map[string]string{}
		}
		d.state.Random[name] = made
	}
	return nil
}
