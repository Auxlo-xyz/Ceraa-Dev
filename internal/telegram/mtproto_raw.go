package telegram


import (
"bytes"
"context"
"crypto/rand"
"encoding/base64"
"encoding/binary"
"encoding/json"
"errors"
"fmt"
"io"
"net"
"runtime"
"sync"


bin "ceraa/internal/telegram/tl"
"ceraa/internal/telegram/mtproto"
)


// Layer 232 TL constructor IDs matching the vendored gotd/td schema.
const (
tlLayer = 232


tlInvokeWithLayerID       uint32 = 0xda9b0d0d
tlInvokeWithoutUpdatesID  uint32 = 0xbf9459b7
tlInitConnectionID        uint32 = 0xc1cd5ea9
tlHelpGetConfigID         uint32 = 0xc4f9186b
tlConfigID                uint32 = 0xcc1a241e
tlDCOptionID              uint32 = 0x18b7a10d
tlAuthImportBotAuthID     uint32 = 0x67a3ff2c
tlAuthExportAuthID        uint32 = 0xe5bfffcd
tlAuthExportedAuthID      uint32 = 0xb434e2b8
tlAuthImportAuthID        uint32 = 0xa57a7dad
tlUsersGetUsersID         uint32 = 0xd91a548
tlInputUserSelfID         uint32 = 0xf7c1b13f
tlInputUserID             uint32 = 0xf21158c6
tlUserEmptyID             uint32 = 0xd3bc4b7a
tlUserID                  uint32 = 0xb1b8cc83
tlUploadGetFileID         uint32 = 0xbe5335be
tlUploadFileID            uint32 = 0x96a18d5
tlUploadFileCDNRedirectID uint32 = 0xf18cda44
tlUploadSaveFilePartID    uint32 = 0xb304a621
tlUploadSaveBigFilePartID uint32 = 0xde7b673d
tlMessagesSendMediaID     uint32 = 0x330e77f
tlInputMediaUploadedDocID uint32 = 0x37c9330
tlDocAttrFilenameID       uint32 = 0x15590068
tlInputFileID             uint32 = 0xf52ff27f
tlInputFileBigID          uint32 = 0xfa4f0bb5
tlInputPeerEmptyID        uint32 = 0x7f3b18ea
tlInputPeerChatID         uint32 = 0x35a95cb9
tlInputPeerUserID         uint32 = 0xdde8a54c
tlInputPeerChannelID      uint32 = 0x27bcbbfc
tlInputEncryptedFileLocID uint32 = 0xf5235d55
tlInputSecureFileLocID    uint32 = 0xcbc7ee28
tlInputPhotoFileLocID     uint32 = 0x40181ffe
tlInputDocumentFileLocID  uint32 = 0xbad07584
tlInputPhotoLegacyLocID   uint32 = 0xd83466f3
tlInputPeerPhotoLocID     uint32 = 0x37257e99
tlInputPeerPhotoLegacyID  uint32 = 0x27d69997
tlInputStickerSetThumbID  uint32 = 0x9d84f3db
tlInputStickerThumbLegID  uint32 = 0xdbaeae9
tlInputStickerSetIDID     uint32 = 0x9de7a269
)


var errSessionNotFound = errors.New("session storage: not found")


type rawSessionStorage interface {
LoadSession(ctx context.Context) ([]byte, error)
StoreSession(ctx context.Context, data []byte) error
}


// Session JSON structs mirror gotd/td/session v1 so existing faze entries
// and mtproto.session files continue working without re-authorization.
type rawSessionEnvelope struct {
Version int            `json:"Version"`
Data    rawSessionData `json:"Data"`
}


type rawSessionData struct {
Config    rawSessionConfig `json:"Config"`
DC        int              `json:"DC"`
Addr      string           `json:"Addr"`
AuthKey   []byte           `json:"AuthKey"`
AuthKeyID []byte           `json:"AuthKeyID"`
Salt      int64            `json:"Salt"`
}


type rawSessionConfig struct {
BlockedMode     bool          `json:"BlockedMode"`
ForceTryIpv6    bool          `json:"ForceTryIpv6"`
Date            int           `json:"Date"`
Expires         int           `json:"Expires"`
TestMode        bool          `json:"TestMode"`
ThisDC          int           `json:"ThisDC"`
DCOptions       []rawDCOption `json:"DCOptions"`
DCTxtDomainName string        `json:"DCTxtDomainName"`
TmpSessions     int           `json:"TmpSessions"`
WebfileDCID     int           `json:"WebfileDCID"`
}


type rawDCOption struct {
Flags             bin.Fields `json:"Flags"`
Ipv6              bool       `json:"Ipv6"`
MediaOnly         bool       `json:"MediaOnly"`
TCPObfuscatedOnly bool       `json:"TCPObfuscatedOnly"`
CDN               bool       `json:"CDN"`
Static            bool       `json:"Static"`
ThisPortOnly      bool       `json:"ThisPortOnly"`
ID                int        `json:"ID"`
IPAddress         string     `json:"IPAddress"`
Port              int        `json:"Port"`
Secret            []byte     `json:"Secret"`
}


var prodDCAddrs = map[int]string{
1: "149.154.175.53:443",
2: "149.154.167.41:443",
3: "149.154.175.100:443",
4: "149.154.167.91:443",
5: "91.108.56.191:443",
}


var prodMediaDCAddrs = map[int]string{
2: "149.154.167.222:443",
4: "149.154.166.120:443",
}


type rawClient struct {
appID   int
appHash string
storage rawSessionStorage


mu      sync.Mutex
session rawSessionData
primary *mtproto.Conn
dcConns map[int]*rawDCConn
}


