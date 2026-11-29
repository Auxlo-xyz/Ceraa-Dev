//go:build !nowhatsapp

package whatsapp

// fazestore.go: the same store boltstore.go implements, over the faze
// engine instead of bbolt. Every method is a straight port of its bolt
// counterpart; only the storage calls differ. Keys live in the one shared
// session database (internal/sessiondb) under the "wa\x00" namespace, laid
// out as wa\x00<bucket>\x00<key>, so MigrateBoltToFaze carries an existing
// device over with a plain copy and no re-pair.
//

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	mathrand "math/rand"
	"strings"
	"time"

	faze "ceraa/internal/fazeffi"
	sessiondb "ceraa/internal/sessiondb"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/util/keys"
	waLog "go.mau.fi/whatsmeow/util/log"
)

type fazeStore struct {
	db *faze.DB
}

var (
	_ store.AllStores       = (*fazeStore)(nil)
	_ store.DeviceContainer = (*fazeStore)(nil)
)

// openFazeStore wraps an already-open shared session database. The store
// does not own the handle: Close is a no-op and the daemon's teardown
// closes the database through sessiondb.
func openFazeStore(db *faze.DB) *fazeStore {
	return &fazeStore{db: db}
}

// Close is a no-op: the handle is shared with the Telegram and
// conversation-session stores.
func (w *fazeStore) Close() error {
	return nil
}

func (w *fazeStore) get(bkt, key []byte) ([]byte, error) {
	v, err := w.db.Get(sessiondb.WaKey(bkt, key))
	if errors.Is(err, faze.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), v...), nil
}

func (w *fazeStore) put(bkt, key, val []byte) error {
	return w.db.Put(sessiondb.WaKey(bkt, key), val)
}

func (w *fazeStore) del(bkt, key []byte) error {
	return w.db.Delete(sessiondb.WaKey(bkt, key))
}

// update runs fn inside one write transaction. faze validates the read set
// before committing, so read-modify-write sequences stay consistent the way
// bbolt's single-writer transactions were.
func (w *fazeStore) update(fn func(tx *faze.Txn) error) error {
	txn := w.db.NewTxn()
	if err := fn(txn); err != nil {
		txn.Rollback()
		return err
	}
	if err := txn.Commit(); err != nil {
		txn.Rollback()
		return err
	}
	return nil
}

// fzGet reads through a transaction with bolt's missing-means-nil shape.
func fzGet(tx *faze.Txn, bkt, key []byte) ([]byte, error) {
	v, err := tx.Get(sessiondb.WaKey(bkt, key))
	if errors.Is(err, faze.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), v...), nil
}

// fzEntry mirrors a scanned record so the store never names the engine's
// internal entry type; the public faze package returns it by value.
type fzEntry struct {
	Key   []byte
	Value []byte
}

// fzScan returns one bucket's entries, key-sorted, with the bucket prefix
// trimmed off so keys read the way the bolt cursor returned them.
func fzScan(tx *faze.Txn, bkt []byte) ([]fzEntry, error) {
	start, end := sessiondb.WaBounds(bkt)
	entries, err := tx.Scan(start, end)
	if err != nil {
		return nil, err
	}
	out := make([]fzEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, fzEntry{
			Key:   bytes.TrimPrefix(e.Key, start),
			Value: append([]byte(nil), e.Value...),
		})
	}
	return out, nil
}

// fzScanDB is fzScan against a plain read, for read-only walk methods.
func (w *fazeStore) fzScanDB(bkt []byte) ([]fzEntry, error) {
	start, end := sessiondb.WaBounds(bkt)
	entries, err := w.db.Scan(start, end)
	if err != nil {
		return nil, err
	}
	out := make([]fzEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, fzEntry{
			Key:   bytes.TrimPrefix(e.Key, start),
			Value: append([]byte(nil), e.Value...),
		})
	}
	return out, nil
}

func fzSet(tx *faze.Txn, bkt, key, val []byte) {
	tx.Set(sessiondb.WaKey(bkt, key), val)
}

func fzDelete(tx *faze.Txn, bkt, key []byte) {
	tx.Delete(sessiondb.WaKey(bkt, key))
}

