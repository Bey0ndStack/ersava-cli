package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	mostFound    = 200
	mostFileSize = 1 << 20
	longestName  = 255
)

// census looks around. Whatever cannot be read is named and does not stop the rest.
func (h *Host) census(ctx context.Context) Census {
	c := Census{
		Containers: []FoundContainer{}, Units: []FoundUnit{}, Processes: []FoundProcess{}, Kept: []FoundKept{},
		Sites: []FoundSite{}, Folders: []FoundFolder{}, Timers: []FoundTimer{}, Blind: []string{},
	}
	if engine, _ := h.dockerVersions(ctx); engine != "" {
		var err error
		if c.Containers, err = h.foundContainers(ctx); err != nil {
			c.Blind = append(c.Blind, "containers: "+limit(err.Error(), 200))
		}
	}
	c.Units = h.foundUnits(ctx)
	c.Processes = h.foundProcesses()
	c.Kept = h.foundKept()
	c.Sites = h.foundSites()
	c.Timers = h.foundTimers()
	c.Folders = h.foundFolders(c)
	return c
}

func short(text string) string { return limit(strings.TrimSpace(text), longestName) }

func (h *Host) small(path string) string {
	file, err := os.Open(filepath.Join(h.root, path))
	if err != nil {
		return ""
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > mostFileSize {
		return ""
	}
	var b strings.Builder
	_, _ = bufio.NewReader(file).WriteTo(&b)
	return b.String()
}

// files lists what matches below the root, without the root, in a steady order.
func (h *Host) files(patterns ...string) []string {
	var found []string
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(filepath.Join(h.root, pattern))
		for _, m := range matches {
			if short, err := filepath.Rel(h.root, m); err == nil {
				found = append(found, "/"+short)
			}
		}
	}
	slices.Sort(found)
	found = slices.Compact(found)
	return found[:min(len(found), mostFound)]
}

// ───────────────────────── Docker ─────────────────────────

type inspected struct {
	ID           string `json:"Id"`
	Name         string
	Image        string
	RestartCount int
	State        struct {
		Status    string
		StartedAt string
		Health    *struct{ Status string }
	}
	Config struct {
		Image  string
		Env    []string
		Labels map[string]string
	}
	Mounts          []struct{ Type, Name, Source, Destination string }
	NetworkSettings struct {
		Ports    map[string][]struct{ HostIp, HostPort string } //nolint:revive // as Docker writes it
		Networks map[string]any
	}
}

// Who else looks after a container, by a label that only it writes.
var managers = []struct{ label, name string }{
	{labelApp, ownProcess},
	{"coolify.managed", "coolify"},
	{"com.dokploy", "dokploy"},
	{"com.caprover", "caprover"},
	{"com.docker.swarm.service.name", "swarm"},
	{"io.portainer", "portainer"},
	{"io.kubernetes.pod.name", "kubernetes"},
}

func managerOf(labels map[string]string) string {
	for _, m := range managers {
		for label := range labels {
			if strings.HasPrefix(label, m.label) {
				return m.name
			}
		}
	}
	return ""
}