type rawDCConn struct {
conn   *mtproto.Conn
cancel context.CancelFunc
done   chan error
}


func newRawClient(appID int, appHash string, storage rawSessionStorage) *rawClient {
return &rawClient{
        appID:   appID,
        appHash: appHash,
        storage: storage,
        dcConns: make(map[int]*rawDCConn),
}
}


func (c *rawClient) Run(ctx context.Context, fn func(context.Context) error) error {
if err := c.loadSession(ctx); err != nil {
        return err
}
defer c.closeSecondaryConns()


for {
        migrateDC := 0
        err := c.runOnce(ctx, fn, &migrateDC)
        if migrateDC != 0 {
                c.switchPrimaryDC(ctx, migrateDC)
                continue
        }
        return err
}
}


func (c *rawClient) runOnce(ctx context.Context, fn func(context.Context) error, migrateDC *int) error {
c.mu.Lock()
dc := c.session.DC
if dc == 0 {
        dc = 2
        c.session.DC = dc
}
addr := c.session.Addr
if addr == "" {
        addr = c.pickAddrLocked(dc, false)
        c.session.Addr = addr
}
key, err := decodeStoredKey(c.session.AuthKey, c.session.AuthKeyID)
if err != nil {
        key = mtproto.AuthKey{}
        c.session.AuthKey = nil
        c.session.AuthKeyID = nil
        c.session.Salt = 0
}
salt := c.session.Salt
c.mu.Unlock()


connCtx, connCancel := context.WithCancel(ctx)
defer connCancel()


conn := mtproto.New(rawDialer(addr), mtproto.Options{
        DC:   dc,
        Key:  key,
        Salt: salt,
        Handler: rawHandler{
                onSession: func(s mtproto.Session) error {
                        return c.savePrimaryKey(connCtx, dc, addr, s)
                },
        },
})


c.mu.Lock()
c.primary = conn
c.mu.Unlock()
defer func() {
        c.mu.Lock()
        c.primary = nil
        c.mu.Unlock()
}()


var (
        cbDone bool
        cbErr  error
)
runErr := conn.Run(connCtx, func(ctx context.Context) error {
        defer func() {
                cbDone = true
                connCancel()
        }()


        cfg, err := c.initConnection(ctx, conn)
        if err != nil {
                if targetDC, ok := isHomeMigrateError(err); ok && targetDC != dc {
                        *migrateDC = targetDC
                        return nil
                }
                cbErr = fmt.Errorf("init connection: %w", err)
                return cbErr
        }
        c.saveConfig(ctx, dc, addr, cfg)


        cbErr = fn(ctx)
        if targetDC, ok := isHomeMigrateError(cbErr); ok && targetDC != dc {
                *migrateDC = targetDC
                cbErr = nil
                return nil
        }
        return cbErr
})


if *migrateDC != 0 {
        return nil
}
if cbDone {
        return cbErr
}
return runErr
}


func (c *rawClient) ensureBotAuthorized(ctx context.Context, token string) error {
_, _, authed, err := c.getSelfUser(ctx)
if err == nil && authed {
        return nil
}
if err != nil && !isUnauthorizedError(err) {
        return fmt.Errorf("auth status: %w", err)
}
req := rawImportBotAuthReq{
        APIID:   c.appID,
        APIHash: c.appHash,
        Token:   token,
}
var resp rawDiscardDecoder
if err := c.invokePrimary(ctx, &req, &resp); err != nil {
        return fmt.Errorf("bot authorization: %w", err)
}
return nil
}


func (c *rawClient) getSelfUser(ctx context.Context) (int64, int64, bool, error) {
req := rawUsersGetUsersReq{self: true}
var resp rawUsersGetUsersResp
if err := c.invokePrimary(ctx, &req, &resp); err != nil {
        return 0, 0, false, err
}
return resp.id, resp.accessHash, resp.found, nil
}


func (c *rawClient) invokePrimary(ctx context.Context, req bin.Encoder, resp bin.Decoder) error {
c.mu.Lock()
conn := c.primary
c.mu.Unlock()
if conn == nil {
        return errors.New("mtproto: primary connection is not active")
}
return invokeWithFloodWait(ctx, conn, req, resp)
}


func (c *rawClient) invokeDC(ctx context.Context, dcID int, mediaOnly bool, req bin.Encoder, resp bin.Decoder) error {
c.mu.Lock()
primaryDC := c.session.DC
primaryConn := c.primary
c.mu.Unlock()


if dcID == 0 || dcID == primaryDC {
        if primaryConn == nil {
                return errors.New("mtproto: primary connection is not active")
        }
        return invokeWithFloodWait(ctx, primaryConn, req, resp)
}


dcConn, err := c.getOrConnectDC(ctx, dcID, mediaOnly)
if err != nil {
        return err
}
return invokeWithFloodWait(ctx, dcConn, req, resp)
}


