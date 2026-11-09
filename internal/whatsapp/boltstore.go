package whatsapp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	mathRand "math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/util/keys"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// waStore persists WhatsApp device state in a single bbolt file. It
// implements the same surface sqlstore provides, without a SQL engine:
// everything is a small blob in one of the buckets below.
type waStore struct {
	db *bolt.DB
}

var (
	_ store.AllStores       = (*waStore)(nil)
	_ store.DeviceContainer = (*waStore)(nil)
)

var (
	bktDevice       = []byte("device")
	bktIdentities   = []byte("identities")
	bktSessions     = []byte("sessions")
	bktPreKeys      = []byte("prekeys")
	bktSenderKeys   = []byte("senderkeys")
	bktAppStateKeys = []byte("appstatekeys")
	bktAppStateVer  = []byte("appstatever")
	bktAppStateMAC  = []byte("appstatemac")
	bktContacts     = []byte("contacts")
	bktChatSettings = []byte("chatsettings")
	bktMsgSecrets   = []byte("msgsecrets")
	bktPrivacyToks  = []byte("privacytokens")
	bktNCTSalt      = []byte("nctsalt")
	bktBufferedEv   = []byte("bufferedevents")
	bktOutgoingEv   = []byte("outgoingevents")
	bktLIDMap       = []byte("lidmap")
	bktMeta         = []byte("meta")
)

var boltBuckets = [][]byte{
	bktDevice, bktIdentities, bktSessions, bktPreKeys, bktSenderKeys,
	bktAppStateKeys, bktAppStateVer, bktAppStateMAC, bktContacts,
	bktChatSettings, bktMsgSecrets, bktPrivacyToks, bktNCTSalt,
	bktBufferedEv, bktOutgoingEv, bktLIDMap, bktMeta,
}

// openBoltStore opens the session store file and creates the buckets.
// A file that is not a bbolt database (the old sqlite whatsapp.db) is
// left untouched and the store opens beside it under a .bolt suffix.
func openBoltStore(_ context.Context, dbPath string) (*waStore, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("whatsapp: create session dir: %w", err)
	}
	path := dbPath
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil && errors.Is(err, bolt.ErrInvalid) {
		path += ".bolt"
		db, err = bolt.Open(path, 0o600, &bolt.Options{Timeout: 5 * time.Second})
	}
	if err != nil {
		return nil, fmt.Errorf("whatsapp: open session store: %w", err)
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range boltBuckets {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("whatsapp: init session store: %w", err)
	}
	return &waStore{db: db}, nil
}

// Close releases the store file. The transport calls it on shutdown,
// replacing the sql container Close it used to hold.
func (w *waStore) Close() error {
	if w == nil || w.db == nil {
		return nil
	}
	return w.db.Close()
}

func (w *waStore) get(b, key []byte) ([]byte, error) {
	var out []byte
	err := w.db.View(func(tx *bolt.Tx) error {
		if v := tx.Bucket(b).Get(key); v != nil {
			out = append([]byte(nil), v...)
		}
		return nil
	})
	return out, err
}

func (w *waStore) put(b, key, val []byte) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(b).Put(key, val)
	})
}

func (w *waStore) del(b, key []byte) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(b).Delete(key)
	})
}

// addrUser extracts the bare user part of a stored signal address, which
// is either "<user>.<device>" or "<user>@<server>.<device>".
func addrUser(k []byte) string {
	s := string(k)
	if i := strings.IndexByte(s, '@'); i >= 0 {
		return s[:i]
	}
	if i := strings.LastIndexByte(s, '.'); i >= 0 {
		return s[:i]
	}
	return s
}

// deleteByPhone removes every entry in a bucket whose address belongs to
// the given bare phone number, mirroring DeleteAllIdentities and
// DeleteAllSessions.
func (w *waStore) deleteByPhone(b, phone []byte) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		c := tx.Bucket(b).Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			if addrUser(k) == string(phone) {
				_ = c.Delete()
			}
		}
		return nil
	})
}

// migratePNToLIDBucket rewrites every key in a bucket that starts with
// the pn signal address over to the lid address, in one transaction.
func (w *waStore) migratePNToLIDBucket(b []byte, pn, lid string) (int, error) {
	moved := 0
	err := w.db.Update(func(tx *bolt.Tx) error {
		var rewrites [][2][]byte
		c := tx.Bucket(b).Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			rest, ok := strings.CutPrefix(string(k), pn)
			if !ok || (rest != "" && rest[0] != '.' && rest[0] != '@') {
				continue
			}
			rewrites = append(rewrites, [2][]byte{k, append([]byte(lid), rest...)})
		}
		for _, rw := range rewrites {
			v := tx.Bucket(b).Get(rw[0])
			if v == nil {
				continue
			}
			if err := tx.Bucket(b).Put(rw[1], append([]byte(nil), v...)); err != nil {
				return err
			}
			if err := tx.Bucket(b).Delete(rw[0]); err != nil {
				return err
			}
			moved++
		}
		return nil
	})
	return moved, err
}