func (h *Host) foundContainers(ctx context.Context) ([]FoundContainer, error) {
	found := []FoundContainer{}
	ids, err := h.lines(ctx, "ps", "--all", "--quiet", "--no-trunc")
	if err != nil || len(ids) == 0 {
		return found, err
	}
	out, err := h.docker(ctx, append([]string{"inspect", "--type", "container"}, ids[:min(len(ids), mostFound)]...)...)
	var all []inspected
	// one that ended meanwhile makes inspect fail, and the others are still told
	if jsonErr := json.Unmarshal([]byte(out), &all); jsonErr != nil {
		if err == nil {
			err = jsonErr
		}
		return found, err
	}
	for _, one := range all {
		labels := one.Config.Labels
		c := FoundContainer{
			ID: limit(one.ID, 12), Name: short(strings.TrimPrefix(one.Name, "/")), Image: short(one.Config.Image),
			ImageID: limit(strings.TrimPrefix(one.Image, "sha256:"), 12), State: one.State.Status,
			Restarts: one.RestartCount, Started: limit(one.State.StartedAt, 40),
			Project: short(labels["com.docker.compose.project"]), Service: short(labels["com.docker.compose.service"]),
			Folder: short(labels["com.docker.compose.project.working_dir"]), Manager: managerOf(labels), App: short(labels[labelApp]),
			Ports: []FoundPort{}, Networks: []string{}, Mounts: []FoundMount{}, Names: []string{},
		}
		if one.State.Health != nil {
			c.Health = one.State.Health.Status
		}
		for inside, outside := range one.NetworkSettings.Ports {
			number, _ := strconv.Atoi(strings.SplitN(inside, "/", 2)[0])
			p := FoundPort{Inside: number}
			for _, o := range outside {
				p.Outside, _ = strconv.Atoi(o.HostPort)
				p.Public = p.Public || (o.HostIp != "127.0.0.1" && o.HostIp != "::1")
			}
			c.Ports = append(c.Ports, p)
		}
		slices.SortFunc(c.Ports, func(a, b FoundPort) int { return a.Inside - b.Inside })
		for network := range one.NetworkSettings.Networks {
			c.Networks = append(c.Networks, short(network))
		}
		slices.Sort(c.Networks)
		for _, m := range one.Mounts {
			if m.Type == "volume" || m.Type == "bind" {
				from := m.Source
				if m.Type == "volume" {
					from = m.Name
				}
				c.Mounts = append(c.Mounts, FoundMount{Kind: m.Type, From: short(from), To: short(m.Destination)})
			}
		}
		slices.SortFunc(c.Mounts, func(a, b FoundMount) int { return strings.Compare(a.To, b.To) })
		for _, pair := range one.Config.Env {
			variable, _, _ := strings.Cut(pair, "=") // the value stays here
			c.Names = append(c.Names, short(variable))
		}
		slices.Sort(c.Names)
		c.Names, c.Mounts, c.Ports = first(c.Names), first(c.Mounts), first(c.Ports)
		found = append(found, c)
	}
	slices.SortFunc(found, func(a, b FoundContainer) int { return strings.Compare(a.Name, b.Name) })
	return found, nil
}

func first[T any](list []T) []T { return list[:min(len(list), mostFound)] }

// ───────────────────────── programs without a container ─────────────────────────

// whatRuns is the file that runs, and the script when that file is only an interpreter. Arguments
// can hold passwords, so nothing else of a command leaves this server.
func whatRuns(command string) string {
	words := strings.Fields(strings.TrimLeft(command, "-@:+!"))
	for len(words) > 0 && strings.Contains(words[0], "=") { // VARIABLE=value in front of it
		words = words[1:]
	}
	if len(words) == 0 {
		return ""
	}
	said := words[0]
	if interpreter.MatchString(filepath.Base(said)) {
		for _, word := range words[1:] {
			if script.MatchString(word) {
				return short(said + " " + word)
			}
		}
	}
	return short(said)
}

var (
	interpreter = regexp.MustCompile(`^(node|bun|deno|php|ruby|perl|java|sh|bash|env|python[\d.]*)$`)
	script      = regexp.MustCompile(`^[\w./-]+\.(js|mjs|cjs|ts|py|php|rb|pl|jar|sh)$`)
)

func (h *Host) foundUnits(ctx context.Context) []FoundUnit {
	found := []FoundUnit{}
	for _, path := range h.files("etc/systemd/system/*.service") {
		unit := filepath.Base(path)
		info, err := os.Lstat(filepath.Join(h.root, path))
		// links lead to what the system brought along
		if err != nil || !info.Mode().IsRegular() || strings.HasPrefix(unit, "ersava") || strings.HasPrefix(unit, "snap") {
			continue
		}
		u := FoundUnit{Name: short(strings.TrimSuffix(unit, ".service"))}
		for _, line := range strings.Split(h.small(path), "\n") {
			key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
			switch strings.TrimSpace(key) {
			case "ExecStart":
				u.Program = whatRuns(value)
			case "WorkingDirectory":
				u.Folder = short(strings.TrimLeft(strings.TrimSpace(value), "-"))
			case "User":
				u.User = short(value)
			}
		}
		if u.Program == "" {
			continue
		}
		state, _ := h.says(ctx, "systemctl", "is-active", unit)
		u.State = limit(state, 20)
		found = append(found, u)
	}
	return found
}

// says runs a program that only reads and returns its words, also when it ends with an error.
func (h *Host) says(ctx context.Context, program string, args ...string) (string, error) {
	var b strings.Builder
	err := h.run(ctx, nil, &b, program, args...)
	return strings.TrimSpace(b.String()), err
}