func (c *rawClient) getOrConnectDC(ctx context.Context, dcID int, mediaOnly bool) (*mtproto.Conn, error) {
c.mu.Lock()
if existing, ok := c.dcConns[dcID]; ok {
        c.mu.Unlock()
        return existing.conn, nil
}
addr := c.pickAddrLocked(dcID, mediaOnly)
primary := c.primary
c.mu.Unlock()


if addr == "" {
        return nil, fmt.Errorf("mtproto: no address for DC %d", dcID)
}
if primary == nil {
        return nil, errors.New("mtproto: primary connection is not active")
}


var exported rawExportedAuth
if err := invokeWithFloodWait(ctx, primary, &rawExportAuthReq{DCID: dcID}, &exported); err != nil {
        return nil, fmt.Errorf("export authorization for DC %d: %w", dcID, err)
}


connCtx, cancel := context.WithCancel(context.Background())
conn := mtproto.New(rawDialer(addr), mtproto.Options{
        DC: dcID,
})
ready := make(chan error, 1)
done := make(chan error, 1)


go func() {
        err := conn.Run(connCtx, func(ctx context.Context) error {
                if _, err := c.initConnection(ctx, conn); err != nil {
                        ready <- err
                        cancel()
                        return err
                }
                var discard rawDiscardDecoder
                if err := invokeWithFloodWait(ctx, conn, &rawImportAuthReq{
                        ID:    exported.ID,
                        Bytes: exported.Bytes,
                }, &discard); err != nil {
                        ready <- err
                        cancel()
                        return err
                }
                ready <- nil
                <-ctx.Done()
                return ctx.Err()
        })
        done <- err
        close(done)
}()


select {
case err := <-ready:
        if err != nil {
                cancel()
                return nil, fmt.Errorf("connect DC %d: %w", dcID, err)
        }
case <-ctx.Done():
        cancel()
        return nil, ctx.Err()
}


c.mu.Lock()
if existing, ok := c.dcConns[dcID]; ok {
        c.mu.Unlock()
        cancel()
        return existing.conn, nil
}
c.dcConns[dcID] = &rawDCConn{
        conn:   conn,
        cancel: cancel,
        done:   done,
}
c.mu.Unlock()


return conn, nil
}


func (c *rawClient) closeSecondaryConns() {
c.mu.Lock()
conns := c.dcConns
c.dcConns = make(map[int]*rawDCConn)
c.mu.Unlock()


for _, dc := range conns {
        dc.cancel()
        <-dc.done
}
}


func (c *rawClient) initConnection(ctx context.Context, conn *mtproto.Conn) (rawSessionConfig, error) {
req := rawInitConnectionReq{
        APIID:          c.appID,
        DeviceModel:    "Go/" + runtime.Version(),
        SystemVersion:  runtime.GOOS + "/" + runtime.GOARCH,
        AppVersion:     "ceraa/1.0",
        SystemLangCode: "en",
        LangCode:       "en",
}
var cfg rawSessionConfig
if err := invokeWithFloodWait(ctx, conn, &req, &cfg); err != nil {
        return rawSessionConfig{}, err
}
return cfg, nil
}


func (c *rawClient) loadSession(ctx context.Context) error {
if c.storage == nil {
        return nil
}
raw, err := c.storage.LoadSession(ctx)
if errors.Is(err, errSessionNotFound) {
        return nil
}
if err != nil {
        return fmt.Errorf("load session: %w", err)
}
var env rawSessionEnvelope
if err := json.Unmarshal(raw, &env); err != nil {
        return nil
}
if env.Version != 1 {
        return nil
}
c.mu.Lock()
c.session = env.Data
c.mu.Unlock()
return nil
}


func (c *rawClient) savePrimaryKey(ctx context.Context, dc int, addr string, s mtproto.Session) error {
if c.storage == nil {
        return nil
}
key := s.PermKey
if key.Zero() {
        key = s.Key
}
c.mu.Lock()
c.session.DC = dc
c.session.Addr = addr
c.session.Salt = s.Salt
if !key.Zero() {
        c.session.AuthKey = append([]byte(nil), key.Value[:]...)
        c.session.AuthKeyID = append([]byte(nil), key.ID[:]...)
}
snapshot := c.session
c.mu.Unlock()


return c.persistSession(ctx, snapshot)
}


func (c *rawClient) saveConfig(ctx context.Context, dc int, addr string, cfg rawSessionConfig) {
if c.storage == nil {
        return
}
c.mu.Lock()
c.session.Config = cfg
c.session.DC = dc
c.session.Addr = addr
snapshot := c.session
c.mu.Unlock()
_ = c.persistSession(ctx, snapshot)
}


func (c *rawClient) switchPrimaryDC(ctx context.Context, targetDC int) {
c.mu.Lock()
c.session.DC = targetDC
c.session.Addr = c.pickAddrLocked(targetDC, false)
c.session.AuthKey = nil
c.session.AuthKeyID = nil
c.session.Salt = 0
snapshot := c.session
c.mu.Unlock()
_ = c.persistSession(ctx, snapshot)
}


func (c *rawClient) persistSession(ctx context.Context, data rawSessionData) error {
if c.storage == nil {
        return nil
}
buf, err := json.Marshal(rawSessionEnvelope{
        Version: 1,
        Data:    data,
})
if err != nil {
        return err
}
return c.storage.StoreSession(ctx, buf)
}


func (c *rawClient) pickAddrLocked(dcID int, mediaOnly bool) string {
var fallback string
for _, opt := range c.session.Config.DCOptions {
        if opt.ID != dcID || opt.Ipv6 || opt.TCPObfuscatedOnly || opt.CDN {
                continue
        }
        addr := net.JoinHostPort(opt.IPAddress, fmt.Sprintf("%d", opt.Port))
        if mediaOnly && opt.MediaOnly {
                return addr
        }
        if !mediaOnly && !opt.MediaOnly {
                if opt.Static {
                        return addr
                }
                if fallback == "" {
                        fallback = addr
                }
        }
        if fallback == "" {
                fallback = addr
        }
}
if fallback != "" {
        return fallback
}
if mediaOnly {
        if addr, ok := prodMediaDCAddrs[dcID]; ok {
                return addr
        }
}
if addr, ok := prodDCAddrs[dcID]; ok {
        return addr
}
return prodDCAddrs[2]
}