// fzDeleteByPhone removes every entry in a bucket whose address belongs to
// the given bare phone number, mirroring DeleteAllIdentities and
// DeleteAllSessions.
func (w *fazeStore) fzDeleteByPhone(bkt, phone []byte) error {
	return w.update(func(tx *faze.Txn) error {
		entries, err := fzScan(tx, bkt)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if addrUser(e.Key) == string(phone) {
				fzDelete(tx, bkt, e.Key)
			}
		}
		return nil
	})
}

// fzMigratePNToLIDBucket rewrites every key in a bucket that starts with
// the pn signal address over to the lid address, in one transaction.
func (w *fazeStore) fzMigratePNToLIDBucket(bkt []byte, pn, lid string) (int, error) {
	moved := 0
	err := w.update(func(tx *faze.Txn) error {
		entries, err := fzScan(tx, bkt)
		if err != nil {
			return err
		}
		for _, e := range entries {
			rest, ok := strings.CutPrefix(string(e.Key), pn)
			if !ok || (rest != "" && rest[0] != '.' && rest[0] != '@') {
				continue
			}
			v, err := fzGet(tx, bkt, e.Key)
			if err != nil {
				return err
			}
			if v == nil {
				continue
			}
			fzSet(tx, bkt, append([]byte(lid), rest...), v)
			fzDelete(tx, bkt, e.Key)
			moved++
		}
		return nil
	})
	return moved, err
}

func (w *fazeStore) fzMigrateSenderKeys(pn, lid string) (int, error) {
	moved := 0
	err := w.update(func(tx *faze.Txn) error {
		entries, err := fzScan(tx, bktSenderKeys)
		if err != nil {
			return err
		}
		for _, e := range entries {
			group, sender, ok := bytes.Cut(e.Key, []byte{0})
			if !ok {
				continue
			}
			rest, ok := strings.CutPrefix(string(sender), pn)
			if !ok || (rest != "" && rest[0] != '.' && rest[0] != '@') {
				continue
			}
			v, err := fzGet(tx, bktSenderKeys, e.Key)
			if err != nil {
				return err
			}
			if v == nil {
				continue
			}
			newKey := append(append(append([]byte(nil), group...), 0), append([]byte(lid), rest...)...)
			fzSet(tx, bktSenderKeys, newKey, v)
			fzDelete(tx, bktSenderKeys, e.Key)
			moved++
		}
		return nil
	})
	return moved, err
}

// --- identities ---

func (w *fazeStore) PutIdentity(_ context.Context, address string, key [32]byte) error {
	return w.put(bktIdentities, []byte(address), key[:])
}

func (w *fazeStore) DeleteAllIdentities(_ context.Context, phone string) error {
	return w.fzDeleteByPhone(bktIdentities, []byte(phone))
}

func (w *fazeStore) DeleteIdentity(_ context.Context, address string) error {
	return w.del(bktIdentities, []byte(address))
}

