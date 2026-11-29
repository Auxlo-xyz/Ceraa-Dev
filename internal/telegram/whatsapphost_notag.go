//go:build nowhatsapp

package telegram

import (
	"ceraa/internal/config"
)

// WhatsApp hosting, size-capped build: the bridge, its whatsmeow transport
// and this file's daemon wiring are compiled out with -tags nowhatsapp, so
// a build that will never run the bridge does not carry whatsmeow, the
// protobuf tables or libsignal (~6 MB of the strip total). The stubs below
// answer the menu and command paths that can still be reached: the link,
// unlink and allow-list actions reply that this build has no WhatsApp, and
// the bridge never starts.
//
// The hub menu reads its state from internal/whatsappcfg, which stays in
// every build; an install that wants the bridge back rebuilds without the
// tag.

func startWhatsAppBridge(cfg *config.Config) {}
func stopWhatsApp()                          {}

func whatsAppStatusText() string {
	return "WhatsApp is not in this build."
}

func whatsAppLinkNow(token string, chatID int64) {
	if chatID != 0 {
		send(token, chatID, whatsAppStatusText())
	}
}

func whatsAppLinkWithPhone(token string, chatID int64, phone string) {
	whatsAppLinkNow(token, chatID)
}

func whatsAppUnlink(token string, chatID int64) {
	whatsAppLinkNow(token, chatID)
}

func whatsAppAddAllowed(token string, chatID int64, raw string) {
	whatsAppLinkNow(token, chatID)
}

func whatsAppRemoveAllowed(token string, chatID int64, raw string) {
	whatsAppLinkNow(token, chatID)
}