func (w *waStore) migrateSenderKeys(pn, lid string) (int, error) {
	moved := 0
	err := w.db.Update(func(tx *bolt.Tx) error {
		var rewrites [][2][]byte
		bkt := tx.Bucket(bktSenderKeys)
		c := bkt.Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			group, sender, ok := bytes.Cut(k, []byte{0})
			if !ok {
				continue
			}
			rest, ok := strings.CutPrefix(string(sender), pn)
			if !ok || (rest != "" && rest[0] != '.' && rest[0] != '@') {
				continue
			}
			newKey := append(append(append([]byte(nil), group...), 0), append([]byte(lid), rest...)...)
			rewrites = append(rewrites, [2][]byte{k, newKey})
		}
		for _, rw := range rewrites {
			v := bkt.Get(rw[0])
			if v == nil {
				continue
			}
			if err := bkt.Put(rw[1], append([]byte(nil), v...)); err != nil {
				return err
			}
			if err := bkt.Delete(rw[0]); err != nil {
				return err
			}
			moved++
		}
		return nil
	})
	return moved, err
}

// --- identities ---

func (w *waStore) PutIdentity(_ context.Context, address string, key [32]byte) error {
	return w.put(bktIdentities, []byte(address), key[:])
}

func (w *waStore) DeleteAllIdentities(_ context.Context, phone string) error {
	return w.deleteByPhone(bktIdentities, []byte(phone))
}

func (w *waStore) DeleteIdentity(_ context.Context, address string) error {
	return w.del(bktIdentities, []byte(address))
}

func (w *waStore) IsTrustedIdentity(_ context.Context, address string, key [32]byte) (bool, error) {
	existing, err := w.get(bktIdentities, []byte(address))
	if err != nil {
		return false, err
	}
	if existing == nil {
		return true, nil
	}
	return bytes.Equal(existing, key[:]), nil
}

// --- sessions ---

func (w *waStore) GetSession(_ context.Context, address string) ([]byte, error) {
	return w.get(bktSessions, []byte(address))
}

func (w *waStore) HasSession(_ context.Context, address string) (bool, error) {
	v, err := w.get(bktSessions, []byte(address))
	return v != nil, err
}

func (w *waStore) GetManySessions(_ context.Context, addresses []string) (map[string][]byte, error) {
	out := make(map[string][]byte, len(addresses))
	err := w.db.View(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktSessions)
		for _, a := range addresses {
			if v := bkt.Get([]byte(a)); v != nil {
				out[a] = append([]byte(nil), v...)
			}
		}
		return nil
	})
	return out, err
}

func (w *waStore) PutSession(_ context.Context, address string, session []byte) error {
	return w.put(bktSessions, []byte(address), session)
}

func (w *waStore) PutManySessions(_ context.Context, sessions map[string][]byte) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktSessions)
		for a, s := range sessions {
			if err := bkt.Put([]byte(a), s); err != nil {
				return err
			}
		}
		return nil
	})
}

func (w *waStore) DeleteAllSessions(_ context.Context, phone string) error {
	return w.deleteByPhone(bktSessions, []byte(phone))
}

func (w *waStore) DeleteSession(_ context.Context, address string) error {
	return w.del(bktSessions, []byte(address))
}

func (w *waStore) MigratePNToLID(_ context.Context, pn, lid types.JID) error {
	pnSignal := pn.SignalAddressUser()
	lidSignal := lid.SignalAddressUser()
	if pnSignal == lidSignal {
		return nil
	}
	if _, err := w.migratePNToLIDBucket(bktSessions, pnSignal, lidSignal); err != nil {
		return fmt.Errorf("whatsapp: migrate sessions: %w", err)
	}
	if _, err := w.migratePNToLIDBucket(bktIdentities, pnSignal, lidSignal); err != nil {
		return fmt.Errorf("whatsapp: migrate identities: %w", err)
	}
	if _, err := w.migrateSenderKeys(pnSignal, lidSignal); err != nil {
		return fmt.Errorf("whatsapp: migrate sender keys: %w", err)
	}
	return nil
}

// --- prekeys ---

type storedPreKey struct {
	Priv     []byte `json:"priv"`
	Pub      []byte `json:"pub"`
	Uploaded bool   `json:"up"`
}

func encodePreKey(pk *keys.PreKey, uploaded bool) []byte {
	b, _ := json.Marshal(storedPreKey{Priv: pk.Priv[:], Pub: pk.Pub[:], Uploaded: uploaded})
	return b
}

func decodePreKey(raw []byte) (*keys.PreKey, bool, error) {
	var sp storedPreKey
	if err := json.Unmarshal(raw, &sp); err != nil {
		return nil, false, err
	}
	if len(sp.Priv) != 32 || len(sp.Pub) != 32 {
		return nil, false, errors.New("whatsapp: stored prekey has invalid key lengths")
	}
	pair := keys.NewKeyPairFromPrivateKey(*(*[32]byte)(sp.Priv))
	return &keys.PreKey{KeyPair: *pair}, sp.Uploaded, nil
}

func preKeyIDBytes(id uint32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], id)
	return b[:]
}

// nextPreKeyIDTx returns one past the highest stored prekey id. It must
// run inside a write transaction.
func nextPreKeyIDTx(bkt *bolt.Bucket) uint32 {
	next := uint32(1)
	c := bkt.Cursor()
	for k, _ := c.Last(); k != nil; k, _ = c.Prev() {
		if len(k) == 4 {
			next = binary.BigEndian.Uint32(k) + 1
			break
		}
	}
	return next
}

