package agent

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// shop is the store for files of an application, with one bucket.
type shop struct {
	*httptest.Server
	objects map[string][]byte
	types   map[string]string
	names   map[string]string // x-amz-meta-name
}

func newShop(t *testing.T) *shop {
	s := &shop{objects: map[string][]byte{}, types: map[string]string{}, names: map[string]string{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/photos/")
		switch {
		case r.URL.Path == "/":
			fmt.Fprint(w, `<ListAllMyBucketsResult><Buckets><Bucket><Name>photos</Name></Bucket></Buckets></ListAllMyBucketsResult>`)
		case r.Method == http.MethodPut:
			if !strings.Contains(r.Header.Get("Authorization"), "x-amz-meta-name") {
				t.Error("a header of AWS that is not signed")
			}
			s.objects[key], _ = io.ReadAll(r.Body)
			s.types[key], s.names[key] = r.Header.Get("Content-Type"), r.Header.Get("X-Amz-Meta-Name")
		case r.URL.Query().Get("list-type") == "2":
			type one struct {
				Key, ETag string
				Size      int
			}
			var page struct {
				XMLName  xml.Name `xml:"ListBucketResult"`
				Contents []one
			}
			for name, raw := range s.objects {
				page.Contents = append(page.Contents, one{name, fmt.Sprintf(`"%x"`, raw), len(raw)})
			}
			sort.Slice(page.Contents, func(i, j int) bool { return page.Contents[i].Key < page.Contents[j].Key })
			_ = xml.NewEncoder(w).Encode(page)
		default:
			w.Header().Set("Content-Type", s.types[key])
			w.Header().Set("X-Amz-Meta-Name", s.names[key])
			_, _ = w.Write(s.objects[key])
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func withFiles(t *testing.T) (*machine, *bucket, *shop, string) {
	m, b, _ := withCopies(t)
	s := newShop(t)
	m.ownFiles = s.URL
	m.answers["docker compose -p er-0b8f7f0e-data ps --quiet files"] = "f1"
	delete(m.answers, "docker compose -p er-0b8f7f0e-data ps")
	m.answers["docker compose -p er-0b8f7f0e-data ps --quiet database"] = "abc"
	m.answers["docker inspect --format {{range"] = "172.20.0.2 "
	m.answers["docker volume inspect --format {{.Mountpoint}} er-0b8f7f0e-folder-uploads"] = "/volumes/uploads"
	state, err := m.loadApp(backedUp)
	if err != nil {
		t.Fatal(err)
	}
	state.Files, state.Folders, state.BackupDays = true, []string{"uploads"}, 0
	if err := m.saveApp(backedUp, state); err != nil {
		t.Fatal(err)
	}
	return m, b, s, filepath.Join(m.root, "volumes/uploads")
}

func (b *bucket) below(folder string) []string {
	var found []string
	for name := range b.files {
		if strings.HasPrefix(name, folder) {
			found = append(found, name)
		}
	}
	sort.Strings(found)
	return found
}

func TestFilesLeaveOnceAndComeBackAsOfADay(t *testing.T) {
	m, b, s, folder := withFiles(t)
	ctx := context.Background()
	s.objects["a b/cat.png"], s.types["a b/cat.png"], s.names["a b/cat.png"] = []byte("a cat"), "image/png", "Mia"
	m.write("volumes/uploads/2027/letter.txt", "dear you")
	m.write("volumes/uploads/empty", "")
	if err := os.Symlink("/etc/passwd", filepath.Join(folder, "trap")); err != nil {
		t.Fatal(err)
	}
	m.guardOnce(ctx, quiet())
	if len(b.below("here/files/")) != 0 {
		t.Fatal("nobody asked for files")
	}
	if err := m.Copies(ctx, []string{"files", "on"}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	m.guardOnce(ctx, quiet())
	first := b.below("here/files/er-0b8f7f0e-shop-production/")
	lists := b.below("here/lists/er-0b8f7f0e-shop-production/")
	if k := m.kept()[backedUp]; len(first) != 3 || len(lists) != 1 || k.Files != 3 || k.FilesProblem != "" {
		t.Fatalf("%q %q %+v", first, lists, k)
	}
	for name, raw := range b.files {
		for _, word := range []string{"cat", "letter", "dear", "Mia"} {
			if bytes.Contains(raw, []byte(word)) || strings.Contains(name, word) {
				t.Fatalf("%s can be read", name)
			}
		}
	}
	if _, news := m.backupNews(); news[0].Files != 3 || news[0].FilesAt == nil {
		t.Fatalf("%+v", news)
	}
	// the next day: one is new, one is another, and one is gone
	m.clock = m.clock.Add(25 * time.Hour)
	s.objects["a b/cat.png"] = []byte("a dog")
	m.write("volumes/uploads/new.txt", "new")
	if err := os.RemoveAll(filepath.Join(folder, "2027")); err != nil {
		t.Fatal(err)
	}
	before := len(b.signed)
	m.guardOnce(ctx, quiet())
	if sent := len(b.below("here/files/")); sent != 5 {
		t.Fatalf("%d files", sent)
	}
	if asked := len(b.signed) - before; asked > 10 {
		t.Fatalf("%d requests for two files", asked)
	}
	// the first day comes back; what is new since then stays
	var said bytes.Buffer
	if err := m.Copies(ctx, nil, nil, &said); err != nil || !strings.Contains(said.String(), strings.TrimPrefix(lists[0], "here/")+"  1 KB") {
		t.Fatal(err, said.String())
	}
	s.names["a b/cat.png"], s.types["a b/cat.png"] = "", ""
	if err := m.Copies(ctx, []string{"files", "back", backedUp, strings.TrimPrefix(lists[0], "here/")}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if string(s.objects["a b/cat.png"]) != "a cat" || s.types["a b/cat.png"] != "image/png" || s.names["a b/cat.png"] != "Mia" {
		t.Fatalf("%q %q %q", s.objects, s.types, s.names)
	}
	for name, want := range map[string]string{"2027/letter.txt": "dear you", "empty": "", "new.txt": "new"} {
		if got, err := os.ReadFile(filepath.Join(folder, name)); err != nil || string(got) != want {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	if err := m.Copies(ctx, []string{"files", "back", backedUp, "lists/../x"}, nil, io.Discard); err == nil {
		t.Fatal("a name that leads elsewhere")
	}
}

func TestFilesThatCannotLeaveAreSaidAndTriedAgain(t *testing.T) {
	m, b, s, _ := withFiles(t)
	ctx := context.Background()
	s.objects["x"] = []byte("x")
	m.write("volumes/uploads/y", "y")
	if err := m.Copies(ctx, []string{"files", "on"}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	b.no = true
	m.guardOnce(ctx, quiet())
	if k := m.kept()[backedUp]; !strings.Contains(k.FilesProblem, "AccessDenied") || !k.FilesAt.IsZero() || len(b.below("here/lists/")) != 0 {
		t.Fatalf("%+v", k)
	}
	b.no = false
	m.guardOnce(ctx, quiet())
	if len(b.below("here/files/")) != 0 {
		t.Fatal("not again at once")
	}
	m.clock = m.clock.Add(2 * time.Hour)
	m.guardOnce(ctx, quiet())
	if k := m.kept()[backedUp]; k.FilesProblem != "" || k.Files != 2 {
		t.Fatalf("%+v", k)
	}
}

func TestAFolderThatNoReleaseHasMadeYetIsNoProblem(t *testing.T) {
	m, _, s, _ := withFiles(t)
	s.objects["x"] = []byte("x")
	plain := m.run
	m.run = func(ctx context.Context, in io.Reader, out io.Writer, name string, args ...string) error {
		if strings.HasPrefix(strings.Join(args, " "), "volume inspect") {
			return &Failure{Program: "docker", Log: []string{"Error response from daemon: get er-0b8f7f0e-folder-uploads: no such volume"}, Err: errors.New("exit status 1")}
		}
		return plain(ctx, in, out, name, args...)
	}
	if err := m.Copies(context.Background(), []string{"files", "on"}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	m.guardOnce(context.Background(), quiet())
	if k := m.kept()[backedUp]; k.FilesProblem != "" || k.Files != 1 {
		t.Fatalf("%+v", k)
	}
}

func TestAFileThatChangesWhileItIsReadIsNoCopy(t *testing.T) {
	for content, size := range map[string]int64{"grown": 3, "cut": 9} {
		e := &exact{from: strings.NewReader(content), left: size}
		if _, err := io.ReadAll(e); err == nil || !e.wrong {
			t.Errorf("%s was taken", content)
		}
	}
	e := &exact{from: strings.NewReader("same"), left: 4}
	if got, err := io.ReadAll(e); err != nil || string(got) != "same" {
		t.Fatal(string(got), err)
	}
}

func TestOnlyFoldersOfPeopleAreKept(t *testing.T) {
	p := &Plan{Services: []Service{
		{Name: "db", One: &OneOfMany{Role: "store", Folders: map[string]string{"data": "/data"}}},
		{Name: "web", One: &OneOfMany{Role: "service", Folders: map[string]string{"uploads": "/up", "data": "/d"}}},
		{Name: "worker", One: &OneOfMany{Role: "worker", Folders: map[string]string{"uploads": "/up"}}},
		{Name: "plain"},
	}}
	if got := p.foldersToKeep(); len(got) != 1 || got[0] != "uploads" {
		t.Fatal(got)
	}
}
