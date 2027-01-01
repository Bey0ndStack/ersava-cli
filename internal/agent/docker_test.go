//go:build docker

package agent

// The whole way with a real Docker: `go test -tags docker ./internal/agent`, as root. It uses
// the images Ersava really names (testdata/wire.json), or others for a machine without a
// registry: AGENT_TEST_PROXY, AGENT_TEST_DATABASE and AGENT_TEST_CACHE.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Bey0ndStack/ersava-cli/internal/web"
)

const (
	testApp  = "er-0b8f7f0e"
	testPort = 18080
)

// scene is one server with an agent and its Ersava.
type scene struct {
	*testing.T
	control *control
	agent   *Agent
	plan    Plan
	program []byte
	release int
}

func newScene(t *testing.T) *scene {
	w, _ := examples(t)
	order, err := readOrder(&Identity{ServerID: "server-1", Ersava: w.ErsavaKey}, w.order(), time.Unix(1767225600, 0), never)
	if err != nil {
		t.Fatal(err)
	}
	p := order.Plan
	for name, image := range map[string]*string{
		"AGENT_TEST_PROXY": &p.ProxyImage, "AGENT_TEST_DATABASE": &p.Database.Image, "AGENT_TEST_CACHE": &p.Cache.Image,
	} {
		if other := os.Getenv(name); other != "" {
			*image = other
		}
	}
	p.Secrets, p.ReleaseCommands = map[string]string{}, nil
	p.Site = Site{URL: fmt.Sprintf("http://localhost:%d", testPort), Port: testPort, Routes: []Route{{Path: "/", Service: "web"}}}
	p.Services = []Service{{Name: "web", Port: 8080, HealthPath: "/health", CPUs: 0.5, MemoryMB: 64, Copies: 1}}
	control := newControl(t)
	// a folder Docker can mount and that is gone afterwards
	host := NewHost()
	host.root = t.TempDir()
	for _, needed := range []string{"etc/os-release", "proc", "var/lib/docker"} {
		target := filepath.Join(host.root, needed)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/"+needed, target); err != nil {
			t.Fatal(err)
		}
	}
	s := &scene{T: t, control: control, plan: *p, program: compile(t)}
	s.agent = New(host, control.identity(), "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	clean := func() {
		host.destroy(context.Background(), testApp, false, func(StepReport) {})
		_, _ = host.docker(context.Background(), "rm", "--force", proxyName)
	}
	clean()
	t.Cleanup(clean)
	return s
}

// compile makes the application the tests deploy: one file, so its image needs no other.
func compile(t *testing.T) []byte {
	target := filepath.Join(t.TempDir(), "app")
	build := exec.Command("go", "build", "-o", target, "./testdata/app")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	program, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	return program
}

// ship deploys a version of the application and returns how it ended.
func (s *scene) ship(version, dockerfile string) (Outcome, []StepReport) {
	s.Helper()
	s.prepare(version, dockerfile)
	return s.work()
}

func (s *scene) prepare(version, dockerfile string) {
	s.Helper()
	s.release++
	s.plan.Release = fmt.Sprintf("%08x", s.release)
	image := fmt.Sprintf("ersava/%s/web:%s", testApp, version)
	s.plan.Builds = []Build{{Image: image, Context: "app", Dockerfile: "app/Dockerfile", Args: map[string]string{"VERSION": version}}}
	for i := range s.plan.Services {
		s.plan.Services[i].Image = image
	}
	s.control.source = s.archive(map[string][]byte{"app/Dockerfile": []byte(dockerfile), "app/server": s.program})
	sum := sha256.Sum256(s.control.source)
	s.plan.Source = &Source{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(s.control.source))}
	s.control.deploy(&s.plan)
}

func (s *scene) work() (Outcome, []StepReport) {
	s.Helper()
	ctx, stop := context.WithTimeout(context.Background(), 8*time.Minute)
	defer stop()
	if _, err := s.agent.once(ctx); err != nil {
		s.Fatal(err)
	}
	return s.control.last()
}