func (w *waStore) genPreKeysTx(bkt *bolt.Bucket, start, count uint32) []*keys.PreKey {
	generated := make([]*keys.PreKey, 0, count)
	for i := uint32(0); i < count; i++ {
		id := start + i
		pk := keys.NewPreKey(id)
		if err := bkt.Put(preKeyIDBytes(id), encodePreKey(pk, false)); err != nil {
			continue
		}
		pk.KeyID = id
		generated = append(generated, pk)
	}
	return generated
}

func (w *waStore) GetOrGenPreKeys(_ context.Context, count uint32) ([]*keys.PreKey, error) {
	var out []*keys.PreKey
	err := w.db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktPreKeys)
		c := bkt.Cursor()
		for k, v := c.First(); k != nil && uint32(len(out)) < count; k, v = c.Next() {
			if len(k) != 4 || v == nil {
				continue
			}
			pk, uploaded, err := decodePreKey(v)
			if err != nil || uploaded {
				continue
			}
			pk.KeyID = binary.BigEndian.Uint32(k)
			out = append(out, pk)
		}
		if uint32(len(out)) < count {
			out = append(out, w.genPreKeysTx(bkt, nextPreKeyIDTx(bkt), count-uint32(len(out)))...)
		}
		return nil
	})
	return out, err
}

func (w *waStore) GenOnePreKey(_ context.Context) (*keys.PreKey, error) {
	var out *keys.PreKey
	err := w.db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktPreKeys)
		generated := w.genPreKeysTx(bkt, nextPreKeyIDTx(bkt), 1)
		if len(generated) == 1 {
			out = generated[0]
		}
		return nil
	})
	return out, err
}

func (w *waStore) GetPreKey(_ context.Context, id uint32) (*keys.PreKey, error) {
	raw, err := w.get(bktPreKeys, preKeyIDBytes(id))
	if err != nil || raw == nil {
		return nil, err
	}
	pk, _, err := decodePreKey(raw)
	if pk != nil {
		pk.KeyID = id
	}
	return pk, err
}

func (w *waStore) RemovePreKey(_ context.Context, id uint32) error {
	return w.del(bktPreKeys, preKeyIDBytes(id))
}

func (w *waStore) MarkPreKeysAsUploaded(_ context.Context, upToID uint32) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktPreKeys)
		c := bkt.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			if len(k) != 4 || v == nil || binary.BigEndian.Uint32(k) > upToID {
				continue
			}
			var sp storedPreKey
			if err := json.Unmarshal(v, &sp); err != nil || sp.Uploaded {
				continue
			}
			sp.Uploaded = true
			if err := bkt.Put(k, mustJSON(sp)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (w *waStore) UploadedPreKeyCount(_ context.Context) (int, error) {
	count := 0
	err := w.db.View(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktPreKeys)
		return bkt.ForEach(func(k, v []byte) error {
			if len(k) != 4 || v == nil {
				return nil
			}
			var sp storedPreKey
			if json.Unmarshal(v, &sp) == nil && sp.Uploaded {
				count++
			}
			return nil
		})
	})
	return count, err
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// --- sender keys ---

func (w *waStore) PutSenderKey(_ context.Context, group, user string, session []byte) error {
	return w.put(bktSenderKeys, senderKeyID(group, user), session)
}

func (w *waStore) GetSenderKey(_ context.Context, group, user string) ([]byte, error) {
	return w.get(bktSenderKeys, senderKeyID(group, user))
}

func senderKeyID(group, user string) []byte {
	return append([]byte(group), append([]byte{0}, []byte(user)...)...)
}

// --- app state sync keys ---

type storedAppStateSyncKey struct {
	Data        []byte `json:"data"`
	Fingerprint []byte `json:"fp"`
	Timestamp   int64  `json:"ts"`
}

func (w *waStore) PutAppStateSyncKey(_ context.Context, id []byte, key store.AppStateSyncKey) error {
	return w.put(bktAppStateKeys, id, mustJSON(storedAppStateSyncKey{
		Data: key.Data, Fingerprint: key.Fingerprint, Timestamp: key.Timestamp,
	}))
}

func (w *waStore) GetAppStateSyncKey(_ context.Context, id []byte) (*store.AppStateSyncKey, error) {
	raw, err := w.get(bktAppStateKeys, id)
	if err != nil || raw == nil {
		return nil, err
	}
	var sk storedAppStateSyncKey
	if err := json.Unmarshal(raw, &sk); err != nil {
		return nil, err
	}
	return &store.AppStateSyncKey{Data: sk.Data, Fingerprint: sk.Fingerprint, Timestamp: sk.Timestamp}, nil
}

func (w *waStore) GetLatestAppStateSyncKeyID(_ context.Context) ([]byte, error) {
	var latest []byte
	var latestTS int64
	err := w.db.View(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktAppStateKeys)
		return bkt.ForEach(func(k, v []byte) error {
			if v == nil {
				return nil
			}
			var sk storedAppStateSyncKey
			if json.Unmarshal(v, &sk) == nil && sk.Timestamp >= latestTS {
				latestTS = sk.Timestamp
				latest = append([]byte(nil), k...)
			}
			return nil
		})
	})
	return latest, err
}