func (w *fazeStore) IsTrustedIdentity(_ context.Context, address string, key [32]byte) (bool, error) {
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

func (w *fazeStore) GetSession(_ context.Context, address string) ([]byte, error) {
	return w.get(bktSessions, []byte(address))
}

func (w *fazeStore) HasSession(_ context.Context, address string) (bool, error) {
	v, err := w.get(bktSessions, []byte(address))
	return v != nil, err
}

func (w *fazeStore) GetManySessions(_ context.Context, addresses []string) (map[string][]byte, error) {
	out := make(map[string][]byte, len(addresses))
	for _, a := range addresses {
		v, err := w.get(bktSessions, []byte(a))
		if err != nil {
			return nil, err
		}
		if v != nil {
			out[a] = v
		}
	}
	return out, nil
}

func (w *fazeStore) PutSession(_ context.Context, address string, session []byte) error {
	return w.put(bktSessions, []byte(address), session)
}

func (w *fazeStore) PutManySessions(_ context.Context, sessions map[string][]byte) error {
	return w.update(func(tx *faze.Txn) error {
		for a, s := range sessions {
			fzSet(tx, bktSessions, []byte(a), s)
		}
		return nil
	})
}

func (w *fazeStore) DeleteAllSessions(_ context.Context, phone string) error {
	return w.fzDeleteByPhone(bktSessions, []byte(phone))
}

func (w *fazeStore) DeleteSession(_ context.Context, address string) error {
	return w.del(bktSessions, []byte(address))
}

func (w *fazeStore) MigratePNToLID(_ context.Context, pn, lid types.JID) error {
	pnSignal := pn.SignalAddressUser()
	lidSignal := lid.SignalAddressUser()
	if pnSignal == lidSignal {
		return nil
	}
	if _, err := w.fzMigratePNToLIDBucket(bktSessions, pnSignal, lidSignal); err != nil {
		return fmt.Errorf("whatsapp: migrate sessions: %w", err)
	}
	if _, err := w.fzMigratePNToLIDBucket(bktIdentities, pnSignal, lidSignal); err != nil {
		return fmt.Errorf("whatsapp: migrate identities: %w", err)
	}
	if _, err := w.fzMigrateSenderKeys(pnSignal, lidSignal); err != nil {
		return fmt.Errorf("whatsapp: migrate sender keys: %w", err)
	}
	return nil
}

// --- prekeys ---

func fzNextPreKeyID(entries []fzEntry) uint32 {
	next := uint32(1)
	for _, e := range entries {
		if len(e.Key) == 4 {
			if id := binary.BigEndian.Uint32(e.Key); id >= next {
				next = id + 1
			}
		}
	}
	return next
}

func (w *fazeStore) fzGenPreKeys(tx *faze.Txn, start, count uint32) []*keys.PreKey {
	generated := make([]*keys.PreKey, 0, count)
	for i := uint32(0); i < count; i++ {
		id := start + i
		pk := keys.NewPreKey(id)
		fzSet(tx, bktPreKeys, preKeyIDBytes(id), encodePreKey(pk, false))
		pk.KeyID = id
		generated = append(generated, pk)
	}
	return generated
}

func (w *fazeStore) GetOrGenPreKeys(_ context.Context, count uint32) ([]*keys.PreKey, error) {
	var out []*keys.PreKey
	err := w.update(func(tx *faze.Txn) error {
		entries, err := fzScan(tx, bktPreKeys)
		if err != nil {
			return err
		}
		next := fzNextPreKeyID(entries)
		for _, e := range entries {
			if uint32(len(out)) >= count {
				break
			}
			if len(e.Key) != 4 || len(e.Value) == 0 {
				continue
			}
			pk, uploaded, err := decodePreKey(e.Value)
			if err != nil || uploaded {
				continue
			}
			pk.KeyID = binary.BigEndian.Uint32(e.Key)
			out = append(out, pk)
		}
		if uint32(len(out)) < count {
			out = append(out, w.fzGenPreKeys(tx, next, count-uint32(len(out)))...)
		}
		return nil
	})
	return out, err
}

func (w *fazeStore) GenOnePreKey(_ context.Context) (*keys.PreKey, error) {
	var out *keys.PreKey
	err := w.update(func(tx *faze.Txn) error {
		entries, err := fzScan(tx, bktPreKeys)
		if err != nil {
			return err
		}
		generated := w.fzGenPreKeys(tx, fzNextPreKeyID(entries), 1)
		if len(generated) == 1 {
			out = generated[0]
		}
		return nil
	})
	return out, err
}

func (w *fazeStore) GetPreKey(_ context.Context, id uint32) (*keys.PreKey, error) {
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

func (w *fazeStore) RemovePreKey(_ context.Context, id uint32) error {
	return w.del(bktPreKeys, preKeyIDBytes(id))
}

func (w *fazeStore) MarkPreKeysAsUploaded(_ context.Context, upToID uint32) error {
	return w.update(func(tx *faze.Txn) error {
		entries, err := fzScan(tx, bktPreKeys)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if len(e.Key) != 4 || len(e.Value) == 0 || binary.BigEndian.Uint32(e.Key) > upToID {
				continue
			}
			var sp storedPreKey
			if err := json.Unmarshal(e.Value, &sp); err != nil || sp.Uploaded {
				continue
			}
			sp.Uploaded = true
			fzSet(tx, bktPreKeys, e.Key, mustJSON(sp))
		}
		return nil
	})
}

func (w *fazeStore) UploadedPreKeyCount(_ context.Context) (int, error) {
	entries, err := w.fzScanDB(bktPreKeys)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, e := range entries {
		if len(e.Key) != 4 || len(e.Value) == 0 {
			continue
		}
		var sp storedPreKey
		if json.Unmarshal(e.Value, &sp) == nil && sp.Uploaded {
			count++
		}
	}
	return count, nil
}

// --- sender keys ---

func (w *fazeStore) PutSenderKey(_ context.Context, group, user string, session []byte) error {
	return w.put(bktSenderKeys, senderKeyID(group, user), session)
}

func (w *fazeStore) GetSenderKey(_ context.Context, group, user string) ([]byte, error) {
	return w.get(bktSenderKeys, senderKeyID(group, user))
}

// --- app state sync keys ---

func (w *fazeStore) PutAppStateSyncKey(_ context.Context, id []byte, key store.AppStateSyncKey) error {
	return w.put(bktAppStateKeys, id, mustJSON(storedAppStateSyncKey{
		Data: key.Data, Fingerprint: key.Fingerprint, Timestamp: key.Timestamp,
	}))
}

func (w *fazeStore) GetAppStateSyncKey(_ context.Context, id []byte) (*store.AppStateSyncKey, error) {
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

func (w *fazeStore) GetLatestAppStateSyncKeyID(_ context.Context) ([]byte, error) {
	entries, err := w.fzScanDB(bktAppStateKeys)
	if err != nil {
		return nil, err
	}
	var latest []byte
	var latestTS int64
	for _, e := range entries {
		if len(e.Value) == 0 {
			continue
		}
		var sk storedAppStateSyncKey
		if json.Unmarshal(e.Value, &sk) == nil && sk.Timestamp >= latestTS {
			latestTS = sk.Timestamp
			latest = append([]byte(nil), e.Key...)
		}
	}
	return latest, nil
}

func (w *fazeStore) GetAllAppStateSyncKeys(_ context.Context) ([]*store.AppStateSyncKey, error) {
	entries, err := w.fzScanDB(bktAppStateKeys)
	if err != nil {
		return nil, err
	}
	var out []*store.AppStateSyncKey
	for _, e := range entries {
		if len(e.Value) == 0 {
			continue
		}
		var sk storedAppStateSyncKey
		if err := json.Unmarshal(e.Value, &sk); err != nil {
			continue
		}
		out = append(out, &store.AppStateSyncKey{Data: sk.Data, Fingerprint: sk.Fingerprint, Timestamp: sk.Timestamp})
	}
	return out, nil
}

// --- app state versions and mutation MACs ---

func (w *fazeStore) PutAppStateVersion(_ context.Context, name string, version uint64, hash [128]byte) error {
	return w.put(bktAppStateVer, []byte(name), mustJSON(storedAppStateVersion{Version: version, Hash: hash[:]}))
}

func (w *fazeStore) GetAppStateVersion(_ context.Context, name string) (uint64, [128]byte, error) {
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

func (w *fazeStore) DeleteAppStateVersion(_ context.Context, name string) error {
	return w.del(bktAppStateVer, []byte(name))
}

func (w *fazeStore) PutAppStateMutationMACs(_ context.Context, name string, version uint64, mutations []store.AppStateMutationMAC) error {
	return w.update(func(tx *faze.Txn) error {
		// Replace the version's mutations wholesale, as sqlstore does.
		prefix := append([]byte(name), 0)
		var vb [8]byte
		binary.BigEndian.PutUint64(vb[:], version)
		prefix = append(prefix, vb[:]...)
		entries, err := fzScan(tx, bktAppStateMAC)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if bytes.HasPrefix(e.Key, prefix) {
				fzDelete(tx, bktAppStateMAC, e.Key)
			}
		}
		for _, m := range mutations {
			fzSet(tx, bktAppStateMAC, appStateMACKey(name, version, m.IndexMAC), m.ValueMAC)
		}
		return nil
	})
}

func (w *fazeStore) DeleteAppStateMutationMACs(_ context.Context, name string, indexMACs [][]byte) error {
	return w.update(func(tx *faze.Txn) error {
		namePrefix := append([]byte(name), 0)
		entries, err := fzScan(tx, bktAppStateMAC)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !bytes.HasPrefix(e.Key, namePrefix) {
				continue
			}
			// The stored key is name\x00<version 8 bytes><index MAC>;
			// skip the version to compare the MAC itself, across every
			// version, as boltstore does.
			suffix := e.Key[len(namePrefix)+8:]
			for _, im := range indexMACs {
				if bytes.Equal(suffix, im) {
					fzDelete(tx, bktAppStateMAC, e.Key)
					break
				}
			}
		}
		return nil
	})
}

func (w *fazeStore) GetAppStateMutationMAC(_ context.Context, name string, indexMAC []byte) ([]byte, error) {
	namePrefix := append([]byte(name), 0)
	entries, err := w.fzScanDB(bktAppStateMAC)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if bytes.HasPrefix(e.Key, namePrefix) && bytes.Equal(e.Key[len(namePrefix)+8:], indexMAC) {
			return e.Value, nil
		}
	}
	return nil, nil
}

