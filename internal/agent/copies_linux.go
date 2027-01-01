package agent

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	copyEvery   = 10 * time.Minute // looks for backups that have no copy yet
	copyEnding  = ".ersava"
	checkEvery  = 7 * 24 * time.Hour
	checkAgain  = 24 * time.Hour // after one that failed
	checkFor    = time.Hour
	checkMemory = 1024 // MB a second database may take for a while
	labelCheck  = "dev.ersava.check"
)

// Kept is what this server knows about the copies of one environment.
type Kept struct {
	// the newest backup that stands in the bucket, by its name here
	Last     string    `json:"last"`
	CopiedAt time.Time `json:"copied_at"`
	// when a backup was last put back into an empty database, and how that went
	CheckedAt time.Time `json:"checked_at"`
	TriedAt   time.Time `json:"tried_at"`
	Tables    int       `json:"tables"`
	// what stands in the way, in words; empty when all is well
	CopyProblem  string `json:"copy_problem,omitempty"`
	CheckProblem string `json:"check_problem,omitempty"`
	// when every file had its copy, and how many there were
	FilesAt      time.Time `json:"files_at"`
	FilesTriedAt time.Time `json:"files_tried_at"`
	Files        int       `json:"files,omitempty"`
	FilesProblem string    `json:"files_problem,omitempty"`
}

func (h *Host) placeFile() string { return filepath.Join(h.root, "etc/ersava/copies.json") }
func (h *Host) keptFile() string  { return h.path("copies.json") }

// place is nil when nobody named one.
func (h *Host) place() (*Place, error) {
	var p Place
	if err := readJSON(h.placeFile(), &p); err != nil {
		if isMissing(err) {
			return nil, nil
		}
		return nil, err
	}
	return &p, p.check()
}

func (h *Host) store(p *Place) *store {
	s := newStore(p, h.now)
	if h.web != nil {
		s.http = h.web
	}
	return s
}

func (h *Host) kept() map[string]Kept {
	all := map[string]Kept{}
	_ = readJSON(h.keptFile(), &all)
	return all
}

// note changes what is known about one environment. Copying and checking are one worker, and a
// person's commands take the same lock.
func (h *Host) note(app string, change func(*Kept)) error {
	h.keeping.Lock()
	defer h.keeping.Unlock()
	all := h.kept()
	one := all[app]
	change(&one)
	all[app] = one
	return writeJSON(h.keptFile(), all)
}

// madeBackups are the whole backups of an environment, the oldest first.
func (h *Host) madeBackups(app string) []string {
	files, _ := os.ReadDir(h.backups(app)) // sorted by name, which begins with the time
	var names []string
	for _, file := range files {
		at, _, _ := strings.Cut(file.Name(), "-")
		if _, err := time.Parse(stamp, at); err == nil {
			names = append(names, file.Name())
		}
	}
	return names
}

// shelf is the folder of an environment in the bucket. It carries the title, because on the day
// it is needed this server may be gone, and only the title says what er-1a2b3c4d was.
func shelf(app, title string) string {
	var word strings.Builder
	for _, r := range strings.ToLower(title) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			word.WriteRune(r)
		} else if s := word.String(); s != "" && !strings.HasSuffix(s, "-") {
			word.WriteByte('-')
		}
	}
	return strings.Trim(app+"-"+limit(word.String(), 60), "-")
}

// Guard copies backups to another place and tries once a week whether they can be used. It stands
// next to everything else, because both can take long and nobody waits for them.
func (h *Host) Guard(ctx context.Context, log *slog.Logger) {
	for h.pause(ctx, copyEvery) == nil {
		h.guardOnce(ctx, log)
	}
}