func (w *waStore) GetAllAppStateSyncKeys(_ context.Context) ([]*store.AppStateSyncKey, error) {
	var out []*store.AppStateSyncKey
	err := w.db.View(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktAppStateKeys)
		return bkt.ForEach(func(k, v []byte) error {
			if v == nil {
				return nil
			}
			var sk storedAppStateSyncKey
			if err := json.Unmarshal(v, &sk); err != nil {
				return nil
			}
			out = append(out, &store.AppStateSyncKey{Data: sk.Data, Fingerprint: sk.Fingerprint, Timestamp: sk.Timestamp})
			return nil
		})
	})
	return out, err
}

// --- app state versions and mutation MACs ---

type storedAppStateVersion struct {
	Version uint64 `json:"v"`
	Hash    []byte `json:"h"`
}

func (w *waStore) PutAppStateVersion(_ context.Context, name string, version uint64, hash [128]byte) error {
	return w.put(bktAppStateVer, []byte(name), mustJSON(storedAppStateVersion{Version: version, Hash: hash[:]}))
}

func (w *waStore) GetAppStateVersion(_ context.Context, name string) (uint64, [128]byte, error) {
	var hash [128]byte
	raw, err := w.get(bktAppStateVer, []byte(name))
	if err != nil || raw == nil {
		return 0, hash, err
	}
	var sv storedAppStateVersion
	if err := json.Unmarshal(raw, &sv); err != nil {
		return 0, hash, err
	}
	copy(hash[:], sv.Hash)
	return sv.Version, hash, nil
}

func (w *waStore) DeleteAppStateVersion(_ context.Context, name string) error {
	return w.del(bktAppStateVer, []byte(name))
}

func appStateMACKey(name string, version uint64, indexMAC []byte) []byte {
	out := make([]byte, 0, len(name)+11+len(indexMAC))
	out = append(out, []byte(name)...)
	out = append(out, 0)
	var vb [8]byte
	binary.BigEndian.PutUint64(vb[:], version)
	out = append(out, vb[:]...)
	out = append(out, indexMAC...)
	return out
}

func (w *waStore) PutAppStateMutationMACs(_ context.Context, name string, version uint64, mutations []store.AppStateMutationMAC) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktAppStateMAC)
		// Replace the version's mutations wholesale, as sqlstore does.
		prefix := append([]byte(name), 0)
		var vb [8]byte
		binary.BigEndian.PutUint64(vb[:], version)
		prefix = append(prefix, vb[:]...)
		var doomed [][]byte
		c := bkt.Cursor()
		for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
			doomed = append(doomed, append([]byte(nil), k...))
		}
		for _, k := range doomed {
			if err := bkt.Delete(k); err != nil {
				return err
			}
		}
		for _, m := range mutations {
			key := appStateMACKey(name, version, m.IndexMAC)
			if err := bkt.Put(key, m.ValueMAC); err != nil {
				return err
			}
		}
		return nil
	})
}

func (w *waStore) DeleteAppStateMutationMACs(_ context.Context, name string, indexMACs [][]byte) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktAppStateMAC)
		prefix := append([]byte(name), 0)
		var doomed [][]byte
		c := bkt.Cursor()
		for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
			suffix := k[len(prefix)+8:]
			for _, im := range indexMACs {
				if bytes.Equal(suffix, im) {
					doomed = append(doomed, append([]byte(nil), k...))
					break
				}
			}
		}
		for _, k := range doomed {
			if err := bkt.Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
}

func (w *waStore) GetAppStateMutationMAC(_ context.Context, name string, indexMAC []byte) ([]byte, error) {
	var out []byte
	err := w.db.View(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktAppStateMAC)
		prefix := append([]byte(name), 0)
		c := bkt.Cursor()
		for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
			if bytes.Equal(k[len(prefix)+8:], indexMAC) {
				out = append([]byte(nil), v...)
				return nil
			}
		}
		return nil
	})
	return out, err
}

// --- contacts ---

type storedContact struct {
	Push     string `json:"push,omitempty"`
	Business string `json:"business,omitempty"`
	First    string `json:"first,omitempty"`
	Full     string `json:"full,omitempty"`
	Redacted string `json:"redacted,omitempty"`
}

func (w *waStore) loadContact(tx *bolt.Tx, user types.JID) (storedContact, bool) {
	raw := tx.Bucket(bktContacts).Get([]byte(user.String()))
	if raw == nil {
		return storedContact{}, false
	}
	var c storedContact
	if json.Unmarshal(raw, &c) != nil {
		return storedContact{}, false
	}
	return c, true
}

func (w *waStore) saveContactTx(tx *bolt.Tx, user types.JID, c storedContact) error {
	return tx.Bucket(bktContacts).Put([]byte(user.String()), mustJSON(c))
}

func (w *waStore) PutPushName(_ context.Context, user types.JID, pushName string) (bool, string, error) {
	var changed bool
	var old string
	err := w.db.Update(func(tx *bolt.Tx) error {
		c, _ := w.loadContact(tx, user)
		old = c.Push
		changed = old != pushName
		c.Push = pushName
		return w.saveContactTx(tx, user, c)
	})
	return changed, old, err
}

func (w *waStore) PutBusinessName(_ context.Context, user types.JID, businessName string) (bool, string, error) {
	var changed bool
	var old string
	err := w.db.Update(func(tx *bolt.Tx) error {
		c, _ := w.loadContact(tx, user)
		old = c.Business
		changed = old != businessName
		c.Business = businessName
		return w.saveContactTx(tx, user, c)
	})
	return changed, old, err
}

