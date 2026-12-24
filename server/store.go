package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"
)

// The server is a dumb mailbox. Each family (or wider-family "circle") has its
// own folder of opaque files, normally ops-<device>-<time>.bin, already
// encrypted on the phone with the family key. The server never sees that key,
// so it cannot read anything it stores. Files are numbered in arrival order
// (seq) so a phone only has to ask for "everything after the last one I saw".

// FileMeta describes one stored file.
type FileMeta struct {
	Seq  int64  `json:"seq"`
	ID   string `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	At   int64  `json:"at"` // unix milliseconds when the server received it
}

// Family is one shared space, reached with its own token.
type Family struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	TokenHash string `json:"tokenHash"` // hex SHA-256 of the token; the token itself is never stored
	Created   int64  `json:"created"`
}

var (
	ErrTooLarge   = errors.New("file too large")
	ErrQuota      = errors.New("family storage quota reached")
	ErrBadName    = errors.New("bad file name")
	ErrNotFound   = errors.New("not found")
	ErrNameExists = errors.New("a family with that name already exists")
	validName     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,200}$`)
	validFamily   = regexp.MustCompile(`^[A-Za-z0-9 ._-]{1,64}$`)
)

// Store keeps every family's files under one data directory:
//
//	<data>/families.json            names and token hashes
//	<data>/f/<familyID>/index.jsonl one line per file, append-only
//	<data>/f/<familyID>/blobs/<id>  the encrypted bytes
type Store struct {
	dir string

	mu         sync.Mutex
	families   map[string]*Family // by token hash
	familiesAt time.Time          // mtime of families.json when last read
	familiesSz int64
	boxes      map[string]*box // by family ID
}

type box struct {
	mu    sync.Mutex
	dir   string
	files []FileMeta
	bytes int64
	subs  map[chan FileMeta]struct{}
}

func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "f"), 0o700); err != nil {
		return nil, err
	}
	matchOwner(dir, filepath.Join(dir, "f"))
	s := &Store{dir: dir, boxes: map[string]*box{}}
	if err := s.reloadFamilies(true); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) familiesPath() string { return filepath.Join(s.dir, "families.json") }

// reloadFamilies re-reads families.json if it changed, so the admin commands
// (add-family etc.) take effect without restarting the server.
func (s *Store) reloadFamilies(force bool) error {
	st, err := os.Stat(s.familiesPath())
	if errors.Is(err, os.ErrNotExist) {
		s.families = map[string]*Family{}
		return nil
	}
	if err != nil {
		return err
	}
	if !force && st.ModTime().Equal(s.familiesAt) && st.Size() == s.familiesSz {
		return nil
	}
	list, err := s.readFamilies()
	if err != nil {
		return err
	}
	m := map[string]*Family{}
	for i := range list {
		m[list[i].TokenHash] = &list[i]
	}
	s.families, s.familiesAt, s.familiesSz = m, st.ModTime(), st.Size()
	return nil
}

func (s *Store) readFamilies() ([]Family, error) {
	b, err := os.ReadFile(s.familiesPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []Family
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("reading %s: %w", s.familiesPath(), err)
	}
	return list, nil
}

func (s *Store) writeFamilies(list []Family) error {
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	b, _ := json.MarshalIndent(list, "", "  ")
	if err := writeFileAtomic(s.familiesPath(), b, 0o600); err != nil {
		return err
	}
	matchOwner(s.dir, s.familiesPath())
	return nil
}

