package whatsapp

import "errors"

// MigrateStats reports how many rows of each kind were carried over. The
// sqlite-to-bolt migration went with the retired bbolt store; the type
// stays because MigrateBoltToFaze reports in it.
type MigrateStats struct {
	Devices, Identities, Sessions, PreKeys, SenderKeys int
	Contacts, MsgSecrets, PrivacyTokens, LIDMappings   int
	AppStateKeys, AppStateVersions, MutationMACs       int
}

// ErrDeviceIDMustBeSet matches sqlstore's rule: nothing is stored before
// the device knows its own JID.
var ErrDeviceIDMustBeSet = errors.New("device JID must be known before storing")