// --- contacts ---

// fzLoadContact and fzSaveContact are the faze shapes of loadContact and
// saveContactTx; boltstore's keep their bolt transaction types.
func fzLoadContact(tx *faze.Txn, user types.JID) (storedContact, bool) {
	raw, err := fzGet(tx, bktContacts, []byte(user.String()))
	if err != nil || raw == nil {
		return storedContact{}, false
	}
	var c storedContact
	if json.Unmarshal(raw, &c) != nil {
		return storedContact{}, false
	}
	return c, true
}

func fzSaveContact(tx *faze.Txn, user types.JID, c storedContact) error {
	fzSet(tx, bktContacts, []byte(user.String()), mustJSON(c))
	return nil
}

func (w *fazeStore) PutPushName(_ context.Context, user types.JID, pushName string) (bool, string, error) {
	var changed bool
	var old string
	err := w.update(func(tx *faze.Txn) error {
		c, _ := fzLoadContact(tx, user)
		old = c.Push
		changed = old != pushName
		c.Push = pushName
		return fzSaveContact(tx, user, c)
	})
	return changed, old, err
}

func (w *fazeStore) PutBusinessName(_ context.Context, user types.JID, businessName string) (bool, string, error) {
	var changed bool
	var old string
	err := w.update(func(tx *faze.Txn) error {
		c, _ := fzLoadContact(tx, user)
		old = c.Business
		changed = old != businessName
		c.Business = businessName
		return fzSaveContact(tx, user, c)
	})
	return changed, old, err
}

