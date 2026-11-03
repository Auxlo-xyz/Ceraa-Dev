package whatsapp

import (
	"context"
	"crypto/rand"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"go.mau.fi/whatsmeow/util/keys"
)

func migrateFixture(t *testing.T, sqlPath string) {
	t.Helper()
	db, err := sql.Open("sqlite", sqlPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range []string{
		`CREATE TABLE whatsmeow_device (jid TEXT PRIMARY KEY, lid TEXT, facebook_uuid TEXT, registration_id INTEGER, noise_key BLOB, identity_key BLOB, signed_pre_key BLOB, signed_pre_key_id INTEGER, signed_pre_key_sig BLOB, adv_key BLOB, adv_details BLOB, adv_account_sig BLOB, adv_account_sig_key BLOB, adv_device_sig BLOB, platform TEXT, business_name TEXT, push_name TEXT, lid_migration_ts INTEGER, companion_meta_nonce TEXT)`,
		`CREATE TABLE whatsmeow_identity_keys (our_jid TEXT, their_id TEXT, identity BLOB)`,
		`CREATE TABLE whatsmeow_pre_keys (jid TEXT, key_id INTEGER, key BLOB, uploaded INTEGER)`,
		`CREATE TABLE whatsmeow_sessions (our_jid TEXT, their_id TEXT, session BLOB)`,
		`CREATE TABLE whatsmeow_sender_keys (our_jid TEXT, chat_id TEXT, sender_id TEXT, sender_key BLOB)`,
		`CREATE TABLE whatsmeow_app_state_sync_keys (jid TEXT, key_id BLOB, key_data BLOB, timestamp INTEGER, fingerprint BLOB)`,
		`CREATE TABLE whatsmeow_app_state_version (jid TEXT, name TEXT, version INTEGER, hash BLOB)`,
		`CREATE TABLE whatsmeow_app_state_mutation_macs (jid TEXT, name TEXT, version INTEGER, index_mac BLOB, value_mac BLOB)`,
		`CREATE TABLE whatsmeow_contacts (our_jid TEXT, their_jid TEXT, first_name TEXT, full_name TEXT, push_name TEXT, business_name TEXT, redacted_phone TEXT)`,
		`CREATE TABLE whatsmeow_message_secrets (our_jid TEXT, chat_jid TEXT, sender_jid TEXT, message_id TEXT, key BLOB)`,
		`CREATE TABLE whatsmeow_privacy_tokens (our_jid TEXT, their_jid TEXT, token BLOB, timestamp INTEGER, sender_timestamp INTEGER)`,
		`CREATE TABLE whatsmeow_lid_map (lid TEXT, pn TEXT)`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	noise, ident, spk, pk := keys.NewKeyPair(), keys.NewKeyPair(), keys.NewKeyPair(), keys.NewKeyPair()
	adv := make([]byte, 32)
	sig := make([]byte, 64)
	sigKey := make([]byte, 32)
	rand.Read(adv)
	rand.Read(sig)
	rand.Read(sigKey)
	if _, err := db.Exec(`INSERT INTO whatsmeow_device (jid, lid, facebook_uuid, registration_id, noise_key, identity_key, signed_pre_key, signed_pre_key_id, signed_pre_key_sig, adv_key, adv_details, adv_account_sig, adv_account_sig_key, adv_device_sig, platform, business_name, push_name, lid_migration_ts, companion_meta_nonce)
		VALUES ('15551234567:9@s.whatsapp.net', '83314262155432:9@lid', NULL, 568616627, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, 'android', '', 'Auxlo XYZ', 0, '')`,
		noise.Priv[:], ident.Priv[:], spk.Priv[:], sig, adv, []byte("details"), sig, sigKey, sig); err != nil {
		t.Fatal(err)
	}
	seed := [][]any{
		{"whatsmeow_identity_keys", "15551234567:9@s.whatsapp.net", "83314262155432_1:0", ident.Pub[:]},
		{"whatsmeow_sessions", "15551234567:9@s.whatsapp.net", "83314262155432_1:0", []byte(`{"AliceKey":1}`)},
		{"whatsmeow_pre_keys", "15551234567:9@s.whatsapp.net", 4, pk.Priv[:], 1},
		{"whatsmeow_sender_keys", "15551234567:9@s.whatsapp.net", "120363424757897774@g.us", "249516796162062_1:0", noise.Pub[:]},
		{"whatsmeow_contacts", "15551234567:9@s.whatsapp.net", "2347034215810@s.whatsapp.net", "", "My Number", "Emperor M.K", "", nil},
		{"whatsmeow_message_secrets", "15551234567:9@s.whatsapp.net", "193471331729523@lid", "193471331729523@lid", "ACB65ADD9E219F72A063FB03384310CB", adv},
		{"whatsmeow_privacy_tokens", "15551234567:9@s.whatsapp.net", "217871477121058@lid", adv, 1792229543, nil},
		{"whatsmeow_lid_map", "83314262155432", "15551234567"},
	}
	for _, row := range seed {
		table := row[0].(string)
		placeholders := ""
		vals := make([]any, 0, len(row)-1)
		for i, v := range row[1:] {
			if i > 0 {
				placeholders += ","
			}
			placeholders += "?"
			vals = append(vals, v)
		}
		if _, err := db.Exec("INSERT INTO "+table+" VALUES ("+placeholders+")", vals...); err != nil {
			t.Fatal(err)
		}
	}
	ask := make([]byte, 6)
	rand.Read(ask)
	fp := make([]byte, 12)
	rand.Read(fp)
	h128 := make([]byte, 128)
	rand.Read(h128)
	idx := make([]byte, 32)
	rand.Read(idx)
	if _, err := db.Exec(`INSERT INTO whatsmeow_app_state_sync_keys VALUES ('15551234567:9@s.whatsapp.net', ?, ?, 1792220672228, ?)`, ask, adv, fp); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO whatsmeow_app_state_version VALUES ('15551234567:9@s.whatsapp.net', 'critical_block', 1, ?)`, h128); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO whatsmeow_app_state_mutation_macs VALUES ('15551234567:9@s.whatsapp.net', 'critical_block', 1, ?, ?)`, idx, adv); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateSQLiteToBolt(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sqlPath := filepath.Join(dir, "whatsapp.db")
	boltPath := filepath.Join(dir, "whatsapp.db.bolt")
	migrateFixture(t, sqlPath)

	stats, err := MigrateSQLiteToBolt(ctx, sqlPath, boltPath, false)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if stats.Devices != 1 || stats.Identities != 1 || stats.Sessions != 1 || stats.PreKeys != 1 ||
		stats.SenderKeys != 1 || stats.Contacts != 1 || stats.MsgSecrets != 1 || stats.PrivacyTokens != 1 ||
		stats.LIDMappings != 1 || stats.AppStateKeys != 1 || stats.AppStateVersions != 1 || stats.MutationMACs != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	w, err := openBoltStore(ctx, boltPath)
	if err != nil {
		t.Fatal(err)
	}
	dev, err := w.GetFirstDevice(ctx)
	if err != nil || dev.ID == nil {
		t.Fatalf("device: %v %v", dev, err)
	}
	if dev.ID.String() != "15551234567:9@s.whatsapp.net" || dev.PushName != "Auxlo XYZ" || dev.RegistrationID != 568616627 || dev.Account == nil {
		t.Fatalf("device round-trip wrong: id=%s push=%q reg=%d account=%v", dev.ID, dev.PushName, dev.RegistrationID, dev.Account != nil)
	}
	if n, _ := w.UploadedPreKeyCount(ctx); n != 1 {
		t.Fatalf("uploaded prekeys: %d", n)
	}
	if s, _ := w.GetSession(ctx, "83314262155432_1:0"); len(s) == 0 {
		t.Fatal("session missing")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	_, refuseErr := MigrateSQLiteToBolt(ctx, sqlPath, boltPath, false)
	if refuseErr == nil {
		t.Fatal("expected refusal on a store that already holds a device")
	}
	if !strings.Contains(refuseErr.Error(), "already holds a device") {
		t.Fatalf("unexpected refusal error: %v", refuseErr)
	}
	if _, err := MigrateSQLiteToBolt(ctx, sqlPath, boltPath, true); err != nil {
		t.Fatalf("force re-run: %v", err)
	}
}