var unitOf = regexp.MustCompile(`/([^/\n]+)\.service(?:/|\n|$)`)

func (h *Host) foundProcesses() []FoundProcess {
	found := []FoundProcess{}
	for port, pid := range holdersOf(filepath.Join(h.root, "proc")) {
		folder := filepath.Join(h.root, "proc", pid)
		group, _ := os.ReadFile(filepath.Join(folder, "cgroup"))
		if strings.Contains(string(group), "docker") || strings.Contains(string(group), "containerd") {
			continue // told as a container
		}
		comm, _ := os.ReadFile(filepath.Join(folder, "comm"))
		p := FoundProcess{Port: port, Name: short(string(comm))}
		if p.Name == "docker-proxy" || p.Name == "systemd" || strings.HasPrefix(p.Name, "ersava") {
			continue
		}
		if cwd, err := os.Readlink(filepath.Join(folder, "cwd")); err == nil && cwd != "/" {
			p.Folder = short(cwd)
		}
		if unit := unitOf.FindStringSubmatch(string(group)); unit != nil {
			p.Unit = short(unit[1])
		}
		found = append(found, p)
	}
	slices.SortFunc(found, func(a, b FoundProcess) int { return a.Port - b.Port })
	return first(found)
}

func (h *Host) foundKept() []FoundKept {
	found := []FoundKept{}
	for _, path := range h.files("root/.pm2/dump.pm2", "home/*/.pm2/dump.pm2") {
		var all []struct {
			Name      string `json:"name"`
			Script    string `json:"pm_exec_path"`
			Folder    string `json:"pm_cwd"`
			Instances any    `json:"instances"`
		}
		if json.Unmarshal([]byte(h.small(path)), &all) != nil {
			continue
		}
		at := map[string]int{}
		for _, one := range all {
			key := one.Name + "\n" + one.Folder
			if i, known := at[key]; known { // a copy of its own in the list for each instance
				found[i].Copies++
				continue
			}
			at[key] = len(found)
			found = append(found, FoundKept{Name: short(one.Name), Script: short(one.Script), Folder: short(one.Folder), Copies: 1})
		}
	}
	return first(found)
}

func (h *Host) foundTimers() []FoundTimer {
	found := []FoundTimer{}
	for _, path := range h.files("etc/crontab", "etc/cron.d/*", "var/spool/cron/*", "var/spool/cron/crontabs/*") {
		system := strings.HasPrefix(path, "/etc/") // these name a user before the command
		for _, line := range strings.Split(h.small(path), "\n") {
			words := strings.Fields(line)
			if len(words) < 2 || strings.HasPrefix(words[0], "#") || strings.Contains(words[0], "=") {
				continue
			}
			times := 5
			if strings.HasPrefix(words[0], "@") {
				times = 1
			}
			skip := times
			if system {
				skip++
			}
			if len(words) <= skip || (times == 5 && strings.Contains(words[1], "=")) {
				continue
			}
			what := whatRuns(strings.Join(words[skip:], " "))
			if distro[filepath.Base(path)] || what == "cd" && path == "/etc/crontab" || what == "test" {
				continue
			}
			found = append(found, FoundTimer{File: short(path), Schedule: short(strings.Join(words[:times], " ")), Program: what})
		}
	}
	return first(found)
}

// what Debian, Ubuntu and RHEL bring along
var distro = map[string]bool{"e2scrub_all": true, "sysstat": true, "popularity-contest": true, "0hourly": true, "raid-check": true, "mdadm": true}

// ───────────────────────── web servers ─────────────────────────

func (h *Host) foundSites() []FoundSite {
	found := []FoundSite{}
	for _, path := range h.files("etc/nginx/nginx.conf", "etc/nginx/conf.d/*.conf", "etc/nginx/sites-enabled/*") {
		found = append(found, nginxSites(path, h.small(path))...)
	}
	for _, path := range h.files("etc/caddy/Caddyfile", "etc/caddy/conf.d/*", "etc/caddy/sites/*") {
		found = append(found, caddySites(path, h.small(path))...)
	}
	for _, path := range h.files("etc/apache2/sites-enabled/*", "etc/httpd/conf.d/*.conf") {
		found = append(found, apacheSites(path, h.small(path))...)
	}
	return first(found)
}

// block is a part of a configuration in braces: what stands before it, and what is inside.
type block struct {
	head   []string
	lines  [][]string
	blocks []*block
}

