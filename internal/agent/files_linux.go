package agent

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// What an application keeps besides its databases: objects in its store for files, and folders on
// volumes. Each file leaves once and is never sent again; a list for each day says which files there
// were and where they belong. So a day costs what changed, and every list can be brought back alone.

// They stand apart from the databases: a rule of the bucket that ends old backups must not reach
// files that an application still has.
const filesShelf, listsShelf = "files/", "lists/"

// head stands in front of the content of each copied file, inside what is encrypted.
type head struct {
	Type string            `json:"type,omitempty"` // of an object
	Meta map[string]string `json:"meta,omitempty"`
	Mode uint32            `json:"mode,omitempty"` // of a file in a folder
	User int               `json:"user,omitempty"`
	Of   int               `json:"group,omitempty"`
	At   int64             `json:"at,omitempty"`
}

// listed is one file on a day.
type listed struct {
	Place string `json:"place"` // "bucket/NAME" or "folder/NAME", the same on every server
	Name  string `json:"name"`
	Copy  string `json:"copy"` // what its copy is called
	Size  int64  `json:"size"`
	link  string
	open  func(context.Context) (io.ReadCloser, head, error)
}

// nameOfCopy changes with the content, as far as that can be told without reading it.
func nameOfCopy(place, name, mark string) string {
	sum := sha256.Sum256([]byte(place + "\x00" + name + "\x00" + mark))
	return hex.EncodeToString(sum[:])
}

// copyFiles brings out what has no copy yet and then writes today's list. A list is only written
// when all of its files are there.
func (h *Host) copyFiles(ctx context.Context, to *store, app string, state AppState) (int, error) {
	files, err := h.filesOf(ctx, app, state)
	if err != nil {
		return 0, err
	}
	shelf := shelf(app, state.Title) + "/"
	there := map[string]bool{}
	found, err := to.list(ctx, filesShelf+shelf)
	if err != nil {
		return 0, err
	}
	for _, one := range found {
		there[strings.TrimSuffix(filepath.Base(one.Key), copyEnding)] = true
	}
	kept := files[:0]
	for _, file := range files {
		if !there[file.Copy] {
			err := h.copyFile(ctx, to, filesShelf+shelf+file.Copy+copyEnding, file)
			if errors.Is(err, errGone) {
				continue // removed or changed while we looked; tomorrow's list has the new one
			}
			if err != nil {
				return 0, fmt.Errorf("%s/%s: %w", file.Place, file.Name, err)
			}
			there[file.Copy] = true
		}
		kept = append(kept, file)
	}
	var list bytes.Buffer
	compressed := gzip.NewWriter(&list)
	if err := errors.Join(json.NewEncoder(compressed).Encode(kept), compressed.Close()); err != nil {
		return 0, err
	}
	name := listsShelf + shelf + h.now().UTC().Format(stamp) + copyEnding
	return len(kept), h.send(ctx, to, name, int64(list.Len()), &list)
}

var errGone = errors.New("the file is not what it was")

func (h *Host) copyFile(ctx context.Context, to *store, name string, file listed) error {
	content, about, err := file.open(ctx)
	if err != nil {
		return err
	}
	defer content.Close()
	first, err := json.Marshal(about)
	if err != nil {
		return err
	}
	first = append(first, '\n')
	exactly := &exact{from: content, left: file.Size}
	err = h.send(ctx, to, name, int64(len(first))+file.Size, io.MultiReader(bytes.NewReader(first), exactly))
	if exactly.wrong {
		return errGone
	}
	return err
}

// exact reads as many bytes as were promised. A file that grew or shrank meanwhile is another one.
type exact struct {
	from  io.Reader
	left  int64
	wrong bool
}