func decodeStoredKey(rawKey, rawID []byte) (mtproto.AuthKey, error) {
var k mtproto.Key
if len(rawKey) != len(k) {
        return mtproto.AuthKey{}, errors.New("invalid auth key length")
}
copy(k[:], rawKey)
key := k.WithID()
if len(rawID) == len(key.ID) && !bytes.Equal(key.ID[:], rawID) {
        return mtproto.AuthKey{}, errors.New("auth key id mismatch")
}
return key, nil
}


func rawDialer(addr string) mtproto.Dialer {
return func(ctx context.Context) (net.Conn, error) {
        var d net.Dialer
        return d.DialContext(ctx, "tcp", addr)
}
}


type rawHandler struct {
onSession func(mtproto.Session) error
}


func (h rawHandler) OnMessage(_ *bin.Buffer) error { return nil }
func (h rawHandler) OnSession(s mtproto.Session) error {
if h.onSession != nil {
        return h.onSession(s)
}
return nil
}


func invokeWithFloodWait(ctx context.Context, conn *mtproto.Conn, req bin.Encoder, resp bin.Decoder) error {
wrapped := &rawLayerWrap{query: req}
for {
        err := conn.Invoke(ctx, wrapped, resp)
        if err == nil {
                return nil
        }
        waited, werr := mtproto.FloodWait(ctx, err)
        if waited {
                continue
        }
        return werr
}
}


func isHomeMigrateError(err error) (int, bool) {
rpcErr, ok := mtproto.As(err)
if !ok {
        return 0, false
}
switch rpcErr.Type {
case "PHONE_MIGRATE", "USER_MIGRATE", "NETWORK_MIGRATE":
        if rpcErr.Argument > 0 {
                return rpcErr.Argument, true
        }
}
return 0, false
}


func isFileMigrateError(err error) (int, bool) {
rpcErr, ok := mtproto.As(err)
if !ok {
        return 0, false
}
switch rpcErr.Type {
case "FILE_MIGRATE", "STATS_MIGRATE", "NETWORK_MIGRATE", "USER_MIGRATE", "PHONE_MIGRATE":
        if rpcErr.Argument > 0 {
                return rpcErr.Argument, true
        }
}
return 0, false
}


func isUnauthorizedError(err error) bool {
rpcErr, ok := mtproto.As(err)
if !ok {
        return false
}
return rpcErr.Code == 401 || rpcErr.Type == "AUTH_KEY_UNREGISTERED" || rpcErr.Type == "SESSION_REVOKED"
}


// --- TL Wrappers & RPC Codecs (Layer 232) ---


type rawLayerWrap struct {
query bin.Encoder
}


func (w *rawLayerWrap) Encode(b *bin.Buffer) error {
b.PutID(tlInvokeWithLayerID)
b.PutInt(tlLayer)
b.PutID(tlInvokeWithoutUpdatesID)
return w.query.Encode(b)
}


type rawInitConnectionReq struct {
APIID          int
DeviceModel    string
SystemVersion  string
AppVersion     string
SystemLangCode string
LangPack       string
LangCode       string
}


func (r *rawInitConnectionReq) Encode(b *bin.Buffer) error {
b.PutID(tlInitConnectionID)
b.PutUint32(0) // flags
b.PutInt(r.APIID)
b.PutString(r.DeviceModel)
b.PutString(r.SystemVersion)
b.PutString(r.AppVersion)
b.PutString(r.SystemLangCode)
b.PutString(r.LangPack)
b.PutString(r.LangCode)
b.PutID(tlHelpGetConfigID)
return nil
}


func (c *rawSessionConfig) Decode(b *bin.Buffer) error {
if err := b.ConsumeID(tlConfigID); err != nil {
        return err
}
var flags bin.Fields
if err := flags.Decode(b); err != nil {
        return err
}
c.BlockedMode = flags.Has(8)
c.ForceTryIpv6 = flags.Has(14)


var err error
if c.Date, err = b.Int(); err != nil {
        return err
}
if c.Expires, err = b.Int(); err != nil {
        return err
}
if c.TestMode, err = b.Bool(); err != nil {
        return err
}
if c.ThisDC, err = b.Int(); err != nil {
        return err
}
n, err := b.VectorHeader()
if err != nil {
        return err
}
if n > 0 {
        c.DCOptions = make([]rawDCOption, 0, n%bin.PreallocateLimit)
}
for i := 0; i < n; i++ {
        var opt rawDCOption
        if err := opt.decode(b); err != nil {
                return err
        }
        c.DCOptions = append(c.DCOptions, opt)
}
if c.DCTxtDomainName, err = b.String(); err != nil {
        return err
}
b.Buf = nil
return nil
}


func (d *rawDCOption) decode(b *bin.Buffer) error {
if err := b.ConsumeID(tlDCOptionID); err != nil {
        return err
}
if err := d.Flags.Decode(b); err != nil {
        return err
}
d.Ipv6 = d.Flags.Has(0)
d.MediaOnly = d.Flags.Has(1)
d.TCPObfuscatedOnly = d.Flags.Has(2)
d.CDN = d.Flags.Has(3)
d.Static = d.Flags.Has(4)
d.ThisPortOnly = d.Flags.Has(5)


var err error
if d.ID, err = b.Int(); err != nil {
        return err
}
if d.IPAddress, err = b.String(); err != nil {
        return err
}
if d.Port, err = b.Int(); err != nil {
        return err
}
if d.Flags.Has(10) {
        if d.Secret, err = b.Bytes(); err != nil {
                return err
        }
}
return nil
}


