package operatorauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

const (
	OK          = 204
	Invalid     = 401
	Limited     = 429
	Unavailable = 503
	BadRequest  = 400
)

type attempt struct {
	At           time.Duration
	Name, Source [32]byte
}

type history struct {
	High     time.Duration
	Attempts []attempt
}

func (h history) valid() bool {
	if h.High < 0 || len(h.Attempts) > historyLimit || h.Attempts == nil {
		return false
	}
	var previous time.Duration
	for _, event := range h.Attempts {
		if event.At < previous || event.At > h.High || event.At <= h.High-window || event.Name == [32]byte{} || event.Source == [32]byte{} {
			return false
		}
		previous = event.At
	}
	return true
}

func (h *history) reserve(now time.Duration, name, source [32]byte) bool {
	first := 0
	for first < len(h.Attempts) && h.Attempts[first].At <= now-window {
		first++
	}
	h.Attempts = h.Attempts[first:]
	var total, from, forName, pair int
	for _, a := range h.Attempts {
		if a.Name == name {
			forName++
			if a.Source == source {
				pair++
			}
		}
		if a.At > now-time.Minute {
			total++
			if a.Source == source {
				from++
			}
		}
	}
	if total >= 60 || from >= 12 || forName >= 40 || pair >= 6 || len(h.Attempts) >= historyLimit {
		return false
	}
	h.High = now
	h.Attempts = append(h.Attempts, attempt{now, name, source})
	return true
}

type session struct {
	Operator string
	Name     string
	Revision uint64
	Expires  time.Duration
}

type auditRecord struct {
	Sequence   uint64
	Operation  string
	At         string
	UID        uint32
	Deployment string
	Target     string
	Generation uint64
	Outcome    string
}

type Authority struct {
	db          *bolt.DB
	anchorPath  string
	anchorLock  *os.File
	gate        sync.RWMutex
	blocked     bool
	start       time.Time
	highAtStart time.Duration
	hold        time.Duration
	elapsed     func(time.Time) time.Duration
	slots       chan struct{}
	dummy       verifier
	rateKey     [32]byte
	anchorHook  func(string) error
}

func Open(dbPath, anchorPath string) (*Authority, error) {
	lock, err := lockAnchor(anchorPath)
	if err != nil {
		return nil, err
	}
	a, err := open(dbPath, anchorPath)
	if err != nil {
		lock.Close()
		return nil, err
	}
	a.anchorLock = lock
	return a, nil
}

func open(dbPath, anchorPath string) (*Authority, error) {
	if !privateFile(dbPath) || !privateFile(anchorPath) {
		return nil, ErrState
	}
	db, err := bolt.Open(dbPath, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, ErrState
	}
	a := &Authority{db: db, anchorPath: anchorPath, hold: window, elapsed: time.Since, slots: make(chan struct{}, 2)}
	a.dummy = newVerifier(randomID(16))
	if err = a.startup(); err != nil {
		db.Close()
		return nil, ErrState
	}
	a.start = time.Now()
	return a, nil
}

func (a *Authority) startup() error {
	trusted, err := loadAnchor(a.anchorPath)
	if err != nil {
		return err
	}
	return a.db.Update(func(tx *bolt.Tx) error {
		if data(tx) == nil || sessions(tx) == nil || audit(tx) == nil || tx.Size() > databaseLimit {
			return ErrState
		}
		var inconsistent bool
		for range tx.Check() {
			inconsistent = true
		}
		if inconsistent || audit(tx).Sequence() > 10000 {
			return ErrState
		}
		var c credentials
		var h history
		key := data(tx).Get(saltKey)
		if len(key) != len(a.rateKey) || decode(data(tx).Get(credentialsKey), &c) != nil || !c.valid() || decode(data(tx).Get(historyKey), &h) != nil || !h.valid() || trusted != anchorFor(c, trusted.Pending) {
			return ErrState
		}
		copy(a.rateKey[:], key)
		a.highAtStart = h.High
		var sequence uint64
		if err := audit(tx).ForEach(func(key, value []byte) error {
			sequence++
			var record auditRecord
			if len(key) != 8 || binary.BigEndian.Uint64(key) != sequence || decode(value, &record) != nil || record.Sequence != sequence || record.Deployment != c.Deployment || record.Generation > c.Generation || record.UID != 0 || record.Outcome != "committed" {
				return ErrState
			}
			return nil
		}); err != nil || sequence != audit(tx).Sequence() {
			return ErrState
		}
		if err := sessions(tx).ForEach(func(key, value []byte) error {
			var s session
			if len(key) != sha256.Size || decode(value, &s) != nil || !hexID(s.Operator, 16) || !names.MatchString(s.Name) || s.Revision == 0 || s.Expires <= 0 {
				return ErrState
			}
			return nil
		}); err != nil {
			return err
		}
		if trusted.Pending {
			if err := saveAnchor(a.anchorPath, anchorFor(c, false), nil); err != nil {
				return err
			}
		}
		// An authority restart never reactivates any stored session.
		if err := tx.DeleteBucket([]byte("sessions")); err != nil {
			return err
		}
		_, err := tx.CreateBucket([]byte("sessions"))
		return err
	})
}

