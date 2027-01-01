package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const aContainer = `[{"Id":"0123456789abcdef0123","Name":"/shop-web-1","Image":"sha256:feedfacecafebeef","RestartCount":3,
"State":{"Status":"running","StartedAt":"2026-12-01T10:00:00Z","Health":{"Status":"healthy"}},
"Config":{"Image":"shop:latest","Env":["DATABASE_URL=postgres://shop:hunter2@db/shop","PORT=3000"],
"Labels":{"com.docker.compose.project":"shop","com.docker.compose.service":"web","com.docker.compose.project.working_dir":"/srv/shop"}},
"Mounts":[{"Type":"volume","Name":"shop_uploads","Source":"/var/lib/docker/volumes/x","Destination":"/app/uploads"},{"Type":"tmpfs","Destination":"/tmp"}],
"NetworkSettings":{"Ports":{"3000/tcp":[{"HostIp":"127.0.0.1","HostPort":"8080"}],"9000/tcp":null},"Networks":{"shop_default":{}}}}]`

// A server somebody set up by hand, as they are found: nginx before Compose, a program under
// systemd, one under pm2, a working copy that was cloned with a token.
func aServerByHand(t *testing.T) *machine {
	m := newMachine(t)
	m.answers["docker version"] = "28.1.0\n"
	m.answers["docker ps --all --quiet --no-trunc"] = "0123456789abcdef0123\n"
	m.answers["docker inspect"] = aContainer
	m.answers["systemctl is-active billing.service"] = "active\n"
	m.write("etc/nginx/sites-enabled/shop", `
upstream app { server 127.0.0.1:8080; }
server {
    listen 443 ssl; # the shop
    server_name shop.example www.shop.example;
    ssl_certificate_key /etc/ssl/private/shop.key;
    location / { proxy_pass http://app; proxy_set_header Authorization "Bearer s3cret"; }
    location /billing/ { proxy_pass http://user:pa55@127.0.0.1:5000/x?token=abc; }
}
server { listen 80; server_name old.example; return 301 https://shop.example; }
server { listen 80; server_name files.example; root /var/www/files; }`)
	m.write("etc/caddy/Caddyfile", "{\n\temail a@b.c\n}\nblog.example, www.blog.example {\n\tbasic_auth {\n\t\tbob $2a$14$hash\n\t}\n\treverse_proxy /api/* localhost:4000\n\thandle {\n\t\troot * /srv/blog\n\t\tfile_server\n\t}\n}\n")
	m.write("etc/apache2/sites-enabled/000.conf", "<VirtualHost *:80>\n ServerName php.example\n DocumentRoot \"/var/www/php\"\n SetEnv DB_PASSWORD hunter2\n</VirtualHost>\n")
	m.write("etc/systemd/system/billing.service", "[Service]\nUser=deploy\nWorkingDirectory=/srv/billing/app\nEnvironment=STRIPE=sk_live_1\nExecStart=/usr/bin/python3 -u main.py --password hunter2\n")
	m.write("etc/systemd/system/ersava-agent.service", "[Service]\nExecStart=/usr/local/bin/ersava-agent run\n")
	m.write("home/deploy/.pm2/dump.pm2", `[{"name":"mailer","pm_exec_path":"/srv/mailer/index.js","pm_cwd":"/srv/mailer","env":{"SMTP_PASSWORD":"hunter2"}},{"name":"mailer","pm_exec_path":"/srv/mailer/index.js","pm_cwd":"/srv/mailer"}]`)
	m.write("srv/billing/.git/HEAD", "ref: refs/heads/main\n")
	m.write("srv/billing/.git/packed-refs", "# pack-refs\n"+strings.Repeat("a", 40)+" refs/heads/main\n")
	m.write("srv/billing/.git/config", "[remote \"origin\"]\n\turl = https://deploy:ghp_secret@github.com/acme/billing.git\n")
	m.write("srv/shop/.git/HEAD", strings.Repeat("b", 40)+"\n")
	m.write("var/spool/cron/crontabs/root", "MAILTO=a@b.c\n0 3 * * * PGPASSWORD=hunter2 /root/backup.sh\n@daily /usr/bin/php /srv/shop/cron.php --key=abc\n")
	m.write("etc/cron.d/clean", "*/5 * * * * root /usr/local/bin/clean --token hunter2\n")
	return m
}