func (w *fazeStore) PutContactName(_ context.Context, user types.JID, fullName, firstName string) error {
	return w.update(func(tx *faze.Txn) error {
		c, _ := fzLoadContact(tx, user)
		c.Full, c.First = fullName, firstName
		return fzSaveContact(tx, user, c)
	})
}

func (w *fazeStore) PutAllContactNames(_ context.Context, contacts []store.ContactEntry) error {
	return w.update(func(tx *faze.Txn) error {
		for _, entry := range contacts {
			c, _ := fzLoadContact(tx, entry.JID)
			c.Full, c.First = entry.FullName, entry.FirstName
			if err := fzSaveContact(tx, entry.JID, c); err != nil {
				return err
			}
		}
		return nil
	})
}

func (w *fazeStore) PutManyRedactedPhones(_ context.Context, entries []store.RedactedPhoneEntry) error {
	return w.update(func(tx *faze.Txn) error {
		for _, entry := range entries {
			c, _ := fzLoadContact(tx, entry.JID)
			c.Redacted = entry.RedactedPhone
			if err := fzSaveContact(tx, entry.JID, c); err != nil {
				return err
			}
		}
		return nil
	})
}

func (w *fazeStore) GetContact(_ context.Context, user types.JID) (types.ContactInfo, error) {
	raw, err := w.get(bktContacts, []byte(user.String()))
	if err != nil || raw == nil {
		return types.ContactInfo{}, err
	}
	var c storedContact
	if json.Unmarshal(raw, &c) != nil {
		return types.ContactInfo{}, nil
	}
	return types.ContactInfo{
		Found: true, FirstName: c.First, FullName: c.Full,
		PushName: c.Push, BusinessName: c.Business, RedactedPhone: c.Redacted,
	}, nil
}

func (w *fazeStore) GetAllContacts(_ context.Context) (map[types.JID]types.ContactInfo, error) {
	out := make(map[types.JID]types.ContactInfo)
	entries, err := w.fzScanDB(bktContacts)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		jid, jerr := types.ParseJID(string(e.Key))
		if jerr != nil {
			continue
		}
		var c storedContact
		if json.Unmarshal(e.Value, &c) != nil {
			continue
		}
		out[jid] = types.ContactInfo{
			Found: true, FirstName: c.First, FullName: c.Full,
			PushName: c.Push, BusinessName: c.Business, RedactedPhone: c.Redacted,
		}
	}
	return out, nil
}

// --- chat settings ---

func fzLoadChatSettings(tx *faze.Txn, chat types.JID) storedChatSettings {
	raw, err := fzGet(tx, bktChatSettings, []byte(chat.String()))
	if err != nil || raw == nil {
		return storedChatSettings{}
	}
	var s storedChatSettings
	if json.Unmarshal(raw, &s) != nil {
		return storedChatSettings{}
	}
	return s
}