func (a *Authority) Close() error { return errors.Join(a.db.Close(), a.anchorLock.Close()) }

func (a *Authority) now() (time.Duration, bool) {
	elapsed := a.elapsed(a.start)
	if elapsed < 0 || a.highAtStart > time.Duration(1<<63-1)-elapsed-lifetime {
		return 0, false
	}
	return a.highAtStart + elapsed, true
}

func sourcePrefix(source string) (string, bool) {
	ip, err := netip.ParseAddr(source)
	if err != nil || ip.Zone() != "" {
		return "", false
	}
	ip = ip.Unmap()
	if ip.Is4() {
		return ip.String(), true
	}
	return netip.PrefixFrom(ip, 64).Masked().String(), true
}

func (a *Authority) identity(label, value string) [32]byte {
	mac := hmac.New(sha256.New, a.rateKey[:])
	mac.Write([]byte(label))
	mac.Write([]byte(value))
	return [32]byte(mac.Sum(nil))
}

func (a *Authority) Login(name, password, source, old string) (int, string) {
	name = strings.ToLower(name)
	source, valid := sourcePrefix(source)
	if !valid || !names.MatchString(name) || len(password) > 512 {
		return BadRequest, ""
	}
	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	default:
		return Limited, ""
	}
	a.gate.RLock()
	if a.blocked {
		a.gate.RUnlock()
		return Unavailable, ""
	}
	status := Limited
	v := a.dummy
	var current account
	err := a.db.Update(func(tx *bolt.Tx) error {
		now, ok := a.now()
		if !ok || tx.Size() > databaseLimit {
			return ErrState
		}
		if a.elapsed(a.start) < a.hold {
			return nil
		}
		var h history
		var c credentials
		if decode(data(tx).Get(historyKey), &h) != nil || !h.valid() || now < h.High ||
			decode(data(tx).Get(credentialsKey), &c) != nil || !c.valid() {
			return ErrState
		}
		if !h.reserve(now, a.identity("name:", name), a.identity("source:", source)) {
			return nil
		}
		if i, ok := c.find(name); ok && !c.Accounts[i].Disabled {
			current = c.Accounts[i]
			v = current.Password
		}
		status = OK
		return put(data(tx), historyKey, h)
	})
	a.gate.RUnlock()
	if err != nil {
		return Unavailable, ""
	}
	if status != OK {
		return status, ""
	}
	matched := v.matches(password)
	if !matched || current.ID == "" || !passwordOK(password) {
		return Invalid, ""
	}
	token := randomID(32)
	key := sha256.Sum256([]byte(token))
	a.gate.RLock()
	defer a.gate.RUnlock()
	if a.blocked {
		return Unavailable, ""
	}
	status = Invalid
	err = a.db.Update(func(tx *bolt.Tx) error {
		now, ok := a.now()
		if !ok || tx.Size() > databaseLimit {
			return ErrState
		}
		var c credentials
		if decode(data(tx).Get(credentialsKey), &c) != nil || !c.valid() {
			return ErrState
		}
		i, exists := c.find(name)
		if !exists || c.Accounts[i] != current {
			return nil
		}
		b := sessions(tx)
		cursor := b.Cursor()
		for k, val := cursor.First(); k != nil; k, val = cursor.Next() {
			var s session
			if decode(val, &s) != nil {
				return ErrState
			}
			if s.Expires <= now {
				if err := cursor.Delete(); err != nil {
					return err
				}
			}
		}
		if hexID(old, 32) {
			oldKey := sha256.Sum256([]byte(old))
			if err := b.Delete(oldKey[:]); err != nil {
				return err
			}
		}
		if b.Stats().KeyN >= 2048 {
			return ErrState
		}
		status = OK
		return put(b, key[:], session{current.ID, name, current.Revision, now + lifetime})
	})
	if err != nil {
		return Unavailable, ""
	}
	if status != OK {
		return status, ""
	}
	return OK, token
}

