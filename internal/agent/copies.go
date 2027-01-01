package agent

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Bey0ndStack/ersava-cli/internal/web"
)

// Place is a bucket that speaks S3, where copies of backups go. A person names it on this server
// and nowhere else: an order cannot, and Ersava hears where it is but none of its keys. Whoever
// controls Ersava could otherwise send every database to a bucket of their own.
type Place struct {
	Endpoint string `json:"endpoint"`
	Region   string `json:"region"`
	Bucket   string `json:"bucket"`
	Folder   string `json:"folder"`
	KeyID    string `json:"key_id"`
	Secret   string `json:"secret"`
	// copies are encrypted with it before they leave; without it nobody can read them
	Recovery []byte `json:"recovery"`
	// the files of applications as well, and not only their databases
	Files bool `json:"files,omitempty"`
}

var (
	copyBucket = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	copyFolder = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_./-]{0,199}$`)
	regionName = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
)

func (p *Place) check() error {
	address, err := url.Parse(p.Endpoint)
	switch {
	case err != nil || address.Scheme != "https" || address.Host == "" || strings.Trim(address.Path, "/") != "" || address.RawQuery != "" || address.User != nil:
		return errors.New("the address of the store has to look like https://s3.eu-central-1.amazonaws.com")
	case !copyBucket.MatchString(p.Bucket):
		return fmt.Errorf("%q is not the name of a bucket", p.Bucket)
	case !copyFolder.MatchString(p.Folder) || strings.Contains(p.Folder, ".."):
		return fmt.Errorf("%q cannot be a folder there", p.Folder)
	case !regionName.MatchString(p.Region):
		return fmt.Errorf("%q is not a region", p.Region)
	case p.KeyID == "" || p.Secret == "":
		return errors.New("the access key and its secret are needed")
	case len(p.Recovery) != recoverySize:
		return errors.New("the recovery key is missing")
	}
	return nil
}

// where is all that Ersava hears about it.
func (p *Place) where() string {
	return strings.TrimPrefix(strings.TrimRight(p.Endpoint, "/"), "https://") + "/" + p.Bucket + "/" + p.Folder
}

// regionOf reads the region from an address of AWS; other stores mostly take "auto".
func regionOf(endpoint string) string {
	if found := regexp.MustCompile(`^https://s3[.-]([a-z0-9-]+)\.amazonaws\.com/?$`).FindStringSubmatch(endpoint); found != nil {
		return found[1]
	}
	return "auto"
}

// ───────────────────────── the key that opens copies ─────────────────────────

const (
	recoverySize = 32
	recoveryMark = "ersava-recovery-"
)

var letters = base32.StdEncoding.WithPadding(base32.NoPadding)

func newRecovery() ([]byte, error) {
	key := make([]byte, recoverySize)
	_, err := rand.Read(key)
	return key, err
}

// showRecovery writes the key for paper: groups of letters, and four of them that find a typo.
func showRecovery(key []byte) string {
	sum := sha256.Sum256(key)
	text := letters.EncodeToString(append(slices.Clone(key), sum[:3]...))
	var groups []string
	for group := range slices.Chunk([]byte(text), 7) {
		groups = append(groups, string(group))
	}
	return recoveryMark + strings.Join(groups, "-")
}

func readRecovery(text string) ([]byte, error) {
	text = strings.TrimPrefix(strings.ToLower(strings.Join(strings.Fields(text), "")), recoveryMark)
	raw, err := letters.DecodeString(strings.ToUpper(strings.ReplaceAll(text, "-", "")))
	if err != nil || len(raw) != recoverySize+3 {
		return nil, errors.New("this is not a recovery key; it begins with " + recoveryMark)
	}
	key := raw[:recoverySize]
	if sum := sha256.Sum256(key); !hmac.Equal(sum[:3], raw[recoverySize:]) {
		return nil, errors.New("there is a typo in the recovery key")
	}
	return key, nil
}

// ───────────────────────── encryption ─────────────────────────

