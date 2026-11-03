package whatsapp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	_ "modernc.org/sqlite"

	bolt "go.etcd.io/bbolt"
	waAdv "go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/util/keys"
)

// MigrateStats reports how many rows of each kind were carried over.
type MigrateStats struct {
	Devices, Identities, Sessions, PreKeys, SenderKeys int
	Contacts, MsgSecrets, PrivacyTokens, LIDMappings   int
	AppStateKeys, AppStateVersions, MutationMACs       int
}

// MigrateSQLiteToBolt copies a whatsmeow sqlite session store (the store
// ceraa used before the bbolt switch) into a bbolt store file, so an
// already-paired device keeps its identity instead of re-linking. The
// sqlite file is opened read-only and never modified. If the target bolt
// file already holds a device, the migration refuses unless force is set.
func MigrateSQLiteToBolt(ctx context.Context, sqlitePath, boltPath string, force bool) (MigrateStats, error) {
	var stats MigrateStats
	if _, err := os.Stat(sqlitePath); err != nil {
		return stats, fmt.Errorf("whatsapp: sqlite store not found: %w", err)
	}
	if !force {
		db, err := bolt.Open(boltPath, 0o600, &bolt.Options{Timeout: 5 * time.Second})
		if err != nil {
			return stats, fmt.Errorf("whatsapp: cannot open target store: %w", err)
		}
		has := false
		_ = db.View(func(tx *bolt.Tx) error {
			b := tx.Bucket(bktDevice)
			if b != nil && b.Get([]byte("device")) != nil {
				has = true
			}
			return nil
		})
		if err := db.Close(); err != nil {
			return stats, err
		}
		if has {
			return stats, errors.New("whatsapp: target store already holds a device; pass force to overwrite")
		}
	}

	sqlDB, err := sql.Open("sqlite", "file:"+sqlitePath+"?mode=ro")
	if err != nil {
		return stats, fmt.Errorf("whatsapp: cannot open sqlite store: %w", err)
	}
	defer sqlDB.Close()
	var one int
	if err := sqlDB.QueryRowContext(ctx, "SELECT 1 FROM whatsmeow_device LIMIT 1").Scan(&one); err != nil {
		return stats, fmt.Errorf("whatsapp: not a whatsmeow sqlite store: %w", err)
	}

	w, err := openBoltStore(ctx, boltPath)
	if err != nil {
		return stats, err
	}
	defer w.Close()

	// --- device ---
	devRows, err := sqlDB.QueryContext(ctx, `SELECT jid, lid, registration_id, noise_key, identity_key,
		signed_pre_key, signed_pre_key_id, signed_pre_key_sig, adv_key, adv_details,
		adv_account_sig, adv_account_sig_key, adv_device_sig, platform, business_name,
		push_name, lid_migration_ts, companion_meta_nonce FROM whatsmeow_device`)
	if err != nil {
		return stats, err
	}
	defer devRows.Close()
	for devRows.Next() {
		var jid, lid string
		var regID, spkID sql.NullInt64
		var noisePriv, identPriv, spkPriv, spkSig, advKey, advDetails, advSig, advSigKey, advDevSig []byte
		var platform, business, push, nonce sql.NullString
		var lidTS sql.NullInt64
		if err := devRows.Scan(&jid, &lid, &regID, &noisePriv, &identPriv, &spkPriv, &spkID, &spkSig,
			&advKey, &advDetails, &advSig, &advSigKey, &advDevSig, &platform, &business, &push, &lidTS, &nonce); err != nil {
			return stats, err
		}
		if len(noisePriv) != 32 || len(identPriv) != 32 || len(spkPriv) != 32 || len(spkSig) != 64 {
			return stats, errors.New("whatsapp: device row has invalid key lengths")
		}
		devID, err := types.ParseJID(jid)
		if err != nil {
			return stats, fmt.Errorf("whatsapp: bad device jid %q: %w", jid, err)
		}
		dev := &store.Device{
			ID:                    &devID,
			LID:                   parseOrNullJID(lid),
			RegistrationID:        uint32(regID.Int64),
			AdvSecretKey:          advKey,
			Platform:              platform.String,
			BusinessName:          business.String,
			PushName:              push.String,
			LIDMigrationTimestamp: lidTS.Int64,
			CompanionMetaNonce:    nonce.String,
		}
		dev.NoiseKey = keys.NewKeyPairFromPrivateKey(*(*[32]byte)(noisePriv))
		dev.IdentityKey = keys.NewKeyPairFromPrivateKey(*(*[32]byte)(identPriv))
		dev.SignedPreKey = &keys.PreKey{
			KeyPair:   *keys.NewKeyPairFromPrivateKey(*(*[32]byte)(spkPriv)),
			KeyID:     uint32(spkID.Int64),
			Signature: (*[64]byte)(spkSig),
		}
		dev.Account = &waAdv.ADVSignedDeviceIdentity{
			Details:             advDetails,
			AccountSignature:    advSig,
			AccountSignatureKey: advSigKey,
			DeviceSignature:     advDevSig,
		}
		if err := w.PutDevice(ctx, dev); err != nil {
			return stats, err
		}
		stats.Devices++
	}
	if err := devRows.Err(); err != nil {
		return stats, err
	}
	devRows.Close()

	// --- identities, sessions, prekeys, sender keys, contacts: one write ---
	type idRow struct {
		addr string
		key  []byte
	}
	type sessRow struct {
		addr string
		data []byte
	}
	type pkRow struct {
		id       uint32
		priv     []byte
		uploaded bool
	}
	type skRow struct {
		group, user string
		data        []byte
	}
	type ctRow struct {
		jid string
		c   storedContact
	}
	var ids []idRow
	var sess []sessRow
	var pks []pkRow
	var sks []skRow
	var cts []ctRow

	idRows, err := sqlDB.QueryContext(ctx, `SELECT their_id, identity FROM whatsmeow_identity_keys`)
	if err != nil {
		return stats, err
	}
	defer idRows.Close()
	for idRows.Next() {
		var r idRow
		if err := idRows.Scan(&r.addr, &r.key); err != nil {
			return stats, err
		}
		ids = append(ids, r)
	}
	idRows.Close()
	if err := idRows.Err(); err != nil {
		return stats, err
	}

	sessRows, err := sqlDB.QueryContext(ctx, `SELECT their_id, session FROM whatsmeow_sessions`)
	if err != nil {
		return stats, err
	}
	defer sessRows.Close()
	for sessRows.Next() {
		var r sessRow
		if err := sessRows.Scan(&r.addr, &r.data); err != nil {
			return stats, err
		}
		sess = append(sess, r)
	}
	sessRows.Close()
	if err := sessRows.Err(); err != nil {
		return stats, err
	}

	pkRows, err := sqlDB.QueryContext(ctx, `SELECT key_id, key, uploaded FROM whatsmeow_pre_keys`)
	if err != nil {
		return stats, err
	}
	defer pkRows.Close()
	for pkRows.Next() {
		var id int64
		var r pkRow
		var up int64
		if err := pkRows.Scan(&id, &r.priv, &up); err != nil {
			return stats, err
		}
		r.id, r.uploaded = uint32(id), up != 0
		if len(r.priv) != 32 {
			return stats, fmt.Errorf("whatsapp: prekey %d has invalid length", id)
		}
		pks = append(pks, r)
	}
	pkRows.Close()
	if err := pkRows.Err(); err != nil {
		return stats, err
	}

	skRows, err := sqlDB.QueryContext(ctx, `SELECT chat_id, sender_id, sender_key FROM whatsmeow_sender_keys`)
	if err != nil {
		return stats, err
	}
	defer skRows.Close()
	for skRows.Next() {
		var r skRow
		if err := skRows.Scan(&r.group, &r.user, &r.data); err != nil {
			return stats, err
		}
		sks = append(sks, r)
	}
	skRows.Close()
	if err := skRows.Err(); err != nil {
		return stats, err
	}

	ctRows, err := sqlDB.QueryContext(ctx, `SELECT their_jid, first_name, full_name, push_name, business_name, redacted_phone FROM whatsmeow_contacts`)
	if err != nil {
		return stats, err
	}
	defer ctRows.Close()
	for ctRows.Next() {
		var r ctRow
		var first, full, push, biz, red sql.NullString
		if err := ctRows.Scan(&r.jid, &first, &full, &push, &biz, &red); err != nil {
			return stats, err
		}
		r.c = storedContact{First: first.String, Full: full.String, Push: push.String, Business: biz.String, Redacted: red.String}
		cts = append(cts, r)
	}
	ctRows.Close()
	if err := ctRows.Err(); err != nil {
		return stats, err
	}

	if err := w.db.Update(func(tx *bolt.Tx) error {
		for _, r := range ids {
			if err := tx.Bucket(bktIdentities).Put([]byte(r.addr), r.key); err != nil {
				return err
			}
		}
		for _, r := range sess {
			if err := tx.Bucket(bktSessions).Put([]byte(r.addr), r.data); err != nil {
				return err
			}
		}
		for _, r := range pks {
			pair := keys.NewKeyPairFromPrivateKey(*(*[32]byte)(r.priv))
			if err := tx.Bucket(bktPreKeys).Put(preKeyIDBytes(r.id), encodePreKey(&keys.PreKey{KeyPair: *pair}, r.uploaded)); err != nil {
				return err
			}
		}
		for _, r := range sks {
			if err := tx.Bucket(bktSenderKeys).Put(senderKeyID(r.group, r.user), r.data); err != nil {
				return err
			}
		}
		for _, r := range cts {
			if err := tx.Bucket(bktContacts).Put([]byte(r.jid), mustJSON(r.c)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return stats, err
	}
	stats.Identities, stats.Sessions, stats.PreKeys, stats.SenderKeys, stats.Contacts = len(ids), len(sess), len(pks), len(sks), len(cts)

	// --- message secrets, batched ---
	secRows, err := sqlDB.QueryContext(ctx, `SELECT chat_jid, sender_jid, message_id, key FROM whatsmeow_message_secrets`)
	if err != nil {
		return stats, err
	}
	defer secRows.Close()
	var batch []store.MessageSecretInsert
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := w.PutMessageSecrets(ctx, batch); err != nil {
			return err
		}
		stats.MsgSecrets += len(batch)
		batch = batch[:0]
		return nil
	}
	for secRows.Next() {
		var ins store.MessageSecretInsert
		if err := secRows.Scan(&ins.Chat, &ins.Sender, &ins.ID, &ins.Secret); err != nil {
			return stats, err
		}
		batch = append(batch, ins)
		if len(batch) >= 500 {
			if err := flush(); err != nil {
				return stats, err
			}
		}
	}
	secRows.Close()
	if err := secRows.Err(); err != nil {
		return stats, err
	}
	if err := flush(); err != nil {
		return stats, err
	}

	// --- privacy tokens ---
	tokRows, err := sqlDB.QueryContext(ctx, `SELECT their_jid, token, timestamp, sender_timestamp FROM whatsmeow_privacy_tokens`)
	if err != nil {
		return stats, err
	}
	defer tokRows.Close()
	var toks []store.PrivacyToken
	for tokRows.Next() {
		var jid string
		var t store.PrivacyToken
		var ts, sts sql.NullInt64
		if err := tokRows.Scan(&jid, &t.Token, &ts, &sts); err != nil {
			return stats, err
		}
		t.User = parseOrNullJID(jid)
		t.Timestamp = time.Unix(ts.Int64, 0)
		if sts.Valid && sts.Int64 != 0 {
			t.SenderTimestamp = time.Unix(sts.Int64, 0)
		}
		toks = append(toks, t)
	}
	tokRows.Close()
	if err := tokRows.Err(); err != nil {
		return stats, err
	}
	if len(toks) > 0 {
		if err := w.PutPrivacyTokens(ctx, toks...); err != nil {
			return stats, err
		}
		stats.PrivacyTokens = len(toks)
	}

	// --- lid mappings ---
	lidRows, err := sqlDB.QueryContext(ctx, `SELECT lid, pn FROM whatsmeow_lid_map`)
	if err != nil {
		return stats, err
	}
	defer lidRows.Close()
	var maps []store.LIDMapping
	for lidRows.Next() {
		var lid, pn string
		if err := lidRows.Scan(&lid, &pn); err != nil {
			return stats, err
		}
		if lid == "" || pn == "" || lid == pn {
			continue
		}
		maps = append(maps, store.LIDMapping{LID: types.JID{User: lid}, PN: types.JID{User: pn}})
	}
	lidRows.Close()
	if err := lidRows.Err(); err != nil {
		return stats, err
	}
	if len(maps) > 0 {
		if err := w.PutManyLIDMappings(ctx, maps); err != nil {
			return stats, err
		}
		stats.LIDMappings = len(maps)
	}

	// --- app state sync keys ---
	askRows, err := sqlDB.QueryContext(ctx, `SELECT key_id, key_data, timestamp, fingerprint FROM whatsmeow_app_state_sync_keys`)
	if err != nil {
		return stats, err
	}
	defer askRows.Close()
	for askRows.Next() {
		var k store.AppStateSyncKey
		var id []byte
		if err := askRows.Scan(&id, &k.Data, &k.Timestamp, &k.Fingerprint); err != nil {
			return stats, err
		}
		if err := w.PutAppStateSyncKey(ctx, id, k); err != nil {
			return stats, err
		}
		stats.AppStateKeys++
	}
	askRows.Close()
	if err := askRows.Err(); err != nil {
		return stats, err
	}

	// --- app state versions + mutation macs ---
	verRows, err := sqlDB.QueryContext(ctx, `SELECT name, version, hash FROM whatsmeow_app_state_version`)
	if err != nil {
		return stats, err
	}
	defer verRows.Close()
	for verRows.Next() {
		var name string
		var ver int64
		var hash []byte
		if err := verRows.Scan(&name, &ver, &hash); err != nil {
			return stats, err
		}
		var h [128]byte
		copy(h[:], hash)
		if err := w.PutAppStateVersion(ctx, name, uint64(ver), h); err != nil {
			return stats, err
		}
		stats.AppStateVersions++
	}
	verRows.Close()
	if err := verRows.Err(); err != nil {
		return stats, err
	}

	macRows, err := sqlDB.QueryContext(ctx, `SELECT name, version, index_mac, value_mac FROM whatsmeow_app_state_mutation_macs`)
	if err != nil {
		return stats, err
	}
	defer macRows.Close()
	type macGroup struct {
		name string
		ver  uint64
		macs []store.AppStateMutationMAC
	}
	groups := map[string]*macGroup{}
	var order []string
	for macRows.Next() {
		var name string
		var ver int64
		var m store.AppStateMutationMAC
		if err := macRows.Scan(&name, &ver, &m.IndexMAC, &m.ValueMAC); err != nil {
			return stats, err
		}
		key := name + "/" + fmt.Sprint(ver)
		g, ok := groups[key]
		if !ok {
			g = &macGroup{name: name, ver: uint64(ver)}
			groups[key] = g
			order = append(order, key)
		}
		g.macs = append(g.macs, m)
	}
	macRows.Close()
	if err := macRows.Err(); err != nil {
		return stats, err
	}
	for _, k := range order {
		g := groups[k]
		if err := w.PutAppStateMutationMACs(ctx, g.name, g.ver, g.macs); err != nil {
			return stats, err
		}
		stats.MutationMACs += len(g.macs)
	}
	return stats, nil
}

func parseOrNullJID(s string) types.JID {
	j, err := types.ParseJID(s)
	if err != nil {
		return types.EmptyJID
	}
	return j
}
