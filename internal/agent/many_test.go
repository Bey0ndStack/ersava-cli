package agent

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const pinned = "public.ecr.aws/x/y:1@sha256:0000000000000000000000000000000000000000000000000000000000000000"

// shopOfMany is a small application of many: a queue, a job for the databases, an API and a page.
func shopOfMany() *Plan {
	image := func(name string) string { return "ersava/er-0b8f7f0e/" + name + ":1" }
	one := func(role string, names ...string) *OneOfMany { return &OneOfMany{Role: role, Names: names} }
	setup, queue, api, web := one("job", "db-setup"), one("store", "queue"), one("service", "api_server"), one("service", "web")
	queue.Folders = map[string]string{"queue-data": "/var/lib/queue"}
	api.Level, api.After = 1, []string{"setup", "queue"}
	api.Values = map[string]string{
		"DATABASE_URL": "postgres://{{DB_USER}}:{{DB_PASSWORD}}@{{DB_HOST}}:{{DB_PORT}}/shop",
		"QUEUE":        "amqp://me:{{RANDOM_QUEUE}}@queue:5672",
		"FILES":        "{{BUCKET_FILES}}", "S3": "https://s3.{{REGION}}.amazonaws.com", "PRICE": "5$", "ODD": "{{NOBODY_KNOWS}}",
	}
	api.Secrets = map[string]string{"JWT": "JWT_SECRET"}
	web.Level, web.Visitors, web.AnyAnswer = 2, true, true
	size := Service{CPUs: 0.25, MemoryMB: 512, Copies: 1}
	with := func(name string, port int, o *OneOfMany) Service {
		s := size
		s.Name, s.Image, s.Port, s.One = name, image(name), port, o
		if o.Visitors {
			s.HealthPath = "/"
		}
		return s
	}
	return &Plan{
		Version: 3, App: testAppOfMany, Release: "00000001", ProxyImage: pinned,
		Site: Site{
			URL: "https://shop.example.com", Domain: "shop.example.com", Routes: []Route{{Path: "/", Service: "web"}},
			Files: &Files{Address: "files.shop.example.com", Buckets: []Bucket{{Name: "files", Public: true}, {Name: "papers"}}},
		},
		Services: []Service{with("setup", 0, setup), with("queue", 5672, queue), with("api", 3000, api), with("web", 8080, web)},
		Database: &Database{Engine: "postgres", Image: pinned}, Secrets: map[string]string{"JWT_SECRET": "sealed"},
		Many: &Many{Random: []string{"QUEUE"}, FilesImage: pinned},
	}
}

const testAppOfMany = "er-0b8f7f0e"

func TestAnApplicationOfManyIsChecked(t *testing.T) {
	if err := shopOfMany().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Plan){
		"two with one name":              func(p *Plan) { p.Services[3].One.Names = []string{"QUEUE"} },
		"the name of the database":       func(p *Plan) { p.Services[3].One.Names = []string{"ersava-database"} },
		"a folder of the kernel":         func(p *Plan) { p.Services[1].One.Folders = map[string]string{"x": "/proc/1"} },
		"a folder of Docker":             func(p *Plan) { p.Services[1].One.Folders = map[string]string{"x": "/var/run/docker.sock"} },
		"a folder that climbs":           func(p *Plan) { p.Services[1].One.Folders = map[string]string{"x": "/a/../etc"} },
		"a folder of the server":         func(p *Plan) { p.Services[1].One.Folders = map[string]string{"/etc": "/a"} },
		"an image of somebody else":      func(p *Plan) { p.Services[1].Image = "rabbitmq:3" },
		"an unknown role":                func(p *Plan) { p.Services[1].One.Role = "root" },
		"two copies":                     func(p *Plan) { p.Services[1].Copies = 2 },
		"not one of many":                func(p *Plan) { p.Services[1].One = nil },
		"one of many without many":       func(p *Plan) { p.Many, p.Version, p.Site.Files = nil, 1, nil },
		"a second address nobody leads":  func(p *Plan) { p.Site.Others = []Address{{"api.shop.example.com", "api"}} },
		"files at a name of others":      func(p *Plan) { p.Site.Files.Address = "files.example.org" },
		"files without an image":         func(p *Plan) { p.Many.FilesImage = "" },
		"an image that is not pinned":    func(p *Plan) { p.Many.FilesImage = "chrislusf/seaweedfs:latest" },
		"a bucket that is a command":     func(p *Plan) { p.Site.Files.Buckets[0].Name = "a\nvolume.delete" },
		"a name that ends the variables": func(p *Plan) { p.Services[2].One.Values["A=B"] = "x" },
		"with several servers":           func(p *Plan) { p.Fleet = &Fleet{} },
		"an old version":                 func(p *Plan) { p.Version = 1; p.Many = nil },
	} {
		p := shopOfMany()
		change(p)
		if p.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func composeOf(t *testing.T, p *Plan) map[string]any {
	t.Helper()
	secret := Credentials{Database: "dbpass", Root: "rootpass", FilesKey: "k", Files: "s"}
	content, err := manyFile(p, factsOf(p, secret, map[string]string{"QUEUE": "qpass"}), map[string]string{"JWT_SECRET": "j$1"}, p.filesAccess(secret))
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]any
	if err := json.Unmarshal(content, &file); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestWhatTheContainersAreTold(t *testing.T) {
	services := composeOf(t, shopOfMany())["services"].(map[string]any)
	api := services["api"].(map[string]any)
	told := api["environment"].(map[string]any)
	for name, want := range map[string]string{
		"DATABASE_URL": "postgres://app:dbpass@ersava-database:5432/shop",
		"QUEUE":        "amqp://me:qpass@queue:5672",
		"FILES":        "files", "S3": "https://files.shop.example.com", "AWS_ENDPOINT_URL_S3": "https://files.shop.example.com",
		"AWS_ACCESS_KEY_ID": "k", "PRICE": "5$$", "JWT": "j$$1", "ODD": "{{NOBODY_KNOWS}}",
	} {
		if told[name] != want {
			t.Errorf("%s is %v, not %s", name, told[name], want)
		}
	}
	if web := services["web"].(map[string]any)["environment"].(map[string]any); len(web) != 0 {
		t.Errorf("a container was told what belongs to others: %v", web)
	}
	if alias := api["networks"].(map[string]any)["app"].(map[string]any)["aliases"].([]any)[0]; alias != "api_server" {
		t.Errorf("the others do not find it: %v", alias)
	}
	if _, open := api["networks"].(map[string]any)["proxy"]; open {
		t.Error("a private container is in the network of the proxy")
	}
	if services["setup"].(map[string]any)["restart"] != "no" {
		t.Error("a job would start again and again")
	}
}

// What a release does not change must look the same to Compose, or it would start again.
func TestNothingNamesTheRelease(t *testing.T) {
	first, second := shopOfMany(), shopOfMany()
	second.Release, second.Commit = "00000002", "other"
	a, _ := json.Marshal(composeOf(t, first))
	b, _ := json.Marshal(composeOf(t, second))
	if string(a) != string(b) {
		t.Error("the same containers are described differently in the next release")
	}
}

func TestTheProxyLeadsToEachPart(t *testing.T) {
	p := shopOfMany()
	p.Services[2].One.Visitors, p.Services[2].HealthPath = true, "/"
	p.Site.Others = []Address{{"api.shop.example.com", "api"}}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	d := &deployment{plan: p}
	s := sites{Image: pinned, Apps: map[string]siteEntry{p.App: d.manyEntry()}}
	text := s.caddyfile()
	for _, want := range []string{
		"\nshop.example.com {", "reverse_proxy er-0b8f7f0e-many-web:8080 {", "\napi.shop.example.com {", "reverse_proxy er-0b8f7f0e-many-api:3000 {",
		"\nfiles.shop.example.com, files.files.shop.example.com, papers.files.shop.example.com {", "path /_files/files/*",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("%q is missing in\n%s", want, text)
		}
	}
	if strings.Contains(text, "/_files/papers") {
		t.Error("visitors can read a private bucket")
	}
	content, err := (&Host{root: t.TempDir()}).proxyFile(&s)
	if err != nil || !strings.Contains(string(content), `"er-0b8f7f0e-files"`) {
		t.Errorf("the proxy does not get to the files: %v", err)
	}
}