type rawDiscardDecoder struct{}


func (rawDiscardDecoder) Decode(b *bin.Buffer) error {
b.Buf = nil
return nil
}


type rawImportBotAuthReq struct {
APIID   int
APIHash string
Token   string
}


func (r *rawImportBotAuthReq) Encode(b *bin.Buffer) error {
b.PutID(tlAuthImportBotAuthID)
b.PutInt(0)
b.PutInt(r.APIID)
b.PutString(r.APIHash)
b.PutString(r.Token)
return nil
}


type rawExportAuthReq struct {
DCID int
}


func (r *rawExportAuthReq) Encode(b *bin.Buffer) error {
b.PutID(tlAuthExportAuthID)
b.PutInt(r.DCID)
return nil
}


type rawExportedAuth struct {
ID    int64
Bytes []byte
}


func (e *rawExportedAuth) Decode(b *bin.Buffer) error {
if err := b.ConsumeID(tlAuthExportedAuthID); err != nil {
        return err
}
var err error
if e.ID, err = b.Long(); err != nil {
        return err
}
if e.Bytes, err = b.Bytes(); err != nil {
        return err
}
return nil
}


type rawImportAuthReq struct {
ID    int64
Bytes []byte
}


func (r *rawImportAuthReq) Encode(b *bin.Buffer) error {
b.PutID(tlAuthImportAuthID)
b.PutLong(r.ID)
b.PutBytes(r.Bytes)
return nil
}


type rawUsersGetUsersReq struct {
self   bool
userID int64
}


func (r *rawUsersGetUsersReq) Encode(b *bin.Buffer) error {
b.PutID(tlUsersGetUsersID)
b.PutVectorHeader(1)
if r.self {
        b.PutID(tlInputUserSelfID)
        return nil
}
b.PutID(tlInputUserID)
b.PutLong(r.userID)
b.PutLong(0)
return nil
}


type rawUsersGetUsersResp struct {
found      bool
id         int64
accessHash int64
}


func (u *rawUsersGetUsersResp) Decode(b *bin.Buffer) error {
n, err := b.VectorHeader()
if err != nil {
        return err
}
if n == 0 {
        u.found = false
        return nil
}
id, err := b.PeekID()
if err != nil {
        return err
}
switch id {
case tlUserEmptyID:
        if _, err := b.Uint32(); err != nil {
                return err
        }
        uid, err := b.Long()
        if err != nil {
                return err
        }
        u.id = uid
        u.found = false
case tlUserID:
        if _, err := b.Uint32(); err != nil {
                return err
        }
        var flags, flags2 bin.Fields
        if err := flags.Decode(b); err != nil {
                return err
        }
        if err := flags2.Decode(b); err != nil {
                return err
        }
        uid, err := b.Long()
        if err != nil {
                return err
        }
        var hash int64
        if flags.Has(0) {
                if hash, err = b.Long(); err != nil {
                        return err
                }
        }
        u.id = uid
        u.accessHash = hash
        u.found = true
default:
        return fmt.Errorf("unexpected user constructor 0x%x", id)
}
b.Buf = nil
return nil
}


type rawUploadGetFileReq struct {
Precise  bool
Location rawFileLocation
Offset   int64
Limit    int
}


func (r *rawUploadGetFileReq) Encode(b *bin.Buffer) error {
b.PutID(tlUploadGetFileID)
var flags bin.Fields
if r.Precise {
        flags.Set(0)
}
if err := flags.Encode(b); err != nil {
        return err
}
if err := r.Location.encode(b); err != nil {
        return err
}
b.PutLong(r.Offset)
b.PutInt(r.Limit)
return nil
}


type rawUploadFileResp struct {
Bytes []byte
}


func (r *rawUploadFileResp) Decode(b *bin.Buffer) error {
id, err := b.PeekID()
if err != nil {
        return err
}
switch id {
case tlUploadFileID:
        _, _ = b.Uint32()
        // Every storage.FileType constructor is a 4-byte bare enum with no fields.
        if _, err := b.Uint32(); err != nil {
                return err
        }
        if _, err := b.Int(); err != nil { // mtime
                return err
        }
        r.Bytes, err = b.Bytes()
        return err
case tlUploadFileCDNRedirectID:
        _, _ = b.Uint32()
        dcID, _ := b.Int()
        b.Buf = nil
        return fmt.Errorf("upload.fileCdnRedirect (dc %d) is not supported", dcID)
default:
        return fmt.Errorf("unexpected upload.file constructor 0x%x", id)
}
}


type rawSaveFilePartReq struct {
FileID   int64
FilePart int
Bytes    []byte
}


func (r *rawSaveFilePartReq) Encode(b *bin.Buffer) error {
b.PutID(tlUploadSaveFilePartID)
b.PutLong(r.FileID)
b.PutInt(r.FilePart)
b.PutBytes(r.Bytes)
return nil
}


type rawSaveBigFilePartReq struct {
FileID         int64
FilePart       int
FileTotalParts int
Bytes          []byte
}


func (r *rawSaveBigFilePartReq) Encode(b *bin.Buffer) error {
b.PutID(tlUploadSaveBigFilePartID)
b.PutLong(r.FileID)
b.PutInt(r.FilePart)
b.PutInt(r.FileTotalParts)
b.PutBytes(r.Bytes)
return nil
}


type rawBoolResp struct {
OK bool
}


