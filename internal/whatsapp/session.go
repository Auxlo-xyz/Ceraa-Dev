package whatsapp

import (
	"context"
	"fmt"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
)

// deviceOSName is what the phone lists under Linked devices. The library
// defaults DeviceProps.Os to "whatsmeow", so a link made without this reads
// as the library rather than as Ceraa.
const deviceOSName = "Ceraa"

// openSession loads or creates the persisted device state and returns a
// client for it. The session lives in a single bbolt file; see
// boltstore.go. Auto reconnect keeps its default (on); nothing here
// changes it.
func openSession(ctx context.Context, dbPath string) (*whatsmeow.Client, *waStore, error) {
	// The linked-device label is read from DeviceProps, which is a
	// package-level default set before pairing, so a fresh link is
	// registered as Ceraa instead of the library's own name.
	store.SetOSInfo(deviceOSName, [3]uint32{1, 0, 0})
	w, err := openBoltStore(ctx, dbPath)
	if err != nil {
		return nil, nil, err
	}
	device, err := w.GetFirstDevice(ctx)
	if err != nil {
		_ = w.Close()
		return nil, nil, fmt.Errorf("whatsapp: load device: %w", err)
	}
	return whatsmeow.NewClient(device, nil), w, nil
}