func TestContainersStartInLevels(t *testing.T) {
	var order []string
	for _, level := range shopOfMany().levels() {
		var names []string
		for _, s := range level {
			names = append(names, s.Name)
		}
		order = append(order, strings.Join(names, "+"))
	}
	if !slices.Equal(order, []string{"setup+queue", "api", "web"}) {
		t.Error(order)
	}
}

// Plans that Ersava wrote for real applications: PLANS=<folder> COMPOSE=<folder>.
func TestPlansOfRealApplications(t *testing.T) {
	folder := os.Getenv("PLANS")
	if folder == "" {
		t.Skip("no plans")
	}
	files, _ := filepath.Glob(filepath.Join(folder, "*.json"))
	for _, file := range files {
		p := &Plan{}
		text, err := os.ReadFile(file)
		if err == nil {
			err = json.Unmarshal(text, p)
		}
		if err == nil {
			err = p.Validate()
		}
		if err != nil {
			t.Errorf("%s: %v", filepath.Base(file), err)
			continue
		}
		if p.Many == nil {
			continue
		}
		random := map[string]string{}
		for _, name := range p.Many.Random {
			random[name] = "r"
		}
		secrets := maps.Clone(p.Secrets)
		content, err := manyFile(p, factsOf(p, Credentials{"d", "r", "k", "f"}, random), secrets, p.filesAccess(Credentials{FilesKey: "k", Files: "f"}))
		if err != nil {
			t.Error(err)
		}
		if out := os.Getenv("COMPOSE"); out != "" {
			_ = os.WriteFile(filepath.Join(out, filepath.Base(file)), content, 0o600)
			if data, err := dataFile(p, Credentials{"d", "r", "k", "f"}); err != nil || os.WriteFile(filepath.Join(out, "data-"+filepath.Base(file)), data, 0o600) != nil {
				t.Error(err)
			}
		}
	}
}

// On a real server Kafka was fine and waited for until the end: "CMD-SHELL" was run as a program.
func TestAHealthCheckKeepsTheWordsOfItsAuthor(t *testing.T) {
	for _, c := range []struct{ said, want []string }{
		{[]string{"CMD-SHELL", "nc -z localhost $PORT"}, []string{"CMD-SHELL", "nc -z localhost $$PORT"}},
		{[]string{"CMD", "pg_isready"}, []string{"CMD", "pg_isready"}},
		{[]string{"pg_isready", "-q"}, []string{"CMD", "pg_isready", "-q"}},
	} {
		if got := healthTest(c.said); !slices.Equal(got, c.want) {
			t.Errorf("%v: %v", c.said, got)
		}
	}
}
