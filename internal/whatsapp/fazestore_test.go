package whatsapp

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	faze "gitlab.com/emperormk01/faze"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func openTestFazeStore(t *testing.T) *fazeStore {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "faze")
	db, err := faze.Open(faze.Options{Dir: dir})
	if err != nil {
		t.Fatalf("open faze: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return openFazeStore(db)
}

func openTestFazeDB(t *testing.T) *faze.DB {
	t.Helper()
	db, err := faze.Open(faze.Options{Dir: filepath.Join(t.TempDir(), "faze")})
	if err != nil {
		t.Fatalf("open faze: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestFazeStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := faze.Open(faze.Options{Dir: filepath.Join(dir, "faze")})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	w := openFazeStore(db)

	device, err := w.GetFirstDevice(ctx)
	if err != nil {
		t.Fatalf("first device: %v", err)
	}
	if device.Sessions == nil || device.Identities == nil || device.LIDs == nil {
		t.Fatal("fresh device is missing its stores")
	}
	device.ID = &types.JID{User: "2348012345678", Server: types.DefaultUserServer}
	if err := device.Save(ctx); err != nil {
		t.Fatalf("save: %v", err)
	}
	noise := *device.NoiseKey.Priv
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, err := faze.Open(faze.Options{Dir: filepath.Join(dir, "faze")})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	w2 := openFazeStore(db2)
	reloaded, err := w2.GetFirstDevice(ctx)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.ID == nil || reloaded.ID.User != "2348012345678" {
		t.Fatalf("device id not restored: %+v", reloaded.ID)
	}
	if reloaded.NoiseKey.Priv == nil || noise != *reloaded.NoiseKey.Priv {
		t.Fatal("noise key not restored")
	}
	if reloaded.SignedPreKey.KeyID != device.SignedPreKey.KeyID {
		t.Fatal("signed prekey not restored")
	}
}

func TestFazeStoreIdentitiesAndSessions(t *testing.T) {
	ctx := context.Background()
	w := openTestFazeStore(t)

	addr := "2348012345678.1"
	var key [32]byte
	for i := range key {
		key[i] = byte(i)
	}
	trusted, err := w.IsTrustedIdentity(ctx, addr, key)
	if err != nil || !trusted {
		t.Fatalf("first use should be trusted: %v %v", trusted, err)
	}
	if err := w.PutIdentity(ctx, addr, key); err != nil {
		t.Fatalf("put identity: %v", err)
	}
	trusted, err = w.IsTrustedIdentity(ctx, addr, key)
	if err != nil || !trusted {
		t.Fatalf("same key should stay trusted: %v %v", trusted, err)
	}
	var rogue [32]byte
	rogue[0] = 9
	if trusted, _ := w.IsTrustedIdentity(ctx, addr, rogue); trusted {
		t.Fatal("different key must not be trusted")
	}

	if err := w.PutSession(ctx, addr, []byte("session-blob")); err != nil {
		t.Fatalf("put session: %v", err)
	}
	if has, _ := w.HasSession(ctx, addr); !has {
		t.Fatal("session should exist")
	}
	many, err := w.GetManySessions(ctx, []string{addr, "999.0"})
	if err != nil || len(many) != 1 || string(many[addr]) != "session-blob" {
		t.Fatalf("get many sessions: %v (%v)", err, many)
	}
	if err := w.PutManySessions(ctx, map[string][]byte{"a.0": []byte("sa"), "b.0": []byte("sb")}); err != nil {
		t.Fatalf("put many sessions: %v", err)
	}
	if has, _ := w.HasSession(ctx, "b.0"); !has {
		t.Fatal("batched session should exist")
	}
	if err := w.DeleteAllSessions(ctx, "2348012345678"); err != nil {
		t.Fatalf("delete all sessions: %v", err)
	}
	if has, _ := w.HasSession(ctx, addr); has {
		t.Fatal("session should be gone")
	}
	if has, _ := w.HasSession(ctx, "a.0"); !has {
		t.Fatal("unrelated session must survive the phone sweep")
	}
}

func TestFazeStorePreKeys(t *testing.T) {
	ctx := context.Background()
	w := openTestFazeStore(t)

	preKeys, err := w.GetOrGenPreKeys(ctx, 3)
	if err != nil {
		t.Fatalf("gen prekeys: %v", err)
	}
	if len(preKeys) != 3 {
		t.Fatalf("want 3 prekeys, got %d", len(preKeys))
	}
	for i, pk := range preKeys {
		if pk.KeyID != uint32(i+1) {
			t.Fatalf("unexpected prekey id %d at index %d", pk.KeyID, i)
		}
	}
	if err := w.MarkPreKeysAsUploaded(ctx, 2); err != nil {
		t.Fatalf("mark uploaded: %v", err)
	}
	if n, _ := w.UploadedPreKeyCount(ctx); n != 2 {
		t.Fatalf("want 2 uploaded, got %d", n)
	}
	more, err := w.GetOrGenPreKeys(ctx, 1)
	if err != nil || len(more) != 1 {
		t.Fatalf("refill: %v (%d)", err, len(more))
	}
	if more[0].KeyID != 3 {
		t.Fatalf("want prekey id 3, got %d", more[0].KeyID)
	}
	got, err := w.GetPreKey(ctx, 2)
	if err != nil || got == nil {
		t.Fatalf("get prekey 2: %v", err)
	}
	if err := w.RemovePreKey(ctx, 2); err != nil {
		t.Fatalf("remove prekey: %v", err)
	}
	if gone, err := w.GetPreKey(ctx, 2); err != nil || gone != nil {
		t.Fatalf("removed prekey still readable: %v %v", gone, err)
	}
}

func TestFazeStoreAppStateKeys(t *testing.T) {
	ctx := context.Background()
	w := openTestFazeStore(t)

	if err := w.PutAppStateSyncKey(ctx, []byte("k1"), store.AppStateSyncKey{Data: []byte("d1"), Timestamp: 10}); err != nil {
		t.Fatalf("put key: %v", err)
	}
	if err := w.PutAppStateSyncKey(ctx, []byte("k2"), store.AppStateSyncKey{Data: []byte("d2"), Timestamp: 20}); err != nil {
		t.Fatalf("put key: %v", err)
	}
	latest, err := w.GetLatestAppStateSyncKeyID(ctx)
	if err != nil || string(latest) != "k2" {
		t.Fatalf("latest key: %q %v", latest, err)
	}
	all, err := w.GetAllAppStateSyncKeys(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("all keys: %v (%d)", err, len(all))
	}
	got, err := w.GetAppStateSyncKey(ctx, []byte("k1"))
	if err != nil || string(got.Data) != "d1" || got.Timestamp != 10 {
		t.Fatalf("get key: %+v %v", got, err)
	}

	var hash [128]byte
	hash[7] = 42
	if err := w.PutAppStateVersion(ctx, "mutTimestamp", 5, hash); err != nil {
		t.Fatalf("put version: %v", err)
	}
	v, h, err := w.GetAppStateVersion(ctx, "mutTimestamp")
	if err != nil || v != 5 || h[7] != 42 {
		t.Fatalf("get version: %d %v", v, err)
	}
	mac := store.AppStateMutationMAC{IndexMAC: []byte("idx"), ValueMAC: []byte("val")}
	if err := w.PutAppStateMutationMACs(ctx, "mutTimestamp", 5, []store.AppStateMutationMAC{mac}); err != nil {
		t.Fatalf("put macs: %v", err)
	}
	// a second version stores alongside the first; the getter returns the
	// first match, the oldest version, exactly as boltstore does
	mac2 := store.AppStateMutationMAC{IndexMAC: []byte("idx"), ValueMAC: []byte("val2")}
	if err := w.PutAppStateMutationMACs(ctx, "mutTimestamp", 6, []store.AppStateMutationMAC{mac2}); err != nil {
		t.Fatalf("put macs v6: %v", err)
	}
	if valueMAC, _ := w.GetAppStateMutationMAC(ctx, "mutTimestamp", []byte("idx")); string(valueMAC) != "val" {
		t.Fatalf("expected oldest version first, as boltstore: %q", valueMAC)
	}
	if err := w.DeleteAppStateMutationMACs(ctx, "mutTimestamp", [][]byte{[]byte("idx")}); err != nil {
		t.Fatalf("delete macs: %v", err)
	}
	if valueMAC, _ := w.GetAppStateMutationMAC(ctx, "mutTimestamp", []byte("idx")); valueMAC != nil {
		t.Fatal("mac should be gone from every version")
	}
}

func TestFazeStoreContactsSettingsLIDs(t *testing.T) {
	ctx := context.Background()
	w := openTestFazeStore(t)

	user := types.JID{User: "2348012345678", Server: types.DefaultUserServer}
	changed, old, err := w.PutPushName(ctx, user, "Trey")
	if err != nil || !changed || old != "" {
		t.Fatalf("first pushname: %v %q %v", changed, old, err)
	}
	changed, old, err = w.PutPushName(ctx, user, "Trey")
	if err != nil || changed || old != "Trey" {
		t.Fatalf("same pushname: %v %q %v", changed, old, err)
	}
	info, err := w.GetContact(ctx, user)
	if err != nil || !info.Found || info.PushName != "Trey" {
		t.Fatalf("contact: %+v %v", info, err)
	}
	if err := w.PutContactName(ctx, user, "Trey Larson", "Trey"); err != nil {
		t.Fatalf("put contact name: %v", err)
	}
	all, err := w.GetAllContacts(ctx)
	if err != nil || len(all) != 1 || all[user].FullName != "Trey Larson" {
		t.Fatalf("all contacts: %v (%+v)", err, all)
	}

	chat := types.JID{User: "12036302@g.us", Server: types.GroupServer}
	if err := w.PutPinned(ctx, chat, true); err != nil {
		t.Fatalf("pin: %v", err)
	}
	settings, err := w.GetChatSettings(ctx, chat)
	if err != nil || !settings.Found || !settings.Pinned {
		t.Fatalf("chat settings: %+v %v", settings, err)
	}

	lid := types.JID{User: "99", Server: types.HiddenUserServer}
	if err := w.PutLIDMapping(ctx, lid, user); err != nil {
		t.Fatalf("lid mapping: %v", err)
	}
	gotLID, err := w.GetLIDForPN(ctx, user)
	if err != nil || gotLID.User != "99" {
		t.Fatalf("lid for pn: %+v %v", gotLID, err)
	}
	gotPN, err := w.GetPNForLID(ctx, lid)
	if err != nil || gotPN.User != "2348012345678" {
		t.Fatalf("pn for lid: %+v %v", gotPN, err)
	}
	many, err := w.GetManyLIDsForPNs(ctx, []types.JID{user, chat})
	if err != nil || len(many) != 1 || many[user].User != "99" {
		t.Fatalf("many lids: %v (%+v)", err, many)
	}
}

func TestFazeStoreMigratePNToLID(t *testing.T) {
	ctx := context.Background()
	w := openTestFazeStore(t)

	pn := types.JID{User: "2348012345678", Server: types.DefaultUserServer}
	lid := types.JID{User: "99", Server: types.HiddenUserServer}
	addr := pn.SignalAddressUser() + ".1"
	lidAddr := lid.SignalAddressUser() + ".1"
	if err := w.PutSession(ctx, addr, []byte("s")); err != nil {
		t.Fatalf("put session: %v", err)
	}
	if err := w.PutIdentity(ctx, addr, [32]byte{}); err != nil {
		t.Fatalf("put identity: %v", err)
	}
	if err := w.MigratePNToLID(ctx, pn, lid); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if has, _ := w.HasSession(ctx, lidAddr); !has {
		t.Fatalf("session should have moved to %s", lidAddr)
	}
	if has, _ := w.HasSession(ctx, addr); has {
		t.Fatal("old pn session should be gone")
	}
}

func TestFazeStoreMessageSecretsAndSenderKeys(t *testing.T) {
	ctx := context.Background()
	w := openTestFazeStore(t)

	chat := types.JID{User: "12036302@g.us", Server: types.GroupServer}
	sender := types.JID{User: "2348012345678", Server: types.DefaultUserServer}
	if err := w.PutMessageSecret(ctx, chat, sender, "MID1", []byte("secret")); err != nil {
		t.Fatalf("put secret: %v", err)
	}
	secret, gotSender, err := w.GetMessageSecret(ctx, chat, sender, "MID1")
	if err != nil || string(secret) != "secret" || gotSender.User != "2348012345678" {
		t.Fatalf("get secret: %q %+v %v", secret, gotSender, err)
	}
	if err := w.PutMessageSecrets(ctx, []store.MessageSecretInsert{
		{Chat: chat, Sender: sender, ID: "MID2", Secret: []byte("s2")},
	}); err != nil {
		t.Fatalf("put secrets batch: %v", err)
	}
	if s, _, err := w.GetMessageSecret(ctx, chat, sender, "MID2"); err != nil || string(s) != "s2" {
		t.Fatalf("get batched secret: %q %v", s, err)
	}
	if err := w.PutSenderKey(ctx, chat.String(), sender.String(), []byte("sk")); err != nil {
		t.Fatalf("put sender key: %v", err)
	}
	sk, err := w.GetSenderKey(ctx, chat.String(), sender.String())
	if err != nil || string(sk) != "sk" {
		t.Fatalf("get sender key: %q %v", sk, err)
	}
}

func TestFazeStorePrivacyTokensAndEvents(t *testing.T) {
	ctx := context.Background()
	w := openTestFazeStore(t)

	user := types.JID{User: "2348012345678", Server: types.DefaultUserServer}
	if err := w.PutPrivacyTokens(ctx, store.PrivacyToken{User: user, Token: []byte("tok")}); err != nil {
		t.Fatalf("put privacy token: %v", err)
	}
	pt, err := w.GetPrivacyToken(ctx, user)
	if err != nil || pt == nil || string(pt.Token) != "tok" {
		t.Fatalf("get privacy token: %+v %v", pt, err)
	}
	n, err := w.DeleteExpiredPrivacyTokens(ctx, time.Now())
	if err != nil || n != 1 {
		t.Fatalf("delete expired: %d %v", n, err)
	}
	if gone, _ := w.GetPrivacyToken(ctx, user); gone != nil {
		t.Fatal("expired token should be gone")
	}

	hash := [32]byte{1}
	if err := w.PutBufferedEvent(ctx, hash, []byte("plain"), time.Now()); err != nil {
		t.Fatalf("put buffered event: %v", err)
	}
	be, err := w.GetBufferedEvent(ctx, hash)
	if err != nil || be == nil || string(be.Plaintext) != "plain" {
		t.Fatalf("get buffered event: %+v %v", be, err)
	}
	if err := w.ClearBufferedEventPlaintext(ctx, hash); err != nil {
		t.Fatalf("clear plaintext: %v", err)
	}
	if cleared, _ := w.GetBufferedEvent(ctx, hash); cleared != nil && cleared.Plaintext != nil {
		t.Fatal("plaintext should be cleared")
	}
	if err := w.DeleteOldBufferedHashes(ctx); err != nil {
		t.Fatalf("delete old hashes: %v", err)
	}

	if err := w.AddOutgoingEvent(ctx, user, "MID3", "proto", []byte("payload")); err != nil {
		t.Fatalf("add outgoing event: %v", err)
	}
	format, payload, err := w.GetOutgoingEvent(ctx, user, types.EmptyJID, "MID3")
	if err != nil || format != "proto" || string(payload) != "payload" {
		t.Fatalf("get outgoing event: %q %q %v", format, payload, err)
	}
	if err := w.DeleteOldOutgoingEvents(ctx); err != nil {
		t.Fatalf("delete old outgoing events: %v", err)
	}
	if format, _, _ := w.GetOutgoingEvent(ctx, user, types.EmptyJID, "MID3"); format == "" {
		t.Fatal("fresh event must survive the old-event sweep")
	}

	if err := w.PutNCTSalt(ctx, []byte("salt")); err != nil {
		t.Fatalf("put nct salt: %v", err)
	}
	if salt, _ := w.GetNCTSalt(ctx); string(salt) != "salt" {
		t.Fatalf("get nct salt: %q", salt)
	}
	if err := w.DeleteNCTSalt(ctx); err != nil {
		t.Fatalf("delete nct salt: %v", err)
	}
	if salt, _ := w.GetNCTSalt(ctx); salt != nil {
		t.Fatal("nct salt should be gone")
	}
}

func TestMigrateBoltToFaze(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	boltPath := filepath.Join(dir, "session.db")

	// build a bolt store with a paired device and a couple of rows
	bw, err := openBoltStore(ctx, boltPath)
	if err != nil {
		t.Fatalf("open bolt: %v", err)
	}
	device, err := bw.GetFirstDevice(ctx)
	if err != nil {
		t.Fatalf("bolt first device: %v", err)
	}
	device.ID = &types.JID{User: "2348012345678", Server: types.DefaultUserServer}
	if err := device.Save(ctx); err != nil {
		t.Fatalf("bolt save: %v", err)
	}
	if err := bw.PutSession(ctx, "2348012345678.1", []byte("carried")); err != nil {
		t.Fatalf("bolt put session: %v", err)
	}
	var key [32]byte
	key[3] = 7
	if err := bw.PutIdentity(ctx, "2348012345678.1", key); err != nil {
		t.Fatalf("bolt put identity: %v", err)
	}
	if err := bw.Close(); err != nil {
		t.Fatalf("bolt close: %v", err)
	}

	fdb := openTestFazeDB(t)
	stats, err := MigrateBoltToFaze(ctx, boltPath, fdb, false)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if stats.Devices != 1 || stats.Sessions != 1 || stats.Identities != 1 {
		t.Fatalf("migration stats: %+v", stats)
	}
	if has, _ := fzHasDevice(fdb); !has {
		t.Fatal("device should be in faze after migration")
	}

	// the migrated store answers like the bolt one did
	fw := openFazeStore(fdb)
	if v, err := fw.GetSession(ctx, "2348012345678.1"); err != nil || string(v) != "carried" {
		t.Fatalf("carried session: %q %v", v, err)
	}
	trusted, err := fw.IsTrustedIdentity(ctx, "2348012345678.1", key)
	if err != nil || !trusted {
		t.Fatalf("carried identity: %v %v", trusted, err)
	}

	// a second run refuses: the device is already there
	if _, err := MigrateBoltToFaze(ctx, boltPath, fdb, false); err == nil {
		t.Fatal("second migration must refuse")
	}
	// force wipes and re-carries
	if _, err := MigrateBoltToFaze(ctx, boltPath, fdb, true); err != nil {
		t.Fatalf("forced re-migrate: %v", err)
	}
	if v, err := openFazeStore(fdb).GetSession(ctx, "2348012345678.1"); err != nil || string(v) != "carried" {
		t.Fatalf("carried session after force: %q %v", v, err)
	}
}

func TestMigrateBoltToFazeEmpty(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	boltPath := filepath.Join(dir, "session.db")
	bw, err := openBoltStore(ctx, boltPath)
	if err != nil {
		t.Fatalf("open bolt: %v", err)
	}
	if err := bw.Close(); err != nil {
		t.Fatalf("close bolt: %v", err)
	}
	fdb := openTestFazeDB(t)
	stats, err := MigrateBoltToFaze(ctx, boltPath, fdb, false)
	if err != nil {
		t.Fatalf("migrate empty store: %v", err)
	}
	if stats.Devices != 0 {
		t.Fatalf("empty store should migrate nothing: %+v", stats)
	}
	if has, _ := fzHasDevice(fdb); has {
		t.Fatal("no device expected")
	}
}