func fzSaveChatSettings(tx *faze.Txn, chat types.JID, s storedChatSettings) error {
	fzSet(tx, bktChatSettings, []byte(chat.String()), mustJSON(s))
	return nil
}

func (w *fazeStore) PutMutedUntil(_ context.Context, chat types.JID, mutedUntil time.Time) error {
	return w.update(func(tx *faze.Txn) error {
		s := fzLoadChatSettings(tx, chat)
		s.Muted = mutedUntil.Format(time.RFC3339Nano)
		return fzSaveChatSettings(tx, chat, s)
	})
}

func (w *fazeStore) PutPinned(_ context.Context, chat types.JID, pinned bool) error {
	return w.update(func(tx *faze.Txn) error {
		s := fzLoadChatSettings(tx, chat)
		s.Pinned = pinned
		return fzSaveChatSettings(tx, chat, s)
	})
}

func (w *fazeStore) PutArchived(_ context.Context, chat types.JID, archived bool) error {
	return w.update(func(tx *faze.Txn) error {
		s := fzLoadChatSettings(tx, chat)
		s.Archived = archived
		return fzSaveChatSettings(tx, chat, s)
	})
}

func (w *fazeStore) PutWASARootSecretID(_ context.Context, chat types.JID, id types.MessageID) error {
	return w.update(func(tx *faze.Txn) error {
		s := fzLoadChatSettings(tx, chat)
		s.WASA = string(id)
		return fzSaveChatSettings(tx, chat, s)
	})
}

func (w *fazeStore) GetWASARootSecretID(_ context.Context, chat types.JID) (types.MessageID, error) {
	raw, err := w.get(bktChatSettings, []byte(chat.String()))
	if err != nil || raw == nil {
		return types.MessageID(""), err
	}
	var s storedChatSettings
	if json.Unmarshal(raw, &s) != nil {
		return types.MessageID(""), nil
	}
	return types.MessageID(s.WASA), nil
}

func (w *fazeStore) GetChatSettings(_ context.Context, chat types.JID) (types.LocalChatSettings, error) {
	var out types.LocalChatSettings
	raw, err := w.get(bktChatSettings, []byte(chat.String()))
	if err != nil || raw == nil {
		return out, err
	}
	s := storedChatSettings{}
	if json.Unmarshal(raw, &s) != nil {
		return out, nil
	}
	out.Pinned, out.Archived = s.Pinned, s.Archived
	if s.Muted != "" {
		if t, err := time.Parse(time.RFC3339Nano, s.Muted); err == nil {
			out.MutedUntil = t
		}
	}
	out.Found = s.Muted != "" || s.Pinned || s.Archived || s.WASA != ""
	return out, nil
}

// --- message secrets ---

func (w *fazeStore) PutMessageSecrets(_ context.Context, inserts []store.MessageSecretInsert) error {
	return w.update(func(tx *faze.Txn) error {
		for _, ins := range inserts {
			key := append([]byte(ins.Chat.String()), 0)
			key = append(key, []byte(ins.Sender.String())...)
			key = append(key, 0)
			key = append(key, []byte(ins.ID)...)
			fzSet(tx, bktMsgSecrets, key, ins.Secret)
		}
		return nil
	})
}

func (w *fazeStore) PutMessageSecret(_ context.Context, chat, sender types.JID, id types.MessageID, secret []byte) error {
	key := append([]byte(chat.String()), 0)
	key = append(key, []byte(sender.String())...)
	key = append(key, 0)
	key = append(key, []byte(id)...)
	return w.put(bktMsgSecrets, key, secret)
}