const goodImage = "FROM scratch\nARG VERSION\nENV VERSION=$VERSION\nCOPY server /server\nCMD [\"/server\"]\n"

func (s *scene) archive(files map[string][]byte) []byte {
	var out bytes.Buffer
	compressed := gzip.NewWriter(&out)
	writer := tar.NewWriter(compressed)
	for name, content := range files {
		header := &tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}
		if err := writer.WriteHeader(header); err != nil {
			s.Fatal(err)
		}
		_, _ = writer.Write(content)
	}
	writer.Close()
	compressed.Close()
	return out.Bytes()
}

// get asks the application like a visitor.
func (s *scene) get(path string) (int, string) {
	s.Helper()
	res, err := web.Client(10 * time.Second).Get(fmt.Sprintf("http://127.0.0.1:%d%s", testPort, path))
	if err != nil {
		return 0, err.Error()
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, strings.TrimSpace(string(body))
}

func (s *scene) expect(path, wanted string) {
	s.Helper()
	if status, body := s.get(path); status != http.StatusOK || body != wanted {
		s.Fatalf("GET %s: HTTP %d %q instead of %q", path, status, body, wanted)
	}
}

func (s *scene) succeed(outcome Outcome, steps []StepReport) Outcome {
	s.Helper()
	if !outcome.OK {
		s.Fatalf("%+v\n%+v", outcome, steps)
	}
	return outcome
}

func (s *scene) containers() string {
	out, err := s.agent.host.docker(context.Background(), "ps", "--all", "--filter", "label="+labelApp+"="+testApp, "--format", "{{.Names}} {{.State}}")
	if err != nil {
		s.Fatal(err)
	}
	return out
}

func TestReleasesFollowEachOtherWithoutAGap(t *testing.T) {
	s := newScene(t)
	s.plan.Database, s.plan.Cache = nil, nil
	s.plan.Environment = map[string]string{"GREETING": "100$ ${HOME} $$"}
	s.succeed(s.ship("one", goodImage))
	s.expect("/version", "one")
	s.expect("/env/GREETING", "100$ ${HOME} $$") // exactly what the customer wrote
	s.expect("/env/APP_URL", s.plan.Site.URL)
	s.expect("/env/PORT", "8080")

	// somebody reloads the page all the time while the next version comes
	watched, stop := make(chan string, 1), make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				watched <- ""
				return
			case <-time.After(20 * time.Millisecond):
				if status, body := s.get("/version"); status != http.StatusOK {
					watched <- fmt.Sprintf("HTTP %d %s", status, body)
					return
				}
			}
		}
	}()
	s.succeed(s.ship("two", goodImage))
	close(stop)
	if problem := <-watched; problem != "" {
		t.Errorf("a visitor saw: %s", problem)
	}
	s.expect("/version", "two")
	if all := s.containers(); strings.Count(all, "\n") != 0 || !strings.Contains(all, "running") {
		t.Errorf("only the new release runs, not:\n%s", all)
	}

	// back to the first one: its image is still here
	outcome, steps := s.ship("one", "FROM nothing-of-this-is-built\n")
	s.succeed(outcome, steps)
	s.expect("/version", "one")
	if steps[3].Message != "Every image is here already" {
		t.Errorf("%+v", steps)
	}
}

