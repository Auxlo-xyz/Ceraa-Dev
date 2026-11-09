package whatsapp

// migratefaze.go: carries a bbolt session store (boltstore.go) into the
// shared faze session database, so an already-paired device keeps its
// identity instead of re-linking, the way the sqlite-to-bolt migration
// worked. The bolt file is opened read-only and never modified; faze keys
// are wa\x00<bucket>\x00<key>, the same bucket/key pairs the bolt store
// used, so the copy is byte-for-byte.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"ceraa/internal/logger"
	sessiondb "ceraa/internal/sessiondb"
	faze "gitlab.com/emperormk01/faze"
	bolt "go.etcd.io/bbolt"
)

// migrateBatchSize caps each write transaction; the whole store is a few
// megabytes, but small commits keep peak memory flat.
const migrateBatchSize = 1000

// MigrateBoltToFaze copies every bbolt bucket into the faze wa namespace.
// It refuses when the faze side already holds a linked device, unless
// force is set, which wipes the namespace first: the copy is always whole,
// never a partial blend of two stores.
func MigrateBoltToFaze(_ context.Context, boltPath string, db *faze.DB, force bool) (MigrateStats, error) {
	var stats MigrateStats
	has, err := fzHasDevice(db)
	if err != nil {
		return stats, fmt.Errorf("whatsapp: check faze store: %w", err)
	}
	if has && !force {
		return stats, errors.New("whatsapp: faze store already holds a linked device; pass force to re-migrate")
	}
	if has {
		if err := wipeWaNamespace(db); err != nil {
			return stats, fmt.Errorf("whatsapp: wipe faze store for re-migration: %w", err)
		}
	}
	bdb, err := openBoltReadOnly(boltPath)
	if err != nil {
		return stats, err
	}
	defer bdb.Close()

	entries := make([]fzEntry, 0, 4096)
	if err := bdb.View(func(tx *bolt.Tx) error {
		for _, name := range boltBuckets {
			bucket := tx.Bucket(name)
			if bucket == nil {
				continue
			}
			if err := bucket.ForEach(func(k, v []byte) error {
				if k == nil || v == nil {
					return nil
				}
				entries = append(entries, fzEntry{
					Key:   sessiondb.WaKey(name, k),
					Value: append([]byte(nil), v...),
				})
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return stats, fmt.Errorf("whatsapp: read bolt store: %w", err)
	}
	for start := 0; start < len(entries); start += migrateBatchSize {
		end := start + migrateBatchSize
		if end > len(entries) {
			end = len(entries)
		}
		txn := db.NewTxn()
		for _, e := range entries[start:end] {
			txn.Set(e.Key, e.Value)
		}
		if err := txn.Commit(); err != nil {
			txn.Rollback()
			return stats, fmt.Errorf("whatsapp: commit faze migration: %w", err)
		}
	}
	stats = countMigrated(entries)
	return stats, nil
}

// openBoltReadOnly opens the bolt store beside boltPath without ever
// writing to it. openBoltStore falls back to a .bolt suffix for non-bbolt
// files, so both names are tried.
func openBoltReadOnly(boltPath string) (*bolt.DB, error) {
	var lastErr error
	for _, candidate := range []string{boltPath, boltPath + ".bolt"} {
		if _, err := os.Stat(candidate); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("whatsapp: stat bolt store: %w", err)
		}
		db, err := bolt.Open(candidate, 0o600, &bolt.Options{ReadOnly: true, Timeout: 5 * time.Second})
		if err != nil {
			lastErr = err
			continue
		}
		return db, nil
	}
	if lastErr != nil {
		return nil, fmt.Errorf("whatsapp: open bolt store read-only: %w", lastErr)
	}
	return nil, errors.New("whatsapp: no bbolt session store found to migrate")
}

// wipeWaNamespace deletes every wa\x00 key in one pass, for forced
// re-migrations.
func wipeWaNamespace(db *faze.DB) error {
	entries, err := db.Scan([]byte("wa\x00"), []byte("wa\x01"))
	if err != nil {
		return err
	}
	txn := db.NewTxn()
	for _, e := range entries {
		txn.Delete(e.Key)
	}
	if err := txn.Commit(); err != nil {
		txn.Rollback()
		return err
	}
	return nil
}

func countMigrated(entries []fzEntry) MigrateStats {
	var stats MigrateStats
	for _, e := range entries {
		bkt, _, ok := splitWaKey(e.Key)
		if !ok {
			continue
		}
		switch string(bkt) {
		case "device":
			stats.Devices++
		case "identities":
			stats.Identities++
		case "sessions":
			stats.Sessions++
		case "prekeys":
			stats.PreKeys++
		case "senderkeys":
			stats.SenderKeys++
		case "contacts":
			stats.Contacts++
		case "msgsecrets":
			stats.MsgSecrets++
		case "privacytokens":
			stats.PrivacyTokens++
		case "lidmap":
			stats.LIDMappings++
		case "appstatekeys":
			stats.AppStateKeys++
		case "appstatever":
			stats.AppStateVersions++
		case "appstatemac":
			stats.MutationMACs++
		}
	}
	return stats
}

// splitWaKey reads a wa\x00<bucket>\x00<key> key back into its parts.
func splitWaKey(key []byte) (bkt, rest []byte, ok bool) {
	prefix := []byte("wa\x00")
	if !bytes.HasPrefix(key, prefix) {
		return nil, nil, false
	}
	body := key[len(prefix):]
	sep := bytes.IndexByte(body, 0)
	if sep < 0 {
		return nil, nil, false
	}
	return body[:sep], body[sep+1:], true
}

// ensureBoltMigrated carries a bbolt store into faze exactly once: when the
// shared database holds no linked device and a bolt file exists beside
// dbPath. A fresh install has neither, and does nothing.
func ensureBoltMigrated(ctx context.Context, dbPath string, fdb *faze.DB) error {
	has, err := fzHasDevice(fdb)
	if err != nil || has {
		return err
	}
	found := false
	for _, candidate := range []string{dbPath, dbPath + ".bolt"} {
		if _, serr := os.Stat(candidate); serr == nil {
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	stats, err := MigrateBoltToFaze(ctx, dbPath, fdb, false)
	if err != nil {
		return fmt.Errorf("whatsapp: migrate bolt store to faze: %w", err)
	}
	logger.Info(fmt.Sprintf(
		"whatsapp: migrated bbolt store to faze devices=%d identities=%d sessions=%d prekeys=%d senderkeys=%d contacts=%d msgsecrets=%d privacytokens=%d lidmappings=%d appstatekeys=%d appstateversions=%d mutationmacs=%d",
		stats.Devices, stats.Identities, stats.Sessions, stats.PreKeys,
		stats.SenderKeys, stats.Contacts, stats.MsgSecrets, stats.PrivacyTokens,
		stats.LIDMappings, stats.AppStateKeys, stats.AppStateVersions, stats.MutationMACs))
	return nil
}