func (w *fazeStore) GetMessageSecret(_ context.Context, chat, sender types.JID, id types.MessageID) ([]byte, types.JID, error) {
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

func (w *fazeStore) PutPrivacyTokens(_ context.Context, tokens ...store.PrivacyToken) error {
	return w.update(func(tx *faze.Txn) error {
		for _, t := range tokens {
			val := storedPrivacyToken{Token: t.Token, TS: t.Timestamp.Format(time.RFC3339Nano)}
			if !t.SenderTimestamp.IsZero() {
				val.STS = t.SenderTimestamp.Format(time.RFC3339Nano)
			}
			fzSet(tx, bktPrivacyToks, []byte(t.User.String()), mustJSON(val))
		}
		return nil
	})
}

func (w *fazeStore) GetPrivacyToken(_ context.Context, user types.JID) (*store.PrivacyToken, error) {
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

func (w *fazeStore) DeleteExpiredPrivacyTokens(_ context.Context, cutoff time.Time) (int64, error) {
	var count int64
	err := w.update(func(tx *faze.Txn) error {
		entries, err := fzScan(tx, bktPrivacyToks)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if len(e.Value) == 0 {
				continue
			}
			var pt storedPrivacyToken
			if json.Unmarshal(e.Value, &pt) != nil {
				continue
			}
			stamp := pt.STS
			if stamp == "" {
				stamp = pt.TS
			}
			if t, err := time.Parse(time.RFC3339Nano, stamp); err == nil && t.Before(cutoff) {
				fzDelete(tx, bktPrivacyToks, e.Key)
				count++
			}
		}
		return nil
	})
	return count, err
}

// --- NCT salt ---

func (w *fazeStore) PutNCTSalt(_ context.Context, salt []byte) error {
	return w.put(bktNCTSalt, []byte("salt"), salt)
}

func (w *fazeStore) GetNCTSalt(_ context.Context) ([]byte, error) {
	return w.get(bktNCTSalt, []byte("salt"))
}

func (w *fazeStore) DeleteNCTSalt(_ context.Context) error {
	return w.del(bktNCTSalt, []byte("salt"))
}

// --- buffered and outgoing events ---

func (w *fazeStore) GetBufferedEvent(_ context.Context, ciphertextHash [32]byte) (*store.BufferedEvent, error) {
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

func (w *fazeStore) PutBufferedEvent(_ context.Context, ciphertextHash [32]byte, plaintext []byte, serverTimestamp time.Time) error {
	val := storedBufferedEvent{
		Plaintext: plaintext,
		Insert:    time.Now().Format(time.RFC3339Nano),
		Server:    serverTimestamp.Format(time.RFC3339Nano),
	}
	return w.put(bktBufferedEv, ciphertextHash[:], mustJSON(val))
}

func (w *fazeStore) DoDecryptionTxn(_ context.Context, fn func(context.Context) error) error {
	return fn(context.Background())
}

func (w *fazeStore) ClearBufferedEventPlaintext(_ context.Context, ciphertextHash [32]byte) error {
	return w.update(func(tx *faze.Txn) error {
		raw, err := fzGet(tx, bktBufferedEv, ciphertextHash[:])
		if err != nil || raw == nil {
			return err
		}
		var be storedBufferedEvent
		if json.Unmarshal(raw, &be) != nil {
			return nil
		}
		be.Plaintext = nil
		fzSet(tx, bktBufferedEv, ciphertextHash[:], mustJSON(be))
		return nil
	})
}

func (w *fazeStore) DeleteOldBufferedHashes(_ context.Context) error {
	return w.update(func(tx *faze.Txn) error {
		entries, err := fzScan(tx, bktBufferedEv)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if len(e.Value) == 0 {
				continue
			}
			var be storedBufferedEvent
			if json.Unmarshal(e.Value, &be) == nil {
				if t, err := time.Parse(time.RFC3339Nano, be.Insert); err == nil && time.Since(t) > 24*time.Hour {
					fzDelete(tx, bktBufferedEv, e.Key)
				}
			}
		}
		return nil
	})
}

func (w *fazeStore) GetOutgoingEvent(_ context.Context, chatJID, altChatJID types.JID, id types.MessageID) (string, []byte, error) {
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

func (w *fazeStore) AddOutgoingEvent(_ context.Context, chatJID types.JID, id types.MessageID, format string, plaintext []byte) error {
	val := storedOutgoingEvent{Format: format, Plaintext: plaintext, Stamp: time.Now().Format(time.RFC3339Nano)}
	return w.put(bktOutgoingEv, outgoingEventKey(chatJID, id), mustJSON(val))
}

func (w *fazeStore) DeleteOldOutgoingEvents(_ context.Context) error {
	return w.update(func(tx *faze.Txn) error {
		entries, err := fzScan(tx, bktOutgoingEv)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if len(e.Value) == 0 {
				continue
			}
			var oe storedOutgoingEvent
			if json.Unmarshal(e.Value, &oe) != nil || oe.Stamp == "" {
				continue
			}
			if t, err := time.Parse(time.RFC3339Nano, oe.Stamp); err == nil && time.Since(t) > 7*24*time.Hour {
				fzDelete(tx, bktOutgoingEv, e.Key)
			}
		}
		return nil
	})
}

// --- LID mappings ---

func (w *fazeStore) PutManyLIDMappings(_ context.Context, mappings []store.LIDMapping) error {
	return w.update(func(tx *faze.Txn) error {
		for _, m := range mappings {
			if m.LID.User == "" || m.PN.User == "" || m.LID.User == m.PN.User {
				continue
			}
			pKey := append([]byte{'p', 0}, []byte(m.PN.User)...)
			lKey := append([]byte{'l', 0}, []byte(m.LID.User)...)
			fzSet(tx, bktLIDMap, pKey, []byte(m.LID.User))
			fzSet(tx, bktLIDMap, lKey, []byte(m.PN.User))
		}
		return nil
	})
}

func (w *fazeStore) PutLIDMapping(_ context.Context, lid, jid types.JID) error {
	return w.PutManyLIDMappings(context.Background(), []store.LIDMapping{{LID: lid, PN: jid}})
}

func (w *fazeStore) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	raw, err := w.get(bktLIDMap, append([]byte{'l', 0}, []byte(lid.User)...))
	if err != nil || raw == nil {
		return types.EmptyJID, err
	}
	return types.JID{User: string(raw), Server: types.DefaultUserServer}, nil
}

