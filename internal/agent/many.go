package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Many is what the containers of one application of many share (ADR-122). Each of them is a
// Service with a OneOfMany. They run in one network of their own, know each other by the names
// their authors gave them, and stay from one release to the next unless something about them
// changed.
type Many struct {
	// secrets that only the containers share; made on this server and kept here
	Random []string `json:"random"`
	// further names of the data stores, as the code knows them: name -> database or cache
	Stores map[string]string `json:"stores"`
	// image of the store for files; empty: the application has none
	FilesImage string `json:"files_image"`
}

// Files is a store that speaks S3, for applications that keep files there. It has addresses of its
// own, because a browser sends and reads files with links that are signed for exactly that name.
type Files struct {
	Address string   `json:"address"`
	Buckets []Bucket `json:"buckets"`
}

type Bucket struct {
	Name   string `json:"name"`
	Public bool   `json:"public"` // visitors read its files at /_files/<name>/ of the application
}

// OneOfMany is what a container of such an application says about itself.
type OneOfMany struct {
	Role       string            `json:"role"`  // service, worker, store or job
	Names      []string          `json:"names"` // how the others call it
	Entrypoint []string          `json:"entrypoint"`
	Health     []string          `json:"health"`      // a command inside the container; empty: its port is asked
	Visitors   bool              `json:"visitors"`    // the proxy leads to it
	AnyAnswer  bool              `json:"any_answer"`  // nobody knows its health page: 404 and 401 show that it works
	Values     map[string]string `json:"values"`      // texts with gaps such as {{DB_HOST}}
	Secrets    map[string]string `json:"secrets"`     // its name for a secret -> name in the plan
	Folders    map[string]string `json:"folders"`     // volume -> where it is in the container
	After      []string          `json:"after"`       // has to work before this one starts
	Level      int               `json:"start_level"` // containers of one level start together
}

// Address is a name of its own for one container.
type Address struct {
	Name    string `json:"name"`
	Service string `json:"service"`
}

const mostOfMany = 60

var (
	hostName   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$`)
	folderName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	folderPath = regexp.MustCompile(`^/[A-Za-z0-9._@+/-]{1,200}$`)
	bucketName = regexp.MustCompile(`^[a-z][a-z0-9-]{1,38}[a-z0-9]$`)
	randomName = regexp.MustCompile(`^[A-Z0-9_]{1,64}$`)
	stageName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	gap        = regexp.MustCompile(`\{\{([A-Z][A-Z0-9_]*)\}\}`)
	roles      = map[string]bool{"service": true, "worker": true, "store": true, "job": true}
	// folders of the kernel and of Docker: no volume belongs there
	notForFolders = []string{"/proc", "/sys", "/dev", "/run", "/var/run"}
)

func (p *Plan) checkMany(services map[string]Service) error {
	if p.Many == nil {
		for _, s := range p.Services {
			if s.One != nil {
				return errors.New("a container says that it is one of many, and the plan does not")
			}
		}
		if len(p.Site.Others) > 0 {
			return errors.New("only an application of many containers has several addresses")
		}
		return nil
	}
	if p.Fleet != nil {
		return errors.New("an application of many containers runs on one server")
	}
	for _, name := range p.Many.Random {
		if !randomName.MatchString(name) {
			return fmt.Errorf("%q cannot be the name of a secret", name)
		}
	}
	if err := p.checkFiles(); err != nil {
		return err
	}
	taken := map[string]string{databaseHost: "the database", cacheHost: "the cache", filesHost: "the files"}
	for name, kind := range p.Many.Stores {
		if !hostName.MatchString(name) || (kind != "database" && kind != "cache") {
			return fmt.Errorf("%q cannot be the name of a data store", name)
		}
		taken[strings.ToLower(name)] = kind
	}
	for _, s := range p.Services {
		if err := s.checkOne(taken); err != nil {
			return err
		}
	}
	return p.Site.checkOthers(services)
}

func (p *Plan) checkFiles() error {
	files := p.Site.Files
	if (files == nil) != (p.Many.FilesImage == "") {
		return errors.New("a store for files needs an image and an address")
	}
	if files == nil {
		return nil
	}
	if !pinnedImage.MatchString(p.Many.FilesImage) {
		return errors.New("the image of the store for files is not pinned to a digest")
	}
	if p.Site.Domain == "" || !strings.HasSuffix(files.Address, "."+p.Site.Domain) || !domainName.MatchString(files.Address) {
		return errors.New("a store for files needs an address below the domain")
	}
	for _, bucket := range files.Buckets {
		if !bucketName.MatchString(bucket.Name) {
			return fmt.Errorf("%q cannot be the name of a bucket", bucket.Name)
		}
	}
	return nil
}

func (s *Service) checkOne(taken map[string]string) error {
	one := s.One
	switch {
	case one == nil || !roles[one.Role]:
		return fmt.Errorf("%s does not say what it is", s.Name)
	case one.Visitors && (s.Port == 0 || !strings.HasPrefix(s.HealthPath, "/")):
		return fmt.Errorf("%s answers visitors and has no port", s.Name)
	case s.Copies != 1 || s.Most != 0:
		return fmt.Errorf("%s runs once in an application of many containers", s.Name)
	case len(one.Names) == 0:
		return fmt.Errorf("%s has no name for the others", s.Name)
	}
	for _, name := range one.Names {
		if !hostName.MatchString(name) {
			return fmt.Errorf("%q cannot be the name of a container", name)
		}
		if owner := taken[strings.ToLower(name)]; owner != "" {
			return fmt.Errorf("%s and %s are both called %s", owner, s.Name, name)
		}
		taken[strings.ToLower(name)] = s.Name
	}
	for _, names := range []map[string]string{one.Values, one.Secrets} {
		for name := range names {
			if !insideName.MatchString(name) {
				return fmt.Errorf("%q cannot be the name of a variable", name)
			}
		}
	}
	for name, target := range one.Folders {
		if !folderName.MatchString(name) || !folderPath.MatchString(target) || path.Clean(target) != strings.TrimSuffix(target, "/") {
			return fmt.Errorf("%s cannot keep files at %q", s.Name, target)
		}
		for _, no := range notForFolders {
			if target == no || strings.HasPrefix(target, no+"/") {
				return fmt.Errorf("%s cannot keep files at %q", s.Name, target)
			}
		}
	}
	return nil
}

// some programs read settings such as Logging__LogLevel or node.name from their environment
var insideName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`)