func (h *Host) guardOnce(ctx context.Context, log *slog.Logger) {
	p, err := h.place()
	if err != nil {
		log.Error("copies of backups go nowhere", "error", err)
	}
	for _, app := range h.apps() {
		state, lost := h.loadApp(app)
		if lost != nil {
			continue
		}
		if p != nil && err == nil && p.Files {
			h.guardFiles(ctx, p, app, state, log)
		}
		if state.Engine == "" {
			continue
		}
		if p != nil {
			problem := ""
			if err == nil {
				err := h.copyOut(ctx, h.store(p), app, state.Title)
				if err != nil {
					problem = limit(err.Error(), 300)
					log.Error("a backup was not copied", "app", app, "error", err)
				}
			} else {
				problem = limit(err.Error(), 300)
			}
			if ctx.Err() != nil {
				return
			}
			_ = h.note(app, func(k *Kept) { k.CopyProblem = problem })
		}
		if state.BackupDays > 0 && h.checkIsDue(app) {
			if err := h.checkBackup(ctx, app); err != nil {
				log.Error("a backup could not be used", "app", app, "error", err)
			}
		}
	}
}

// guardFiles copies what is new among the files of an application, once a day.
func (h *Host) guardFiles(ctx context.Context, p *Place, app string, state AppState, log *slog.Logger) {
	wait := backupEvery
	k := h.kept()[app]
	if k.FilesProblem != "" {
		wait = time.Hour
	}
	if !state.Files && len(state.Folders) == 0 || h.now().Sub(k.FilesTriedAt) < wait {
		return
	}
	count, err := h.copyFiles(ctx, h.store(p), app, state)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		log.Error("files were not copied", "app", app, "error", err)
	}
	_ = h.note(app, func(k *Kept) {
		k.FilesTriedAt = h.now().UTC()
		if err != nil {
			k.FilesProblem = limit(err.Error(), 300)
			return
		}
		k.FilesAt, k.Files, k.FilesProblem = k.FilesTriedAt, count, ""
	})
}

// copyOut sends what has no copy yet, the oldest first. Copies are never deleted from here: who
// takes over this server must not reach them, so the key needs no right to delete, and how long
// they stay is a rule of the bucket.
func (h *Host) copyOut(ctx context.Context, to *store, app, title string) error {
	names := h.madeBackups(app)
	last := h.kept()[app].Last
	if last == "" && len(names) > 1 { // a new place begins with the newest
		names = names[len(names)-1:]
	}
	for _, name := range names {
		if name <= last {
			continue
		}
		if err := h.copyOne(ctx, to, filepath.Join(h.backups(app), name), shelf(app, title)+"/"+name+copyEnding); err != nil {
			return err
		}
		if err := h.note(app, func(k *Kept) { k.Last, k.CopiedAt = name, h.now().UTC() }); err != nil {
			return err
		}
	}
	return nil
}

func (h *Host) copyOne(ctx context.Context, to *store, file, name string) error {
	from, err := os.Open(file)
	if err != nil {
		return err
	}
	defer from.Close()
	info, err := from.Stat()
	if err != nil {
		return err
	}
	return h.send(ctx, to, name, info.Size(), from)
}

// bring fetches a copy and opens it. Half a file never gets the name of a whole one.
func (h *Host) bring(ctx context.Context, from *store, name, folder string) (string, error) {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return "", err
	}
	content, err := from.get(ctx, name)
	if err != nil {
		return "", err
	}
	defer content.Close()
	draft, err := os.CreateTemp(folder, ".draft-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(draft.Name())
	err = decrypt(draft, content, from.Recovery)
	if err = errors.Join(err, draft.Sync(), draft.Close()); err != nil {
		return "", err
	}
	file := filepath.Join(folder, strings.TrimSuffix(filepath.Base(name), copyEnding))
	return file, os.Rename(draft.Name(), file)
}

// ───────────────────────── can it be used? ─────────────────────────

func (h *Host) checkIsDue(app string) bool {
	k := h.kept()[app]
	if len(h.madeBackups(app)) == 0 || h.now().Sub(k.TriedAt) < checkAgain {
		return false
	}
	return h.now().Sub(k.CheckedAt) >= checkEvery
}