// Authenticate returns the family a token belongs to, or nil.
func (s *Store) Authenticate(token string) *Family {
	if token == "" {
		return nil
	}
	h := hashToken(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.reloadFamilies(false)
	return s.families[h]
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func newToken() string { return "fam_" + randomHex(32) }

// AddFamily creates a family and returns its token. Only call from the admin commands.
func (s *Store) AddFamily(name string) (Family, string, error) {
	if !validFamily.MatchString(name) {
		return Family{}, "", errors.New("family name: use 1-64 letters, numbers, spaces, dots, dashes or underscores")
	}
	list, err := s.readFamilies()
	if err != nil {
		return Family{}, "", err
	}
	for _, f := range list {
		if f.Name == name {
			return Family{}, "", ErrNameExists
		}
	}
	token := newToken()
	f := Family{ID: randomHex(8), Name: name, TokenHash: hashToken(token), Created: time.Now().Unix()}
	if err := os.MkdirAll(filepath.Join(s.dir, "f", f.ID, "blobs"), 0o700); err != nil {
		return Family{}, "", err
	}
	matchOwner(s.dir, filepath.Join(s.dir, "f", f.ID), filepath.Join(s.dir, "f", f.ID, "blobs"))
	if err := s.writeFamilies(append(list, f)); err != nil {
		return Family{}, "", err
	}
	return f, token, nil
}

// ResetToken replaces a family's token; phones using the old one stop syncing.
func (s *Store) ResetToken(name string) (string, error) {
	list, err := s.readFamilies()
	if err != nil {
		return "", err
	}
	for i := range list {
		if list[i].Name == name {
			token := newToken()
			list[i].TokenHash = hashToken(token)
			return token, s.writeFamilies(list)
		}
	}
	return "", ErrNotFound
}

// RemoveFamily deletes a family and all of its files.
func (s *Store) RemoveFamily(name string) error {
	list, err := s.readFamilies()
	if err != nil {
		return err
	}
	for i, f := range list {
		if f.Name == name {
			if err := s.writeFamilies(append(list[:i:i], list[i+1:]...)); err != nil {
				return err
			}
			return os.RemoveAll(filepath.Join(s.dir, "f", f.ID))
		}
	}
	return ErrNotFound
}

func (s *Store) Families() ([]Family, error) { return s.readFamilies() }

// box loads (once) and returns the mailbox for a family.
func (s *Store) box(familyID string) (*box, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.boxes[familyID]; ok {
		return b, nil
	}
	b := &box{dir: filepath.Join(s.dir, "f", familyID), subs: map[chan FileMeta]struct{}{}}
	if err := os.MkdirAll(filepath.Join(b.dir, "blobs"), 0o700); err != nil {
		return nil, err
	}
	if err := b.load(); err != nil {
		return nil, err
	}
	s.boxes[familyID] = b
	return b, nil
}

func (b *box) load() error {
	f, err := os.Open(filepath.Join(b.dir, "index.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var m FileMeta
		// A torn last line (power cut mid-write) is skipped; its blob is orphaned but harmless.
		if json.Unmarshal(sc.Bytes(), &m) != nil || m.ID == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(b.dir, "blobs", m.ID)); err != nil {
			continue
		}
		b.files = append(b.files, m)
		b.bytes += m.Size
	}
	return sc.Err()
}

func (b *box) lastSeq() int64 {
	if len(b.files) == 0 {
		return 0
	}
	return b.files[len(b.files)-1].Seq
}

// Put stores a new file read from r (at most maxSize bytes) and tells listeners about it.
func (s *Store) Put(familyID, name string, r io.Reader, maxSize, quota int64) (FileMeta, error) {
	if !validName.MatchString(name) || name[0] == '.' {
		return FileMeta{}, ErrBadName
	}
	b, err := s.box(familyID)
	if err != nil {
		return FileMeta{}, err
	}
	// Write the bytes to a temp file first, outside the lock, so a slow upload doesn't block others.
	tmp, err := os.CreateTemp(filepath.Join(b.dir, "blobs"), ".upload-*")
	if err != nil {
		return FileMeta{}, err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(r, maxSize+1))
	if err == nil && n > maxSize {
		err = ErrTooLarge
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return FileMeta{}, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if quota > 0 && b.bytes+n > quota {
		return FileMeta{}, ErrQuota
	}
	m := FileMeta{Seq: b.lastSeq() + 1, ID: randomHex(12), Name: name, Size: n, At: time.Now().UnixMilli()}
	if err := os.Rename(tmp.Name(), filepath.Join(b.dir, "blobs", m.ID)); err != nil {
		return FileMeta{}, err
	}
	line, _ := json.Marshal(m)
	idx, err := os.OpenFile(filepath.Join(b.dir, "index.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return FileMeta{}, err
	}
	_, err = idx.Write(append(line, '\n'))
	if err == nil {
		err = idx.Sync()
	}
	if cerr := idx.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return FileMeta{}, err
	}
	b.files = append(b.files, m)
	b.bytes += n
	for ch := range b.subs {
		select {
		case ch <- m:
		default: // listener is stuck; it will catch up from its seq when it reconnects
		}
	}
	return m, nil
}

// List returns files with seq greater than after, oldest first, at most limit of them.
func (s *Store) List(familyID string, after int64, limit int) ([]FileMeta, int64, error) {
	b, err := s.box(familyID)
	if err != nil {
		return nil, 0, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	i := sort.Search(len(b.files), func(i int) bool { return b.files[i].Seq > after })
	out := b.files[i:]
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return append([]FileMeta(nil), out...), b.lastSeq(), nil
}

// Open returns a stored file for reading.
func (s *Store) Open(familyID, id string) (*os.File, FileMeta, error) {
	b, err := s.box(familyID)
	if err != nil {
		return nil, FileMeta{}, err
	}
	b.mu.Lock()
	var meta FileMeta
	found := false
	for i := len(b.files) - 1; i >= 0; i-- {
		if b.files[i].ID == id {
			meta, found = b.files[i], true
			break
		}
	}
	b.mu.Unlock()
	if !found {
		return nil, FileMeta{}, ErrNotFound
	}
	f, err := os.Open(filepath.Join(b.dir, "blobs", id))
	if err != nil {
		return nil, FileMeta{}, ErrNotFound
	}
	return f, meta, nil
}

// Subscribe returns a channel that receives each new file, plus a cancel func.
func (s *Store) Subscribe(familyID string) (<-chan FileMeta, func(), error) {
	b, err := s.box(familyID)
	if err != nil {
		return nil, nil, err
	}
	ch := make(chan FileMeta, 64)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		delete(b.subs, ch)
		b.mu.Unlock()
	}, nil
}

// Usage returns the number of files and bytes stored for a family.
func (s *Store) Usage(familyID string) (int, int64) {
	b, err := s.box(familyID)
	if err != nil {
		return 0, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.files), b.bytes
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), perm); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