// words that belong together; a # begins a comment, quotes hold spaces together
var token = regexp.MustCompile(`#[^\n]*|"(?:[^"\\]|\\.)*"|'[^']*'|[{};\n]|[^\s{};"']+`)

// readBlocks reads nginx and Caddy alike. ends: what closes a line in this language.
func readBlocks(text, ends string) *block {
	top := &block{}
	stack := []*block{top}
	var words []string
	flush := func() {
		if len(words) > 0 {
			at := stack[len(stack)-1]
			at.lines = append(at.lines, words)
			words = nil
		}
	}
	for _, t := range token.FindAllString(text, 200_000) {
		switch {
		case t[0] == '#' || t == "\n" && ends != "\n":
		case t == ends || t == "\n" || t == ";":
			flush()
		case t == "{":
			inner := &block{head: words}
			at := stack[len(stack)-1]
			at.blocks, words = append(at.blocks, inner), nil
			stack = append(stack, inner)
		case t == "}":
			flush()
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		default:
			words = append(words, strings.Trim(t, `"'`))
		}
	}
	flush()
	return top
}

func (b *block) every(visit func(*block)) {
	visit(b)
	for _, inner := range b.blocks {
		inner.every(visit)
	}
}

// leadsTo keeps where a request goes and drops a path, a query or a password in the address.
func leadsTo(text string) string {
	if strings.HasPrefix(text, "unix:") || strings.HasPrefix(text, "unix//") {
		return short(strings.SplitN(strings.Replace(text, "unix//", "unix:/", 1), ":/var/www", 2)[0])
	}
	if !strings.Contains(text, "://") {
		text = "http://" + text
	}
	address, err := url.Parse(text)
	if err != nil || address.Host == "" || strings.Contains(address.Host, "$") {
		return ""
	}
	return short(address.Host)
}

func add(list []string, one string) []string {
	if one == "" || slices.Contains(list, one) || len(list) >= 50 {
		return list
	}
	return append(list, one)
}

func nginxSites(path, text string) []FoundSite {
	top := readBlocks(text, ";")
	groups := map[string][]string{} // upstream blocks
	top.every(func(b *block) {
		if len(b.head) == 2 && b.head[0] == "upstream" {
			for _, line := range b.lines {
				if line[0] == "server" && len(line) > 1 {
					groups[b.head[1]] = add(groups[b.head[1]], leadsTo(line[1]))
				}
			}
		}
	})
	var found []FoundSite
	top.every(func(b *block) {
		if len(b.head) != 1 || b.head[0] != "server" {
			return
		}
		site := FoundSite{Server: "nginx", File: short(path), Names: []string{}, To: []string{}}
		b.every(func(part *block) {
			for _, line := range part.lines {
				if len(line) < 2 {
					continue
				}
				switch line[0] {
				case "server_name":
					for _, n := range line[1:] {
						site.Names = add(site.Names, short(n))
					}
				case "listen":
					site.TLS = site.TLS || slices.Contains(line, "ssl")
				case "root":
					if site.Folder == "" {
						site.Folder = short(line[1])
					}
				case "proxy_pass", "fastcgi_pass", "uwsgi_pass", "grpc_pass":
					to := leadsTo(line[1])
					if group, known := groups[to]; known {
						for _, one := range group {
							site.To = add(site.To, one)
						}
					} else {
						site.To = add(site.To, to)
					}
				}
			}
		})
		if len(site.To) > 0 || site.Folder != "" {
			found = append(found, site)
		}
	})
	return found
}

func caddySites(path, text string) []FoundSite {
	var found []FoundSite
	for _, b := range readBlocks(text, "\n").blocks {
		if len(b.head) == 0 || strings.HasPrefix(b.head[0], "(") { // settings, and parts to be included
			continue
		}
		site := FoundSite{Server: "caddy", File: short(path), Names: []string{}, To: []string{}, TLS: true}
		for _, n := range b.head {
			n = strings.TrimSuffix(n, ",")
			if strings.HasPrefix(n, "http://") || strings.HasPrefix(n, ":") {
				site.TLS = false
			}
			site.Names = add(site.Names, short(strings.TrimPrefix(strings.TrimPrefix(n, "https://"), "http://")))
		}
		b.every(func(part *block) {
			lines := part.lines
			if len(part.head) > 0 && part != b {
				lines = append(lines, part.head)
			}
			for _, line := range lines {
				switch line[0] {
				case "reverse_proxy", "php_fastcgi":
					for _, to := range line[1:] {
						if !strings.HasPrefix(to, "/") && !strings.HasPrefix(to, "@") && to != "*" {
							site.To = add(site.To, leadsTo(to))
						}
					}
				case "root":
					site.Folder = short(line[len(line)-1])
				}
			}
		})
		if len(site.To) > 0 || site.Folder != "" {
			found = append(found, site)
		}
	}
	return found
}