// checkBackup puts the newest backup into an empty database of the same version, counts its
// tables, and throws it away. With a place for copies it takes the one from there, so the store,
// the key and the line are tried as well. The application and its database do not notice.
func (h *Host) checkBackup(ctx context.Context, app string) error {
	ctx, cancel := context.WithTimeout(ctx, checkFor)
	defer cancel()
	tables, err := h.tryBackup(ctx, app)
	return errors.Join(err, h.note(app, func(k *Kept) {
		k.TriedAt = h.now().UTC()
		if err != nil {
			k.CheckProblem = limit(err.Error(), 300)
			return
		}
		k.CheckedAt, k.Tables, k.CheckProblem = k.TriedAt, tables, ""
	}))
}

func (h *Host) tryBackup(ctx context.Context, app string) (int, error) {
	state, err := h.loadApp(app)
	if err != nil {
		return 0, err
	}
	kind, known := state.kind()
	names := h.madeBackups(app)
	if !known || len(names) == 0 {
		return 0, errors.New("there is no backup yet")
	}
	if free := availableMB(h.root); free < checkMemory+512 {
		return 0, fmt.Errorf("not tried: that takes %d MB of free memory, and there are %d", checkMemory+512, free)
	}
	file := filepath.Join(h.backups(app), names[len(names)-1])
	if p, err := h.place(); err != nil {
		return 0, err
	} else if last := h.kept()[app].Last; p != nil && last != "" {
		folder, err := os.MkdirTemp(h.path(), "check-")
		if err != nil {
			return 0, err
		}
		defer os.RemoveAll(folder)
		if file, err = h.bring(ctx, h.store(p), shelf(app, state.Title)+"/"+last+copyEnding, folder); err != nil {
			return 0, err
		}
	}
	live, err := countTables(kind, func(out io.Writer, command []string) error {
		return h.inDatabase(ctx, app, nil, out, command)
	})
	if err != nil {
		return 0, err
	}
	tables, err := h.inSpareDatabase(ctx, app, kind, file)
	if err == nil && tables == 0 && live > 0 {
		err = fmt.Errorf("the backup was put back and is empty, while the database has %d tables", live)
	}
	return tables, err
}

func (h *Host) inSpareDatabase(ctx context.Context, app string, kind engine, file string) (int, error) {
	running, err := h.lines(ctx, "compose", "-p", dataProject(app), "ps", "--quiet", "database")
	if err != nil || len(running) != 1 {
		return 0, errors.Join(errors.New("the database does not run"), err)
	}
	image, err := h.docker(ctx, "inspect", "--format", "{{.Image}}", running[0])
	if err != nil {
		return 0, err
	}
	password := make([]byte, 24)
	if _, err := rand.Read(password); err != nil {
		return 0, err
	}
	secret, spare := hex.EncodeToString(password), app+"-check"
	settings := h.path("check.env")
	content := "POSTGRES_USER=" + databaseUser + "\nPOSTGRES_DB=" + databaseName + "\nPOSTGRES_PASSWORD=" + secret +
		"\nMYSQL_USER=" + databaseUser + "\nMYSQL_DATABASE=" + databaseName + "\nMYSQL_PASSWORD=" + secret + "\nMYSQL_ROOT_PASSWORD=" + secret + "\n"
	if err := writeFile(settings, []byte(content), 0o600); err != nil {
		return 0, err
	}
	defer os.Remove(settings)
	away := func() {
		end, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_, _ = h.docker(end, "rm", "--force", "--volumes", spare)
	}
	away() // one that a power cut left behind
	defer away()
	if _, err := h.docker(ctx, "run", "--detach", "--name", spare, "--label", labelCheck+"=1", "--network", "none",
		"--memory", strconv.Itoa(checkMemory)+"m", "--cpus", "1", "--pids-limit", "500", "--env-file", settings, image); err != nil {
		return 0, err
	}
	inside := func(in io.Reader, out io.Writer, command []string) error {
		args := []string{"exec"}
		if in != nil {
			args = append(args, "--interactive")
		}
		return h.run(ctx, in, out, "docker", append(append(args, spare), command...)...)
	}
	for tries := 0; ; tries++ {
		if err = inside(nil, io.Discard, kind.ready); err == nil {
			break
		}
		if tries == 60 {
			return 0, fmt.Errorf("a second database did not start: %w", err)
		}
		if err := h.pause(ctx, 2*time.Second); err != nil {
			return 0, err
		}
	}
	archive, err := os.Open(file)
	if err != nil {
		return 0, err
	}
	defer archive.Close()
	plain, err := gzip.NewReader(archive)
	if err != nil {
		return 0, err
	}
	if err := inside(plain, io.Discard, kind.restore); err != nil {
		return 0, fmt.Errorf("the backup cannot be put back: %w", err)
	}
	return countTables(kind, func(out io.Writer, command []string) error { return inside(nil, out, command) })
}