func TestAReleaseThatDoesNotWorkChangesNothing(t *testing.T) {
	s := newScene(t)
	s.plan.Database, s.plan.Cache = nil, nil
	s.succeed(s.ship("good", goodImage))

	outcome, steps := s.ship("broken-build", "FROM scratch\nCOPY missing /\n")
	if outcome.OK || outcome.Code != "BUILD_FAILED" {
		t.Fatalf("%+v", outcome)
	}
	if last := steps[len(steps)-1]; last.Status != "FAILED" || !strings.Contains(strings.Join(last.Log, "\n"), "missing") {
		t.Errorf("%+v", last)
	}
	s.expect("/version", "good")

	outcome, steps = s.ship("crash", goodImage+"ENV CRASH=1\n")
	if outcome.OK || outcome.Code != "RELEASE_NOT_HEALTHY" || !strings.Contains(outcome.Message, "web stopped with exit code 3") {
		t.Fatalf("%+v", outcome)
	}
	if last := steps[len(steps)-1]; !strings.Contains(strings.Join(last.Log, "\n"), "it crashed on purpose") {
		t.Errorf("the log of the application is missing: %+v", last)
	}
	s.expect("/version", "good")
	if all := s.containers(); strings.Count(all, "\n") != 0 {
		t.Errorf("the broken release is still there:\n%s", all)
	}

	outcome, _ = s.ship("hungry", goodImage+"ENV HUNGRY=1\n")
	if outcome.OK || !strings.Contains(outcome.Message, "needs more than the 64 MB of memory it may take") {
		t.Errorf("what took too much memory is told so: %+v", outcome)
	}

	s.plan.ReleaseCommands = []ReleaseCommand{{Service: "web", Command: "migrate"}}
	outcome, _ = s.ship("no-shell", goodImage) // an image without sh
	if outcome.OK || outcome.Code != "RELEASE_COMMAND_FAILED" {
		t.Fatalf("%+v", outcome)
	}
	s.expect("/version", "good")

	// the source is not the approved one
	s.plan.ReleaseCommands = nil
	s.control.mu.Lock()
	s.control.queue = nil
	s.control.mu.Unlock()
	s.release++
	s.plan.Release = "ffffffff"
	s.plan.Builds[0].Image = "ersava/" + testApp + "/web:other"
	s.plan.Services[0].Image = s.plan.Builds[0].Image
	s.control.source = append(s.control.source, 0)
	s.control.deploy(&s.plan)
	outcome, _ = s.work()
	if outcome.OK || !strings.Contains(outcome.Message, "not the one that was approved") {
		t.Fatalf("%+v", outcome)
	}
	s.expect("/version", "good")
}

func TestDataOutlivesReleasesAndComesBack(t *testing.T) {
	s := newScene(t)
	ctx, host := context.Background(), s.agent.host
	s.plan.Services = append(s.plan.Services, Service{Name: "worker", Command: []string{"/server", "work"}, CPUs: 0.2, MemoryMB: 64, Copies: 1})
	s.succeed(s.ship("one", goodImage))
	s.expect("/cache", "PONG")
	s.expect("/database", "reachable")
	if all := s.containers(); strings.Count(all, "running") != 4 { // web, worker, database, cache
		t.Fatalf("\n%s", all)
	}
	sql := func(text string) string {
		var out bytes.Buffer
		command := []string{"psql", "-U", databaseUser, "-d", databaseName, "-tAc", text}
		if err := host.inDatabase(ctx, testApp, nil, &out, command); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out.String())
	}
	sql("CREATE TABLE orders (id int); INSERT INTO orders VALUES (7)")

	outcome, steps := s.ship("two", goodImage)
	s.succeed(outcome, steps)
	if !strings.Contains(steps[1].Message, "the database was saved to") {
		t.Errorf("%+v", steps[1])
	}
	if sql("SELECT id FROM orders") != "7" {
		t.Fatal("the data is gone")
	}
	saved, err := host.backup(ctx, testApp, "manual")
	if err != nil {
		t.Fatal(err)
	}
	sql("DROP TABLE orders")
	var said bytes.Buffer
	if err := host.Restore(ctx, testApp, saved, &said); err != nil {
		t.Fatal(err)
	}
	if sql("SELECT id FROM orders") != "7" {
		t.Fatal("the backup did not bring it back")
	}

	s.copiesWork()

	// the design drops the cache: it stops; the database goes on
	s.plan.Cache = nil
	s.succeed(s.ship("three", goodImage))
	if all := s.containers(); strings.Contains(all, "cache") || !strings.Contains(all, "database") {
		t.Errorf("\n%s", all)
	}

	// it drops the database as well, and a later one has it again: the volume was there all the time
	database := s.plan.Database
	s.plan.Database = nil
	s.succeed(s.ship("four", goodImage))
	if all := s.containers(); strings.Contains(all, "database") {
		t.Errorf("\n%s", all)
	}
	s.plan.Database = database
	s.succeed(s.ship("five", goodImage))
	if sql("SELECT id FROM orders") != "7" {
		t.Fatal("the data did not wait")
	}

	s.control.order(map[string]any{"kind": "DESTROY", "app": testApp, "final_backup": true})
	gone, _ := s.work()
	if !gone.OK || len(gone.Kept) != 1 || !strings.HasSuffix(gone.Kept[0], "-final.dump.gz") {
		t.Fatalf("%+v", gone)
	}
	if left := host.leftovers(ctx, testApp); len(left) != 0 {
		t.Fatal(left)
	}
	if _, err := os.Stat(gone.Kept[0]); err != nil {
		t.Fatal(err)
	}
	if status, _ := s.get("/version"); status != 0 {
		t.Errorf("the port still answers: HTTP %d", status)
	}
}