// A copy is a mark, a salt, and pieces of AES-256-GCM. The nonce counts the pieces and says which
// is the last, so that a copy that was cut short, or put together from others, does not open.
const (
	copyMark  = "ersava backup 1\n"
	copySalt  = 16
	copyPiece = 1 << 20
	copyExtra = 16 // of each piece
)

func pieces(recovery, salt []byte) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, recovery, salt, "ersava backup 1", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func pieceNonce(n uint64, last bool) []byte {
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce[3:11], n)
	if last {
		nonce[11] = 1
	}
	return nonce
}

func encryptedSize(plain int64) int64 {
	count := max(1, (plain+copyPiece-1)/copyPiece)
	return int64(len(copyMark)) + copySalt + plain + count*copyExtra
}

func encrypt(out io.Writer, in io.Reader, recovery []byte) error {
	salt := make([]byte, copySalt)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	seal, err := pieces(recovery, salt)
	if err != nil {
		return err
	}
	if _, err := out.Write(append([]byte(copyMark), salt...)); err != nil {
		return err
	}
	return eachPiece(in, copyPiece, func(n uint64, piece []byte, last bool) error {
		_, err := out.Write(seal.Seal(nil, pieceNonce(n, last), piece, nil))
		return err
	})
}

func decrypt(out io.Writer, in io.Reader, recovery []byte) error {
	head := make([]byte, len(copyMark)+copySalt)
	if _, err := io.ReadFull(in, head); err != nil || string(head[:len(copyMark)]) != copyMark {
		return errors.New("this is not a copy that ersava-agent made")
	}
	open, err := pieces(recovery, head[len(copyMark):])
	if err != nil {
		return err
	}
	return eachPiece(in, copyPiece+copyExtra, func(n uint64, piece []byte, last bool) error {
		plain, err := open.Open(nil, pieceNonce(n, last), piece, nil)
		if err != nil {
			return errors.New("the copy is damaged, or the recovery key is another one")
		}
		_, err = out.Write(plain)
		return err
	})
}

// eachPiece always has a last piece, which is empty when there is nothing at all.
func eachPiece(in io.Reader, size int, do func(n uint64, piece []byte, last bool) error) error {
	reader := bufio.NewReaderSize(in, 64<<10)
	piece := make([]byte, size)
	for n := uint64(0); ; n++ {
		got, err := io.ReadFull(reader, piece)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return err
		}
		_, more := reader.Peek(1)
		if more != nil && !errors.Is(more, io.EOF) {
			return more
		}
		last := more != nil
		if err := do(n, piece[:got], last); err != nil || last {
			return err
		}
	}
}

// ───────────────────────── a little S3 ─────────────────────────

// mostInOne is what one request may carry. Bigger databases say so and are not copied.
const mostInOne = 5 << 30

// mostInLists is how many files are looked after for one application.
const mostInLists = 2_000_000

type store struct {
	*Place
	http    *http.Client
	now     func() time.Time
	headers http.Header // of what is written next
}

// within is a name below the folder of this place.
func (p *Place) within(name string) string {
	if p.Folder == "" {
		return name
	}
	return p.Folder + "/" + name
}

func newStore(p *Place, now func() time.Time) *store {
	// no limit for the whole request: a backup takes as long as the line needs
	return &store{Place: p, http: web.Client(0), now: now}
}

func (s *store) put(ctx context.Context, name string, size int64, content io.Reader) error {
	if size > mostInOne {
		return fmt.Errorf("the backup has %d GB; copies of more than 5 GB are not made yet", size>>30)
	}
	res, err := s.ask(ctx, http.MethodPut, name, nil, size, content)
	if err != nil {
		return err
	}
	return res.Body.Close()
}