func countTables(kind engine, ask func(io.Writer, []string) error) (int, error) {
	var out bytes.Buffer
	if err := ask(&out, kind.count); err != nil {
		return 0, err
	}
	total := 0
	for _, number := range strings.Fields(out.String()) {
		one, err := strconv.Atoi(number)
		if err != nil {
			return 0, fmt.Errorf("the database answered %q", limit(number, 50))
		}
		total += one
	}
	return total, nil
}

// backupNews is what Ersava shows about backups. Words of the store are in it, keys are not.
func (h *Host) backupNews() (string, []BackupNews) {
	where := ""
	p, err := h.place()
	if p != nil && err == nil {
		where = limit(p.where(), 300)
	}
	kept := h.kept()
	news := []BackupNews{}
	for _, app := range h.apps() {
		state, err := h.loadApp(app)
		files := where != "" && p.Files && (state.Files || len(state.Folders) > 0)
		if err != nil || state.Engine == "" && !files {
			continue
		}
		k := kept[app]
		one := BackupNews{App: app, Days: state.BackupDays, Tables: k.Tables, CheckProblem: k.CheckProblem,
			SavedAt: moment(state.LastBackup), CheckedAt: moment(k.CheckedAt)}
		if where != "" {
			one.CopiedAt, one.CopyProblem = moment(k.CopiedAt), k.CopyProblem
		}
		if files {
			one.FilesAt, one.Files, one.FilesProblem = moment(k.FilesAt), k.Files, k.FilesProblem
		}
		news = append(news, one)
	}
	return where, news[:min(len(news), 200)]
}

func moment(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	at = at.UTC().Truncate(time.Second)
	return &at
}

// ───────────────────────── what a person types ─────────────────────────

const copiesHelp = `ersava-agent copies keeps your backups in a second place: a bucket of yours that speaks S3.

  copies                         where they go, and which are there
  copies to ADDRESS BUCKET       begin; asks for the key of the bucket
      --folder NAME              default: ersava
      --region NAME              default: read from an address of AWS, else "auto"
  copies check ENVIRONMENT       put the newest backup into an empty database now, and throw that away
  copies fetch NAME              bring one back to this server, ready for ` + "`restore`" + `
  copies files on                the files of applications as well, each only once; "off" ends it
  copies files back ENVIRONMENT LIST   put the files of one day back
  copies off                     no more copies; those that are there stay

The key of the bucket needs to write, read and list, and nothing else. Nothing is deleted from here:
say in the bucket how long copies of databases stay (names that begin with er-). Files have no such
rule, because one that never changes is copied once. All is encrypted before it leaves this server.
`