func TestAListOfAddressesAndSeveralPaths(t *testing.T) {
	s := newScene(t)
	s.plan.Database, s.plan.Cache = nil, nil
	api := Service{Name: "api", Port: 9000, HealthPath: "/health", CPUs: 0.5, MemoryMB: 64, Copies: 2}
	s.plan.Services = append(s.plan.Services, api)
	s.plan.Site.Routes = []Route{{Path: "/api", Strip: true, Service: "api"}, {Path: "/old", Service: "api"}, {Path: "/", Service: "web"}}
	s.succeed(s.ship("one", goodImage))
	s.expect("/env/PORT", "8080")
	s.expect("/api/env/PORT", "9000")
	s.expect("/api/path/x", "/path/x")
	s.expect("/old/path/x", "/old/path/x")

	s.plan.Site.Allowed = []string{"203.0.113.0/24"}
	outcome, steps := s.ship("two", goodImage)
	s.succeed(outcome, steps)
	if status, _ := s.get("/version"); status != http.StatusForbidden {
		t.Errorf("HTTP %d for somebody who is not on the list", status)
	}
	facts := s.agent.host.facts(context.Background())
	for _, l := range facts.Listeners {
		if l.Port == testPort && l.Process != ownProcess {
			t.Errorf("port %d belongs to Ersava, not to %q", l.Port, l.Process)
		}
	}
	if facts.Docker == "" || facts.Compose == "" || facts.MemoryMB < 100 || facts.DiskTotalGB <= 0 {
		t.Errorf("%+v", facts)
	}
}