func (w *fazeStore) GetLIDForPN(_ context.Context, pn types.JID) (types.JID, error) {
	raw, err := w.get(bktLIDMap, append([]byte{'p', 0}, []byte(pn.User)...))
	if err != nil || raw == nil {
		return types.EmptyJID, err
	}
	return types.JID{User: string(raw), Server: types.HiddenUserServer}, nil
}

func (w *fazeStore) GetManyLIDsForPNs(_ context.Context, pns []types.JID) (map[types.JID]types.JID, error) {
	out := make(map[types.JID]types.JID, len(pns))
	for _, pn := range pns {
		v, err := w.get(bktLIDMap, append([]byte{'p', 0}, []byte(pn.User)...))
		if err != nil {
			return nil, err
		}
		if v != nil {
			out[pn] = types.JID{User: string(v), Server: types.HiddenUserServer}
		}
	}
	return out, nil
}

// --- device container ---

// attach wires the store into the device, as sqlstore's initializeDevice
// does.
func (w *fazeStore) attach(device *store.Device) {
	device.SetAllStores(w)
	device.LIDs = w
	device.Container = w
	device.Initialized = true
	device.Log = waLog.Noop
}

// GetFirstDevice loads the stored device, or returns a freshly generated
// one when the store is empty, mirroring sqlstore's GetFirstDevice and
// NewDevice. A fresh device is not persisted until pairing saves it.
func (w *fazeStore) GetFirstDevice(_ context.Context) (*store.Device, error) {
	raw, err := w.get(bktDevice, []byte("device"))
	if err != nil {
		return nil, err
	}
	if raw != nil {
		device, err := decodeDevice(raw)
		if err != nil {
			return nil, err
		}
		w.attach(device)
		return device, nil
	}
	device := &store.Device{
		NoiseKey:       keys.NewKeyPair(),
		IdentityKey:    keys.NewKeyPair(),
		RegistrationID: mathrand.Uint32(),
		AdvSecretKey:   randomBytes(32),
	}
	device.SignedPreKey = device.IdentityKey.CreateSignedPreKey(1)
	w.attach(device)
	return device, nil
}

func (w *fazeStore) PutDevice(_ context.Context, device *store.Device) error {
	if device.ID == nil {
		return ErrDeviceIDMustBeSet
	}
	if err := w.put(bktDevice, []byte("device"), encodeDevice(device)); err != nil {
		return err
	}
	if !device.Initialized {
		w.attach(device)
	}
	return nil
}

func (w *fazeStore) DeleteDevice(_ context.Context, device *store.Device) error {
	if device == nil {
		return nil
	}
	return w.del(bktDevice, []byte("device"))
}

// fzHasDevice reports whether the faze wa namespace already holds a linked
// device, the migration's done marker.
func fzHasDevice(db *faze.DB) (bool, error) {
	_, err := db.Get(sessiondb.WaKey(bktDevice, []byte("device")))
	if errors.Is(err, faze.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}
