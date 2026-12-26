package operatorauth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	bolt "go.etcd.io/bbolt"
	"golang.org/x/crypto/argon2"
)

const (
	window        = 5 * time.Minute
	lifetime      = 8 * time.Hour
	historyLimit  = 300
	databaseLimit = 64 << 20
)

var (
	ErrState       = errors.New("operator authentication state unavailable or inconsistent")
	names          = regexp.MustCompile("^[a-z][a-z0-9._-]{0,63}$")
	saltKey        = []byte("source-key")
	credentialsKey = []byte("credentials")
	historyKey     = []byte("history")
)

type verifier struct {
	Profile uint8
	Salt    [16]byte
	Digest  [32]byte
}

func derive(password string, salt [16]byte) [32]byte {
	return [32]byte(argon2.IDKey([]byte(password), salt[:], 3, 64*1024, 1, 32))
}

func passwordOK(password string) bool {
	return len(password) <= 512 && utf8.ValidString(password) && utf8.RuneCountInString(password) >= 16
}

func newVerifier(password string) verifier {
	var v verifier
	v.Profile = 1
	rand.Read(v.Salt[:])
	v.Digest = derive(password, v.Salt)
	return v
}

func (v verifier) valid() bool {
	return v.Profile == 1 && v.Salt != [16]byte{} && v.Digest != [32]byte{}
}

func (v verifier) matches(password string) bool {
	if !v.valid() {
		return false
	}
	got := derive(password, v.Salt)
	return subtle.ConstantTimeCompare(got[:], v.Digest[:]) == 1
}

type account struct {
	ID       string
	Name     string
	Revision uint64
	Disabled bool
	Password verifier
}

type credentials struct {
	Deployment string
	Generation uint64
	Accounts   []account
}

func (c credentials) valid() bool {
	if !hexID(c.Deployment, 16) || c.Generation == 0 || len(c.Accounts) > 256 {
		return false
	}
	ids := make(map[string]bool, len(c.Accounts))
	var previous string
	for _, a := range c.Accounts {
		if !hexID(a.ID, 16) || ids[a.ID] || !names.MatchString(a.Name) || a.Name <= previous || a.Revision == 0 || !a.Password.valid() {
			return false
		}
		ids[a.ID] = true
		previous = a.Name
	}
	return true
}

func (c credentials) find(name string) (int, bool) {
	return slices.BinarySearchFunc(c.Accounts, name, func(a account, b string) int { return strings.Compare(a.Name, b) })
}

type anchor struct {
	Deployment string
	Generation uint64
	Roster     [32]byte
	Pending    bool
}

func anchorFor(c credentials, pending bool) anchor {
	raw, _ := json.Marshal(c)
	return anchor{c.Deployment, c.Generation, sha256.Sum256(raw), pending}
}

func hexID(value string, size int) bool {
	if len(value) != size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil && strings.ToLower(value) == value
}

func decode(raw []byte, out any) error {
	// Canonical validation rejects truncated, extra, duplicate and unknown fields.
	if json.Unmarshal(raw, out) != nil {
		return ErrState
	}
	canonical, err := json.Marshal(out)
	if err != nil || string(canonical) != string(raw) {
		return ErrState
	}
	return nil
}

func randomID(n int) string {
	buf := make([]byte, n)
	rand.Read(buf)
	return hex.EncodeToString(buf)
}

func newFileOK(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist)
}

func privateFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm() == 0600
}

func loadAnchor(path string) (anchor, error) {
	var a anchor
	if !privateFile(path) {
		return a, ErrState
	}
	f, err := os.Open(path)
	if err != nil {
		return a, ErrState
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 2049))
	if err != nil || len(raw) > 2048 {
		return a, ErrState
	}
	var envelope struct {
		Anchor anchor
		Digest [32]byte
	}
	if decode(raw, &envelope) != nil {
		return a, ErrState
	}
	payload, _ := json.Marshal(envelope.Anchor)
	a = envelope.Anchor
	if envelope.Digest != sha256.Sum256(payload) || a.Generation == 0 || !hexID(a.Deployment, 16) || a.Roster == [32]byte{} {
		return a, ErrState
	}
	return a, nil
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func saveAnchor(path string, a anchor, hook func(string) error) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".auth-anchor-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	payload, _ := json.Marshal(a)
	envelope := struct {
		Anchor anchor
		Digest [32]byte
	}{a, sha256.Sum256(payload)}
	raw, _ := json.Marshal(envelope)
	if _, err = file.Write(raw); err != nil {
		return err
	}
	if hook != nil {
		if err = hook("written"); err != nil {
			return err
		}
	}
	if err = file.Sync(); err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if hook != nil {
		if err = hook("synced"); err != nil {
			return err
		}
	}
	if err = os.Rename(file.Name(), path); err != nil {
		return err
	}
	if hook != nil {
		if err = hook("renamed"); err != nil {
			return err
		}
	}
	if err := syncDirectory(dir); err != nil {
		return err
	}
	if hook != nil {
		return hook("directory-synced")
	}
	return nil
}

func data(tx *bolt.Tx) *bolt.Bucket     { return tx.Bucket([]byte("state")) }
func sessions(tx *bolt.Tx) *bolt.Bucket { return tx.Bucket([]byte("sessions")) }
func audit(tx *bolt.Tx) *bolt.Bucket    { return tx.Bucket([]byte("audit")) }

func put(bucket *bolt.Bucket, key []byte, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return bucket.Put(key, raw)
}

func Init(dbPath, anchorPath string) error {
	lock, err := lockAnchor(anchorPath)
	if err != nil {
		return err
	}
	defer lock.Close()
	if !newFileOK(dbPath) || !newFileOK(anchorPath) || filepath.Dir(dbPath) == filepath.Dir(anchorPath) {
		return ErrState
	}
	c := credentials{Deployment: randomID(16), Generation: 1, Accounts: []account{}}
	db, err := bolt.Open(dbPath, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return ErrState
	}
	defer db.Close()
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range []string{"state", "sessions", "audit"} {
			if _, err := tx.CreateBucket([]byte(b)); err != nil {
				return err
			}
		}
		key := make([]byte, 32)
		rand.Read(key)
		if err := data(tx).Put(saltKey, key); err != nil {
			return err
		}
		if err := put(data(tx), credentialsKey, c); err != nil {
			return err
		}
		return put(data(tx), historyKey, history{Attempts: []attempt{}})
	})
	if err != nil {
		return ErrState
	}
	if err = syncDirectory(filepath.Dir(dbPath)); err != nil {
		return ErrState
	}
	if err = saveAnchor(anchorPath, anchorFor(c, false), nil); err != nil {
		return ErrState
	}
	return nil
}