func (e *exact) Read(p []byte) (int, error) {
	if e.left == 0 {
		if n, _ := e.from.Read(make([]byte, 1)); n > 0 {
			e.wrong = true
			return 0, errGone
		}
		return 0, io.EOF
	}
	n, err := e.from.Read(p[:min(int64(len(p)), e.left)])
	e.left -= int64(n)
	if errors.Is(err, io.EOF) && e.left > 0 {
		e.wrong = true
		return n, errGone
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}

// send encrypts while it sends.
func (h *Host) send(ctx context.Context, to *store, name string, size int64, from io.Reader) error {
	out, in := io.Pipe()
	defer out.Close() // whoever encrypts ends, also when the store hung up
	go func() { in.CloseWithError(encrypt(in, from, to.Recovery)) }()
	return to.put(ctx, name, encryptedSize(size), out)
}

// filesOf lists everything, by place and name.
func (h *Host) filesOf(ctx context.Context, app string, state AppState) ([]listed, error) {
	var all []listed
	own, err := h.ownStore(ctx, app, state)
	if err != nil {
		return nil, err
	}
	if own != nil {
		objects, err := objectsOf(ctx, own)
		if err != nil {
			return nil, err
		}
		all = append(all, objects...)
	}
	for _, name := range state.Folders {
		folder, err := h.docker(ctx, "volume", "inspect", "--format", "{{.Mountpoint}}", folderVolume(app, name))
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "no such volume") {
			continue // the first release has not come that far yet
		}
		if err != nil {
			return nil, err
		}
		files, err := filesIn(h.hostPath(folder), "folder/"+name)
		if err != nil {
			return nil, err
		}
		all = append(all, files...)
	}
	if len(all) > mostInLists {
		return nil, fmt.Errorf("there are %d files; more than %d are not copied", len(all), mostInLists)
	}
	sort.Slice(all, func(i, j int) bool {
		return all[i].Place < all[j].Place || all[i].Place == all[j].Place && all[i].Name < all[j].Name
	})
	return all, nil
}

func (h *Host) hostPath(path string) string { return filepath.Join(h.root, path) }

// ownStore is the application's store for files, as its containers see it; nil when it has none.
// It is asked inside this server, where nobody listens.
func (h *Host) ownStore(ctx context.Context, app string, state AppState) (*store, error) {
	if !state.Files {
		return nil, nil
	}
	ids, err := h.lines(ctx, "compose", "-p", dataProject(app), "ps", "--quiet", "files")
	if err != nil || len(ids) != 1 {
		return nil, errors.Join(errors.New("the store for files does not run"), err)
	}
	addresses, err := h.lines(ctx, "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", ids[0])
	if err != nil || len(addresses) == 0 {
		return nil, errors.Join(errors.New("the store for files has no address"), err)
	}
	s := h.store(&Place{Endpoint: "http://" + addresses[0] + ":" + strconv.Itoa(filesPort), Region: "us-east-1", KeyID: state.Secret.FilesKey, Secret: state.Secret.Files})
	if h.ownFiles != "" {
		s.Endpoint = h.ownFiles
	}
	return s, nil
}

// objectsOf lists every object of every bucket of a store.
func objectsOf(ctx context.Context, from *store) ([]listed, error) {
	res, err := from.ask(ctx, http.MethodGet, "", nil, 0, nil)
	if err != nil {
		return nil, err
	}
	var answer struct {
		Buckets []string `xml:"Buckets>Bucket>Name"`
	}
	err = xml.NewDecoder(io.LimitReader(res.Body, mostAnswer)).Decode(&answer)
	res.Body.Close()
	if err != nil {
		return nil, err
	}
	var all []listed
	for _, bucket := range answer.Buckets {
		in := *from
		in.Place = &Place{Endpoint: from.Endpoint, Region: from.Region, Bucket: bucket, KeyID: from.KeyID, Secret: from.Secret}
		found, err := in.list(ctx, "")
		if err != nil {
			return nil, err
		}
		for _, one := range found {
			if strings.HasSuffix(one.Key, "/") && one.Size == 0 {
				continue // a folder that only the browser of the store needs
			}
			place := "bucket/" + bucket
			all = append(all, listed{
				Place: place, Name: one.Key, Size: one.Size, Copy: nameOfCopy(place, one.Key, one.Mark),
				open: func(ctx context.Context) (io.ReadCloser, head, error) {
					res, err := in.ask(ctx, http.MethodGet, one.Key, nil, 0, nil)
					if err != nil {
						return nil, head{}, err
					}
					return res.Body, head{Type: res.Header.Get("Content-Type"), Meta: metaOf(res.Header)}, nil
				},
			})
		}
	}
	return all, nil
}

const metaPrefix = "X-Amz-Meta-"

func metaOf(header http.Header) map[string]string {
	found := map[string]string{}
	for name := range header {
		if rest, ok := strings.CutPrefix(name, metaPrefix); ok {
			found[strings.ToLower(rest)] = header.Get(name)
		}
	}
	return found
}

// filesIn lists the files of a folder. A link is kept as a link and never followed, so that
// nobody gets a file of the server into a copy by pointing at it.
func filesIn(folder, place string) ([]listed, error) {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var all []listed
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err // sockets, devices and links are made by the application again
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		mark := fmt.Sprintf("%d %d", info.Size(), info.ModTime().UnixNano())
		all = append(all, listed{
			Place: place, Name: name, Size: info.Size(), Copy: nameOfCopy(place, name, mark),
			open: func(context.Context) (io.ReadCloser, head, error) { return openIn(folder, name, info) },
		})
		return nil
	})
	return all, err
}