func (r *rawBoolResp) Decode(b *bin.Buffer) error {
v, err := b.Bool()
r.OK = v
return err
}


type rawInputFile struct {
Big         bool
ID          int64
Parts       int
Name        string
MD5Checksum string
}


func (f rawInputFile) encode(b *bin.Buffer) {
if f.Big {
        b.PutID(tlInputFileBigID)
        b.PutLong(f.ID)
        b.PutInt(f.Parts)
        b.PutString(f.Name)
        return
}
b.PutID(tlInputFileID)
b.PutLong(f.ID)
b.PutInt(f.Parts)
b.PutString(f.Name)
b.PutString(f.MD5Checksum)
}


type rawSendMediaReq struct {
Peer     rawInputPeer
File     rawInputFile
MimeType string
FileName string
Message  string
RandomID int64
}


func (r *rawSendMediaReq) Encode(b *bin.Buffer) error {
b.PutID(tlMessagesSendMediaID)
b.PutUint32(0) // flags
r.Peer.encode(b)
b.PutID(tlInputMediaUploadedDocID)
b.PutUint32(0) // media flags
r.File.encode(b)
b.PutString(r.MimeType)
b.PutVectorHeader(1)
b.PutID(tlDocAttrFilenameID)
b.PutString(r.FileName)
b.PutString(r.Message)
b.PutLong(r.RandomID)
return nil
}


type rawInputPeer struct {
kind       string // "", "user", "chat", "channel"
id         int64
accessHash int64
}


func (p rawInputPeer) encode(b *bin.Buffer) {
switch p.kind {
case "user":
        b.PutID(tlInputPeerUserID)
        b.PutLong(p.id)
        b.PutLong(p.accessHash)
case "chat":
        b.PutID(tlInputPeerChatID)
        b.PutLong(p.id)
case "channel":
        b.PutID(tlInputPeerChannelID)
        b.PutLong(p.id)
        b.PutLong(p.accessHash)
default:
        b.PutID(tlInputPeerEmptyID)
}
}


// rawTDLibPeerID ports the gotd/td/constant.TDLibPeerID subset Ceraa uses.
type rawTDLibPeerID int64

const (
	rawMaxTDLibChatID       = 999999999999
	rawZeroTDLibChannelID   = -1000000000000
	rawMaxTDLibUserID       = (1 << 40) - 1
	rawMinBotAPIMonoforumID = -4000000000000
	rawMaxBotAPIMonoforumID = -2002147483649
)

func (id rawTDLibPeerID) isUser() bool { return id > 0 && int64(id) <= rawMaxTDLibUserID }

func (id rawTDLibPeerID) isChat() bool { return id < 0 && id >= -rawMaxTDLibChatID }

func (id rawTDLibPeerID) isChannel() bool {
	if id >= 0 {
		return false
	}
	if int64(id) == rawZeroTDLibChannelID || id.isChat() {
		return false
	}
	// Regular channels: -1997852516352 to -1000000000001
	if id >= -1997852516352 && id <= -1000000000001 {
		return true
	}
	// Monoforums: -4000000000000 to -2002147483649
	return id >= rawMinBotAPIMonoforumID && id <= rawMaxBotAPIMonoforumID
}

func (id rawTDLibPeerID) toPlain() int64 {
	switch {
	case id.isUser():
		return int64(id)
	case id.isChat():
		return -int64(id)
	case id.isChannel():
		return -(int64(id) - rawZeroTDLibChannelID)
	}
	return 0
}

func rawPeerFromTDLib(dialogID rawTDLibPeerID, accessHash int64) rawInputPeer {
switch {
case dialogID.isUser():
        return rawInputPeer{kind: "user", id: dialogID.toPlain(), accessHash: accessHash}
case dialogID.isChat():
        return rawInputPeer{kind: "chat", id: dialogID.toPlain()}
case dialogID.isChannel():
        return rawInputPeer{kind: "channel", id: dialogID.toPlain(), accessHash: accessHash}
default:
        return rawInputPeer{}
}
}


func mtprotoRandomInt64() (int64, error) {
var buf [8]byte
if _, err := rand.Read(buf[:]); err != nil {
        return 0, err
}
return int64(binary.LittleEndian.Uint64(buf[:])), nil
}


// --- Standalone Bot API v4 file_id decoder ---


type rawFileLocation struct {
ctor uint32


id            int64
accessHash    int64
fileReference []byte
thumbSize     string


volumeID int64
localID  int
secret   int64


big  bool
peer rawInputPeer


stickerSetID   int64
stickerSetHash int64
thumbVersion   int
}