func (w *waStore) PutContactName(_ context.Context, user types.JID, fullName, firstName string) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		c, _ := w.loadContact(tx, user)
		c.Full, c.First = fullName, firstName
		return w.saveContactTx(tx, user, c)
	})
}

func (w *waStore) PutAllContactNames(_ context.Context, contacts []store.ContactEntry) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		for _, entry := range contacts {
			c, _ := w.loadContact(tx, entry.JID)
			c.Full, c.First = entry.FullName, entry.FirstName
			if err := w.saveContactTx(tx, entry.JID, c); err != nil {
				return err
			}
		}
		return nil
	})
}

func (w *waStore) PutManyRedactedPhones(_ context.Context, entries []store.RedactedPhoneEntry) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		for _, entry := range entries {
			c, _ := w.loadContact(tx, entry.JID)
			c.Redacted = entry.RedactedPhone
			if err := w.saveContactTx(tx, entry.JID, c); err != nil {
				return err
			}
		}
		return nil
	})
}

func (w *waStore) GetContact(_ context.Context, user types.JID) (types.ContactInfo, error) {
	var out types.ContactInfo
	err := w.db.View(func(tx *bolt.Tx) error {
		c, found := w.loadContact(tx, user)
		if found {
			out = types.ContactInfo{
				Found: true, FirstName: c.First, FullName: c.Full,
				PushName: c.Push, BusinessName: c.Business, RedactedPhone: c.Redacted,
			}
		}
		return nil
	})
	return out, err
}

func (w *waStore) GetAllContacts(_ context.Context) (map[types.JID]types.ContactInfo, error) {
	out := make(map[types.JID]types.ContactInfo)
	err := w.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bktContacts).ForEach(func(k, v []byte) error {
			if v == nil {
				return nil
			}
			jid, err := types.ParseJID(string(k))
			if err != nil {
				return nil
			}
			var c storedContact
			if json.Unmarshal(v, &c) != nil {
				return nil
			}
			out[jid] = types.ContactInfo{
				Found: true, FirstName: c.First, FullName: c.Full,
				PushName: c.Push, BusinessName: c.Business, RedactedPhone: c.Redacted,
			}
			return nil
		})
	})
	return out, err
}

// --- chat settings ---

type storedChatSettings struct {
	Muted    string `json:"muted,omitempty"`
	Pinned   bool   `json:"pinned,omitempty"`
	Archived bool   `json:"archived,omitempty"`
	WASA     string `json:"wasa,omitempty"`
}

func (w *waStore) loadChatSettings(tx *bolt.Tx, chat types.JID) storedChatSettings {
	raw := tx.Bucket(bktChatSettings).Get([]byte(chat.String()))
	if raw == nil {
		return storedChatSettings{}
	}
	var s storedChatSettings
	if json.Unmarshal(raw, &s) != nil {
		return storedChatSettings{}
	}
	return s
}

func (w *waStore) saveChatSettingsTx(tx *bolt.Tx, chat types.JID, s storedChatSettings) error {
	return tx.Bucket(bktChatSettings).Put([]byte(chat.String()), mustJSON(s))
}

func (w *waStore) PutMutedUntil(_ context.Context, chat types.JID, mutedUntil time.Time) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		s := w.loadChatSettings(tx, chat)
		s.Muted = mutedUntil.Format(time.RFC3339Nano)
		return w.saveChatSettingsTx(tx, chat, s)
	})
}

func (w *waStore) PutPinned(_ context.Context, chat types.JID, pinned bool) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		s := w.loadChatSettings(tx, chat)
		s.Pinned = pinned
		return w.saveChatSettingsTx(tx, chat, s)
	})
}

func (w *waStore) PutArchived(_ context.Context, chat types.JID, archived bool) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		s := w.loadChatSettings(tx, chat)
		s.Archived = archived
		return w.saveChatSettingsTx(tx, chat, s)
	})
}

func (w *waStore) PutWASARootSecretID(_ context.Context, chat types.JID, id types.MessageID) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		s := w.loadChatSettings(tx, chat)
		s.WASA = string(id)
		return w.saveChatSettingsTx(tx, chat, s)
	})
}

func (w *waStore) GetWASARootSecretID(_ context.Context, chat types.JID) (types.MessageID, error) {
	var out types.MessageID
	err := w.db.View(func(tx *bolt.Tx) error {
		out = types.MessageID(w.loadChatSettings(tx, chat).WASA)
		return nil
	})
	return out, err
}

func (w *waStore) GetChatSettings(_ context.Context, chat types.JID) (types.LocalChatSettings, error) {
	var out types.LocalChatSettings
	err := w.db.View(func(tx *bolt.Tx) error {
		s := w.loadChatSettings(tx, chat)
		out.Pinned, out.Archived = s.Pinned, s.Archived
		if s.Muted != "" {
			if t, err := time.Parse(time.RFC3339Nano, s.Muted); err == nil {
				out.MutedUntil = t
			}
		}
		out.Found = s.Muted != "" || s.Pinned || s.Archived || s.WASA != ""
		return nil
	})
	return out, err
}

// --- message secrets ---

