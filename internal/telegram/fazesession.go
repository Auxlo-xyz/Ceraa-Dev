package telegram


// fazesession.go: the MTProto session lives in the shared faze session
// database (internal/sessiondb) under the tg namespace, replacing the
// mtproto.session file. The stored bytes are the same JSON gotd's
// FileStorage wrote, so the first open carries the old file over verbatim
// and the bot never re-authorizes. The file is only ever read after that:
// a rollback to an older build still finds the last session it knew.


import (
"context"
"errors"
"os"
"path/filepath"


"ceraa/internal/paths"
sessiondb "ceraa/internal/sessiondb"
faze "gitlab.com/emperormk01/faze"
)


// tgMTProtoKey is the faze key holding the MTProto session blob.
const tgMTProtoKey = "mtproto"


// mtprotoSessionPath is where the legacy session file lives. Read-only
// after the migration; Ceraa writes nothing there again.
func mtprotoSessionPath() string {
return filepath.Join(paths.DataDir(), "mtproto.session")
}


// fazeSessionStorage implements rawSessionStorage over the shared faze
// session database. The daemon holds the database handle, so no locking
// beyond the engine's is needed.
type fazeSessionStorage struct{}


// LoadSession returns the stored session, or errSessionNotFound when
// neither the database nor the legacy file has one.
func (fazeSessionStorage) LoadSession(_ context.Context) ([]byte, error) {
db, err := sessiondb.DB()
if err != nil {
        return nil, err
}
raw, err := db.Get(sessiondb.TgKey(tgMTProtoKey))
if errors.Is(err, faze.ErrNotFound) {
        if fileRaw, ferr := os.ReadFile(mtprotoSessionPath()); ferr == nil && len(fileRaw) > 0 {
                if perr := db.Put(sessiondb.TgKey(tgMTProtoKey), fileRaw); perr == nil {
                        return append([]byte(nil), fileRaw...), nil
                }
        }
        return nil, errSessionNotFound
}
if err != nil {
        return nil, err
}
if len(raw) == 0 {
        return nil, errSessionNotFound
}
return raw, nil
}


func (fazeSessionStorage) StoreSession(_ context.Context, data []byte) error {
db, err := sessiondb.DB()
if err != nil {
        return err
}
return db.Put(sessiondb.TgKey(tgMTProtoKey), data)
}
