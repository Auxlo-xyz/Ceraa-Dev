//go:build !nowhatsapp

package whatsapp

// storetypes.go: the record types and small helpers the whatsapp session
// store shares across backends. The bbolt store was retired; the faze
// store (fazestore.go) and the bolt-to-faze migration (migratefaze.go)
// still use these, so they live here on their own.

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	waAdv "go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/util/keys"
	"google.golang.org/protobuf/proto"
)

// Bucket names, used as faze namespace segments via sessiondb.WaKey.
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

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func senderKeyID(group, user string) []byte {
	return append([]byte(group), append([]byte{0}, []byte(user)...)...)
}

func outgoingEventKey(chat types.JID, id types.MessageID) []byte {
	return append([]byte(chat.String()), append([]byte{0}, []byte(id)...)...)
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

func preKeyIDBytes(id uint32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], id)
	return b[:]
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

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

type storedAppStateSyncKey struct {
	Data        []byte `json:"data"`
	Fingerprint []byte `json:"fp"`
	Timestamp   int64  `json:"ts"`
}

type storedAppStateVersion struct {
	Version uint64 `json:"v"`
	Hash    []byte `json:"h"`
}

type storedContact struct {
	Push     string `json:"push,omitempty"`
	Business string `json:"business,omitempty"`
	First    string `json:"first,omitempty"`
	Full     string `json:"full,omitempty"`
	Redacted string `json:"redacted,omitempty"`
}

type storedChatSettings struct {
	Muted    string `json:"muted,omitempty"`
	Pinned   bool   `json:"pinned,omitempty"`
	Archived bool   `json:"archived,omitempty"`
	WASA     string `json:"wasa,omitempty"`
}

type storedPrivacyToken struct {
	Token []byte `json:"token"`
	TS    string `json:"ts,omitempty"`
	STS   string `json:"sts,omitempty"`
}

type storedBufferedEvent struct {
	Plaintext []byte `json:"p,omitempty"`
	Insert    string `json:"i,omitempty"`
	Server    string `json:"s,omitempty"`
}

type storedOutgoingEvent struct {
	Format    string `json:"f"`
	Plaintext []byte `json:"p,omitempty"`
	Stamp     string `json:"t,omitempty"`
}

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

func encodeDevice(device *store.Device) []byte {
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

func decodeDevice(raw []byte) (*store.Device, error) {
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

// boltBuckets lists every bucket the retired bbolt store used, in the
// order MigrateBoltToFaze walks them.
var boltBuckets = [][]byte{
	bktDevice, bktIdentities, bktSessions, bktPreKeys, bktSenderKeys,
	bktAppStateKeys, bktAppStateVer, bktAppStateMAC, bktContacts,
	bktChatSettings, bktMsgSecrets, bktPrivacyToks, bktNCTSalt,
	bktBufferedEv, bktOutgoingEv, bktLIDMap, bktMeta,
}