func openIn(folder, name string, was fs.FileInfo) (io.ReadCloser, head, error) {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return nil, head{}, err
	}
	defer root.Close()
	file, err := root.Open(name)
	if err != nil {
		return nil, head{}, errGone
	}
	about := head{Mode: uint32(was.Mode().Perm()), At: was.ModTime().Unix()}
	if owner, ok := was.Sys().(*syscall.Stat_t); ok {
		about.User, about.Of = int(owner.Uid), int(owner.Gid)
	}
	return file, about, nil
}

// ───────────────────────── the way back ─────────────────────────

// RestoreFiles puts the files of one list back. What is there and not in the list stays; what has
// the same name is written over.
func (h *Host) restoreFiles(ctx context.Context, from *store, app, list string, say io.Writer) error {
	state, err := h.loadApp(app)
	if err != nil {
		return err
	}
	content, err := from.get(ctx, list)
	if err != nil {
		return err
	}
	defer content.Close()
	var plain bytes.Buffer
	if err := decrypt(&plain, content, from.Recovery); err != nil {
		return err
	}
	compressed, err := gzip.NewReader(&plain)
	if err != nil {
		return err
	}
	var files []listed
	if err := json.NewDecoder(compressed).Decode(&files); err != nil {
		return err
	}
	own, err := h.ownStore(ctx, app, state)
	if err != nil {
		return err
	}
	folders := map[string]string{}
	for _, name := range state.Folders {
		folder, err := h.docker(ctx, "volume", "inspect", "--format", "{{.Mountpoint}}", folderVolume(app, name))
		if err != nil {
			return err
		}
		folders[name] = h.hostPath(folder)
	}
	shelf := strings.TrimPrefix(filepath.Dir(list), listsShelf) + "/"
	for _, file := range files {
		kind, name, _ := strings.Cut(file.Place, "/")
		if kind == "bucket" && own == nil || kind == "folder" && folders[name] == "" || kind != "bucket" && kind != "folder" {
			return fmt.Errorf("this environment has no %s; deploy the application first", file.Place)
		}
		if err := h.backTo(ctx, from, filesShelf+shelf+file.Copy+copyEnding, file, own, name, folders[name]); err != nil {
			return fmt.Errorf("%s/%s: %w", file.Place, file.Name, err)
		}
	}
	fmt.Fprintf(say, "%d files are back. What was there and is not in this list stayed.\n", len(files))
	return nil
}

func (h *Host) backTo(ctx context.Context, from *store, name string, file listed, own *store, bucket, folder string) error {
	content, err := from.get(ctx, name)
	if err != nil {
		return err
	}
	defer content.Close()
	out, in := io.Pipe()
	defer out.Close()
	go func() { in.CloseWithError(decrypt(in, content, from.Recovery)) }()
	reader := bufio.NewReader(out)
	first, err := reader.ReadBytes('\n')
	if err != nil {
		return err
	}
	var about head
	if err := json.Unmarshal(first, &about); err != nil {
		return err
	}
	if folder != "" {
		return writeBack(folder, file.Name, about, reader)
	}
	to := *own
	to.Place = &Place{Endpoint: own.Endpoint, Region: own.Region, Bucket: bucket, KeyID: own.KeyID, Secret: own.Secret}
	to.headers = http.Header{}
	if about.Type != "" {
		to.headers.Set("Content-Type", about.Type)
	}
	for key, value := range about.Meta {
		to.headers.Set(metaPrefix+key, value)
	}
	return to.put(ctx, file.Name, file.Size, reader)
}

// writeBack never leaves the folder, whatever the name says. What it has to make belongs to whom
// the file belongs, or the application could not write beside it.
func writeBack(folder, name string, about head, content io.Reader) error {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return err
	}
	defer root.Close()
	own := func(file *os.File) error {
		if os.Geteuid() != 0 {
			return nil
		}
		return file.Chown(about.User, about.Of)
	}
	path := ""
	for _, part := range strings.Split(filepath.Dir(name), "/") {
		path = filepath.Join(path, part)
		if _, err := root.Lstat(path); err == nil {
			continue
		}
		if err := makeFolders(root, path); err != nil {
			return err
		}
		made, err := root.Open(path)
		if err != nil {
			return err
		}
		if err := errors.Join(own(made), made.Close()); err != nil {
			return err
		}
	}
	file, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, content)
	at := syscall.NsecToTimeval(about.At * int64(time.Second))
	return errors.Join(err, file.Chmod(fs.FileMode(about.Mode).Perm()), own(file), syscall.Futimes(int(file.Fd()), []syscall.Timeval{at, at}), file.Close())
}
