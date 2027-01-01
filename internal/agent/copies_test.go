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

// bucket is a store that speaks as much S3 as we use, and can be told to refuse.
type bucket struct {
	*httptest.Server
	files  map[string][]byte
	signed []string
	no     bool
}

func newBucket(t *testing.T) *bucket {
	b := &bucket{files: map[string][]byte{}}
	b.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.signed = append(b.signed, r.Header.Get("Authorization"))
		if b.no {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>not you</Message></Error>`)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/my-backups/")
		switch {
		case r.Method == http.MethodPut:
			raw, err := io.ReadAll(r.Body)
			if err != nil || int64(len(raw)) != r.ContentLength {
				t.Errorf("%d of %d bytes, %v", len(raw), r.ContentLength, err)
			}
			b.files[key] = raw
		case r.URL.Query().Get("list-type") == "2":
			type one struct {
				Key  string
				Size int
			}
			var page struct {
				XMLName     xml.Name `xml:"ListBucketResult"`
				Contents    []one
				IsTruncated bool
			}
			for name, raw := range b.files {
				if strings.HasPrefix(name, r.URL.Query().Get("prefix")) && name > r.URL.Query().Get("start-after") {
					page.Contents = append(page.Contents, one{name, len(raw)})
				}
			}
			sort.Slice(page.Contents, func(i, j int) bool { return page.Contents[i].Key < page.Contents[j].Key })
			if len(page.Contents) > 2 {
				page.Contents, page.IsTruncated = page.Contents[:2], true
			}
			_ = xml.NewEncoder(w).Encode(page)
		case b.files[key] == nil:
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = w.Write(b.files[key])
		}
	}))
	t.Cleanup(b.Close)
	return b
}

const backedUp = "er-0b8f7f0e"

func withCopies(t *testing.T) (*machine, *bucket, string) {
	m, b := newMachine(t), newBucket(t)
	m.web = b.Client()
	m.write("proc/meminfo", "MemAvailable: 8000000 kB\n")
	m.answers["docker compose -p er-0b8f7f0e-data exec --no-TTY database pg_dump"] = "the data"
	m.answers["docker compose -p er-0b8f7f0e-data exec --no-TTY database bash"] = "2\n3\n"
	m.answers["docker compose -p er-0b8f7f0e-data ps"] = "abc"
	m.answers["docker inspect --format {{.Image}}"] = "sha256:1"
	m.answers["docker exec er-0b8f7f0e-check bash"] = "2\n3\n"
	if err := m.saveApp(backedUp, AppState{Title: "Shop / Production", Engine: "postgres", BackupDays: 7}); err != nil {
		t.Fatal(err)
	}
	var said bytes.Buffer
	in := strings.NewReader("KEYID\nsecret-of-the-bucket\n\n")
	if err := m.Copies(context.Background(), []string{"to", b.URL, "my-backups", "--folder", "here"}, in, &said); err != nil {
		t.Fatal(err)
	}
	_, after, _ := strings.Cut(said.String(), recoveryMark)
	recovery, _, _ := strings.Cut(after, "\n")
	return m, b, recoveryMark + recovery
}

func TestACopyLeavesEncryptedAndComesBack(t *testing.T) {
	m, b, recovery := withCopies(t)
	ctx := context.Background()
	if _, err := m.backup(ctx, backedUp, "daily"); err != nil {
		t.Fatal(err)
	}
	m.guardOnce(ctx, quiet())
	name := "here/er-0b8f7f0e-shop-production/20261223T030000Z-daily.dump.gz.ersava"
	sent := b.files[name]
	if sent == nil || bytes.Contains(sent, []byte("the data")) {
		t.Fatal(b.files)
	}
	k := m.kept()[backedUp]
	if k.CopyProblem != "" || k.CheckProblem != "" || k.Tables != 5 || k.CopiedAt.IsZero() || k.CheckedAt.IsZero() {
		t.Fatalf("%+v", k)
	}
	// what was checked came from the bucket, went into a database nobody can reach, and is gone
	if !m.did("docker run --detach --name er-0b8f7f0e-check --label dev.ersava.check=1 --network none") || !m.did("docker exec --interactive er-0b8f7f0e-check pg_restore") {
		t.Fatalf("%q", m.ran)
	}
	if end := m.ran[len(m.ran)-1]; end != "docker rm --force --volumes er-0b8f7f0e-check" {
		t.Fatal(end)
	}
	for _, line := range m.ran {
		if strings.Contains(line, "PASSWORD=") {
			t.Fatal("a password in the list of processes: " + line)
		}
	}
	// a second look has nothing to do
	before := len(b.signed)
	m.guardOnce(ctx, quiet())
	if len(b.signed) != before {
		t.Fatal("copied again")
	}
	// another server, after this one is gone: the bucket and the recovery key are enough
	other := newMachine(t)
	other.web = b.Client()
	in := strings.NewReader("KEYID\nsecret-of-the-bucket\n" + strings.ToUpper(recovery) + "\n")
	if err := other.Copies(ctx, []string{"to", "--folder=here", b.URL, "my-backups"}, in, io.Discard); err != nil {
		t.Fatal(err)
	}
	var said bytes.Buffer
	if err := other.Copies(ctx, nil, nil, &said); err != nil || !strings.Contains(said.String(), strings.TrimPrefix(name, "here/")) {
		t.Fatal(err, said.String())
	}
	if err := other.Copies(ctx, []string{"fetch", strings.TrimPrefix(name, "here/")}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(other.root, backupFolder, "fetched/20261223T030000Z-daily.dump.gz"))
	want, _ := os.ReadFile(filepath.Join(m.backups(backedUp), "20261223T030000Z-daily.dump.gz"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal(err, "another file")
	}
	if err := other.Copies(ctx, []string{"fetch", "../x.ersava"}, nil, io.Discard); err == nil {
		t.Fatal("a name that leaves the folder")
	}
}

func TestErsavaHearsHowBackupsAreAndNoKey(t *testing.T) {
	m, b, recovery := withCopies(t)
	ctx := context.Background()
	if _, err := m.backup(ctx, backedUp, "daily"); err != nil {
		t.Fatal(err)
	}
	b.no = true
	m.guardOnce(ctx, quiet())
	where, news := m.backupNews()
	if len(news) != 1 || news[0].CopiedAt != nil || !strings.Contains(news[0].CopyProblem, "AccessDenied") || !strings.HasSuffix(where, "/my-backups/here") {
		t.Fatalf("%s %+v", where, news)
	}
	for _, secret := range []string{"secret-of-the-bucket", "KEYID", recovery} {
		if strings.Contains(fmt.Sprintf("%s %+v", where, news), secret) {
			t.Fatal("a key is told")
		}
	}
	// it goes on by itself when the store is back
	b.no = false
	m.guardOnce(ctx, quiet())
	if _, news = m.backupNews(); news[0].CopiedAt == nil || news[0].CopyProblem != "" {
		t.Fatalf("%+v", news)
	}
	if err := m.Copies(ctx, []string{"off"}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if where, news = m.backupNews(); where != "" || news[0].CopiedAt != nil {
		t.Fatal(where, news)
	}
}

func TestABackupThatCannotBeUsedIsSaid(t *testing.T) {
	m, _, _ := withCopies(t)
	ctx := context.Background()
	if _, err := m.backup(ctx, backedUp, "daily"); err != nil {
		t.Fatal(err)
	}
	m.answers["docker exec er-0b8f7f0e-check bash"] = "0\n"
	m.guardOnce(ctx, quiet())
	if k := m.kept()[backedUp]; !strings.Contains(k.CheckProblem, "is empty") || !k.CheckedAt.IsZero() {
		t.Fatalf("%+v", k)
	}
	if m.checkIsDue(backedUp) {
		t.Fatal("not again at once")
	}
	m.clock = m.clock.Add(25 * time.Hour)
	m.answers["docker exec er-0b8f7f0e-check bash"] = "5\n"
	m.fail["docker exec --interactive er-0b8f7f0e-check pg_restore"] = true
	m.guardOnce(ctx, quiet())
	if k := m.kept()[backedUp]; !strings.Contains(k.CheckProblem, "cannot be put back") {
		t.Fatalf("%+v", k)
	}
	m.write("proc/meminfo", "MemAvailable: 500000 kB\n")
	if err := m.checkBackup(ctx, backedUp); err == nil || !strings.Contains(err.Error(), "not tried") {
		t.Fatal(err)
	}
}

func TestAPlaceThatDoesNotWorkIsNotKept(t *testing.T) {
	m, b := newMachine(t), newBucket(t)
	m.web, b.no = b.Client(), true
	in := func() io.Reader { return strings.NewReader("KEYID\nsecret\n\n") }
	err := m.Copies(context.Background(), []string{"to", b.URL, "my-backups"}, in(), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed: writing does not work") {
		t.Fatal(err)
	}
	for _, wrong := range [][]string{
		{"to", strings.Replace(b.URL, "https", "http", 1), "my-backups"}, {"to", b.URL, "My_Backups"}, {"to", b.URL},
		{"to", b.URL + "/path", "my-backups"}, {"to", b.URL, "my-backups", "--folder", "../x"}, {"never"},
	} {
		if err := m.Copies(context.Background(), wrong, in(), io.Discard); err == nil {
			t.Errorf("%q", wrong)
		}
	}
	if p, err := m.place(); p != nil || err != nil {
		t.Fatal(p, err)
	}
}

func TestEncryptionFindsEveryChange(t *testing.T) {
	key, err := newRecovery()
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{0, 1, copyPiece - 1, copyPiece, copyPiece + 1, 2*copyPiece + 7} {
		plain := bytes.Repeat([]byte{7}, size)
		var sealed, opened bytes.Buffer
		if err := errors.Join(encrypt(&sealed, bytes.NewReader(plain), key), decrypt(&opened, bytes.NewReader(sealed.Bytes()), key)); err != nil {
			t.Fatal(size, err)
		}
		if !bytes.Equal(opened.Bytes(), plain) || int64(sealed.Len()) != encryptedSize(int64(size)) {
			t.Fatal(size, sealed.Len(), encryptedSize(int64(size)))
		}
		raw := sealed.Bytes()
		changed := bytes.Clone(raw)
		changed[len(changed)-1] ^= 1
		head := len(copyMark) + copySalt
		broken := map[string][]byte{"changed": changed, "cut": raw[:len(raw)-1], "nothing": nil}
		if size > copyPiece {
			broken["whole pieces only"] = raw[:head+copyPiece+copyExtra]
			broken["the first twice"] = append(bytes.Clone(raw[:head+copyPiece+copyExtra]), raw[head:]...)
		}
		for why, bad := range broken {
			if decrypt(io.Discard, bytes.NewReader(bad), key) == nil {
				t.Errorf("%d: %s was opened", size, why)
			}
		}
		other, _ := newRecovery()
		if decrypt(io.Discard, bytes.NewReader(raw), other) == nil {
			t.Fatal("opened with another key")
		}
	}
	text := showRecovery(key)
	if got, err := readRecovery(" " + strings.ToLower(text) + "\n"); err != nil || !bytes.Equal(got, key) {
		t.Fatal(err)
	}
	typo := []byte(text)
	if typo[20] = 'A'; text[20] == 'A' {
		typo[20] = 'B'
	}
	if _, err := readRecovery(string(typo)); err == nil {
		t.Fatal("a typo is not found")
	}
}

// The signature of the same request, computed with the library of AWS for Python (botocore).
func TestTheSignatureIsThatOfAWS(t *testing.T) {
	var got string
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Get("Authorization") }))
	defer s.Close()
	p := &Place{Endpoint: "https://s3.eu-central-1.amazonaws.com", Region: "eu-central-1", Bucket: "my-backups", Folder: "a b", KeyID: "AKIDEXAMPLE", Secret: "secret"}
	to := newStore(p, func() time.Time { return time.Date(2027, 1, 1, 5, 0, 0, 0, time.UTC) })
	client := s.Client()
	client.Transport = toHere{s.Listener.Addr().String(), client.Transport}
	to.http = client
	res, err := to.ask(context.Background(), http.MethodGet, "x+y/20270101T050000Z-daily.dump.gz", nil, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if !strings.HasSuffix(got, "Signature="+signedByBotocore) {
		t.Fatal(got)
	}
}

type toHere struct {
	address string
	http.RoundTripper
}

func (h toHere) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Host, r.URL.Host = r.URL.Host, h.address
	return h.RoundTripper.RoundTrip(r)
}

const signedByBotocore = "3d1d3cd36edc702c79499ad38bead02202eca21fdab4e7efc6d64678cd073497"

func TestBuildsGiveRoomBack(t *testing.T) {
	const prune = "docker builder prune --force --all"
	for _, disk := range []struct {
		total, free float64
		narrow      bool
	}{{80, 60, false}, {80, 19, true}, {20, 9, true}, {0, 0, false}} {
		m := newMachine(t)
		m.space = func() (float64, float64) { return disk.total, disk.free }
		m.keepRoom(context.Background())
		if m.did(prune) != disk.narrow {
			t.Errorf("%+v %q", disk, m.ran)
		}
	}
}