func TestTheCensusOfAServerThatWasSetUpByHand(t *testing.T) {
	c := aServerByHand(t).census(context.Background())
	if len(c.Blind) != 0 || len(c.Containers) != 1 {
		t.Fatalf("containers: %+v, blind: %v", c.Containers, c.Blind)
	}
	web := c.Containers[0]
	if web.Name != "shop-web-1" || web.Project != "shop" || web.Service != "web" || web.Folder != "/srv/shop" || web.Health != "healthy" || web.Restarts != 3 {
		t.Errorf("container: %+v", web)
	}
	if want := []FoundPort{{Inside: 3000, Outside: 8080}, {Inside: 9000}}; !reflect.DeepEqual(web.Ports, want) {
		t.Errorf("ports: %+v", web.Ports)
	}
	if want := []string{"DATABASE_URL", "PORT"}; !reflect.DeepEqual(web.Names, want) {
		t.Errorf("names: %v", web.Names)
	}
	if want := []FoundMount{{"volume", "shop_uploads", "/app/uploads"}}; !reflect.DeepEqual(web.Mounts, want) {
		t.Errorf("mounts: %v", web.Mounts)
	}
	sites := []FoundSite{
		{"nginx", "/etc/nginx/sites-enabled/shop", []string{"shop.example", "www.shop.example"}, true, []string{"127.0.0.1:8080", "127.0.0.1:5000"}, ""},
		{"nginx", "/etc/nginx/sites-enabled/shop", []string{"files.example"}, false, []string{}, "/var/www/files"},
		{"caddy", "/etc/caddy/Caddyfile", []string{"blog.example", "www.blog.example"}, true, []string{"localhost:4000"}, "/srv/blog"},
		{"apache", "/etc/apache2/sites-enabled/000.conf", []string{"php.example"}, false, []string{}, "/var/www/php"},
	}
	if !reflect.DeepEqual(c.Sites, sites) {
		t.Errorf("sites: %+v", c.Sites)
	}
	if want := []FoundUnit{{"billing", "active", "/usr/bin/python3 main.py", "/srv/billing/app", "deploy"}}; !reflect.DeepEqual(c.Units, want) {
		t.Errorf("units: %+v", c.Units)
	}
	if want := []FoundKept{{"mailer", "/srv/mailer/index.js", "/srv/mailer", 2}}; !reflect.DeepEqual(c.Kept, want) {
		t.Errorf("kept: %+v", c.Kept)
	}
	folders := []FoundFolder{
		{"/srv/billing", "https://github.com/acme/billing.git", "main", strings.Repeat("a", 40)},
		{"/srv/shop", "", "", strings.Repeat("b", 40)},
	}
	if !reflect.DeepEqual(c.Folders, folders) {
		t.Errorf("folders: %+v", c.Folders)
	}
	timers := []FoundTimer{
		{"/etc/cron.d/clean", "*/5 * * * *", "/usr/local/bin/clean"},
		{"/var/spool/cron/crontabs/root", "0 3 * * *", "/root/backup.sh"},
		{"/var/spool/cron/crontabs/root", "@daily", "/usr/bin/php /srv/shop/cron.php"},
	}
	if !reflect.DeepEqual(c.Timers, timers) {
		t.Errorf("timers: %+v", c.Timers)
	}
}

// The backend reads the same file (backend/tests/test_census.py), so both sides speak of one shape.
func TestTheBackendKnowsThisShape(t *testing.T) {
	said, err := json.MarshalIndent(aServerByHand(t).census(context.Background()), "", " ")
	if err != nil {
		t.Fatal(err)
	}
	const file = "testdata/census.json"
	if os.Getenv("UPDATE") != "" {
		if err := os.WriteFile(file, append(said, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	kept, err := os.ReadFile(file)
	if err != nil || strings.TrimSpace(string(kept)) != string(said) {
		t.Errorf("run it with UPDATE=1 and look at the difference (%v)", err)
	}
}

func TestNoValueLeavesTheServer(t *testing.T) {
	said, err := json.Marshal(aServerByHand(t).census(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"hunter2", "s3cret", "pa55", "sk_live", "ghp_", "token=", "$2a$", "--key", "Bearer"} {
		if strings.Contains(string(said), secret) {
			t.Errorf("the census holds %q", secret)
		}
	}
}

func TestTheCensusChangesNothing(t *testing.T) {
	m := aServerByHand(t)
	m.census(context.Background())
	for _, line := range m.ran {
		switch {
		case strings.HasPrefix(line, "docker version"), strings.HasPrefix(line, "docker compose version"),
			strings.HasPrefix(line, "docker ps"), strings.HasPrefix(line, "docker inspect"), strings.HasPrefix(line, "systemctl is-active"):
		default:
			t.Errorf("it ran %q", line)
		}
	}
}

func TestACensusWithoutDockerAndWithBrokenFiles(t *testing.T) {
	m := newMachine(t)
	m.fail["docker"] = true
	m.write("etc/nginx/conf.d/a.conf", "server { listen 80; server_name a; { { ; } \"")
	m.write("etc/caddy/Caddyfile", "}}}{")
	m.write("home/x/.pm2/dump.pm2", "not json")
	c := m.census(context.Background())
	if len(c.Containers) != 0 || c.Units == nil || c.Kept == nil || c.Folders == nil {
		t.Errorf("%+v", c)
	}
}

func TestWhoLooksAfterAContainer(t *testing.T) {
	for label, want := range map[string]string{"coolify.managed": "coolify", "ersava.app": "ersava", "com.dokploy.x": "dokploy", "a": ""} {
		if got := managerOf(map[string]string{label: "1"}); got != want {
			t.Errorf("%s: %q", label, got)
		}
	}
}

func TestAPortLeadsToItsProgram(t *testing.T) {
	m := newMachine(t)
	m.write("proc/net/tcp", "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n   0: 0100007F:1388 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 777 1\n")
	m.write("proc/42/comm", "python3\n")
	m.write("proc/42/cgroup", "0::/system.slice/billing.service\n")
	for link, to := range map[string]string{"proc/42/fd/3": "socket:[777]", "proc/42/cwd": "/srv/billing/app"} {
		at := filepath.Join(m.root, link)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, at); err != nil {
			t.Fatal(err)
		}
	}
	if want := []FoundProcess{{5000, "python3", "/srv/billing/app", "billing"}}; !reflect.DeepEqual(m.foundProcesses(), want) {
		t.Errorf("%+v", m.foundProcesses())
	}
}