func (a *Authority) Check(token string) int {
	if !hexID(token, 32) {
		return Invalid
	}
	key := sha256.Sum256([]byte(token))
	a.gate.RLock()
	defer a.gate.RUnlock()
	if a.blocked {
		return Unavailable
	}
	status := Invalid
	err := a.db.View(func(tx *bolt.Tx) error {
		raw := sessions(tx).Get(key[:])
		if raw == nil {
			return nil
		}
		var s session
		var c credentials
		now, ok := a.now()
		if !ok || decode(raw, &s) != nil || decode(data(tx).Get(credentialsKey), &c) != nil || !c.valid() {
			return ErrState
		}
		if i, found := c.find(s.Name); found && now < s.Expires {
			op := c.Accounts[i]
			if !op.Disabled && op.ID == s.Operator && op.Revision == s.Revision {
				status = OK
			}
		}
		return nil
	})
	if err != nil {
		return Unavailable
	}
	return status
}

func (a *Authority) Logout(token string) int {
	if !hexID(token, 32) {
		return OK
	}
	key := sha256.Sum256([]byte(token))
	a.gate.RLock()
	defer a.gate.RUnlock()
	if a.blocked {
		return Unavailable
	}
	if a.db.Update(func(tx *bolt.Tx) error { return sessions(tx).Delete(key[:]) }) != nil {
		return Unavailable
	}
	return OK
}

// Change is reachable only through the isolated administrative socket.
func (a *Authority) Change(uid uint32, operation, name, password string) int {
	if uid != 0 {
		return Invalid
	}
	name = strings.ToLower(name)
	if !names.MatchString(name) {
		return BadRequest
	}
	var next verifier
	switch operation {
	case "create", "rotate":
		if !passwordOK(password) {
			return BadRequest
		}
		select {
		case a.slots <- struct{}{}:
			next = newVerifier(password)
			<-a.slots
		default:
			return Limited
		}
	case "disable", "revoke":
		if password != "" {
			return BadRequest
		}
	default:
		return BadRequest
	}
	a.gate.Lock()
	defer a.gate.Unlock()
	if a.blocked {
		return Unavailable
	}
	var c credentials
	if a.db.View(func(tx *bolt.Tx) error { return decode(data(tx).Get(credentialsKey), &c) }) != nil || !c.valid() {
		return Unavailable
	}
	trusted, err := loadAnchor(a.anchorPath)
	if err != nil || trusted != anchorFor(c, false) {
		a.blocked = true
		return Unavailable
	}
	i, found := c.find(name)
	if operation == "create" {
		if found || len(c.Accounts) >= 256 {
			return BadRequest
		}
		c.Accounts = slices.Insert(c.Accounts, i, account{randomID(16), name, 1, false, next})
	} else {
		if !found || c.Accounts[i].Revision == ^uint64(0) {
			return BadRequest
		}
		c.Accounts[i].Revision++
		if operation == "rotate" {
			c.Accounts[i].Password = next
		}
		if operation == "disable" {
			c.Accounts[i].Disabled = true
		}
	}
	if c.Generation == ^uint64(0) {
		return Unavailable
	}
	c.Generation++
	a.blocked = true
	if err = saveAnchor(a.anchorPath, anchorFor(c, true), a.anchorHook); err != nil {
		return Unavailable
	}
	err = a.db.Update(func(tx *bolt.Tx) error {
		b := audit(tx)
		if tx.Size() > databaseLimit || b.Sequence() >= 10000 {
			return ErrState
		}
		n, err := b.NextSequence()
		if err != nil {
			return err
		}
		var key [8]byte
		binary.BigEndian.PutUint64(key[:], n)
		if err = put(b, key[:], auditRecord{n, operation, time.Now().UTC().Format(time.RFC3339Nano), uid, c.Deployment, c.Accounts[i].ID, c.Generation, "committed"}); err != nil {
			return err
		}
		return put(data(tx), credentialsKey, c)
	})
	if err != nil {
		return Unavailable
	}
	if err = saveAnchor(a.anchorPath, anchorFor(c, false), a.anchorHook); err != nil {
		return Unavailable
	}
	a.blocked = false
	return OK
}