func (w *waStore) PutMessageSecrets(_ context.Context, inserts []store.MessageSecretInsert) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktMsgSecrets)
		for _, ins := range inserts {
			key := append([]byte(ins.Chat.String()), 0)
			key = append(key, []byte(ins.Sender.String())...)
			key = append(key, 0)
			key = append(key, []byte(ins.ID)...)
			if err := bkt.Put(key, ins.Secret); err != nil {
				return err
			}
		}
		return nil
	})
}

func (w *waStore) PutMessageSecret(_ context.Context, chat, sender types.JID, id types.MessageID, secret []byte) error {
	key := append([]byte(chat.String()), 0)
	key = append(key, []byte(sender.String())...)
	key = append(key, 0)
	key = append(key, []byte(id)...)
	return w.put(bktMsgSecrets, key, secret)
}

func (w *waStore) GetMessageSecret(_ context.Context, chat, sender types.JID, id types.MessageID) ([]byte, types.JID, error) {
	key := append([]byte(chat.String()), 0)
	key = append(key, []byte(sender.String())...)
	key = append(key, 0)
	key = append(key, []byte(id)...)
	raw, err := w.get(bktMsgSecrets, key)
	if err != nil || raw == nil {
		return nil, types.EmptyJID, err
	}
	return raw, sender, nil
}

// --- privacy tokens ---

type storedPrivacyToken struct {
	Token []byte `json:"token"`
	TS    string `json:"ts,omitempty"`
	STS   string `json:"sts,omitempty"`
}

func (w *waStore) PutPrivacyTokens(_ context.Context, tokens ...store.PrivacyToken) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktPrivacyToks)
		for _, t := range tokens {
			val := storedPrivacyToken{Token: t.Token, TS: t.Timestamp.Format(time.RFC3339Nano)}
			if !t.SenderTimestamp.IsZero() {
				val.STS = t.SenderTimestamp.Format(time.RFC3339Nano)
			}
			if err := bkt.Put([]byte(t.User.String()), mustJSON(val)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (w *waStore) GetPrivacyToken(_ context.Context, user types.JID) (*store.PrivacyToken, error) {
	raw, err := w.get(bktPrivacyToks, []byte(user.String()))
	if err != nil || raw == nil {
		return nil, err
	}
	var pt storedPrivacyToken
	if err := json.Unmarshal(raw, &pt); err != nil {
		return nil, err
	}
	out := &store.PrivacyToken{User: user, Token: pt.Token}
	if t, err := time.Parse(time.RFC3339Nano, pt.TS); err == nil {
		out.Timestamp = t
	}
	if t, err := time.Parse(time.RFC3339Nano, pt.STS); err == nil {
		out.SenderTimestamp = t
	}
	return out, nil
}

func (w *waStore) DeleteExpiredPrivacyTokens(_ context.Context, cutoff time.Time) (int64, error) {
	var count int64
	err := w.db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktPrivacyToks)
		var doomed [][]byte
		c := bkt.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			if v == nil {
				continue
			}
			var pt storedPrivacyToken
			if json.Unmarshal(v, &pt) != nil {
				continue
			}
			stamp := pt.STS
			if stamp == "" {
				stamp = pt.TS
			}
			if t, err := time.Parse(time.RFC3339Nano, stamp); err == nil && t.Before(cutoff) {
				doomed = append(doomed, append([]byte(nil), k...))
			}
		}
		for _, k := range doomed {
			if err := bkt.Delete(k); err != nil {
				return err
			}
			count++
		}
		return nil
	})
	return count, err
}

// --- NCT salt ---

func (w *waStore) PutNCTSalt(_ context.Context, salt []byte) error {
	return w.put(bktNCTSalt, []byte("salt"), salt)
}

func (w *waStore) GetNCTSalt(_ context.Context) ([]byte, error) {
	return w.get(bktNCTSalt, []byte("salt"))
}

func (w *waStore) DeleteNCTSalt(_ context.Context) error {
	return w.del(bktNCTSalt, []byte("salt"))
}

// --- buffered and outgoing events ---

type storedBufferedEvent struct {
	Plaintext []byte `json:"p,omitempty"`
	Insert    string `json:"i,omitempty"`
	Server    string `json:"s,omitempty"`
}

func (w *waStore) GetBufferedEvent(_ context.Context, ciphertextHash [32]byte) (*store.BufferedEvent, error) {
	raw, err := w.get(bktBufferedEv, ciphertextHash[:])
	if err != nil || raw == nil {
		return nil, err
	}
	var be storedBufferedEvent
	if err := json.Unmarshal(raw, &be); err != nil {
		return nil, err
	}
	out := &store.BufferedEvent{Plaintext: be.Plaintext}
	if t, err := time.Parse(time.RFC3339Nano, be.Insert); err == nil {
		out.InsertTime = t
	}
	if t, err := time.Parse(time.RFC3339Nano, be.Server); err == nil {
		out.ServerTime = t
	}
	return out, nil
}

func (w *waStore) PutBufferedEvent(_ context.Context, ciphertextHash [32]byte, plaintext []byte, serverTimestamp time.Time) error {
	val := storedBufferedEvent{
		Plaintext: plaintext,
		Insert:    time.Now().Format(time.RFC3339Nano),
		Server:    serverTimestamp.Format(time.RFC3339Nano),
	}
	return w.put(bktBufferedEv, ciphertextHash[:], mustJSON(val))
}

func (w *waStore) DoDecryptionTxn(_ context.Context, fn func(context.Context) error) error {
	return fn(context.Background())
}