func (s *Site) checkOthers(services map[string]Service) error {
	if len(s.Others) > 0 && s.Domain == "" {
		return errors.New("several addresses need a domain")
	}
	seen := map[string]bool{s.Domain: true}
	for _, other := range s.Others {
		service := services[other.Service]
		if !domainName.MatchString(other.Name) || seen[other.Name] || service.One == nil || !service.One.Visitors {
			return fmt.Errorf("%q cannot be an address", other.Name)
		}
		seen[other.Name] = true
	}
	return nil
}

// ───────────────────────── what the containers are told ─────────────────────────

const databaseHost, cacheHost, filesHost = "ersava-database", "ersava-cache", "ersava-files"

// factsOf is what the gaps stand for. Nothing of it leaves this server.
func factsOf(p *Plan, secret Credentials, random map[string]string) map[string]string {
	facts := map[string]string{"APP_URL": p.Site.URL, "APP_HOST": hostIn(p.Site.URL), "REGION": filesRegion}
	if d := p.Database; d != nil {
		kind := engines[d.Engine]
		port := strconv.Itoa(kind.port)
		maps.Copy(facts, map[string]string{
			"DB_HOST": databaseHost, "DB_PORT": port, "DB_NAME": databaseName, "DB_USER": databaseUser, "DB_PASSWORD": secret.Database,
			"DATABASE_URL": fmt.Sprintf("%s://%s:%s@%s:%s/%s", kind.scheme, databaseUser, secret.Database, databaseHost, port, databaseName),
		})
	}
	if p.Cache != nil {
		maps.Copy(facts, map[string]string{"REDIS_HOST": cacheHost, "REDIS_PORT": "6379", "REDIS_URL": "redis://" + cacheHost + ":6379/0"})
	}
	for name, value := range random {
		facts["RANDOM_"+name] = value
	}
	if files := p.Site.Files; files != nil {
		for _, bucket := range files.Buckets {
			name := "BUCKET_" + strings.ToUpper(strings.ReplaceAll(strings.TrimPrefix(bucket.Name, p.App+"-"), "-", "_"))
			facts[name], facts[name+"_URL"] = bucket.Name, p.Site.URL+"/_files/"+bucket.Name
		}
	}
	for _, other := range p.Site.Others {
		facts["URL_"+strings.ToUpper(strings.ReplaceAll(other.Service, "-", "_"))] = "https://" + other.Name
	}
	return facts
}