// Copies is the command for a person on this server.
func (h *Host) Copies(ctx context.Context, args []string, in io.Reader, say io.Writer) error {
	if len(args) == 0 {
		return h.showCopies(ctx, say)
	}
	switch word, rest := args[0], args[1:]; {
	case word == "to":
		return h.copiesTo(ctx, rest, in, say)
	case word == "check" && len(rest) == 1 && appName.MatchString(rest[0]):
		if err := h.checkBackup(ctx, rest[0]); err != nil {
			return err
		}
		k := h.kept()[rest[0]]
		_, err := fmt.Fprintf(say, "It can be used: %d tables came back. The second database is gone again.\n", k.Tables)
		return err
	case word == "fetch" && len(rest) == 1:
		p, err := h.place()
		if err != nil || p == nil {
			return errors.Join(errors.New("no place for copies is named here; begin with `ersava-agent copies to`"), err)
		}
		if strings.Contains(rest[0], "..") || !strings.HasSuffix(rest[0], copyEnding) {
			return errors.New("name a copy as `ersava-agent copies` shows it")
		}
		file, err := h.bring(ctx, h.store(p), rest[0], filepath.Join(h.root, backupFolder, "fetched"))
		if err == nil {
			fmt.Fprintf(say, "%s\nPut it back with: ersava-agent restore ENVIRONMENT %s\n", file, file)
		}
		return err
	case word == "files" && len(rest) > 0:
		return h.copiesOfFiles(ctx, rest, say)
	case word == "off" && len(rest) == 0:
		if err := os.Remove(h.placeFile()); err != nil && !isMissing(err) {
			return err
		}
		fmt.Fprintln(say, "No more copies are made. Those that are there stay.")
		return nil
	}
	fmt.Fprint(say, copiesHelp)
	return errors.New("that is not a command")
}

func (h *Host) copiesOfFiles(ctx context.Context, args []string, say io.Writer) error {
	p, err := h.place()
	if err != nil || p == nil {
		return errors.Join(errors.New("no place for copies is named here; begin with `ersava-agent copies to`"), err)
	}
	switch word := args[0]; {
	case (word == "on" || word == "off") && len(args) == 1:
		p.Files = word == "on"
		if err := writeJSON(h.placeFile(), p); err != nil {
			return err
		}
		if !p.Files {
			fmt.Fprintln(say, "Files are not copied any more. Those that are there stay.")
			return nil
		}
		fmt.Fprintln(say, "Files are copied within minutes, and then once a day what is new.")
		return nil
	case word == "back" && len(args) == 3 && appName.MatchString(args[1]) && strings.HasPrefix(args[2], listsShelf) && !strings.Contains(args[2], ".."):
		return h.restoreFiles(ctx, h.store(p), args[1], args[2], say)
	}
	return errors.New("say `copies files on`, `copies files off`, or `copies files back ENVIRONMENT LIST` with a list as `ersava-agent copies` shows it")
}

func (h *Host) showCopies(ctx context.Context, say io.Writer) error {
	p, err := h.place()
	if err != nil {
		return err
	}
	if p == nil {
		fmt.Fprint(say, "Backups stay on this server only. If its disk breaks, they are gone with it.\n\n"+copiesHelp)
		return nil
	}
	fmt.Fprintf(say, "Copies go to %s\n", p.where())
	for _, folder := range []string{"er-", listsShelf} {
		found, err := h.store(p).list(ctx, folder)
		if err != nil {
			return err
		}
		for _, one := range found {
			fmt.Fprintf(say, "%s  %s\n", one.Key, sizeInWords(one.Size))
		}
	}
	for app, k := range h.kept() {
		for _, problem := range []string{k.CopyProblem, k.FilesProblem} {
			if problem != "" {
				fmt.Fprintf(say, "%s has a problem: %s\n", app, problem)
			}
		}
	}
	return nil
}

