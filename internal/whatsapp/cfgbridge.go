package whatsapp

import "ceraa/internal/whatsappcfg"

// The config/status/allow-list layer lives in internal/whatsappcfg so the
// hub menus can read it without this package pulling whatsmeow in. The
// aliases and wrappers keep the rest of this package (and the daemon host)
// on the names it has always used.

type Config = whatsappcfg.Config
type Status = whatsappcfg.Status

var ErrNotAPhoneNumber = whatsappcfg.ErrNotAPhoneNumber

func LoadConfig() Config                                 { return whatsappcfg.LoadConfig() }
func LoadStatus() Status                                 { return whatsappcfg.LoadStatus() }
func SaveStatus(s Status) error                          { return whatsappcfg.SaveStatus(s) }
func StatusPath() string                                 { return whatsappcfg.StatusPath() }
func SetStatusPathForTest(path string) func()            { return whatsappcfg.SetStatusPathForTest(path) }
func LoadAllowList() []string                            { return whatsappcfg.LoadAllowList() }
func SaveAllowList(jids []string) error                  { return whatsappcfg.SaveAllowList(jids) }
func AllowListPath() string                              { return whatsappcfg.AllowListPath() }
func SetAllowListPathForTest(path string) func()         { return whatsappcfg.SetAllowListPathForTest(path) }
func AddAllowListEntry(raw string) (string, bool, error) { return whatsappcfg.AddAllowListEntry(raw) }
func RemoveAllowListEntry(raw string) (bool, error)      { return whatsappcfg.RemoveAllowListEntry(raw) }
func EnvAllowList() []string                             { return whatsappcfg.EnvAllowList() }
func EffectiveAllowList() []string                       { return whatsappcfg.EffectiveAllowList() }
func Allowed(senderJID, selfJID string) bool             { return whatsappcfg.Allowed(senderJID, selfJID) }
func SameNumber(a, b string) bool                        { return whatsappcfg.SameNumber(a, b) }