// filled puts facts into the gaps of a text, once: what comes in is not read again. A gap that
// nobody knows stays as it is.
func filled(text string, facts map[string]string) string {
	return gap.ReplaceAllStringFunc(text, func(found string) string {
		if value, known := facts[found[2:len(found)-2]]; known {
			return value
		}
		return found
	})
}

// toldTo is the environment of one container: what its design says, and its own secrets.
func (s *Service) toldTo(facts, secrets map[string]string, files *filesAccess) map[string]string {
	values := make(map[string]string, len(s.One.Values)+len(s.One.Secrets))
	usesFiles := false
	for name, text := range s.One.Values {
		if files != nil {
			usesFiles = usesFiles || strings.Contains(text, "{{BUCKET_")
			text = strings.ReplaceAll(text, "s3.{{REGION}}.amazonaws.com", files.address)
		}
		values[name] = filled(text, facts)
	}
	if usesFiles { // every AWS library reads these; what the application says itself wins below
		for name, value := range map[string]string{
			"AWS_ENDPOINT_URL_S3": "https://" + files.address, "AWS_ACCESS_KEY_ID": files.key, "AWS_SECRET_ACCESS_KEY": files.secret, "AWS_REGION": filesRegion,
		} {
			if values[name] == "" {
				values[name] = value
			}
		}
	}
	for name, source := range s.One.Secrets {
		if value, known := secrets[source]; known {
			values[name] = filled(value, facts)
		}
	}
	return values
}

// ───────────────────────── files ─────────────────────────

const (
	filesPort   = 8333
	filesRegion = "us-east-1" // the store knows no regions; every library knows this one
)

// filesAccess is how the containers get to their files.
type filesAccess struct{ address, key, secret string }

func (p *Plan) filesAccess(secret Credentials) *filesAccess {
	if p.Site.Files == nil {
		return nil
	}
	return &filesAccess{p.Site.Files.Address, secret.FilesKey, secret.Files}
}

// filesRights are written for the store: the application may do everything with its key, and
// everybody else only read single files of a public bucket.
func filesRights(files *Files, secret Credentials) ([]byte, error) {
	identities := []object{{
		"name":        "application",
		"credentials": []object{{"accessKey": secret.FilesKey, "secretKey": secret.Files}},
		"actions":     []string{"Admin", "Read", "Write", "List", "Tagging"},
	}}
	var open []string
	for _, bucket := range files.Buckets {
		if bucket.Public {
			open = append(open, "Read:"+bucket.Name)
		}
	}
	if len(open) > 0 {
		identities = append(identities, object{"name": "anonymous", "actions": open})
	}
	return json.Marshal(object{"identities": identities})
}

func filesUpstream(app string) string { return app + "-files" }
func filesNetwork(app string) string  { return app + "-files" }

// ───────────────────────── containers ─────────────────────────

// openFiles is how many files and connections a container may have open at once. Java and Kafka ask
// for more than the usual 1024; a server that allows less than this says so (many_linux.go).
var openFiles uint64 = 65536

const manyRelease = "many" // the part of a name where others have their release

// foldersToKeep are the volumes with files of people. The disk of a database that the application
// brings itself is none of them: copied while it runs, it would not open again.
func (p *Plan) foldersToKeep() []string {
	found, stores := map[string]bool{}, map[string]bool{}
	for _, s := range p.Services {
		if s.One == nil {
			continue
		}
		for name := range s.One.Folders {
			if s.One.Role == "store" {
				stores[name] = true
			} else {
				found[name] = true
			}
		}
	}
	maps.DeleteFunc(found, func(name string, _ bool) bool { return stores[name] })
	return slices.Sorted(maps.Keys(found))
}

func folderVolume(app, name string) string { return app + "-folder-" + name }

func literals(words []string) []string {
	out := make([]string, len(words))
	for i, word := range words {
		out[i] = strings.ReplaceAll(word, "$", "$$")
	}
	return out
}