func apacheSites(path, text string) []FoundSite {
	var found []FoundSite
	var site *FoundSite
	for _, line := range strings.Split(text, "\n") {
		words := strings.Fields(line)
		if len(words) == 0 || strings.HasPrefix(words[0], "#") {
			continue
		}
		switch key := strings.ToLower(words[0]); {
		case key == "<virtualhost":
			site = &FoundSite{Server: "apache", File: short(path), Names: []string{}, To: []string{}, TLS: strings.Contains(line, ":443")}
		case key == "</virtualhost>" && site != nil:
			if len(site.To) > 0 || site.Folder != "" {
				found = append(found, *site)
			}
			site = nil
		case site == nil || len(words) < 2:
		case key == "servername" || key == "serveralias":
			for _, n := range words[1:] {
				site.Names = add(site.Names, short(n))
			}
		case key == "documentroot":
			site.Folder = short(strings.Trim(words[1], `"`))
		case key == "proxypass" && len(words) > 2 && words[2] != "!":
			site.To = add(site.To, leadsTo(words[2]))
		}
	}
	return found
}

// ───────────────────────── where the code is ─────────────────────────

// foundFolders follows the folders that running things named. It does not search the disk.
func (h *Host) foundFolders(c Census) []FoundFolder {
	var places []string
	for _, x := range c.Containers {
		places = append(places, x.Folder)
	}
	for _, x := range c.Units {
		places = append(places, x.Folder)
	}
	for _, x := range c.Kept {
		places = append(places, x.Folder)
	}
	for _, x := range c.Processes {
		places = append(places, x.Folder)
	}
	for _, x := range c.Sites {
		places = append(places, x.Folder)
	}
	slices.Sort(places)
	found, seen := []FoundFolder{}, map[string]bool{}
	for _, place := range slices.Compact(places) {
		for range 4 { // the application is often a folder of its repository
			if !filepath.IsAbs(place) || place == "/" || seen[place] {
				break
			}
			seen[place] = true
			if folder, ok := h.workingCopy(place); ok {
				found = append(found, folder)
				break
			}
			place = filepath.Dir(place)
		}
	}
	return first(found)
}

var (
	remoteURL = regexp.MustCompile(`(?m)^\s*url\s*=\s*(\S+)`)
	commitID  = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

func (h *Host) workingCopy(path string) (FoundFolder, bool) {
	head := strings.TrimSpace(h.small(filepath.Join(path, ".git/HEAD")))
	if head == "" {
		return FoundFolder{}, false
	}
	f := FoundFolder{Path: short(path)}
	if ref, ok := strings.CutPrefix(head, "ref: "); ok && !strings.Contains(ref, "..") {
		f.Branch = short(strings.TrimPrefix(ref, "refs/heads/"))
		head = strings.TrimSpace(h.small(filepath.Join(path, ".git", ref)))
		if head == "" {
			for _, line := range strings.Split(h.small(filepath.Join(path, ".git/packed-refs")), "\n") {
				if id, ok := strings.CutSuffix(line, " "+ref); ok {
					head = id
				}
			}
		}
	}
	if commitID.MatchString(head) {
		f.Commit = head
	}
	if m := remoteURL.FindStringSubmatch(h.small(filepath.Join(path, ".git/config"))); m != nil {
		f.Remote = withoutPassword(m[1])
	}
	return f, true
}

// withoutPassword: a token in the address of a repository is a common way to clone a private one.
func withoutPassword(remote string) string {
	if address, err := url.Parse(remote); err == nil && address.Host != "" {
		address.User, address.RawQuery, address.Fragment = nil, "", ""
		return short(address.String())
	}
	if at := strings.LastIndex(remote, "@"); at >= 0 { // git@host:path
		return short(remote[at+1:])
	}
	return short(remote)
}