func (l rawFileLocation) encode(b *bin.Buffer) error {
switch l.ctor {
case tlInputDocumentFileLocID, tlInputPhotoFileLocID:
        b.PutID(l.ctor)
        b.PutLong(l.id)
        b.PutLong(l.accessHash)
        b.PutBytes(l.fileReference)
        b.PutString(l.thumbSize)
case tlInputPhotoLegacyLocID:
        b.PutID(l.ctor)
        b.PutLong(l.id)
        b.PutLong(l.accessHash)
        b.PutBytes(l.fileReference)
        b.PutLong(l.volumeID)
        b.PutInt(l.localID)
        b.PutLong(l.secret)
case tlInputPeerPhotoLocID:
        b.PutID(l.ctor)
        var flags bin.Fields
        if l.big {
                flags.Set(0)
        }
        _ = flags.Encode(b)
        l.peer.encode(b)
        b.PutLong(l.id)
case tlInputPeerPhotoLegacyID:
        b.PutID(l.ctor)
        var flags bin.Fields
        if l.big {
                flags.Set(0)
        }
        _ = flags.Encode(b)
        l.peer.encode(b)
        b.PutLong(l.volumeID)
        b.PutInt(l.localID)
case tlInputEncryptedFileLocID, tlInputSecureFileLocID:
        b.PutID(l.ctor)
        b.PutLong(l.id)
        b.PutLong(l.accessHash)
case tlInputStickerSetThumbID:
        b.PutID(l.ctor)
        b.PutID(tlInputStickerSetIDID)
        b.PutLong(l.stickerSetID)
        b.PutLong(l.stickerSetHash)
        b.PutInt(l.thumbVersion)
case tlInputStickerThumbLegID:
        b.PutID(l.ctor)
        b.PutID(tlInputStickerSetIDID)
        b.PutLong(l.stickerSetID)
        b.PutLong(l.stickerSetHash)
        b.PutLong(l.volumeID)
        b.PutInt(l.localID)
default:
        return fmt.Errorf("unsupported file location constructor 0x%x", l.ctor)
}
return nil
}


func decodeFileIDLocation(fileID string) (rawFileLocation, int, error) {
raw, err := base64.RawURLEncoding.DecodeString(fileID)
if err != nil {
        return rawFileLocation{}, 0, fmt.Errorf("base64 decode: %w", err)
}
data := fileIDRLEDecode(raw)
if len(data) < 2 {
        return rawFileLocation{}, 0, io.ErrUnexpectedEOF
}
version := data[len(data)-1]
if version != 4 {
        return rawFileLocation{}, 0, fmt.Errorf("unsupported file_id version %d", version)
}


payload := data[:len(data)-1]
subVersion := payload[len(payload)-1]
b := &bin.Buffer{Buf: payload}


const (
        webLocationFlag   uint32 = 1 << 24
        fileReferenceFlag uint32 = 1 << 25


        ftypeThumbnail      uint32 = 0
        ftypeProfilePhoto   uint32 = 1
        ftypePhoto          uint32 = 2
        ftypeVoice          uint32 = 3
        ftypeVideo          uint32 = 4
        ftypeDocument       uint32 = 5
        ftypeEncrypted      uint32 = 6
        ftypeSticker        uint32 = 8
        ftypeAudio          uint32 = 9
        ftypeAnimation      uint32 = 10
        ftypeVideoNote      uint32 = 13
        ftypeSecureRaw      uint32 = 14
        ftypeSecure         uint32 = 15
        ftypeBackground     uint32 = 16
        ftypeDocumentAsFile uint32 = 17
        ftypeLast           uint32 = 18
)


typeID, err := b.Uint32()
if err != nil {
        return rawFileLocation{}, 0, err
}
hasWebLocation := typeID&webLocationFlag != 0
hasReference := typeID&fileReferenceFlag != 0
typeID &^= webLocationFlag | fileReferenceFlag
if typeID >= ftypeLast {
        return rawFileLocation{}, 0, fmt.Errorf("unknown file_id type %d", typeID)
}


dcID, err := b.Uint32()
if err != nil {
        return rawFileLocation{}, 0, err
}
var fileRef []byte
if hasReference {
        if fileRef, err = b.Bytes(); err != nil {
                return rawFileLocation{}, 0, err
        }
}
if hasWebLocation {
        if _, err := b.String(); err != nil {
                return rawFileLocation{}, 0, err
        }
        return rawFileLocation{}, 0, errors.New("file id does not name a downloadable location")
}


id, err := b.Long()
if err != nil {
        return rawFileLocation{}, 0, err
}
accessHash, err := b.Long()
if err != nil {
        return rawFileLocation{}, 0, err
}


switch typeID {
case ftypeEncrypted:
        return rawFileLocation{ctor: tlInputEncryptedFileLocID, id: id, accessHash: accessHash}, int(dcID), nil
case ftypeSecureRaw, ftypeSecure:
        return rawFileLocation{ctor: tlInputSecureFileLocID, id: id, accessHash: accessHash}, int(dcID), nil
case ftypeVoice, ftypeVideo, ftypeDocument, ftypeSticker, ftypeAudio, ftypeAnimation, ftypeVideoNote, ftypeBackground, ftypeDocumentAsFile:
        return rawFileLocation{
                ctor:          tlInputDocumentFileLocID,
                id:            id,
                accessHash:    accessHash,
                fileReference: fileRef,
        }, int(dcID), nil
case ftypeThumbnail, ftypeProfilePhoto, ftypePhoto:
        loc, ok, err := decodePhotoLocation(b, subVersion, id, accessHash, fileRef)
        if err != nil {
                return rawFileLocation{}, 0, err
        }
        if !ok {
                return rawFileLocation{}, 0, errors.New("file id does not name a downloadable location")
        }
        return loc, int(dcID), nil
default:
        return rawFileLocation{}, 0, errors.New("file id does not name a downloadable location")
}
}