func (s *store) get(ctx context.Context, name string) (io.ReadCloser, error) {
	res, err := s.ask(ctx, http.MethodGet, name, nil, 0, nil)
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

// Copy is one file in the bucket.
type Copy struct {
	Key  string    `xml:"Key"`
	Size int64     `xml:"Size"`
	At   time.Time `xml:"LastModified"`
	Mark string    `xml:"ETag"` // another one as soon as the content is
}

// list returns what stands below a folder, in the order of names: the newest backup of an
// environment is the last.
func (s *store) list(ctx context.Context, folder string) ([]Copy, error) {
	var all []Copy
	for after := ""; ; {
		query := url.Values{"list-type": {"2"}, "prefix": {s.within(folder)}}
		if after != "" {
			query.Set("start-after", after)
		}
		res, err := s.ask(ctx, http.MethodGet, "", query, 0, nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Contents    []Copy `xml:"Contents"`
			IsTruncated bool   `xml:"IsTruncated"`
		}
		err = xml.NewDecoder(io.LimitReader(res.Body, mostAnswer)).Decode(&page)
		res.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("the store answered with something that is no list: %w", err)
		}
		for _, one := range page.Contents {
			after = one.Key
			one.Key = strings.TrimPrefix(one.Key, s.within(""))
			all = append(all, one)
		}
		if !page.IsTruncated || len(page.Contents) == 0 {
			return all, nil
		}
		if len(all) > mostInLists {
			return nil, fmt.Errorf("there are more than %d files", mostInLists)
		}
	}
}

// ask signs a request the way AWS describes it (Signature Version 4) and sends it. The content is
// not part of the signature: it goes over TLS, and it is encrypted so that a change is found.
func (s *store) ask(ctx context.Context, method, name string, query url.Values, size int64, content io.Reader) (*http.Response, error) {
	address, err := url.Parse(strings.TrimRight(s.Endpoint, "/"))
	if err != nil {
		return nil, err
	}
	path := "/" + s.Bucket
	if name != "" {
		path += "/" + s.within(name)
	}
	address.Path, address.RawPath = path, escaped(path)
	address.RawQuery = strings.ReplaceAll(query.Encode(), "+", "%20")
	req, err := http.NewRequestWithContext(ctx, method, address.String(), content)
	if err != nil {
		return nil, err
	}
	if content != nil {
		req.ContentLength = size
	}
	const unsigned = "UNSIGNED-PAYLOAD"
	if method == http.MethodPut {
		maps.Copy(req.Header, s.headers)
	}
	at := s.now().UTC()
	day, moment := at.Format("20060102"), at.Format("20060102T150405Z")
	req.Header.Set("X-Amz-Date", moment)
	req.Header.Set("X-Amz-Content-Sha256", unsigned)
	scope := day + "/" + s.Region + "/s3/aws4_request"
	// every header of AWS is signed, and the name of the host
	values := map[string]string{"host": address.Host}
	for name := range req.Header {
		if lower := strings.ToLower(name); strings.HasPrefix(lower, "x-amz-") {
			values[lower] = strings.Join(strings.Fields(req.Header.Get(name)), " ")
		}
	}
	names := slices.Sorted(maps.Keys(values))
	signed := strings.Join(names, ";")
	lines := []string{method, address.EscapedPath(), address.RawQuery}
	for _, name := range names {
		lines = append(lines, name+":"+values[name])
	}
	canonical := strings.Join(append(lines, "", signed, unsigned), "\n")
	sum := sha256.Sum256([]byte(canonical))
	text := strings.Join([]string{"AWS4-HMAC-SHA256", moment, scope, hex.EncodeToString(sum[:])}, "\n")
	key := []byte("AWS4" + s.Secret)
	for _, part := range []string{day, s.Region, "s3", "aws4_request", text} {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", s.KeyID, scope, signed, hex.EncodeToString(key)))
	res, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 300 {
		return res, nil
	}
	defer res.Body.Close()
	var said struct{ Code, Message string }
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	_ = xml.Unmarshal(raw, &said)
	return nil, fmt.Errorf("the store says no (HTTP %d %s): %s", res.StatusCode, limit(said.Code, 100), limit(said.Message, 300))
}

// escaped writes a path as the signature wants it: everything but letters, digits and -._~/.
func escaped(path string) string {
	var out strings.Builder
	for _, b := range []byte(path) {
		if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.IndexByte("-._~/", b) >= 0 {
			out.WriteByte(b)
			continue
		}
		fmt.Fprintf(&out, "%%%02X", b)
	}
	return out.String()
}