func (h *Host) copiesTo(ctx context.Context, args []string, in io.Reader, say io.Writer) error {
	flags := flag.NewFlagSet("copies to", flag.ContinueOnError)
	folder := flags.String("folder", "ersava", "")
	region := flags.String("region", "", "")
	var words []string
	for len(args) > 0 { // names and options in any order
		if err := flags.Parse(args); err != nil {
			return err
		}
		if args = flags.Args(); len(args) > 0 {
			words, args = append(words, args[0]), args[1:]
		}
	}
	if len(words) != 2 {
		return errors.New("name the address of the store and the bucket, for example: copies to https://s3.eu-central-1.amazonaws.com my-backups")
	}
	p := &Place{Endpoint: strings.TrimRight(words[0], "/"), Bucket: words[1], Folder: strings.Trim(*folder, "/"), Region: *region}
	if p.Region == "" {
		p.Region = regionOf(p.Endpoint)
	}
	lines := bufio.NewReader(in)
	ask := func(question string, hidden bool) (string, error) {
		fmt.Fprint(say, question)
		if hidden && typing("-echo") {
			defer func() { typing("echo"); fmt.Fprintln(say) }()
		}
		answer, err := lines.ReadString('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
		return strings.TrimSpace(answer), err
	}
	var err error
	if p.KeyID, err = ask("Access key id: ", false); err != nil {
		return err
	}
	if p.Secret, err = ask("Secret access key (not shown): ", true); err != nil {
		return err
	}
	old, err := ask("Recovery key, if you have copies already (empty: a new one): ", true)
	if err != nil {
		return err
	}
	fresh := old == ""
	if fresh {
		p.Recovery, err = newRecovery()
	} else {
		p.Recovery, err = readRecovery(old)
	}
	if err = errors.Join(err, p.check()); err != nil {
		return err
	}
	if err := h.tryPlace(ctx, h.store(p)); err != nil {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	if err := writeJSON(h.placeFile(), p); err != nil {
		return err
	}
	// a new place has nothing yet
	h.keeping.Lock()
	defer h.keeping.Unlock()
	all := h.kept()
	for app, k := range all {
		k.Last, k.CopiedAt, k.CopyProblem = "", time.Time{}, ""
		k.Files, k.FilesAt, k.FilesTriedAt, k.FilesProblem = 0, time.Time{}, time.Time{}, ""
		all[app] = k
	}
	if err := writeJSON(h.keptFile(), all); err != nil {
		return err
	}
	fmt.Fprintf(say, "Writing, reading and listing work. Backups are copied to %s within minutes.\n", p.where())
	if fresh {
		fmt.Fprintf(say, `
Your recovery key:

  %s

Keep it somewhere else than on this server, for example in a password manager. Without it nobody can
read the copies, not even Ersava, which does not have it.
`, showRecovery(p.Recovery))
	}
	return nil
}

func sizeInWords(bytes int64) string {
	if bytes < 1<<20 {
		return fmt.Sprintf("%d KB", (bytes+1023)>>10)
	}
	return fmt.Sprintf("%.1f MB", float64(bytes)/(1<<20))
}

// tryPlace does once what copies need.
func (h *Host) tryPlace(ctx context.Context, s *store) error {
	const text = "ersava-agent can write here"
	name := "check/" + h.now().UTC().Format(stamp)
	if err := s.put(ctx, name, int64(len(text)), strings.NewReader(text)); err != nil {
		return fmt.Errorf("writing does not work: %w", err)
	}
	content, err := s.get(ctx, name)
	if err != nil {
		return fmt.Errorf("reading does not work: %w", err)
	}
	defer content.Close()
	if got, _ := io.ReadAll(io.LimitReader(content, 100)); string(got) != text {
		return errors.New("the store gave back something else than it got")
	}
	found, err := s.list(ctx, "check/")
	if err != nil {
		return fmt.Errorf("listing does not work: %w", err)
	}
	if !slices.ContainsFunc(found, func(c Copy) bool { return c.Key == name }) {
		return errors.New("the store does not list what was just written")
	}
	return nil
}

// typing switches what the terminal shows of the typing. It is false when there is no terminal.
func typing(mode string) bool {
	stty := exec.Command("stty", mode)
	stty.Stdin = os.Stdin
	return stty.Run() == nil
}