func (w *waStore) ClearBufferedEventPlaintext(_ context.Context, ciphertextHash [32]byte) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktBufferedEv)
		raw := bkt.Get(ciphertextHash[:])
		if raw == nil {
			return nil
		}
		var be storedBufferedEvent
		if json.Unmarshal(raw, &be) != nil {
			return nil
		}
		be.Plaintext = nil
		return bkt.Put(ciphertextHash[:], mustJSON(be))
	})
}

func (w *waStore) DeleteOldBufferedHashes(_ context.Context) error {
	return deleteOlderThan(w.db, bktBufferedEv, func(be storedBufferedEvent) bool {
		t, err := time.Parse(time.RFC3339Nano, be.Insert)
		return err == nil && time.Since(t) > 24*time.Hour
	})
}

func deleteOlderThan(db *bolt.DB, bucket []byte, older func(storedBufferedEvent) bool) error {
	return db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bucket)
		var doomed [][]byte
		c := bkt.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			if v == nil {
				continue
			}
			var be storedBufferedEvent
			if json.Unmarshal(v, &be) == nil && older(be) {
				doomed = append(doomed, append([]byte(nil), k...))
			}
		}
		for _, k := range doomed {
			if err := bkt.Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
}

type storedOutgoingEvent struct {
	Format    string `json:"f"`
	Plaintext []byte `json:"p,omitempty"`
	Stamp     string `json:"t,omitempty"`
}

func outgoingEventKey(chat types.JID, id types.MessageID) []byte {
	return append([]byte(chat.String()), append([]byte{0}, []byte(id)...)...)
}

func (w *waStore) GetOutgoingEvent(_ context.Context, chatJID, altChatJID types.JID, id types.MessageID) (string, []byte, error) {
	for _, jid := range []types.JID{chatJID, altChatJID} {
		raw, err := w.get(bktOutgoingEv, outgoingEventKey(jid, id))
		if err != nil {
			return "", nil, err
		}
		if raw != nil {
			var oe storedOutgoingEvent
			if err := json.Unmarshal(raw, &oe); err != nil {
				return "", nil, err
			}
			return oe.Format, oe.Plaintext, nil
		}
	}
	return "", nil, nil
}

func (w *waStore) AddOutgoingEvent(_ context.Context, chatJID types.JID, id types.MessageID, format string, plaintext []byte) error {
	val := storedOutgoingEvent{Format: format, Plaintext: plaintext, Stamp: time.Now().Format(time.RFC3339Nano)}
	return w.put(bktOutgoingEv, outgoingEventKey(chatJID, id), mustJSON(val))
}

func (w *waStore) DeleteOldOutgoingEvents(_ context.Context) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktOutgoingEv)
		var doomed [][]byte
		c := bkt.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			if v == nil {
				continue
			}
			var oe storedOutgoingEvent
			if json.Unmarshal(v, &oe) != nil || oe.Stamp == "" {
				continue
			}
			if t, err := time.Parse(time.RFC3339Nano, oe.Stamp); err == nil && time.Since(t) > 7*24*time.Hour {
				doomed = append(doomed, append([]byte(nil), k...))
			}
		}
		for _, k := range doomed {
			if err := bkt.Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
}

// --- LID mappings ---

