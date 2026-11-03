package whatsapp

import (
	"context"
	"fmt"

	sessiondb "ceraa/internal/sessiondb"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
)

// deviceOSName is what the phone lists under Linked devices. The library
// defaults DeviceProps.Os to "whatsmeow", so a link made without this reads
// as the library rather than as Ceraa.
const deviceOSName = "Ceraa"

// openSession loads or creates the persisted device state and returns a
// client for it. The session lives in the shared faze session database
// (internal/sessiondb) under the wa namespace; see fazestore.go. A bbolt
// store left behind by an older build is migrated in on first open, so the
// device keeps its identity with no re-pair. Auto reconnect keeps its
// default (on); nothing here changes it.
func openSession(ctx context.Context, dbPath string) (*whatsmeow.Client, *fazeStore, error) {
	// The linked-device label is read from DeviceProps, which is a
	// package-level default set before pairing, so a fresh link is
	// registered as Ceraa instead of the library's own name.
	store.SetOSInfo(deviceOSName, [3]uint32{1, 0, 0})
	fdb, err := sessiondb.DB()
	if err != nil {
		return nil, nil, fmt.Errorf("whatsapp: open session db: %w", err)
	}
	if err := ensureBoltMigrated(ctx, dbPath, fdb); err != nil {
		return nil, nil, err
	}
	w := openFazeStore(fdb)
	device, err := w.GetFirstDevice(ctx)
	if err != nil {
		_ = w.Close()
		return nil, nil, fmt.Errorf("whatsapp: load device: %w", err)
	}
	return whatsmeow.NewClient(device, nil), w, nil
}