func decodePhotoLocation(b *bin.Buffer, subVersion byte, id, accessHash int64, fileRef []byte) (rawFileLocation, bool, error) {
var volumeID, secret int64
var localID int


if subVersion < 32 {
        v, err := b.Long()
        if err != nil {
                return rawFileLocation{}, false, err
        }
        volumeID = v
        if subVersion < 22 {
                if _, err := b.Long(); err != nil {
                        return rawFileLocation{}, false, err
                }
                if _, err := b.Int(); err != nil {
                        return rawFileLocation{}, false, err
                }
                return rawFileLocation{}, false, nil
        }
}


var photoSizeType int
if subVersion >= 4 {
        v, err := b.Int()
        if err != nil {
                return rawFileLocation{}, false, err
        }
        photoSizeType = v
}


const (
        pssLegacy                 = 0
        pssThumbnail              = 1
        pssDialogPhotoSmall       = 2
        pssDialogPhotoBig         = 3
        pssStickerSetThumbnail    = 4
        pssFullLegacy             = 5
        pssDialogPhotoSmallLegacy = 6
        pssDialogPhotoBigLegacy   = 7
        pssStickerSetThumbLegacy  = 8
        pssStickerSetThumbVersion = 9
        pssLast                   = 10
)
if photoSizeType < 0 || photoSizeType >= pssLast {
        return rawFileLocation{}, false, fmt.Errorf("unknown photo size source type %d", photoSizeType)
}


var loc rawFileLocation
var downloadable bool


switch photoSizeType {
case pssLegacy:
        if _, err := b.Long(); err != nil {
                return rawFileLocation{}, false, err
        }
case pssThumbnail:
        ft, err := b.Uint32()
        if err != nil {
                return rawFileLocation{}, false, err
        }
        tt, err := b.Int32()
        if err != nil {
                return rawFileLocation{}, false, err
        }
        if ft == 0 || ft == 2 { // Thumbnail or Photo
                downloadable = true
                loc = rawFileLocation{
                        ctor:          tlInputPhotoFileLocID,
                        id:            id,
                        accessHash:    accessHash,
                        fileReference: fileRef,
                        thumbSize:     string(tt),
                }
        }
case pssDialogPhotoSmall, pssDialogPhotoBig:
        did, err := b.Long()
        if err != nil {
                return rawFileLocation{}, false, err
        }
        dhash, err := b.Long()
        if err != nil {
                return rawFileLocation{}, false, err
        }
        downloadable = true
        loc = rawFileLocation{
                ctor: tlInputPeerPhotoLocID,
                id:   id,
                big:  photoSizeType == pssDialogPhotoBig,
                peer: rawPeerFromTDLib(rawTDLibPeerID(did), dhash),
        }
case pssStickerSetThumbnail:
        if _, err := b.Long(); err != nil {
                return rawFileLocation{}, false, err
        }
        if _, err := b.Long(); err != nil {
                return rawFileLocation{}, false, err
        }
case pssFullLegacy:
        var err error
        if volumeID, err = b.Long(); err != nil {
                return rawFileLocation{}, false, err
        }
        if secret, err = b.Long(); err != nil {
                return rawFileLocation{}, false, err
        }
        if localID, err = b.Int(); err != nil {
                return rawFileLocation{}, false, err
        }
        downloadable = true
        loc = rawFileLocation{
                ctor:          tlInputPhotoLegacyLocID,
                id:            id,
                accessHash:    accessHash,
                fileReference: fileRef,
                volumeID:      volumeID,
                localID:       localID,
                secret:        secret,
        }
case pssDialogPhotoSmallLegacy, pssDialogPhotoBigLegacy:
        did, err := b.Long()
        if err != nil {
                return rawFileLocation{}, false, err
        }
        dhash, err := b.Long()
        if err != nil {
                return rawFileLocation{}, false, err
        }
        if volumeID, err = b.Long(); err != nil {
                return rawFileLocation{}, false, err
        }
        if localID, err = b.Int(); err != nil {
                return rawFileLocation{}, false, err
        }
        downloadable = true
        loc = rawFileLocation{
                ctor:     tlInputPeerPhotoLegacyID,
                big:      photoSizeType == pssDialogPhotoBigLegacy,
                peer:     rawPeerFromTDLib(rawTDLibPeerID(did), dhash),
                volumeID: volumeID,
                localID:  localID,
        }
case pssStickerSetThumbLegacy:
        sid, err := b.Long()
        if err != nil {
                return rawFileLocation{}, false, err
        }
        shash, err := b.Long()
        if err != nil {
                return rawFileLocation{}, false, err
        }
        if volumeID, err = b.Long(); err != nil {
                return rawFileLocation{}, false, err
        }
        if localID, err = b.Int(); err != nil {
                return rawFileLocation{}, false, err
        }
        downloadable = true
        loc = rawFileLocation{
                ctor:           tlInputStickerThumbLegID,
                stickerSetID:   sid,
                stickerSetHash: shash,
                volumeID:       volumeID,
                localID:        localID,
        }
case pssStickerSetThumbVersion:
        sid, err := b.Long()
        if err != nil {
                return rawFileLocation{}, false, err
        }
        shash, err := b.Long()
        if err != nil {
                return rawFileLocation{}, false, err
        }
        ver, err := b.Int32()
        if err != nil {
                return rawFileLocation{}, false, err
        }
        downloadable = true
        loc = rawFileLocation{
                ctor:           tlInputStickerSetThumbID,
                stickerSetID:   sid,
                stickerSetHash: shash,
                thumbVersion:   int(ver),
        }
}


if subVersion < 32 && subVersion >= 22 {
        v, err := b.Int()
        if err != nil {
                return rawFileLocation{}, false, err
        }
        loc.localID = v
}


return loc, downloadable, nil
}


func fileIDRLEDecode(s []byte) []byte {
r := make([]byte, 0, len(s))
zeroPending := false
for _, cur := range s {
        if zeroPending {
                for i := byte(0); i < cur; i++ {
                        r = append(r, 0)
                }
                zeroPending = false
                continue
        }
        if cur == 0 {
                zeroPending = true
                continue
        }
        r = append(r, cur)
}
if zeroPending {
        r = append(r, 0)
}
return r
}