func TestSomebodyLooksAtAnApplication(t *testing.T) {
	s := newScene(t)
	s.plan.Database, s.plan.Cache = nil, nil
	s.succeed(s.ship("one", goodImage))
	ctx := context.Background()
	w := &watcher{host: s.agent.host}
	if _, err := w.look(ctx); err != nil {
		t.Fatal(err)
	}
	s.expect("/say/hello", "said")
	for range 3 {
		if status, _ := s.get("/fail"); status != http.StatusInternalServerError {
			t.Fatal(status)
		}
	}

	var q Question
	q.ID, q.Kind = "question-1", "LOGS"
	q.Ask.App, q.Ask.Search, q.Ask.Limit = testApp, "HELLO", 10
	q.Ask.Since, q.Ask.Until = time.Now().Add(-time.Hour), time.Now().Add(time.Minute)
	s.agent.reply(ctx, []Question{q}) // the way it comes: next to the work, over the wire
	said := (<-s.control.answers).Logs
	if said == nil || len(said.Lines) != 2 || said.More {
		t.Fatalf("%+v", said)
	}
	// the two streams are two pipes: which of them Docker reads first is chance
	texts := []string{said.Lines[0].Text, said.Lines[1].Text}
	slices.Sort(texts)
	if said.Lines[0].Service != "web" || !slices.Equal(texts, []string{"err hello", "out hello"}) {
		t.Errorf("%+v", said.Lines)
	}
	q.Ask.Service = "worker"
	if found := s.agent.host.answer(ctx, q); found.Error != "" || len(found.Logs.Lines) != 0 {
		t.Errorf("%+v", found)
	}

	time.Sleep(500 * time.Millisecond) // the proxy writes its log a little later
	minute, err := w.look(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mine := minute.Apps[testApp]
	if mine.Requests != 4 || mine.Errors != 3 || mine.Services["web"].Memory <= 0 || mine.Services["web"].Copies != 1 {
		t.Errorf("%+v", minute)
	}
	// somebody stops it by hand, or it dies again and again: it should run and does not
	if _, err := s.agent.host.docker(ctx, "stop", strings.Fields(s.containers())[0]); err != nil {
		t.Fatal(err)
	}
	stopped, err := w.look(ctx)
	if web := stopped.Apps[testApp].Services["web"]; err != nil || web.Wanted != 1 || web.Copies != 0 {
		t.Errorf("%+v %v", stopped, err)
	}
	if minute.Server.Memory <= 0 || minute.Server.Disk <= 0 {
		t.Errorf("%+v", minute.Server)
	}
	raw, err := os.ReadFile(s.agent.host.accessLog(testApp))
	if err != nil || strings.Contains(string(raw), "/say/") || strings.Contains(string(raw), "127.0.0.1") {
		t.Errorf("the proxy wrote down who asked for what: %s %v", raw, err)
	}
}

// many makes the plan into an application of a page, an API that only the page reaches, and a store.
func (s *scene) many() {
	s.plan.Version, s.plan.Many, s.plan.Fleet = 3, &Many{Random: []string{"QUEUE"}}, nil
	s.plan.Environment = nil
	one := func(role string, level int, name string) *OneOfMany {
		return &OneOfMany{Role: role, Level: level, Names: []string{name}, Values: map[string]string{"PORT": "8080", "VERSION": s.plan.Title}}
	}
	web, api, store := one("service", 2, "web"), one("service", 1, "orders_api"), one("store", 0, "queue")
	web.Visitors, web.After, api.After = true, []string{"api"}, []string{"store"}
	// the application asks the host of this address: by the name its authors gave it
	web.Values["DATABASE_URL"] = "http://orders_api:8080"
	web.Values["SHARED"], api.Values["SHARED"] = "{{RANDOM_QUEUE}}", "{{RANDOM_QUEUE}}"
	store.Folders, web.Folders = map[string]string{"queue-data": "/data"}, map[string]string{"uploads": "/uploads"}
	s.plan.Services = nil
	for name, o := range map[string]*OneOfMany{"web": web, "api": api, "store": store} {
		service := Service{Name: name, Port: 8080, CPUs: 0.25, MemoryMB: 64, Copies: 1, One: o}
		if o.Visitors {
			service.HealthPath = "/health"
		}
		s.plan.Services = append(s.plan.Services, service)
	}
}

func (s *scene) idOf(service string) string {
	s.Helper()
	id, err := s.agent.host.docker(context.Background(), "ps", "--quiet", "--filter", "label="+labelApp+"="+testApp, "--filter", "label="+labelService+"="+service)
	if err != nil || id == "" {
		s.Fatalf("%s does not run: %v", service, err)
	}
	return id
}

// copiesWork lets a backup leave, come back, and go into a second database, in both forms.
func (s *scene) copiesWork() {
	s.Helper()
	ctx, host, b := context.Background(), s.agent.host, newBucket(s.T)
	host.web = b.Client()
	in := strings.NewReader("KEYID\nsecret\n\n")
	if err := host.Copies(ctx, []string{"to", b.URL, "my-backups"}, in, io.Discard); err != nil {
		s.Fatal(err)
	}
	state, err := host.loadApp(testApp)
	if err != nil {
		s.Fatal(err)
	}
	for _, state.Many = range []bool{true, false} { // all databases of the server, or the one
		if err := host.saveApp(testApp, state); err != nil {
			s.Fatal(err)
		}
		host.now = func() time.Time { return time.Now().Add(time.Second) }
		if _, err := host.backup(ctx, testApp, "manual"); err != nil {
			s.Fatal(err)
		}
		host.now = time.Now
		if err := host.note(testApp, func(k *Kept) { k.TriedAt, k.CheckedAt = time.Time{}, time.Time{} }); err != nil {
			s.Fatal(err)
		}
		time.Sleep(time.Second) // the next name has to be a later one
		host.guardOnce(ctx, slog.Default())
		if k := host.kept()[testApp]; k.Tables != 1 || k.CheckedAt.IsZero() || k.CopyProblem+k.CheckProblem != "" {
			s.Fatalf("many: %v %+v", state.Many, k)
		}
	}
	if left, _ := host.lines(ctx, "ps", "--all", "--quiet", "--filter", "label="+labelCheck); len(left) != 0 {
		s.Fatal("the second database is still there")
	}
}

func TestAnApplicationOfManyContainers(t *testing.T) {
	s := newScene(t)
	s.plan.Database, s.plan.Cache = nil, nil
	s.many()
	s.succeed(s.ship("one", goodImage+"USER 65532:65532\n"))
	s.expect("/health", "ok")
	s.expect("/keep", "kept")          // the folder belongs to who writes into it
	s.expect("/database", "reachable") // the page finds the API by its name
	if _, secret := s.get("/env/SHARED"); len(secret) != 48 {
		t.Errorf("the shared secret is %q", secret)
	}
	store, web := s.idOf("store"), s.idOf("web")

	// a release that changes the page leaves the store alone
	change := func(value string) {
		for i := range s.plan.Services {
			if s.plan.Services[i].Name == "web" {
				s.plan.Services[i].One.Values["GREETING"] = value
			}
		}
	}
	change("hello")
	s.succeed(s.ship("one", goodImage))
	s.expect("/env/GREETING", "hello")
	if s.idOf("store") != store || s.idOf("web") == web {
		t.Error("the wrong containers were made again")
	}

	// one that does not start: the page of before comes back, with what it was told
	change("broken")
	for i := range s.plan.Services {
		if s.plan.Services[i].Name == "web" {
			s.plan.Services[i].One.Values["CRASH"] = "1"
		}
	}
	outcome, steps := s.ship("one", goodImage)
	if outcome.OK || outcome.Code != "RELEASE_NOT_HEALTHY" {
		t.Fatalf("%+v", outcome)
	}
	if last := steps[len(steps)-1]; !strings.Contains(strings.Join(last.Log, "\n"), "it crashed on purpose") {
		t.Errorf("the log of the container is missing: %+v", last)
	}
	for range 20 {
		if status, _ := s.get("/health"); status == http.StatusOK {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	s.expect("/env/GREETING", "hello")
	if s.idOf("store") != store {
		t.Error("the store was started again")
	}

	// one that answers and ends a moment later, again and again, is no release either
	for i := range s.plan.Services {
		if s.plan.Services[i].Name == "web" {
			delete(s.plan.Services[i].One.Values, "CRASH")
			s.plan.Services[i].One.Values["FICKLE"] = "1"
		}
	}
	outcome, _ = s.ship("one", goodImage)
	if outcome.OK || outcome.Code != "RELEASE_NOT_HEALTHY" || !strings.Contains(outcome.Message, "web") {
		t.Fatalf("%+v", outcome)
	}

	// nothing of it stays, not even its folders
	gone := s.agent.host.destroy(context.Background(), testApp, false, func(StepReport) {})
	if !gone.OK {
		t.Errorf("%+v", gone)
	}
}