func (w *waStore) PutManyLIDMappings(_ context.Context, mappings []store.LIDMapping) error {
	return w.db.Update(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktLIDMap)
		for _, m := range mappings {
			if m.LID.User == "" || m.PN.User == "" || m.LID.User == m.PN.User {
				continue
			}
			pKey := append([]byte{'p', 0}, []byte(m.PN.User)...)
			lKey := append([]byte{'l', 0}, []byte(m.LID.User)...)
			if err := bkt.Put(pKey, []byte(m.LID.User)); err != nil {
				return err
			}
			if err := bkt.Put(lKey, []byte(m.PN.User)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (w *waStore) PutLIDMapping(_ context.Context, lid, jid types.JID) error {
	return w.PutManyLIDMappings(context.Background(), []store.LIDMapping{{LID: lid, PN: jid}})
}

func (w *waStore) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	raw, err := w.get(bktLIDMap, append([]byte{'l', 0}, []byte(lid.User)...))
	if err != nil || raw == nil {
		return types.EmptyJID, err
	}
	return types.JID{User: string(raw), Server: types.DefaultUserServer}, nil
}

func (w *waStore) GetLIDForPN(_ context.Context, pn types.JID) (types.JID, error) {
	raw, err := w.get(bktLIDMap, append([]byte{'p', 0}, []byte(pn.User)...))
	if err != nil || raw == nil {
		return types.EmptyJID, err
	}
	return types.JID{User: string(raw), Server: types.HiddenUserServer}, nil
}

func (w *waStore) GetManyLIDsForPNs(_ context.Context, pns []types.JID) (map[types.JID]types.JID, error) {
	out := make(map[types.JID]types.JID, len(pns))
	err := w.db.View(func(tx *bolt.Tx) error {
		bkt := tx.Bucket(bktLIDMap)
		for _, pn := range pns {
			if v := bkt.Get(append([]byte{'p', 0}, []byte(pn.User)...)); v != nil {
				out[pn] = types.JID{User: string(v), Server: types.HiddenUserServer}
			}
		}
		return nil
	})
	return out, err
}

// --- device container ---

type storedDevice struct {
	ID       *types.JID `json:"id,omitempty"`
	LID      types.JID  `json:"lid,omitempty"`
	RegID    uint32     `json:"reg_id"`
	Noise    []byte     `json:"noise"`
	Ident    []byte     `json:"ident"`
	SPK      []byte     `json:"spk"`
	SPKID    uint32     `json:"spk_id"`
	SPKSig   []byte     `json:"spk_sig"`
	Adv      []byte     `json:"adv"`
	Account  []byte     `json:"account,omitempty"`
	Platform string     `json:"platform,omitempty"`
	Business string     `json:"business,omitempty"`
	Push     string     `json:"push,omitempty"`
	FB       []byte     `json:"fb,omitempty"`
	LIDTS    int64      `json:"lid_ts,omitempty"`
	Nonce    string     `json:"nonce,omitempty"`
}

// attach wires the store into the device, as sqlstore's
// initializeDevice does.
func (w *waStore) attach(device *store.Device) {
	device.SetAllStores(w)
	device.LIDs = w
	device.Container = w
	device.Initialized = true
	device.Log = waLog.Noop
}

// GetFirstDevice loads the stored device, or returns a freshly generated
// one when the store is empty, mirroring sqlstore's GetFirstDevice and
// NewDevice. A fresh device is not persisted until pairing saves it.
func (w *waStore) GetFirstDevice(_ context.Context) (*store.Device, error) {
	raw, err := w.get(bktDevice, []byte("device"))
	if err != nil {
		return nil, err
	}
	if raw != nil {
		device, err := w.decodeDevice(raw)
		if err != nil {
			return nil, err
		}
		w.attach(device)
		return device, nil
	}
	device := &store.Device{
		NoiseKey:       keys.NewKeyPair(),
		IdentityKey:    keys.NewKeyPair(),
		RegistrationID: mathRand.Uint32(),
		AdvSecretKey:   randomBytes(32),
	}
	device.SignedPreKey = device.IdentityKey.CreateSignedPreKey(1)
	w.attach(device)
	return device, nil
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func (w *waStore) encodeDevice(device *store.Device) []byte {
	sd := storedDevice{
		ID: device.ID, LID: device.LID, RegID: device.RegistrationID,
		Noise: device.NoiseKey.Priv[:], Ident: device.IdentityKey.Priv[:],
		SPK: device.SignedPreKey.Priv[:], SPKID: device.SignedPreKey.KeyID,
		SPKSig:   device.SignedPreKey.Signature[:],
		Adv:      device.AdvSecretKey,
		Platform: device.Platform, Business: device.BusinessName, Push: device.PushName,
		LIDTS: device.LIDMigrationTimestamp, Nonce: device.CompanionMetaNonce,
	}
	sd.FB = device.FacebookUUID[:]
	if device.Account != nil {
		sd.Account, _ = proto.Marshal(device.Account)
	}
	return mustJSON(sd)
}

func (w *waStore) decodeDevice(raw []byte) (*store.Device, error) {
	var sd storedDevice
	if err := json.Unmarshal(raw, &sd); err != nil {
		return nil, fmt.Errorf("whatsapp: decode stored device: %w", err)
	}
	if len(sd.Noise) != 32 || len(sd.Ident) != 32 || len(sd.SPK) != 32 || len(sd.SPKSig) != 64 {
		return nil, errors.New("whatsapp: stored device has invalid key lengths")
	}
	device := &store.Device{
		ID: sd.ID, LID: sd.LID, RegistrationID: sd.RegID, AdvSecretKey: sd.Adv,
		Platform: sd.Platform, BusinessName: sd.Business, PushName: sd.Push,
		LIDMigrationTimestamp: sd.LIDTS, CompanionMetaNonce: sd.Nonce,
		NoiseKey:    keys.NewKeyPairFromPrivateKey(*(*[32]byte)(sd.Noise)),
		IdentityKey: keys.NewKeyPairFromPrivateKey(*(*[32]byte)(sd.Ident)),
		SignedPreKey: &keys.PreKey{
			KeyPair:   *keys.NewKeyPairFromPrivateKey(*(*[32]byte)(sd.SPK)),
			KeyID:     sd.SPKID,
			Signature: (*[64]byte)(sd.SPKSig),
		},
	}
	if len(sd.FB) == 16 {
		copy(device.FacebookUUID[:], sd.FB)
	}
	if len(sd.Account) > 0 {
		account := &waAdv.ADVSignedDeviceIdentity{}
		if err := proto.Unmarshal(sd.Account, account); err == nil {
			device.Account = account
		}
	}
	return device, nil
}

// ErrDeviceIDMustBeSet matches sqlstore's rule: nothing is stored before
// the device knows its own JID.
var ErrDeviceIDMustBeSet = errors.New("device JID must be known before storing")

func (w *waStore) PutDevice(_ context.Context, device *store.Device) error {
	if device.ID == nil {
		return ErrDeviceIDMustBeSet
	}
	if err := w.put(bktDevice, []byte("device"), w.encodeDevice(device)); err != nil {
		return err
	}
	if !device.Initialized {
		w.attach(device)
	}
	return nil
}

func (w *waStore) DeleteDevice(_ context.Context, device *store.Device) error {
	if device == nil {
		return nil
	}
	return w.del(bktDevice, []byte("device"))
}