// manyFile is the one Compose file of an application of many. Nothing in it names the release, so
// Compose leaves alone what a new release does not change.
func manyFile(p *Plan, facts, secrets map[string]string, files *filesAccess) ([]byte, error) {
	services, volumes := object{}, object{}
	for i := range p.Services {
		s := &p.Services[i]
		networks := object{"app": object{"aliases": s.One.Names}}
		if s.One.Visitors {
			networks["proxy"] = object{"aliases": []string{upstream(p.App, manyRelease, s.Name)}}
		}
		service := object{
			"image":       s.Image,
			"pull_policy": "never",
			"environment": literal(s.toldTo(facts, secrets, files)),
			"networks":    networks,
			"mem_limit":   fmt.Sprintf("%dm", s.wallMB()),
			// a share and no wall: a container may use what the others leave, which makes a Java
			// service start in seconds and not in minutes
			"cpu_shares":        max(2, int(s.CPUs*1024)),
			"ulimits":           object{"nofile": object{"soft": openFiles, "hard": openFiles}},
			"stop_grace_period": "30s",
		}
		if len(s.Command) > 0 {
			service["command"] = literals(s.Command)
		}
		if s.One.Role != "store" {
			service["oom_score_adj"] = goesFirst
		}
		if len(s.One.Entrypoint) > 0 {
			service["entrypoint"] = literals(s.One.Entrypoint)
		}
		if len(s.One.Health) > 0 {
			service["healthcheck"] = object{
				"test": healthTest(s.One.Health), "interval": "5s", "timeout": "10s", "retries": 60,
			}
		}
		var mounts []string
		for _, name := range slices.Sorted(maps.Keys(s.One.Folders)) {
			mounts = append(mounts, name+":"+s.One.Folders[name])
			volumes[name] = object{"name": folderVolume(p.App, name), "labels": map[string]string{labelApp: p.App}}
		}
		if len(mounts) > 0 {
			service["volumes"] = mounts
		}
		harden(service, map[string]string{labelApp: p.App, labelService: s.Name})
		if s.One.Role == "job" {
			service["restart"] = "no"
		}
		services[s.Name] = service
	}
	return json.MarshalIndent(object{
		"name":     releaseProject(p.App, manyRelease),
		"services": services,
		"volumes":  volumes,
		"networks": object{
			"app":   object{"external": true, "name": p.App},
			"proxy": object{"external": true, "name": proxyNetwork},
		},
	}, "", "  ")
}

// enough: where nobody knows a health page, every answer but an error of the program will do.
func (p *Plan) enough(service string, status int) bool {
	for _, s := range p.Services {
		if s.Name == service && s.One != nil && s.One.AnyAnswer {
			return status >= 200 && status < 500
		}
	}
	return false
}

// levels are the containers in the order in which they start.
func (p *Plan) levels() [][]Service {
	by := map[int][]Service{}
	for _, s := range p.Services {
		by[s.One.Level] = append(by[s.One.Level], s)
	}
	var found [][]Service
	for _, level := range slices.Sorted(maps.Keys(by)) {
		found = append(found, by[level])
	}
	return found
}

// ───────────────────────── all databases of a server ─────────────────────────

// everyDatabase is how the backup of an application with a database for each service is made and
// brought back. The names come from the database itself and are quoted by it.
var everyDatabase = map[string]engine{
	"postgres": {
		dump: []string{"bash", "-c", `set -eo pipefail
ask() { psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -tAc "$1"; }
ask "SELECT format('SELECT %L WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = %L)', format('CREATE DATABASE %I', datname), datname) || ' \gexec' FROM pg_database WHERE NOT datistemplate AND datname <> 'postgres' ORDER BY 1"
ask "SELECT datname FROM pg_database WHERE NOT datistemplate AND datname <> 'postgres' ORDER BY 1" | while IFS= read -r name; do
  printf '\\connect "%s"\n' "${name//\"/\"\"}"
  pg_dump -U "$POSTGRES_USER" -d "$name" --clean --if-exists --no-owner
done`},
		restore: []string{"sh", "-c", `exec psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -v ON_ERROR_STOP=1 --quiet`},
		suffix:  ".all.sql",
	},
	"mysql": {
		dump: []string{"bash", "-c", `set -eo pipefail
export MYSQL_PWD="$MYSQL_ROOT_PASSWORD"
mapfile -t names < <(mysql -h 127.0.0.1 -u root -N -B -e "SELECT schema_name FROM information_schema.schemata WHERE schema_name NOT IN ('mysql','sys','information_schema','performance_schema')")
exec mysqldump --single-transaction --routines --no-tablespaces -h 127.0.0.1 -u root --databases "${names[@]}"`},
		restore: []string{"sh", "-c", `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -h 127.0.0.1 -u root`},
		suffix:  ".all.sql",
	},
}

// healthTest is the check as Compose writes it. The plan has it in the words of its author, who
// says first whether a shell reads it; a plain command is one without a shell.
func healthTest(words []string) []string {
	if words[0] == "CMD" || words[0] == "CMD-SHELL" {
		return append([]string{words[0]}, literals(words[1:])...)
	}
	return append([]string{"CMD"}, literals(words)...)
}
