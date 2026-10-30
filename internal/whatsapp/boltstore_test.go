package whatsapp

import (
	"context"
	"path/filepath"
	"testing"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func openTestStore(t *testing.T) *waStore {
	t.Helper()
	w, err := openBoltStore(context.Background(), filepath.Join(t.TempDir(), "session.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return w
}

func TestBoltStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	w, err := openBoltStore(context.Background(), filepath.Join(dir, "session.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer w.Close()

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
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	w2, err := openBoltStore(context.Background(), filepath.Join(dir, "session.db"))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer w2.Close()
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

func TestBoltStoreIdentitiesAndSessions(t *testing.T) {
	ctx := context.Background()
	w := openTestStore(t)
	defer w.Close()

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
	if err := w.DeleteAllSessions(ctx, "2348012345678"); err != nil {
		t.Fatalf("delete all sessions: %v", err)
	}
	if has, _ := w.HasSession(ctx, addr); has {
		t.Fatal("session should be gone")
	}
}

func TestBoltStorePreKeys(t *testing.T) {
	ctx := context.Background()
	w := openTestStore(t)
	defer w.Close()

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
	// the remaining unuploaded key (id 3) is returned first, as sqlstore does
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
}

func TestBoltStoreAppStateKeys(t *testing.T) {
	ctx := context.Background()
	w := openTestStore(t)
	defer w.Close()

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

	// app state version + mutation MACs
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
	valueMAC, err := w.GetAppStateMutationMAC(ctx, "mutTimestamp", []byte("idx"))
	if err != nil || string(valueMAC) != "val" {
		t.Fatalf("get mac: %q %v", valueMAC, err)
	}
	if err := w.DeleteAppStateMutationMACs(ctx, "mutTimestamp", [][]byte{[]byte("idx")}); err != nil {
		t.Fatalf("delete macs: %v", err)
	}
	if valueMAC, _ = w.GetAppStateMutationMAC(ctx, "mutTimestamp", []byte("idx")); valueMAC != nil {
		t.Fatal("mac should be gone")
	}
}

func TestBoltStoreContactsSettingsLIDs(t *testing.T) {
	ctx := context.Background()
	w := openTestStore(t)
	defer w.Close()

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
}

func TestBoltStoreMigratePNToLID(t *testing.T) {
	ctx := context.Background()
	w := openTestStore(t)
	defer w.Close()

	pn := types.JID{User: "2348012345678", Server: types.DefaultUserServer}
	lid := types.JID{User: "99", Server: types.HiddenUserServer}
	// whatsmeow addresses a session as <SignalAddressUser>.<device>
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

func TestBoltStoreMessageSecretsAndSenderKeys(t *testing.T) {
	ctx := context.Background()
	w := openTestStore(t)
	defer w.Close()

	chat := types.JID{User: "12036302@g.us", Server: types.GroupServer}
	sender := types.JID{User: "2348012345678", Server: types.DefaultUserServer}
	if err := w.PutMessageSecret(ctx, chat, sender, "MID1", []byte("secret")); err != nil {
		t.Fatalf("put secret: %v", err)
	}
	secret, gotSender, err := w.GetMessageSecret(ctx, chat, sender, "MID1")
	if err != nil || string(secret) != "secret" || gotSender.User != "2348012345678" {
		t.Fatalf("get secret: %q %+v %v", secret, gotSender, err)
	}
	if err := w.PutSenderKey(ctx, chat.String(), sender.String(), []byte("sk")); err != nil {
		t.Fatalf("put sender key: %v", err)
	}
	sk, err := w.GetSenderKey(ctx, chat.String(), sender.String())
	if err != nil || string(sk) != "sk" {
		t.Fatalf("get sender key: %q %v", sk, err)
	}
}
